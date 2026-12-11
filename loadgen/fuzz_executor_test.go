package loadgen

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"google.golang.org/protobuf/proto"
)

func TestRebindGeneratedNexusEndpoints(t *testing.T) {
	generated := kitchensink.NexusOperation(&kitchensink.ExecuteNexusOperation{
		Endpoint: "test-nexus-endpoint-previous-run",
	})
	nested := kitchensink.NexusOperation(&kitchensink.ExecuteNexusOperation{
		Endpoint: "test-nexus-endpoint-previous-run",
	})
	external := kitchensink.NexusOperation(&kitchensink.ExecuteNexusOperation{
		Endpoint: "external-endpoint",
	})
	input := &kitchensink.TestInput{WorkflowInput: &kitchensink.WorkflowInput{
		InitialActions: kitchensink.ListActionSet(
			&kitchensink.Action{Variant: &kitchensink.Action_SetWorkflowState{
				SetWorkflowState: &kitchensink.WorkflowState{Kvs: map[string]string{"key": "value"}},
			}},
			generated,
			&kitchensink.Action{Variant: &kitchensink.Action_NestedActionSet{
				NestedActionSet: kitchensink.SingleActionSet(nested),
			}},
			external,
		),
	}}
	saved := proto.Clone(input)

	require.Equal(t, 2, rebindGeneratedNexusEndpoints(input.ProtoReflect(), "test-nexus-endpoint-replay"))
	require.Equal(t, "test-nexus-endpoint-replay", generated.GetNexusOperation().Endpoint)
	require.Equal(t, "test-nexus-endpoint-replay", nested.GetNexusOperation().Endpoint)
	require.Equal(t, "external-endpoint", external.GetNexusOperation().Endpoint)
	require.Equal(t, "test-nexus-endpoint-previous-run",
		saved.(*kitchensink.TestInput).WorkflowInput.InitialActions[0].Actions[1].GetNexusOperation().Endpoint)
}
