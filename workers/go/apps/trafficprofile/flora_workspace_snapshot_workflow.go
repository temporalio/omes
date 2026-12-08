package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("FloraWorkspaceSnapshotWorkflow", floraWorkspaceSnapshotWorkflow) }

type floraSnapshotParams struct {
	// Cycles is the variable block: the number of (timer, snapshot activity) pairs.
	// Step 3.2 changes it.
	Cycles       int          `json:"cycles"`
	FirstTimerMs int64        `json:"first_timer_ms"`
	TimerMs      int64        `json:"timer_ms"`
	Snapshot     ActivitySpec `json:"snapshot"`
}

func floraWorkspaceSnapshotWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	var p floraSnapshotParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	s := in.TimeScale
	// Initial schedule_snapshot signal (at offset 0 in the profile's external list).
	drainSignal(ctx, "schedule_snapshot")
	for i := 0; i < p.Cycles; i++ {
		ms := p.TimerMs
		if i == 0 {
			// WT1 carries marker p1 and the first (longer) timer.
			version(ctx, "p1")
			ms = p.FirstTimerMs
		}
		if err := newTimer(ctx, s, ms).Get(ctx, nil); err != nil {
			return nil, err
		}
		// Each snapshot WT; the first one carries marker p2.
		if i == 0 {
			version(ctx, "p2")
		}
		if err := startActivity(ctx, s, p.Snapshot).Get(ctx, nil); err != nil {
			return nil, err
		}
	}
	// The source trace is open here: the last timer is started and never fires (D3, synthetic completion).
	newTimer(ctx, s, p.TimerMs)
	return nil, nil
}
