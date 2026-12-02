package loadgen_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	. "github.com/temporalio/omes/internal/workertest"
	. "github.com/temporalio/omes/loadgen"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/zap"
)

func TestVerifyNoFailedWorkflowsExcept(t *testing.T) {
	t.Parallel()
	server := StartDevServer(t)
	c, err := client.Dial(client.Options{HostPort: server.FrontendHostPort(), Namespace: "default"})
	require.NoError(t, err)
	defer c.Close()

	ctx := context.Background()
	executionID := fmt.Sprintf("verify-%d", time.Now().UnixNano())
	info := ScenarioInfo{
		Client:      c,
		Namespace:   "default",
		ExecutionID: executionID,
		Logger:      zap.NewNop().Sugar(),
	}
	require.NoError(t, info.RegisterDefaultSearchAttributes(ctx))

	prefix := "w-run-" + executionID
	recoveredAttempt := prefix + "-2"
	// A recovered attempt, its child, and a workflow that is not part of any recovered attempt.
	terminated := []string{recoveredAttempt, recoveredAttempt + "/child-0", prefix + "-27"}
	for _, id := range terminated {
		_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID:        id,
			TaskQueue: "no-worker",
			TypedSearchAttributes: temporal.NewSearchAttributes(
				temporal.NewSearchAttributeKeyString(OmesExecutionIDSearchAttribute).ValueSet(executionID)),
		}, "kitchenSink")
		require.NoError(t, err)
		require.NoError(t, c.TerminateWorkflow(ctx, id, "", "test"))
	}
	require.Eventually(t, func() bool {
		resp, err := c.CountWorkflow(ctx, &workflowservice.CountWorkflowExecutionsRequest{
			Namespace: "default",
			Query:     fmt.Sprintf("%s='%s' and ExecutionStatus = 'Terminated'", OmesExecutionIDSearchAttribute, executionID),
		})
		return err == nil && resp.Count == int64(len(terminated))
	}, 30*time.Second, 200*time.Millisecond)

	err = VerifyNoFailedWorkflowsExcept(ctx, info, OmesExecutionIDSearchAttribute, executionID, nil)
	require.ErrorContains(t, err, "unexpected 3 workflows with status Terminated", "no exclusions keeps the original check")

	err = VerifyNoFailedWorkflowsExcept(ctx, info, OmesExecutionIDSearchAttribute, executionID, []string{recoveredAttempt})
	require.ErrorContains(t, err, "unexpected 1 workflows with status Terminated (e.g. "+prefix+"-27)")
	require.NotContains(t, err.Error(), recoveredAttempt+",")

	err = VerifyNoFailedWorkflowsExcept(ctx, info, OmesExecutionIDSearchAttribute, executionID,
		[]string{recoveredAttempt, prefix + "-27"})
	require.NoError(t, err)
}
