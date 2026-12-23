package kitchensink

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestCheckExpectedOutputWorkflowStateEncodings(t *testing.T) {
	state := &WorkflowState{Kvs: map[string]string{"0": "x", "1": "x"}}
	binary, err := proto.Marshal(state)
	require.NoError(t, err)
	json, err := protojson.Marshal(state)
	require.NoError(t, err)
	metadata := func(encoding string) map[string][]byte {
		return map[string][]byte{"encoding": []byte(encoding), "messageType": []byte("temporal.omes.kitchen_sink.WorkflowState")}
	}
	expected := &common.Payload{Metadata: metadata("binary/protobuf"), Data: binary}
	actual := &common.Payload{Metadata: metadata("json/protobuf"), Data: json}
	require.NoError(t, CheckExpectedOutput(expected, converter.NewRawValue(actual)))

	otherJSON, err := protojson.Marshal(&WorkflowState{Kvs: map[string]string{"0": "different"}})
	require.NoError(t, err)
	actual.Data = otherJSON
	require.ErrorContains(t, CheckExpectedOutput(expected, converter.NewRawValue(actual)), "expected output")
}

func TestActivityNameAndArgsRequiresSupportedVariant(t *testing.T) {
	_, _, err := ActivityNameAndArgs(&ExecuteActivityAction{})
	require.ErrorContains(t, err, "unsupported activity type")
	_, _, err = ActivityNameAndArgs(&ExecuteActivityAction{
		ActivityType: &ExecuteActivityAction_Resources{Resources: &ExecuteActivityAction_ResourcesActivity{}},
	})
	require.ErrorContains(t, err, "unsupported activity type")
	name, args, err := ActivityNameAndArgs(&ExecuteActivityAction{
		ActivityType: &ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
	})
	require.NoError(t, err)
	require.Equal(t, "noop", name)
	require.Empty(t, args)
}
