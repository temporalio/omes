package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("FloraWorkspaceSetupWorkflow", floraWorkspaceSetupWorkflow) }

// floraWorkspaceSetupWorkflow runs one activity; attempt 1 fails by heartbeat timeout.
func floraWorkspaceSetupWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return singleActivity(ctx, in)
}
