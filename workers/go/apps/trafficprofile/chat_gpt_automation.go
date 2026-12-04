package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() {
	register("ChatGPTAutomationPaidWorkflow", chatGPTAutomationPaidWorkflow)
	register("ChatGPTAutomationFreeWorkflow", chatGPTAutomationFreeWorkflow)
}

// chatGPTAutomationParams drives both ChatGPT automation types.
type chatGPTAutomationParams struct {
	StartupLocalMs int64 `json:"startup_local_ms"`
	TimerMs        int64 `json:"timer_ms"`
	// Loads is the variable block: each entry adds one timer, one local
	// activity and one load activity. Step 3.2 changes its length.
	Loads       []ActivitySpec `json:"loads"`
	Status      ActivitySpec   `json:"status"`
	ResultBytes int            `json:"result_bytes"`
}

func chatGPTAutomationPaidWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return chatGPTAutomation(ctx, in)
}

func chatGPTAutomationFreeWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return chatGPTAutomation(ctx, in)
}

func chatGPTAutomation(ctx workflow.Context, in Input) ([]byte, error) {
	var p chatGPTAutomationParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	s := in.TimeScale

	// Workflow task 1: four version markers and two local activities.
	version(ctx, "p1")
	version(ctx, "p2")
	if err := runLocalActivity(ctx, s, p.StartupLocalMs); err != nil {
		return nil, err
	}
	version(ctx, "p3")
	if err := runLocalActivity(ctx, s, p.StartupLocalMs); err != nil {
		return nil, err
	}
	version(ctx, "p4")

	for i, load := range p.Loads {
		if i == 1 {
			version(ctx, "p8")
		}
		if err := newTimer(ctx, s, p.TimerMs).Get(ctx, nil); err != nil {
			return nil, err
		}
		if err := runLocalActivity(ctx, s, 0); err != nil {
			return nil, err
		}
		if i == 0 {
			version(ctx, "p5")
			version(ctx, "p6")
			version(ctx, "p7")
		}
		if err := startActivity(ctx, s, load).Get(ctx, nil); err != nil {
			return nil, err
		}
	}

	version(ctx, "p9")
	if err := startActivity(ctx, s, p.Status).Get(ctx, nil); err != nil {
		return nil, err
	}
	return result(p.ResultBytes), nil
}
