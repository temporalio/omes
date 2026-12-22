package scenarios

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/internal/workerctl"
	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	enumspb "go.temporal.io/api/enums/v1"
	sessionpb "go.temporal.io/api/session/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	// PythonSDKVersionFlag is the Python SDK the scenario builds its workers from.
	PythonSDKVersionFlag = "python-sdk-version"

	workerSessionsShutdownTimeout = 10 * time.Second
	// workerSessionsStepTimeout bounds each step, so a step that never completes fails the iteration.
	workerSessionsStepTimeout  = 30 * time.Second
	workerSessionsPollInterval = 100 * time.Millisecond
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Checks single-session workers end to end in a single iteration: a worker acquires one workflow, " +
			"never takes a second one, keeps the workflow across a graceful restart with the same stable identity, " +
			"and keeps it across continue-as-new. Starts its own Python workers, so run it without a worker. " +
			"Requires dynamic config frontend.enableSingleSessionWorkers=true and system.enableActivityEagerExecution=false " +
			"on the namespace; with eager activities on, session activities skip Matching and their placement is not exercised.",
		Options: func(o *loadgen.OptionSet) {
			o.String(PythonSDKVersionFlag, "", "Python SDK version, or path to an SDK checkout, with worker session support.")
			o.MarkRequired(PythonSDKVersionFlag)
		},
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return workerSessionsExecutor{} },
	})
}

type workerSessionsExecutor struct{}

// workerSessionNames are the names one iteration uses, shared with the test that checks its histories.
type workerSessionNames struct {
	// StableIdentity names the single-session worker's worker queue; both processes use it.
	StableIdentity string
	// FirstProcess and SecondProcess are the identities of the processes before and after the restart.
	FirstProcess  string
	SecondProcess string
	// Bound is the workflow the single-session worker acquires; Other is the workflow it must never take.
	Bound string
	Other string
	// Plain is the identity of a worker without sessions that runs only activities from the normal task queue.
	Plain string
}

func newWorkerSessionNames(run *loadgen.Run) workerSessionNames {
	stableIdentity := fmt.Sprintf("%s-%d-S", run.RunID, run.Iteration)
	bound := run.DefaultStartWorkflowOptions().ID
	return workerSessionNames{
		StableIdentity: stableIdentity,
		FirstProcess:   stableIdentity + "-proc-1",
		SecondProcess:  stableIdentity + "-proc-2",
		Bound:          bound,
		Other:          bound + "-other",
		Plain:          fmt.Sprintf("%s-%d-plain", run.RunID, run.Iteration),
	}
}

func (e workerSessionsExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	// Iterations share the run's task queue, and a retry reuses the stable identity bound to the failed attempt's
	// workflow, so neither can work.
	if info.Configuration.Iterations != 1 || info.Configuration.MaxIterationAttempts > 1 {
		return errors.New("worker_sessions runs exactly one iteration with one attempt: use --iterations 1")
	}
	// Build the worker once; each process then loads it from this directory.
	baseDir := workerctl.BaseDir(info.RootPath, clioptions.LangPython)
	dirName := "omes-temp-sessions-" + info.ExecutionID
	builder := workerctl.Builder{
		DirName: dirName,
		SdkOptions: clioptions.SdkOptions{
			Language: clioptions.LangPython,
			Version:  info.OptionString(PythonSDKVersionFlag),
		},
		Logger: info.Logger.Named("python-builder"),
	}
	defer os.RemoveAll(filepath.Join(baseDir, dirName))
	if _, err := builder.Build(ctx, baseDir); err != nil {
		return fmt.Errorf("failed building Python worker: %w", err)
	}

	executor := &loadgen.GenericExecutor{
		Execute: func(ctx context.Context, run *loadgen.Run) error {
			return e.executeIteration(ctx, run, baseDir, dirName)
		},
	}
	return executor.Run(ctx, info)
}

