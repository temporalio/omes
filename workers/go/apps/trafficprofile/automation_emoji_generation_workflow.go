package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("AutomationEmojiGenerationWorkflow", automationEmojiGenerationWorkflow) }

func automationEmojiGenerationWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return singleActivity(ctx, in)
}
