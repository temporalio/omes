package scenarios

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"golang.org/x/sync/errgroup"
)

// The race options make worker_sessions_drain signal the workflows while the killed worker's queues drain, to check
// that a task pushed to the killed worker around the drain is moved to the spare worker exactly once.
const (
	workerSessionsDrainRaceSignalersFlag  = "race-signalers"
	workerSessionsDrainRaceSignalRateFlag = "race-signal-rate"
	workerSessionsDrainRaceSignalLeadFlag = "race-signal-lead"
	workerSessionsDrainRaceSignalForFlag  = "race-signal-for"
	workerSessionsDrainQueuedFlag         = "queued-activities"
	// workerSessionsDrainMaxRaceSignalRate bounds race-signal-rate, so each signaller waits a positive interval.
	workerSessionsDrainMaxRaceSignalRate = 10000
)

func drainRaceOptions(o *loadgen.OptionSet) {
	o.Int(workerSessionsDrainRaceSignalersFlag, 0, "When positive, this many goroutines signal random workflows "+
		"from before the kill until after the drain, each signal scheduling one session activity, and every session "+
		"activity of every workflow is checked.")
	o.Float64(workerSessionsDrainRaceSignalRateFlag, 200, "The race signals' total rate per second, so the spare "+
		"worker keeps up and start times show when a task moved.")
	o.Duration(workerSessionsDrainRaceSignalLeadFlag, 0, "How long the race signals run before the kill.")
	o.Duration(workerSessionsDrainRaceSignalForFlag, 0, "How long the race signals run after the kill; 0 is the "+
		"predicted drain time plus 5s.")
	o.Int(workerSessionsDrainQueuedFlag, -1, "With race-signalers, how many of the workflows queue a session activity "+
		"on the killed worker before the kill; -1 is all.")
}

func validateDrainRaceOptions(info loadgen.ScenarioInfo) error {
	signalers := info.OptionInt(workerSessionsDrainRaceSignalersFlag)
	if signalers < 0 {
		return fmt.Errorf("%s needs a non-negative %s", info.ScenarioName, workerSessionsDrainRaceSignalersFlag)
	}
	if signalers == 0 {
		for _, name := range []string{workerSessionsDrainRaceSignalRateFlag, workerSessionsDrainRaceSignalLeadFlag,
			workerSessionsDrainRaceSignalForFlag, workerSessionsDrainQueuedFlag} {
			if info.OptionUserSpecified(name) {
				return fmt.Errorf("%s: %s needs %s", info.ScenarioName, name, workerSessionsDrainRaceSignalersFlag)
			}
		}
		return nil
	}
	// The race checks follow one killed and one spare worker.
	if info.OptionInt(workerSessionsDrainKilledWorkersFlag) != 1 || info.OptionInt(workerSessionsDrainSpareWorkersFlag) != 1 {
		return fmt.Errorf("%s: %s needs one of %s and %s each", info.ScenarioName, workerSessionsDrainRaceSignalersFlag,
			workerSessionsDrainKilledWorkersFlag, workerSessionsDrainSpareWorkersFlag)
	}
	if rate := info.OptionFloat64(workerSessionsDrainRaceSignalRateFlag); rate <= 0 || rate > workerSessionsDrainMaxRaceSignalRate {
		return fmt.Errorf("%s needs a %s above 0 and at most %d", info.ScenarioName, workerSessionsDrainRaceSignalRateFlag,
			workerSessionsDrainMaxRaceSignalRate)
	}
	if info.OptionDuration(workerSessionsDrainRaceSignalLeadFlag) < 0 {
		return fmt.Errorf("%s needs a non-negative %s", info.ScenarioName, workerSessionsDrainRaceSignalLeadFlag)
	}
	if info.OptionDuration(workerSessionsDrainRaceSignalForFlag) < 0 {
		return fmt.Errorf("%s needs a non-negative %s", info.ScenarioName, workerSessionsDrainRaceSignalForFlag)
	}
	if queued := info.OptionInt(workerSessionsDrainQueuedFlag); queued < -1 || queued > info.OptionInt(workerSessionsDrainWorkflowsFlag) {
		return fmt.Errorf("%s needs a %s of -1, or 0 up to %s", info.ScenarioName, workerSessionsDrainQueuedFlag,
			workerSessionsDrainWorkflowsFlag)
	}
	return nil
}