func (e workerSessionsExecutor) executeIteration(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
) (err error) {
	names := newWorkerSessionNames(run)
	// A worker that exits on its own fails the iteration instead of leaving a step waiting.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var stops []func() error
	defer func() {
		if err != nil {
			terminateWorkerSessionsWorkflows(ctx, run, names.Bound, names.Other)
		}
		for _, stop := range stops {
			err = errors.Join(err, stop())
		}
	}()
	startWorker := func(identity string, workerFlags map[string]string) (stop func() error, err error) {
		stop, err = startWorkerProcess(ctx, cancel, run, baseDir, dirName, identity, workerFlags)
		if err == nil {
			stops = append(stops, stop)
		}
		return stop, err
	}
	sessionWorkerFlags := map[string]string{"worker-session-stable-identity": names.StableIdentity}
	step := func(name string, fn func(ctx context.Context) error) error {
		ctx, cancelStep := context.WithTimeout(ctx, workerSessionsStepTimeout)
		defer cancelStep()
		if err := fn(ctx); err != nil {
			return fmt.Errorf("%s: %w", name, withCause(ctx, err))
		}
		return nil
	}
	workflowSession := &sessionpb.ActivitySessionOptions{
		Placement: &sessionpb.ActivitySessionOptions_WorkflowSession{WorkflowSession: &emptypb.Empty{}},
	}

	stopFirst, err := startWorker(names.FirstProcess, sessionWorkerFlags)
	if err != nil {
		return err
	}
	options := run.DefaultStartWorkflowOptions()
	var boundRun client.WorkflowRun
	if err := step("acquisition by "+names.FirstProcess, func(ctx context.Context) (err error) {
		if boundRun, err = run.Client.ExecuteWorkflow(ctx, options, "kitchenSink", &kitchensink.WorkflowInput{}); err != nil {
			return err
		}
		// Only the single-session worker polls the task queue so far, so the update completes once it has
		// acquired the workflow.
		return doActionsUpdate(ctx, run.Client, names.Bound, &kitchensink.ActionSet{})
	}); err != nil {
		return err
	}

	// The plain worker starts only now, so the first workflow task could only go to the single-session worker.
	// It takes no workflow tasks, so it cannot take the other workflow's either.
	if _, err := startWorker(names.Plain, map[string]string{"worker-activities-only": "true"}); err != nil {
		return err
	}
	if err := step("waiting for "+names.Plain+" to poll", func(ctx context.Context) error {
		return awaitTaskQueue(ctx, run.Client, &workflowservice.DescribeTaskQueueRequest{
			Namespace:     run.Namespace,
			TaskQueue:     &taskqueuepb.TaskQueue{Name: run.TaskQueue(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			TaskQueueType: enumspb.TASK_QUEUE_TYPE_ACTIVITY,
		}, func(response *workflowservice.DescribeTaskQueueResponse) bool {
			return slices.ContainsFunc(response.GetPollers(), func(poller *taskqueuepb.PollerInfo) bool {
				return poller.GetIdentity() == names.Plain
			})
		})
	}); err != nil {
		return err
	}

	if err := step("starting workflow "+names.Other, func(ctx context.Context) error {
		options.ID = names.Other
		_, err := run.Client.ExecuteWorkflow(ctx, options, "kitchenSink", &kitchensink.WorkflowInput{})
		return err
	}); err != nil {
		return err
	}
	if err := step("session activity on "+names.FirstProcess, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(workflowSession))
	}); err != nil {
		return err
	}
	// Only the plain worker polls the normal activity queue, so it runs this activity unless the server starts it
	// eagerly on the single-session worker; the test turns eager activity execution off.
	if err := step("activity outside the session", func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(nil))
	}); err != nil {
		return err
	}
	// The other workflow's task waits on the normal task queue while the single-session worker polls, so it could
	// have taken it.
	if err := step("waiting for workflow "+names.Other+" to be backlogged", func(ctx context.Context) error {
		return awaitTaskQueue(ctx, run.Client, &workflowservice.DescribeTaskQueueRequest{
			Namespace:     run.Namespace,
			TaskQueue:     &taskqueuepb.TaskQueue{Name: run.TaskQueue(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW,
			ReportStats:   true,
		}, func(response *workflowservice.DescribeTaskQueueResponse) bool {
			return response.GetStats().GetApproximateBacklogCount() > 0
		})
	}); err != nil {
		return err
	}

	if err := stopFirst(); err != nil {
		return fmt.Errorf("stopping %s: %w", names.FirstProcess, err)
	}
	// The harness exits on SIGINT without awaiting the SDK's shutdown, so the scenario sends the ShutdownWorker the
	// SDK would have sent. Sending it after the process has exited keeps a live poll from reloading the worker queue.
	if err := step("shutting down "+names.FirstProcess, func(ctx context.Context) error {
		_, err := run.Client.WorkflowService().ShutdownWorker(ctx, &workflowservice.ShutdownWorkerRequest{
			Namespace: run.Namespace,
			// The SDK names a single-session worker's worker queue after its stable identity.
			StickyTaskQueue: names.StableIdentity,
			Identity:        names.FirstProcess,
		})
		return err
	}); err != nil {
		return err
	}
	if _, err := startWorker(names.SecondProcess, sessionWorkerFlags); err != nil {
		return err
	}
	if err := step("session activity after restart", func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(workflowSession))
	}); err != nil {
		return err
	}

	var nextRunID string
	if err := step("continue-as-new", func(ctx context.Context) (err error) {
		if err := signalInMain(ctx, run.Client, names.Bound, &kitchensink.Action{
			Variant: &kitchensink.Action_ContinueAsNew{ContinueAsNew: &kitchensink.ContinueAsNewAction{}},
		}); err != nil {
			return err
		}
		nextRunID, err = awaitContinuedAsNew(ctx, run.Client, names.Bound, boundRun.GetRunID())
		return err
	}); err != nil {
		return err
	}
	if err := step("session activity after continue-as-new", func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(workflowSession))
	}); err != nil {
		return err
	}
	if err := step("completing workflow "+names.Bound, func(ctx context.Context) error {
		if err := signalInMain(ctx, run.Client, names.Bound, kitchensink.NewEmptyReturnResultAction()); err != nil {
			return err
		}
		return run.Client.GetWorkflow(ctx, names.Bound, nextRunID).Get(ctx, nil)
	}); err != nil {
		return err
	}

	// The other workflow outlives the bound one: the single-session worker stays bound after its workflow closes.
	return step("terminating workflow "+names.Other, func(ctx context.Context) error {
		return run.Client.TerminateWorkflow(ctx, names.Other, "", "worker_sessions: isolation checked")
	})
}

