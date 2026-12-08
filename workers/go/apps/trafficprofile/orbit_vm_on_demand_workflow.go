package trafficprofile

import (
	"fmt"

	"go.temporal.io/sdk/workflow"
)

func init() { register("OrbitVmOnDemandWorkflow", orbitVmOnDemandWorkflow) }

// orbitVmParams drives OrbitVmOnDemandWorkflow. Activity roles, by their observed timeouts:
// Poll is the 160 s maintenance poll, Prepare runs first in every update, Work, Notify and
// Finish run in prepare_turn, and Idle runs when the idle timer fires.
type orbitVmParams struct {
	LifetimeTimerMs  int64 `json:"lifetime_timer_ms"`
	FirstIdleTimerMs int64 `json:"first_idle_timer_ms"`
	IdleTimerMs      int64 `json:"idle_timer_ms"`
	PollTimerMs      int64 `json:"poll_timer_ms"`
	// Polls is the variable block: the (poll timer -> poll activity) iterations of each
	// maintenance loop, in order: after startup, after turns 1-2, after child turns 1 and 2,
	// after turn 4. Entries 1 and 4 must be >= 1 (their first timer starts inside the turn).
	// Step 3.2 changes these counts.
	Polls     []int        `json:"polls"`
	Poll      ActivitySpec `json:"poll"`
	PollRetry ActivitySpec `json:"poll_retry"` // the poll that the trace records on attempt 2
	Prepare   ActivitySpec `json:"prepare"`
	Work      ActivitySpec `json:"work"`
	Notify    ActivitySpec `json:"notify"`
	Finish    ActivitySpec `json:"finish"`
	Idle      ActivitySpec `json:"idle"`
}