// drainQueuedWorkflows returns the workflows that queue a session activity on the killed worker.
func drainQueuedWorkflows(run *loadgen.Run, workflowIDs []string) []string {
	if queued := run.OptionInt(workerSessionsDrainQueuedFlag); queued >= 0 {
		return workflowIDs[:queued]
	}
	return workflowIDs
}

// drainRaceSignals signals random workflows until stopped, each signal scheduling one session activity.
type drainRaceSignals struct {
	cancel context.CancelFunc
	group  *errgroup.Group
	// failed is done once a signal fails, or the signals stop.
	failed   context.Context
	sent     []int
	stopOnce sync.Once
}

// startDrainRace starts the race signals if the options ask for them, and lets them run for race-signal-lead. It
// returns the signals whenever it started them, so the caller can stop them after a failure.
func startDrainRace(
	ctx context.Context,
	run *loadgen.Run,
	step func(string, time.Duration, func(context.Context) error) error,
	workflowIDs []string,
) (*drainRaceSignals, error) {
	signalers := run.OptionInt(workerSessionsDrainRaceSignalersFlag)
	if signalers == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	group, failed := errgroup.WithContext(ctx)
	signals := &drainRaceSignals{cancel: cancel, group: group, failed: failed, sent: make([]int, signalers)}
	interval := time.Duration(float64(signalers) / run.OptionFloat64(workerSessionsDrainRaceSignalRateFlag) * float64(time.Second))
	for g := range signalers {
		group.Go(func() error {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-failed.Done():
					return nil
				case <-ticker.C:
				}
				workflowID := workflowIDs[rand.IntN(len(workflowIDs))]
				// The actions run in the signal handler, so each signal schedules its activity at once instead of
				// waiting for the workflow's main loop.
				err := run.Client.SignalWorkflow(failed, workflowID, "", doActionsSignal, &kitchensink.DoSignal_DoSignalActions{
					Variant: &kitchensink.DoSignal_DoSignalActions_DoActions{DoActions: noopActivitySet(newWorkflowSession(), 1)},
				})
				if failed.Err() != nil {
					return nil
				}
				if err != nil {
					return fmt.Errorf("signalling workflow %s: %w", workflowID, err)
				}
				signals.sent[g]++
			}
		})
	}
	lead := run.OptionDuration(workerSessionsDrainRaceSignalLeadFlag)
	return signals, step(fmt.Sprintf("signalling for %v before the kill", lead), lead+workerSessionsStepTimeout, func(ctx context.Context) error {
		return signals.wait(ctx, lead)
	})
}

// wait waits for d, and fails early if a signal fails.
func (s *drainRaceSignals) wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.failed.Done():
		if _, err := s.stop(); err != nil {
			return err
		}
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// stop stops the signals and returns how many were sent and the first failure. Only the first call reports the
// failure, so a caller that stops the signals after another failure does not report it twice.
func (s *drainRaceSignals) stop() (sent int, err error) {
	s.stopOnce.Do(func() {
		s.cancel()
		err = s.group.Wait()
	})
	for _, count := range s.sent {
		sent += count
	}
	return sent, err
}