// startWorkerProcess starts one worker process with these worker flags; stop shuts it down gracefully and waits for
// it to exit. stop can be called more than once.
func startWorkerProcess(
	ctx context.Context,
	failIteration context.CancelCauseFunc,
	run *loadgen.Run,
	baseDir, dirName, identity string,
	workerFlags map[string]string,
) (stop func() error, err error) {
	runner := &workerctl.Runner{
		Builder: workerctl.Builder{
			DirName:    dirName,
			SdkOptions: clioptions.SdkOptions{Language: clioptions.LangPython},
			Logger:     run.Logger.Named(identity),
		},
		TaskQueueName:            run.TaskQueue(),
		GracefulShutdownDuration: workerSessionsShutdownTimeout,
		ScenarioID:               clioptions.ScenarioID{Scenario: run.ScenarioName, RunID: run.RunID},
		ClientOptions:            run.ClientOptions,
		LoggingOptions:           clioptions.LoggingOptions{PreparedLogger: run.Logger.Named(identity)},
	}
	if err := runner.WorkerOptions.FlagSet().Set("worker-identity", identity); err != nil {
		return nil, err
	}
	for name, value := range workerFlags {
		if err := runner.WorkerOptions.FlagSet().Set(name, value); err != nil {
			return nil, err
		}
	}

	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		err := runner.Run(workerCtx, baseDir)
		if err != nil && workerCtx.Err() == nil {
			failIteration(fmt.Errorf("worker %s exited: %w", identity, err))
		}
		done <- err
	}()
	return sync.OnceValue(func() error {
		stopWorker()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * workerSessionsShutdownTimeout):
			return fmt.Errorf("timed out waiting for worker %s to exit", identity)
		}
	}), nil
}

