package loadgen

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/loadgen/journal"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/zap"
)

type startInputsClient struct {
	client.Client
	ids          []string
	inputs       []int32
	startErrors  []error
	resultErrors []error
	resultIDs    []string
}

func (c *startInputsClient) ExecuteWorkflow(ctx context.Context, opts client.StartWorkflowOptions, _ interface{}, args ...interface{}) (client.WorkflowRun, error) {
	c.ids = append(c.ids, opts.ID)
	c.inputs = append(c.inputs, args[0].(*kitchensink.WorkflowInput).ExpectedSignalCount)
	if i := len(c.ids) - 1; i < len(c.startErrors) && c.startErrors[i] != nil {
		return nil, c.startErrors[i]
	}
	return originalStartRun{id: opts.ID, client: c}, nil
}

type originalStartRun struct {
	client.WorkflowRun
	id     string
	client *startInputsClient
}

func (r originalStartRun) GetID() string    { return r.id }
func (r originalStartRun) GetRunID() string { return "original-run" }

func (r originalStartRun) Get(context.Context, interface{}) error {
	r.client.resultIDs = append(r.client.resultIDs, r.id)
	if i := len(r.client.resultIDs) - 1; i < len(r.client.resultErrors) {
		return r.client.resultErrors[i]
	}
	return nil
}

func TestKitchenSinkOriginalStartFreezesRetryConstruction(t *testing.T) {
	lostReply := serviceerror.NewDeadlineExceeded("start response unavailable")
	cl := &startInputsClient{startErrors: []error{lostReply, lostReply}}
	counter := &RunCounter{}
	generation := int32(0)
	executor := KitchenSinkExecutor{
		TestInput: &kitchensink.TestInput{
			WorkflowInput: &kitchensink.WorkflowInput{},
		},
		UpdateWorkflowOptions: func(ctx context.Context, r *Run, o *KitchenSinkWorkflowOptions) error {
			generation++
			o.StartOptions.ID = fmt.Sprintf("custom-%d", generation)
			o.Params.WorkflowInput.ExpectedSignalCount = generation
			return nil
		},
	}
	executor.RecoverOriginalStart = true

	info := ScenarioInfo{
		Client:         cl,
		Namespace:      "default",
		RunID:          "frozen",
		ExecutionID:    "same",
		Logger:         zap.NewNop().Sugar(),
		MetricsHandler: client.MetricsNopHandler,
		Configuration: RunConfiguration{
			Iterations:                    1,
			MaxConcurrent:                 1,
			MaxIterationAttempts:          3,
			DoNotRegisterSearchAttributes: true,
			Counter:                       counter,
		},
	}
	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, executor.Run(t.Context(), info))
	})
	require.Equal(t, []string{"custom-1", "custom-1", "custom-1"}, cl.ids)
	require.Equal(t, []int32{1, 1, 1}, cl.inputs)
	recoveries := counter.Snapshot().Recoveries
	require.Len(t, recoveries, 1)
	require.Equal(t, cl.ids[:2], recoveries[0].WorkflowIDs)
}

func TestKitchenSinkOriginalStartReplacesClosedExecution(t *testing.T) {
	const originalID = "w-run-exec-1"
	const replacementID = "w-run-exec-1-a2"
	cl := &startInputsClient{resultErrors: []error{
		serviceerror.NewDeadlineExceeded("result read interrupted"),
		&temporal.WorkflowExecutionError{},
	}}
	counter := &RunCounter{}
	executor := KitchenSinkExecutor{
		RecoverOriginalStart: true,
		TestInput:            &kitchensink.TestInput{WorkflowInput: &kitchensink.WorkflowInput{}},
	}
	info := ScenarioInfo{
		Client:         cl,
		Namespace:      "default",
		RunID:          "run",
		ExecutionID:    "exec",
		Logger:         zap.NewNop().Sugar(),
		MetricsHandler: client.MetricsNopHandler,
		Configuration: RunConfiguration{
			Iterations:                    1,
			MaxConcurrent:                 1,
			MaxIterationAttempts:          3,
			DoNotRegisterSearchAttributes: true,
			Counter:                       counter,
		},
	}
	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, executor.Run(t.Context(), info))
	})
	require.Equal(t, []string{originalID, replacementID}, cl.ids)
	require.Equal(t, []string{originalID, originalID, replacementID}, cl.resultIDs)
	recoveries := counter.Snapshot().Recoveries
	require.Len(t, recoveries, 1)
	require.Equal(t, []string{originalID, originalID}, recoveries[0].WorkflowIDs)
}

func TestKitchenSinkOriginalStartRejectsClientSequence(t *testing.T) {
	for _, configuredByCallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("configured_by_callback=%t", configuredByCallback), func(t *testing.T) {
			cl := &startInputsClient{}
			seq := &kitchensink.ClientSequence{ActionSets: []*kitchensink.ClientActionSet{{}}}
			executor := KitchenSinkExecutor{
				RecoverOriginalStart: true,
				TestInput:            &kitchensink.TestInput{WorkflowInput: &kitchensink.WorkflowInput{}},
			}
			if configuredByCallback {
				executor.UpdateWorkflowOptions = func(_ context.Context, _ *Run, o *KitchenSinkWorkflowOptions) error {
					o.Params.ClientSequence = seq
					return nil
				}
			} else {
				executor.TestInput.ClientSequence = seq
			}
			info := ScenarioInfo{
				Client:         cl,
				Namespace:      "default",
				Logger:         zap.NewNop().Sugar(),
				MetricsHandler: client.MetricsNopHandler,
				Configuration: RunConfiguration{
					Iterations:                    1,
					MaxConcurrent:                 1,
					DoNotRegisterSearchAttributes: true,
				},
			}
			err := executor.Run(t.Context(), info)
			require.ErrorContains(t, err, "original start recovery does not support client sequences")
			require.Empty(t, cl.ids, "invalid recovery must be rejected before starting a workflow")
		})
	}
}

type followingResultClient struct {
	client.Client
	starts int
	reads  []string
}

func (c *followingResultClient) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	c.starts++
	return &followingResultHandle{id: opts.ID, runID: "original", client: c}, nil
}

func (c *followingResultClient) GetWorkflow(_ context.Context, workflowID, runID string) client.WorkflowRun {
	return &followingResultHandle{id: workflowID, runID: runID, client: c}
}

type followingResultHandle struct {
	client.WorkflowRun
	id, runID string
	client    *followingResultClient
}

func (h *followingResultHandle) GetID() string    { return h.id }
func (h *followingResultHandle) GetRunID() string { return h.runID }

func (h *followingResultHandle) Get(context.Context, any) error {
	h.client.reads = append(h.client.reads, h.runID)
	h.runID = "continuation"
	if len(h.client.reads) == 1 {
		return serviceerror.NewDeadlineExceeded("continuation result read interrupted")
	}
	return nil
}

func TestJournaledKitchenSinkRetryKeepsOriginalRunBinding(t *testing.T) {
	backend := &testJournal{}
	cl := &followingResultClient{}
	info := recoveryInfo(backend)
	info.Client = cl
	info.Namespace = "default"
	info.Configuration.MaxIterationAttempts = 2
	executor := KitchenSinkExecutor{TestInput: &kitchensink.TestInput{WorkflowInput: &kitchensink.WorkflowInput{}}}

	require.NoError(t, executor.Run(t.Context(), info))
	require.Equal(t, 1, cl.starts)
	require.Equal(t, []string{"original", "original"}, cl.reads)
	require.Equal(t, journal.Counts{Allocated: 1, Succeeded: 1}, backend.states["lane"].Counts)
}