// runDrainRace finishes an iteration whose workflows are signalled across the kill: it lets the signals run for
// race-signal-for after the kill, waits for every workflow to have nothing pending, and checks every session activity
// and every task pushed to the killed worker. A workflow still pending at the deadline is reported as stuck, not failed
// on the spot.
func runDrainRace(
	run *loadgen.Run,
	step func(string, time.Duration, func(context.Context) error) error,
	names workerSessionsDrainNames,
	fillers []string,
	queued int,
	signals *drainRaceSignals,
	exited time.Time,
	drainTime, bulkTimeout time.Duration,
) error {
	signalFor := run.OptionDuration(workerSessionsDrainRaceSignalForFlag)
	if signalFor == 0 {
		signalFor = drainTime + 5*time.Second
	}
	var sent int
	if err := step(fmt.Sprintf("signalling until %v after the kill", signalFor), signalFor+workerSessionsStepTimeout, func(ctx context.Context) error {
		if err := signals.wait(ctx, time.Until(exited.Add(signalFor))); err != nil {
			return err
		}
		var err error
		sent, err = signals.stop()
		return err
	}); err != nil {
		return err
	}

	n := len(names.Workflows)
	stuck := make([]bool, n)
	closed := make([]bool, n)
	settleTimeout := 2*run.OptionDuration(workerSessionsRegistryTTLFlag) + drainTime + bulkTimeout
	if err := step("waiting for every workflow to have nothing pending", settleTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, names.Workflows, func(ctx context.Context, i int, workflowID string) error {
			err := awaitPendingActivities(ctx, run.Client, workflowID, 0, enumspb.PENDING_ACTIVITY_STATE_UNSPECIFIED, true)
			switch {
			case ctx.Err() != nil:
				stuck[i] = true
			case errors.Is(err, errWorkflowNotRunning):
				closed[i] = true
			default:
				return err
			}
			return nil
		})
	}); err != nil {
		return err
	}

	histories := make([][]*historypb.HistoryEvent, n)
	if err := step("reading histories", bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, names.Workflows, func(ctx context.Context, i int, workflowID string) (err error) {
			histories[i], err = readWorkflowHistory(ctx, run.Client, workflowID, "")
			return err
		})
	}); err != nil {
		return err
	}
	check := checkDrainRace(names, queued, histories, exited)
	var completed []string
	for i, workflowID := range names.Workflows {
		switch {
		case closed[i]:
			check.problems = append(check.problems, fmt.Sprintf("%s closed before it was completed", workflowID))
		case !stuck[i]:
			completed = append(completed, workflowID)
		}
	}
	logDrainRace(run, names, check, stuck, exited, sent)
	if err := finishDrainIteration(run, step, completed, fillers, bulkTimeout); err != nil {
		return err
	}
	if stuckCount := n - len(completed) - countTrue(closed); stuckCount > 0 || len(check.problems) > 0 {
		return fmt.Errorf("drain race: %d workflows stuck, %d problems", stuckCount, len(check.problems))
	}
	return nil
}

