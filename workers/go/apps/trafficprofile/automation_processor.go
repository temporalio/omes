package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("AutomationProcessor", automationProcessor) }

// dotAutomationParams drives AutomationProcessor, DotAutomationWorkflow and DotDreamerWorkflow,
// which share one startup / load / status-sync skeleton.
type dotAutomationParams struct {
	StartupTimerMs int64 `json:"startup_timer_ms"`
	// LongTimersMs are the waits after the load and sync activities (fixed day-long
	// waits). JitterMs is the observed jittered wait that follows them.
	LongTimersMs []int64 `json:"long_timers_ms"`
	JitterMs     int64   `json:"jitter_ms"`
	// Load is the variable block: Loads copies of the load activity. Step 3.2 changes its count.
	Load        ActivitySpec `json:"load"`
	Loads       int          `json:"loads"`
	Sync        ActivitySpec `json:"sync"`
	Status      ActivitySpec `json:"status"`
	Dispatch    ActivitySpec `json:"dispatch"`
	Final       ActivitySpec `json:"final"`
	ResultBytes int          `json:"result_bytes"`
}

func la(ctx workflow.Context, s float64, n int) error {
	for ; n > 0; n-- {
		if err := runLocalActivity(ctx, s, 0); err != nil {
			return err
		}
	}
	return nil
}

func vs(ctx workflow.Context, ids ...string) {
	for _, id := range ids {
		version(ctx, id)
	}
}

// startupPhase is workflow tasks 1-4 shared by all three types, up to the point where the
// long wait starts: startup markers, the startup timer, the load activity, the sync activity and the
// markers p16..p18.
func startupPhase(ctx workflow.Context, s float64, p dotAutomationParams) error {
	// WT1: 2 versions, 2 local activities, 2 versions, then the startup timer.
	vs(ctx, "p1", "p2")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p3")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p4")
	if err := newTimer(ctx, s, p.StartupTimerMs).Get(ctx, nil); err != nil {
		return err
	}
	// WT2: local activity, 3 versions, load activity.
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p5", "p6", "p7")
	// Variable block: p.Loads load activities (count parameter "loads", for step 3.2).
	for i := 0; i < p.Loads; i++ {
		if err := startActivity(ctx, s, p.Load).Get(ctx, nil); err != nil {
			return err
		}
	}
	// WT3: 2 versions, 2 local activities, 5 versions, sync activity.
	vs(ctx, "p8", "p9")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p10")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p11", "p12", "p13", "p14", "p15")
	if err := startActivity(ctx, s, p.Sync).Get(ctx, nil); err != nil {
		return err
	}
	// WT4 head: version, 2 local activities with a version between, then the long wait follows.
	vs(ctx, "p16")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p17")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p18")
	return nil
}

// finishPhase is the tail shared by all types: the status-load activity, the dispatch activity
// and the final status sync.
func finishPhase(ctx workflow.Context, s float64, p dotAutomationParams) error {
	// WT: local activity, then the status-load activity.
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	if err := startActivity(ctx, s, p.Status).Get(ctx, nil); err != nil {
		return err
	}
	// WT: local activity, 2 versions, local activity, 3 versions, dispatch activity.
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p19", "p20")
	if err := la(ctx, s, 1); err != nil {
		return err
	}
	vs(ctx, "p21", "p22", "p23")
	if err := startActivity(ctx, s, p.Dispatch).Get(ctx, nil); err != nil {
		return err
	}
	// WT: 2 local activities, version, final status sync activity.
	if err := la(ctx, s, 2); err != nil {
		return err
	}
	vs(ctx, "p24")
	return startActivity(ctx, s, p.Final).Get(ctx, nil)
}

func automationProcessor(ctx workflow.Context, in Input) ([]byte, error) {
	var p dotAutomationParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	s := in.TimeScale
	if err := startupPhase(ctx, s, p); err != nil {
		return nil, err
	}
	// WT4-WT7: two day-long timers, each followed by a local activity, then the jittered wait.
	for _, ms := range p.LongTimersMs {
		if err := newTimer(ctx, s, ms).Get(ctx, nil); err != nil {
			return nil, err
		}
		if err := la(ctx, s, 1); err != nil {
			return nil, err
		}
	}
	if err := newTimer(ctx, s, p.JitterMs).Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT7-WT10: status load, dispatch and final status sync, then complete.
	if err := finishPhase(ctx, s, p); err != nil {
		return nil, err
	}
	return result(p.ResultBytes), nil
}
