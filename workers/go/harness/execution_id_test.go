package harness

import (
	"context"
	"testing"

	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
)

func TestWithExecutionIDAddsTypedAttributeWithoutMutatingInput(t *testing.T) {
	other := temporal.NewSearchAttributeKeyKeyword("Other")
	opts := &sdkclient.StartWorkflowOptions{
		ID:                    "wf",
		TypedSearchAttributes: temporal.NewSearchAttributes(other.ValueSet("x")),
	}

	got := withExecutionID(opts, "exec-id")

	if v, _ := got.TypedSearchAttributes.GetKeyword(executionIDKey); v != "exec-id" {
		t.Fatalf("execution ID = %q, want exec-id", v)
	}
	if v, _ := got.TypedSearchAttributes.GetKeyword(other); v != "x" {
		t.Fatalf("existing attribute lost: %q", v)
	}
	if opts.TypedSearchAttributes.ContainsKey(executionIDKey) {
		t.Fatal("caller's options were mutated")
	}
}

func TestWithExecutionIDKeepsProjectValue(t *testing.T) {
	opts := &sdkclient.StartWorkflowOptions{
		TypedSearchAttributes: temporal.NewSearchAttributes(executionIDKey.ValueSet("mine")),
	}
	if v, _ := withExecutionID(opts, "exec-id").TypedSearchAttributes.GetKeyword(executionIDKey); v != "mine" {
		t.Fatalf("execution ID = %q, want mine", v)
	}
}

func TestWithExecutionIDUsesUntypedMapWhenProjectDoes(t *testing.T) {
	opts := &sdkclient.StartWorkflowOptions{SearchAttributes: map[string]any{"Other": "x"}}

	got := withExecutionID(opts, "exec-id")

	if got.SearchAttributes[executionIDKey.GetName()] != "exec-id" || got.SearchAttributes["Other"] != "x" {
		t.Fatalf("unexpected attributes: %v", got.SearchAttributes)
	}
	if got.TypedSearchAttributes.Size() != 0 {
		t.Fatal("typed attributes set alongside untyped ones")
	}
	if _, ok := opts.SearchAttributes[executionIDKey.GetName()]; ok {
		t.Fatal("caller's map was mutated")
	}
}

type recordingOutbound struct {
	interceptor.ClientOutboundInterceptor
	execute *interceptor.ClientExecuteWorkflowInput
	sws     *interceptor.ClientSignalWithStartWorkflowInput
}

func (r *recordingOutbound) ExecuteWorkflow(_ context.Context, in *interceptor.ClientExecuteWorkflowInput) (sdkclient.WorkflowRun, error) {
	r.execute = in
	return nil, nil
}

func (r *recordingOutbound) SignalWithStartWorkflow(_ context.Context, in *interceptor.ClientSignalWithStartWorkflowInput) (sdkclient.WorkflowRun, error) {
	r.sws = in
	return nil, nil
}

func TestExecutionIDInterceptorTagsStarts(t *testing.T) {
	next := &recordingOutbound{}
	options := BuildSDKClientOptions(ClientConfig{ExecutionID: "exec-id"})
	if len(options.Interceptors) != 1 {
		t.Fatalf("interceptors = %d, want 1", len(options.Interceptors))
	}
	outbound := options.Interceptors[0].InterceptClient(next)

	_, _ = outbound.ExecuteWorkflow(context.Background(), &interceptor.ClientExecuteWorkflowInput{Options: &sdkclient.StartWorkflowOptions{}})
	_, _ = outbound.SignalWithStartWorkflow(context.Background(), &interceptor.ClientSignalWithStartWorkflowInput{Options: &sdkclient.StartWorkflowOptions{}})

	for name, opts := range map[string]*sdkclient.StartWorkflowOptions{"execute": next.execute.Options, "signal-with-start": next.sws.Options} {
		if v, _ := opts.TypedSearchAttributes.GetKeyword(executionIDKey); v != "exec-id" {
			t.Fatalf("%s: execution ID = %q, want exec-id", name, v)
		}
	}
}

func TestBuildSDKClientOptionsWithoutExecutionIDAddsNoInterceptor(t *testing.T) {
	if n := len(BuildSDKClientOptions(ClientConfig{}).Interceptors); n != 0 {
		t.Fatalf("interceptors = %d, want 0", n)
	}
}

type rejectingOutbound struct {
	interceptor.ClientOutboundInterceptor
	calls []*sdkclient.StartWorkflowOptions
}

func (r *rejectingOutbound) ExecuteWorkflow(_ context.Context, in *interceptor.ClientExecuteWorkflowInput) (sdkclient.WorkflowRun, error) {
	r.calls = append(r.calls, in.Options)
	if in.Options.TypedSearchAttributes.ContainsKey(executionIDKey) {
		return nil, serviceerror.NewInvalidArgument("Namespace default has no mapping defined for search attribute OmesExecutionID")
	}
	return nil, nil
}

func TestExecutionIDInterceptorFallsBackWhenNamespaceLacksAttribute(t *testing.T) {
	next := &rejectingOutbound{}
	outbound := (&executionIDInterceptor{executionID: "exec-id"}).InterceptClient(next)
	start := func() error {
		_, err := outbound.ExecuteWorkflow(context.Background(), &interceptor.ClientExecuteWorkflowInput{Options: &sdkclient.StartWorkflowOptions{}})
		return err
	}

	if err := start(); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if err := start(); err != nil {
		t.Fatalf("second start: %v", err)
	}
	// Tagged attempt, untagged retry, then untagged only.
	if len(next.calls) != 3 || next.calls[1].TypedSearchAttributes.Size() != 0 || next.calls[2].TypedSearchAttributes.Size() != 0 {
		t.Fatalf("unexpected calls: %d", len(next.calls))
	}
}
