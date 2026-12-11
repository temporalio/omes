package kitchensink

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestContinueAsNewUsesGeneratedOptions(t *testing.T) {
	payload, err := converter.GetDefaultDataConverter().ToPayload(&kitchensink.WorkflowInput{})
	require.NoError(t, err)
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(KitchenSinkWorkflow, workflow.RegisterOptions{Name: "kitchenSink"})
	env.ExecuteWorkflow(KitchenSinkWorkflow, &kitchensink.WorkflowInput{InitialActions: []*kitchensink.ActionSet{{
		Actions: []*kitchensink.Action{{Variant: &kitchensink.Action_ContinueAsNew{ContinueAsNew: &kitchensink.ContinueAsNewAction{
			WorkflowType:        "kitchenSink",
			TaskQueue:           "next-queue",
			Arguments:           []*common.Payload{payload},
			WorkflowRunTimeout:  durationpb.New(2 * time.Minute),
			WorkflowTaskTimeout: durationpb.New(5 * time.Second),
		}}}},
	}}})
	var continued *workflow.ContinueAsNewError
	require.ErrorAs(t, env.GetWorkflowError(), &continued)
	require.Equal(t, "next-queue", continued.TaskQueueName)
	require.Equal(t, 2*time.Minute, continued.WorkflowRunTimeout)
	require.Equal(t, 5*time.Second, continued.WorkflowTaskTimeout)
	require.Equal(t, payload, continued.Input.Payloads[0])
}
