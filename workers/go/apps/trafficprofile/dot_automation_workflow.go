package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("DotAutomationWorkflow", dotAutomationWorkflow) }

// drainSignal registers a handler for the named signal that discards its payloads.
func drainSignal(ctx workflow.Context, name string) {
	ch := workflow.GetSignalChannel(ctx, name)
	workflow.Go(ctx, func(ctx workflow.Context) {
		for {
			ch.Receive(ctx, nil)
		}
	})
}

func dotAutomationWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	var p dotAutomationParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	s := in.TimeScale
	// Inbound signal at offset 0 (the profile's external list); its name is a placeholder.
	drainSignal(ctx, "s1")
	if err := startupPhase(ctx, s, p); err != nil {
		return nil, err
	}
	// WT4: the jittered wait; the observed duration is the param.
	if err := newTimer(ctx, s, p.JitterMs).Get(ctx, nil); err != nil {
		return nil, err
	}
	// WT5-WT7: status load, dispatch and final status sync, then complete.
	if err := finishPhase(ctx, s, p); err != nil {
		return nil, err
	}
	return result(p.ResultBytes), nil
}
