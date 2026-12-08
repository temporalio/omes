package harness

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync/atomic"

	"github.com/temporalio/omes/loadgen"
	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/zap"
)

var executionIDKey = temporal.NewSearchAttributeKeyKeyword(loadgen.OmesExecutionIDSearchAttribute)

// executionIDInterceptor tags every workflow a project starts with the run's
// execution ID, so run-scenario can find the run's workflows (e.g. --export-histories-dir).
type executionIDInterceptor struct {
	interceptor.ClientInterceptorBase
	executionID string
	logger      *zap.SugaredLogger
}

func (i *executionIDInterceptor) InterceptClient(next interceptor.ClientOutboundInterceptor) interceptor.ClientOutboundInterceptor {
	return &executionIDOutbound{
		ClientOutboundInterceptorBase: interceptor.ClientOutboundInterceptorBase{Next: next},
		executionID:                   i.executionID,
		logger:                        i.logger,
	}
}

type executionIDOutbound struct {
	interceptor.ClientOutboundInterceptorBase
	executionID string
	logger      *zap.SugaredLogger
	// disabled is set once the namespace rejects the attribute, so later starts skip it.
	disabled atomic.Bool
}

func (o *executionIDOutbound) ExecuteWorkflow(ctx context.Context, in *interceptor.ClientExecuteWorkflowInput) (sdkclient.WorkflowRun, error) {
	return o.start(&in.Options, func() (sdkclient.WorkflowRun, error) { return o.Next.ExecuteWorkflow(ctx, in) })
}

func (o *executionIDOutbound) SignalWithStartWorkflow(ctx context.Context, in *interceptor.ClientSignalWithStartWorkflowInput) (sdkclient.WorkflowRun, error) {
	return o.start(&in.Options, func() (sdkclient.WorkflowRun, error) { return o.Next.SignalWithStartWorkflow(ctx, in) })
}

// start tags *opts and calls the next interceptor. If the namespace has no such
// attribute (e.g. --do-not-register-search-attributes), it retries untagged; the
// rejected request created nothing, so the retry is safe.
func (o *executionIDOutbound) start(opts **sdkclient.StartWorkflowOptions, call func() (sdkclient.WorkflowRun, error)) (sdkclient.WorkflowRun, error) {
	if o.disabled.Load() {
		return call()
	}
	original := *opts
	*opts = withExecutionID(original, o.executionID)
	run, err := call()
	var invalid *serviceerror.InvalidArgument
	if *opts == original || !errors.As(err, &invalid) || !strings.Contains(invalid.Message, executionIDKey.GetName()) {
		return run, err
	}
	if o.disabled.CompareAndSwap(false, true) && o.logger != nil {
		o.logger.Warnf("Namespace rejected search attribute %s; starting workflows without it: %v", executionIDKey.GetName(), err)
	}
	*opts = original
	return call()
}

// withExecutionID returns a tagged copy of opts, leaving the caller's options and
// any value the project already set untouched.
func withExecutionID(opts *sdkclient.StartWorkflowOptions, executionID string) *sdkclient.StartWorkflowOptions {
	tagged := *opts
	// The SDK rejects options that set both the untyped and typed forms.
	if tagged.SearchAttributes != nil {
		if _, ok := tagged.SearchAttributes[executionIDKey.GetName()]; ok {
			return opts
		}
		tagged.SearchAttributes = maps.Clone(tagged.SearchAttributes)
		tagged.SearchAttributes[executionIDKey.GetName()] = executionID
		return &tagged
	}
	if tagged.TypedSearchAttributes.ContainsKey(executionIDKey) {
		return opts
	}
	tagged.TypedSearchAttributes = temporal.NewSearchAttributes(
		tagged.TypedSearchAttributes.Copy(),
		executionIDKey.ValueSet(executionID),
	)
	return &tagged
}
