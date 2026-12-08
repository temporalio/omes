package trafficprofile

import "go.temporal.io/sdk/workflow"

func init() { register("OrbitRootRecoveryWorkflow", orbitRootRecoveryWorkflow) }

// orbitRootRecoveryWorkflow runs one activity; attempt 1 fails with a retryable error.
func orbitRootRecoveryWorkflow(ctx workflow.Context, in Input) ([]byte, error) {
	return singleActivity(ctx, in)
}