// terminateWorkerSessionsWorkflows leaves no workflow of a failed iteration running (best effort).
func terminateWorkerSessionsWorkflows(ctx context.Context, run *loadgen.Run, workflowIDs ...string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerSessionsStepTimeout)
	defer cancel()
	for _, workflowID := range workflowIDs {
		if err := run.Client.TerminateWorkflow(ctx, workflowID, "", "worker_sessions: iteration failed"); err != nil {
			run.Logger.Warnf("Failed terminating workflow %s: %v", workflowID, err)
		}
	}
}

func noopActivitySet(activitySession *sessionpb.ActivitySessionOptions) *kitchensink.ActionSet {
	return &kitchensink.ActionSet{
		Actions: []*kitchensink.Action{{Variant: &kitchensink.Action_ExecActivity{
			ExecActivity: &kitchensink.ExecuteActivityAction{
				ActivityType:        &kitchensink.ExecuteActivityAction_Noop{},
				StartToCloseTimeout: durationpb.New(5 * time.Second),
			},
		}}},
		ActivitySession: activitySession,
	}
}

func doActionsUpdate(ctx context.Context, c client.Client, workflowID string, actions *kitchensink.ActionSet) error {
	handle, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   workflowID,
		UpdateName:   "do_actions_update",
		WaitForStage: client.WorkflowUpdateStageCompleted,
		Args:         []any{&kitchensink.DoActionsUpdate{Variant: &kitchensink.DoActionsUpdate_DoActions{DoActions: actions}}},
	})
	if err != nil {
		return err
	}
	return handle.Get(ctx, nil)
}

// awaitTaskQueue describes the task queue until done accepts the response.
func awaitTaskQueue(
	ctx context.Context,
	c client.Client,
	request *workflowservice.DescribeTaskQueueRequest,
	done func(*workflowservice.DescribeTaskQueueResponse) bool,
) error {
	for {
		response, err := c.WorkflowService().DescribeTaskQueue(ctx, request)
		if err != nil {
			return err
		}
		if done(response) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(workerSessionsPollInterval):
		}
	}
}

// withCause reports why the iteration was canceled, e.g. a worker exiting, instead of a bare context error.
func withCause(ctx context.Context, err error) error {
	if err != nil && context.Cause(ctx) != nil {
		return context.Cause(ctx)
	}
	return err
}

func signalInMain(ctx context.Context, c client.Client, workflowID string, actions ...*kitchensink.Action) error {
	return c.SignalWorkflow(ctx, workflowID, "", "do_actions_signal", &kitchensink.DoSignal_DoSignalActions{
		Variant: &kitchensink.DoSignal_DoSignalActions_DoActionsInMain{DoActionsInMain: kitchensink.SingleActionSet(actions...)},
	})
}

// awaitContinuedAsNew waits for runID to close and returns the run it continued as.
func awaitContinuedAsNew(ctx context.Context, c client.Client, workflowID, runID string) (string, error) {
	events := c.GetWorkflowHistory(ctx, workflowID, runID, true, enumspb.HISTORY_EVENT_FILTER_TYPE_CLOSE_EVENT)
	for events.HasNext() {
		event, err := events.Next()
		if err != nil {
			return "", fmt.Errorf("failed waiting for run %s to close: %w", runID, err)
		}
		if attributes := event.GetWorkflowExecutionContinuedAsNewEventAttributes(); attributes != nil {
			return attributes.GetNewExecutionRunId(), nil
		}
		return "", fmt.Errorf("run %s closed with %v instead of continuing as new", runID, event.GetEventType())
	}
	return "", fmt.Errorf("run %s has no close event", runID)
}
