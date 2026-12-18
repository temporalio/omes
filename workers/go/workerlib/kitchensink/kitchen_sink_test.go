package kitchensink

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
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

func TestActivityActionOptions(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	probe := &activityOptionsProbe{}
	env.SetWorkerOptions(worker.Options{Interceptors: []interceptor.WorkerInterceptor{probe}})
	env.SetContextPropagators([]workflow.ContextPropagator{HeaderPropagator{}})
	env.RegisterWorkflowWithOptions(KitchenSinkWorkflow, workflow.RegisterOptions{Name: "kitchenSink"})
	env.RegisterActivityWithOptions(Noop, activity.RegisterOptions{Name: "noop"})
	headers := map[string]*common.Payload{"local": {Data: []byte("local")}}
	env.ExecuteWorkflow(KitchenSinkWorkflow, &kitchensink.WorkflowInput{InitialActions: kitchensink.ListActionSet(
		&kitchensink.Action{Variant: &kitchensink.Action_ExecActivity{ExecActivity: &kitchensink.ExecuteActivityAction{
			ActivityType:        &kitchensink.ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
			StartToCloseTimeout: durationpb.New(time.Second),
			Locality: &kitchensink.ExecuteActivityAction_Remote{Remote: &kitchensink.RemoteActivityOptions{
				DoNotEagerlyExecute: true,
			}},
		}}},
		kitchensink.GenericActivity("noop", kitchensink.DefaultRemoteActivity),
		&kitchensink.Action{Variant: &kitchensink.Action_ExecActivity{ExecActivity: &kitchensink.ExecuteActivityAction{
			ActivityType:        &kitchensink.ExecuteActivityAction_Noop{Noop: &emptypb.Empty{}},
			StartToCloseTimeout: durationpb.New(time.Second),
			Locality:            &kitchensink.ExecuteActivityAction_IsLocal{IsLocal: &emptypb.Empty{}},
			Headers:             headers,
		}}},
		kitchensink.NewEmptyReturnResultAction(),
	)})
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []bool{true, false}, probe.disableEager)
	require.Equal(t, headers, probe.localHeaders)
}

type activityOptionsProbe struct {
	interceptor.WorkerInterceptorBase
	disableEager []bool
	localHeaders map[string]*common.Payload
}

func (p *activityOptionsProbe) InterceptWorkflow(_ workflow.Context, next interceptor.WorkflowInboundInterceptor) interceptor.WorkflowInboundInterceptor {
	return &activityOptionsInbound{WorkflowInboundInterceptorBase: interceptor.WorkflowInboundInterceptorBase{Next: next}, probe: p}
}

func (p *activityOptionsProbe) InterceptActivity(_ context.Context, next interceptor.ActivityInboundInterceptor) interceptor.ActivityInboundInterceptor {
	return &activityHeadersInbound{ActivityInboundInterceptorBase: interceptor.ActivityInboundInterceptorBase{Next: next}, probe: p}
}

type activityOptionsInbound struct {
	interceptor.WorkflowInboundInterceptorBase
	probe *activityOptionsProbe
}

func (i *activityOptionsInbound) Init(out interceptor.WorkflowOutboundInterceptor) error {
	return i.Next.Init(&activityOptionsOutbound{WorkflowOutboundInterceptorBase: interceptor.WorkflowOutboundInterceptorBase{Next: out}, probe: i.probe})
}

type activityOptionsOutbound struct {
	interceptor.WorkflowOutboundInterceptorBase
	probe *activityOptionsProbe
}

func (o *activityOptionsOutbound) ExecuteActivity(ctx workflow.Context, activityType string, args ...any) workflow.Future {
	o.probe.disableEager = append(o.probe.disableEager, workflow.GetActivityOptions(ctx).DisableEagerExecution)
	return o.Next.ExecuteActivity(ctx, activityType, args...)
}

type activityHeadersInbound struct {
	interceptor.ActivityInboundInterceptorBase
	probe *activityOptionsProbe
}

func (i *activityHeadersInbound) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (any, error) {
	if activity.GetInfo(ctx).IsLocalActivity {
		i.probe.localHeaders = interceptor.Header(ctx)
	}
	return i.Next.ExecuteActivity(ctx, in)
}