// The six updates (four prepare_turn, two track_child_turn) are accepted on arrival and then
// block until the main coroutine has issued the trace's commands for them and releases them,
// in arrival order. Determinism choice: the main coroutine waits for each update at the point
// where it arrived in the trace instead of racing it against a timer, so an early or late
// update changes only the task grouping, never the counts. The driver sends updates one at a
// time and waits for each to complete, so turn 2 cannot overlap turn 1 as it does in the
// trace: turn 1 completes before the workflow waits for turn 2. The only timer that an update
// cancels after a short gap is the 160 s poll timer of turn 1 (cancelled ~10 s later in the
// trace); it would fire instead only if turn 2 arrived over 150 s (unscaled) late.
func orbitVmOnDemandWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	var p orbitVmParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	if len(p.Polls) != 5 || p.Polls[1] < 1 || p.Polls[4] < 1 {
		return nil, fmt.Errorf("polls must have 5 entries, entries 1 and 4 >= 1: %v", p.Polls)
	}
	s := in.TimeScale

	arrived, released := 0, 0
	handler := func(ctx workflow.Context, _ []byte) error {
		n := arrived
		arrived++
		return workflow.Await(ctx, func() bool { return released > n })
	}
	for _, name := range []string{"prepare_turn", "track_child_turn"} {
		if err := workflow.SetUpdateHandler(ctx, name, handler); err != nil {
			return nil, err
		}
	}
	waited := 0 // updates the main coroutine has reached; an early update is already counted in arrived
	waitUpdate := func() error {
		waited++
		return workflow.Await(ctx, func() bool { return arrived >= waited })
	}
	release := func() { released++ }

	start := func(spec ActivitySpec) workflow.Future { return startActivity(ctx, s, spec) }
	run := func(spec ActivitySpec) error { return start(spec).Get(ctx, nil) }
	type timer struct {
		f      workflow.Future
		cancel workflow.CancelFunc
	}
	startTimer := func(ms int64) timer {
		c, cancel := workflow.WithCancel(ctx)
		return timer{newTimer(c, s, ms), cancel}
	}
	stop := func(t timer) {
		t.cancel()
		_ = t.f.Get(ctx, nil) // resolves as canceled; also lets the test environment record the cancel
	}
	// pollLoop runs n (timer -> poll) iterations; first, if set, is the already started first timer.
	pollLoop := func(n int, first workflow.Future) error {
		for i := 0; i < n; i++ {
			t := first
			if i > 0 || t == nil {
				t = newTimer(ctx, s, p.PollTimerMs)
			}
			if err := t.Get(ctx, nil); err != nil {
				return err
			}
			if err := run(p.Poll); err != nil {
				return err
			}
		}
		return nil
	}

	// WT1: markers p1..p4, lifetime timer, startup poll, first idle timer.
	vs(ctx, "p1", "p2", "p3", "p4")
	lifetime := startTimer(p.LifetimeTimerMs)
	startupPoll := start(p.Poll)
	idle := startTimer(p.FirstIdleTimerMs)
	if err := startupPoll.Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT2..WT6: startup maintenance loop (count polls[0]); WT4 carries marker p5.
	for i := 0; i < p.Polls[0]; i++ {
		if err := newTimer(ctx, s, p.PollTimerMs).Get(ctx, nil); err != nil {
			return nil, err
		}
		if err := run(p.Poll); err != nil {
			return nil, err
		}
		if i == 0 {
			version(ctx, "p5")
		}
	}

	// Turn 1 (prepare_turn). WT7: accepted, p6, prepare.
	if err := waitUpdate(); err != nil {
		return nil, err
	}
	version(ctx, "p6")
	if err := run(p.Prepare); err != nil {
		return nil, err
	}
	// WT8: cancel the lifetime timer, start work and the immediate poll.
	stop(lifetime)
	work := start(p.Work)
	if err := run(p.Poll); err != nil {
		return nil, err
	}
	// WT9: poll timer (cancelled by turn 2), cancel the idle timer.
	pollTimer := startTimer(p.PollTimerMs)
	stop(idle)
	// WT13..WT15: after work, p7, notify, complete turn 1, finish, then a new idle timer.
	if err := work.Get(ctx, nil); err != nil {
		return nil, err
	}
	version(ctx, "p7")
	notify := start(p.Notify)
	release()
	if err := run(p.Finish); err != nil {
		return nil, err
	}
	if err := notify.Get(ctx, nil); err != nil {
		return nil, err
	}
	idle = startTimer(p.IdleTimerMs)

	// Turn 2 (prepare_turn). WT10: accepted, prepare. WT11: cancel the poll timer, immediate poll.
	if err := waitUpdate(); err != nil {
		return nil, err
	}
	if err := run(p.Prepare); err != nil {
		return nil, err
	}
	stop(pollTimer)
	if err := run(p.Poll); err != nil {
		return nil, err
	}
	// WT12: the first timer of the next maintenance loop; then work.
	loopTimer := newTimer(ctx, s, p.PollTimerMs)
	if err := run(p.Work); err != nil {
		return nil, err
	}
	// WT16: p8, notify, new lifetime timer, complete turn 2, cancel the idle timer, finish.
	version(ctx, "p8")
	notify = start(p.Notify)
	lifetime = startTimer(p.LifetimeTimerMs)
	release()
	stop(idle)
	if err := run(p.Finish); err != nil {
		return nil, err
	}
	if err := notify.Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT17: idle timer (fires).
	idleFire := newTimer(ctx, s, p.IdleTimerMs)
	// WT18..WT21: maintenance loop (count polls[1]).
	if err := pollLoop(p.Polls[1], loopTimer); err != nil {
		return nil, err
	}
	// WT22: the idle timer fires; idle activity.
	if err := idleFire.Get(ctx, nil); err != nil {
		return nil, err
	}
	if err := run(p.Idle); err != nil {
		return nil, err
	}

	// Turn 3 (prepare_turn). WT24: accepted, prepare. WT25: cancel lifetime, work and poll.
	if err := waitUpdate(); err != nil {
		return nil, err
	}
	if err := run(p.Prepare); err != nil {
		return nil, err
	}
	stop(lifetime)
	work = start(p.Work)
	if err := run(p.Poll); err != nil {
		return nil, err
	}
	// WT26: poll timer (fires). WT27: p9, notify, lifetime and idle timers, complete turn 3.
	loopTimer = newTimer(ctx, s, p.PollTimerMs)
	if err := work.Get(ctx, nil); err != nil {
		return nil, err
	}
	version(ctx, "p9")
	notify = start(p.Notify)
	lifetime = startTimer(p.LifetimeTimerMs)
	idle = startTimer(p.IdleTimerMs)
	release()
	if err := notify.Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT29: the poll timer fires; the poll that retries once.
	if err := loopTimer.Get(ctx, nil); err != nil {
		return nil, err
	}
	retryPoll := start(p.PollRetry)
	// Child turn 1 (track_child_turn) arrives while that poll retries. WT30: accepted,
	// prepare. WT31: complete.
	if err := waitUpdate(); err != nil {
		return nil, err
	}
	if err := run(p.Prepare); err != nil {
		return nil, err
	}
	release()
	// WT32..WT35: the retried poll completes; immediate poll, maintenance loop (count polls[2]).
	if err := retryPoll.Get(ctx, nil); err != nil {
		return nil, err
	}
	if err := run(p.Poll); err != nil {
		return nil, err
	}
	if err := pollLoop(p.Polls[2], nil); err != nil {
		return nil, err
	}

	// Child turn 2 (track_child_turn). WT36: accepted, prepare. WT37: complete, immediate poll.
	if err := waitUpdate(); err != nil {
		return nil, err
	}
	if err := run(p.Prepare); err != nil {
		return nil, err
	}
	release()
	if err := run(p.Poll); err != nil {
		return nil, err
	}
	// WT38..WT40: maintenance loop (count polls[3]), then cancel the idle timer.
	if err := pollLoop(p.Polls[3], nil); err != nil {
		return nil, err
	}
	stop(idle)

	// Turn 4 (prepare_turn). WT41: accepted, prepare. WT42: cancel lifetime, work and poll.
	if err := waitUpdate(); err != nil {
		return nil, err
	}
	if err := run(p.Prepare); err != nil {
		return nil, err
	}
	stop(lifetime)
	work = start(p.Work)
	if err := run(p.Poll); err != nil {
		return nil, err
	}
	// WT43: poll timer. WT44: p10, notify, lifetime timer (pending at the cutoff), finish, complete.
	loopTimer = newTimer(ctx, s, p.PollTimerMs)
	if err := work.Get(ctx, nil); err != nil {
		return nil, err
	}
	version(ctx, "p10")
	notify = start(p.Notify)
	newTimer(ctx, s, p.LifetimeTimerMs)
	finish := start(p.Finish)
	release()
	if err := notify.Get(ctx, nil); err != nil {
		return nil, err
	}
	if err := finish.Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT45: idle timer (fires). WT46..WT48: maintenance loop (count polls[4]).
	idleFire = newTimer(ctx, s, p.IdleTimerMs)
	if err := pollLoop(p.Polls[4], loopTimer); err != nil {
		return nil, err
	}
	// WT49: the idle timer fires; idle activity. The source trace is open after it: the
	// workflow returns with the lifetime timer pending (D3, synthetic completion).
	if err := idleFire.Get(ctx, nil); err != nil {
		return nil, err
	}
	if err := run(p.Idle); err != nil {
		return nil, err
	}
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return nil, err
	}
	return nil, nil
}