func countTrue(values []bool) (count int) {
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

// drainRaceAdd is a task History pushed to the killed worker's queue, and when the spare worker started it.
type drainRaceAdd struct {
	workflowID string
	kind       string
	// signal reports whether a race signal made the task: a workflow task for a signal received since the workflow's
	// last workflow task, or any session activity but a queued workflow's first.
	signal bool
	// moved is when History unbound the workflow from the killed worker for this task, if its history shows it (a
	// workflow task scheduled on the normal queue), or else when the spare worker started the task.
	scheduled, moved, started time.Time
}

const (
	drainRaceAddActivity     = "activity"
	drainRaceAddWorkflowTask = "workflow task"
)

// drainRaceCheck is what the histories of a race iteration show.
type drainRaceCheck struct {
	// activities is the number of session activities, signals the number of race signals the workflows received.
	activities, signals int
	// signalTimes are when the workflows received the race signals.
	signalTimes []time.Time
	// adds are the tasks pushed to the killed worker and started by the spare one.
	adds []drainRaceAdd
	// drainStart is when the killed worker's queues began draining: its first unbind, or the exit if that came first.
	drainStart time.Time
	problems   []string
}

// checkDrainRace checks the histories of a race iteration: each workflow ran one session activity per race signal it
// received, plus the queued one for the first queued workflows; each ran exactly once, as attempt 1, on the spare
// worker; the killed worker started no workflow task after the drain began; and at least one task pushed to the killed
// worker, and one made by a race signal, were started by the spare one.
func checkDrainRace(names workerSessionsDrainNames, queued int, histories [][]*historypb.HistoryEvent, exited time.Time) drainRaceCheck {
	type activity struct {
		scheduled, started time.Time
		onKilled           bool
		starts             int
		completed          bool
	}
	check := drainRaceCheck{drainStart: exited}
	var killedWorkflowTaskStarts []time.Time
	for w, events := range histories {
		workflowID := names.Workflows[w]
		binder := ""
		var taskScheduled time.Time
		taskOnKilled := false
		var unbinds []time.Time
		byID := map[int64]*activity{}
		signals, signalsSinceTask := 0, 0
		for i, event := range events {
			at := event.GetEventTime().AsTime()
			switch {
			case event.GetWorkflowExecutionSignaledEventAttributes().GetSignalName() == doActionsSignal:
				signals++
				signalsSinceTask++
				check.signalTimes = append(check.signalTimes, at)
			case event.GetWorkflowTaskScheduledEventAttributes() != nil:
				kind := event.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue().GetKind()
				if i > 1 && kind == enumspb.TASK_QUEUE_KIND_NORMAL && binder == names.Killed[0] {
					unbinds = append(unbinds, at)
					if at.Before(check.drainStart) {
						check.drainStart = at
					}
				}
				taskScheduled = at
				taskOnKilled = kind == enumspb.TASK_QUEUE_KIND_STICKY && binder == names.Killed[0]
			case event.GetWorkflowTaskStartedEventAttributes() != nil:
				switch identity := eventIdentity(event); {
				case identity == names.Killed[0]:
					killedWorkflowTaskStarts = append(killedWorkflowTaskStarts, at)
				case taskOnKilled:
					check.adds = append(check.adds, drainRaceAdd{workflowID: workflowID, kind: drainRaceAddWorkflowTask,
						signal: signalsSinceTask > 0, scheduled: taskScheduled, moved: at, started: at})
				}
				taskOnKilled = false
			case event.GetWorkflowTaskCompletedEventAttributes() != nil:
				binder = eventIdentity(event)
				signalsSinceTask = 0
			case event.GetActivityTaskScheduledEventAttributes().GetSessionOptions() != nil:
				byID[event.GetEventId()] = &activity{scheduled: at, onKilled: binder == names.Killed[0]}
			case event.GetActivityTaskStartedEventAttributes() != nil:
				attributes := event.GetActivityTaskStartedEventAttributes()
				a := byID[attributes.GetScheduledEventId()]
				if a == nil {
					continue
				}
				a.starts++
				a.started = at
				if identity := eventIdentity(event); identity != names.Spare[0] {
					check.problems = append(check.problems, fmt.Sprintf("%s: activity %d started by %s", workflowID,
						attributes.GetScheduledEventId(), identity))
				}
				if attributes.GetAttempt() != 1 {
					check.problems = append(check.problems, fmt.Sprintf("%s: activity %d attempt %d", workflowID,
						attributes.GetScheduledEventId(), attributes.GetAttempt()))
				}
			case event.GetActivityTaskCompletedEventAttributes() != nil:
				if a := byID[event.GetActivityTaskCompletedEventAttributes().GetScheduledEventId()]; a != nil {
					a.completed = true
				}
			}
		}
		check.signals += signals
		check.activities += len(byID)
		want := signals
		if w < queued {
			want++
		}
		if len(byID) != want {
			check.problems = append(check.problems, fmt.Sprintf("%s: %d session activities, want %d (%d race signals)",
				workflowID, len(byID), want, signals))
		}
		for n, id := range slices.Sorted(maps.Keys(byID)) {
			a := byID[id]
			if a.starts != 1 || !a.completed {
				check.problems = append(check.problems, fmt.Sprintf("%s: activity %d started %d times, completed %v",
					workflowID, id, a.starts, a.completed))
				continue
			}
			if a.onKilled {
				moved := a.started
				if i := slices.IndexFunc(unbinds, func(unbind time.Time) bool { return !unbind.Before(a.scheduled) }); i >= 0 {
					moved = unbinds[i]
				}
				check.adds = append(check.adds, drainRaceAdd{workflowID: workflowID, kind: drainRaceAddActivity,
					signal: n > 0 || w >= queued, scheduled: a.scheduled, moved: moved, started: a.started})
			}
		}
	}
	for _, started := range killedWorkflowTaskStarts {
		if started.After(check.drainStart) {
			check.problems = append(check.problems, fmt.Sprintf("the killed worker started a workflow task at %v, "+
				"after the drain began at %v", started, check.drainStart))
		}
	}
	if check.activities == 0 {
		check.problems = append(check.problems, "no session activity ran")
	}
	if len(check.adds) == 0 {
		check.problems = append(check.problems, "no task pushed to the killed worker was started by the spare one")
	}
	// The queued activities always move; this shows the race signals reached the killed worker's queues too, with
	// their task moved once the drain began.
	if !slices.ContainsFunc(check.adds, func(add drainRaceAdd) bool { return add.signal && !add.moved.Before(check.drainStart) }) {
		check.problems = append(check.problems, "no task a race signal made was pushed to the killed worker and moved "+
			"to the spare one after the drain began")
	}
	return check
}

// logDrainRace logs a race iteration. The drain's end is in the server's log only (the queue unloads), so each task
// pushed to the killed worker is logged at debug level, with a histogram of the signals, for comparing with it offline.
func logDrainRace(run *loadgen.Run, names workerSessionsDrainNames, check drainRaceCheck, stuck []bool, exited time.Time, sent int) {
	counts := map[string]int{}
	latencies := make([]time.Duration, 0, len(check.adds))
	for _, add := range check.adds {
		counts[add.kind]++
		latencies = append(latencies, add.started.Sub(add.scheduled))
		run.Logger.Debugf("Drain race add: kind=%q workflow=%s scheduled=%d moved=%d started=%d", add.kind, add.workflowID,
			add.scheduled.UnixMilli(), add.moved.UnixMilli(), add.started.UnixMilli())
	}
	if len(check.signalTimes) > 0 {
		const bucket = 100 * time.Millisecond
		times := slices.SortedFunc(slices.Values(check.signalTimes), time.Time.Compare)
		buckets := make([]int, int(times[len(times)-1].Sub(times[0])/bucket)+1)
		for _, at := range times {
			buckets[int(at.Sub(times[0])/bucket)]++
		}
		run.Logger.Debugf("Drain race signals: first=%d bucket=%v counts=%v", times[0].UnixMilli(), bucket, buckets)
	}
	latency := "n/a"
	if len(latencies) > 0 {
		slices.Sort(latencies)
		latency = fmt.Sprintf("p50 %v max %v", percentile(latencies, 0.5), latencies[len(latencies)-1].Round(time.Millisecond))
	}
	var stuckIDs []string
	for i, isStuck := range stuck {
		if isStuck {
			stuckIDs = append(stuckIDs, names.Workflows[i])
		}
	}
	run.Logger.Infof("Drain race: %d signals sent by the client, %d received; drain began %d (%v after the exit at %d); %d session "+
		"activities checked; pushed to %s and started by %s: %d activities, %d workflow tasks, add to start %s; stuck "+
		"workflows %d %v; problems %d", sent, check.signals, check.drainStart.UnixMilli(),
		check.drainStart.Sub(exited).Round(time.Millisecond), exited.UnixMilli(), check.activities, names.Killed[0],
		names.Spare[0], counts[drainRaceAddActivity], counts[drainRaceAddWorkflowTask], latency, len(stuckIDs), stuckIDs,
		len(check.problems))
	for _, problem := range check.problems[:min(len(check.problems), 20)] {
		run.Logger.Errorf("Drain race problem: %s", problem)
	}
}
