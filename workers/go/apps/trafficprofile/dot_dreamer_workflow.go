package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("DotDreamerWorkflow", dotDreamerWorkflow) }

type dotDreamerParams struct {
	StartupTimerMs int64 `json:"startup_timer_ms"`
	// Load is the variable block: Loads copies of the load activity. Step 3.2 changes its count.
	Load        ActivitySpec `json:"load"`
	Loads       int          `json:"loads"`
	LongTimerMs int64        `json:"long_timer_ms"`
	ResultBytes int          `json:"result_bytes"`
}

func dotDreamerWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	var p dotDreamerParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	s := in.TimeScale
	// WT1: markers p1..p4, two local activities, the startup timer.
	vs(ctx, "p1", "p2")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p3")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p4")
	if err := newTimer(ctx, s, p.StartupTimerMs).Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT2: local activity, p5..p7, load activity (count parameter "loads", for step 3.2).
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p5", "p6", "p7")
	for i := 0; i < p.Loads; i++ {
		if err := startActivity(ctx, s, p.Load).Get(ctx, nil); err != nil {
			return nil, err
		}
	}
	// WT3: five local activities interleaved with p8..p16, then the long timer.
	vs(ctx, "p8", "p9")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p10")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p11", "p12", "p13")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p14")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p15")
	if err := la(ctx, s, 1); err != nil {
		return nil, err
	}
	vs(ctx, "p16")
	// WT4: the inbound signal cancels the pending long timer; then complete.
	ch := workflow.GetSignalChannel(ctx, "s1")
	timerCtx, cancel := workflow.WithCancel(ctx)
	timer := newTimer(timerCtx, s, p.LongTimerMs)
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(ch, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil) })
	sel.AddFuture(timer, func(workflow.Future) {})
	sel.Select(ctx)
	cancel()
	_ = timer.Get(ctx, nil) // resolves as canceled; also lets the test environment record the cancel
	return result(p.ResultBytes), nil
}
