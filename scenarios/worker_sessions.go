package scenarios

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/internal/workerctl"
	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	sessionpb "go.temporal.io/api/session/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workerpb "go.temporal.io/api/worker/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	// PythonSDKVersionFlag is the Python SDK the scenario builds its workers from.
	PythonSDKVersionFlag = "python-sdk-version"
	// PythonWorkerDirNameFlag names a Python worker directory that omes prepare-worker built, which the scenario runs
	// its workers from instead of building its own.
	PythonWorkerDirNameFlag = "python-worker-dir-name"

	workerSessionsShutdownTimeout = 10 * time.Second
	// workerSessionsStepTimeout bounds every other step, so a step that never completes fails the iteration.
	workerSessionsStepTimeout  = 30 * time.Second
	workerSessionsPollInterval = 100 * time.Millisecond
	// workerSessionsConcurrency bounds the requests a scenario sends at once for its workflows.
	workerSessionsConcurrency = 100
	// workerSessionsHeartbeatInterval is every worker's heartbeat interval. Steps read heartbeats, and a worker's first
	// one can take a full interval, so the SDK default (60s) would not fit in a step; a server with a short worker
	// registry TTL would also evict a live worker.
	workerSessionsHeartbeatInterval = time.Second
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Checks single-session workers end to end in each iteration: a worker acquires one workflow, " +
			"never takes a second one, keeps the workflow across a graceful restart with the same stable identity, " +
			"and keeps it across continue-as-new. Starts its own Python workers, so run it without a worker. " +
			"Requires dynamic config frontend.enableSingleSessionWorkers=true and system.enableActivityEagerExecution=false " +
			"on the namespace; with eager activities on, session activities skip Matching and their placement is not exercised.",
		Options:              pythonWorkerOptions,
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return workerSessionsExecutor{} },
	})
}

// pythonWorkerOptions declares where a worker session scenario gets its Python worker: exactly one of these is set.
func pythonWorkerOptions(o *loadgen.OptionSet) {
	o.String(PythonSDKVersionFlag, "", "Python SDK version, or path to an SDK checkout, with worker session support.")
	o.String(PythonWorkerDirNameFlag, "", "Directory in workers/python of a worker that omes prepare-worker built from "+
		"such an SDK, to run instead of building one.")
}

type workerSessionsExecutor struct{}

// workerSessionNames are the names one iteration uses, shared with the test that checks its histories.
type workerSessionNames struct {
	// TaskQueue is the iteration's task queue; see workerSessionsTaskQueue.
	TaskQueue string
	// StableIdentity names the single-session worker's worker queue; both processes use it.
	StableIdentity string
	// FirstProcess and SecondProcess are the identities of the processes before and after the restart.
	FirstProcess  string
	SecondProcess string
	// Bound is the workflow the single-session worker acquires; Other is the workflow it must never take.
	Bound string
	Other string
	// Plain is the identity of a worker without sessions that runs only activities, from PlainTaskQueue.
	Plain string
	// PlainTaskQueue holds the bound workflow's activities outside the session: the server rejects those on the task
	// queue of a workflow bound to a single-session worker.
	PlainTaskQueue string
}

func newWorkerSessionNames(run *loadgen.Run) workerSessionNames {
	stableIdentity := workerSessionsName(run, "S")
	bound := run.DefaultStartWorkflowOptions().ID
	taskQueue := workerSessionsTaskQueue(run)
	return workerSessionNames{
		TaskQueue:      taskQueue,
		StableIdentity: stableIdentity,
		FirstProcess:   stableIdentity + "-proc-1",
		SecondProcess:  stableIdentity + "-proc-2",
		Bound:          bound,
		Other:          bound + "-other",
		Plain:          workerSessionsName(run, "plain"),
		PlainTaskQueue: taskQueue + "-plain",
	}
}

func (e workerSessionsExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	return runWorkerSessionsScenario(ctx, info, e.executeIteration)
}

// runWorkerSessionsScenario runs the iterations with the prepared Python worker, or builds one for it.
func runWorkerSessionsScenario(
	ctx context.Context,
	info loadgen.ScenarioInfo,
	executeIteration func(ctx context.Context, run *loadgen.Run, baseDir, dirName string) error,
) error {
	// A retry reuses the failed attempt's task queue and worker identities, so it cannot work.
	if info.Configuration.MaxIterationAttempts > 1 {
		return fmt.Errorf("%s runs each iteration with one attempt: use --max-iteration-attempts 1", info.ScenarioName)
	}
	sdkVersion, dirName := info.OptionString(PythonSDKVersionFlag), info.OptionString(PythonWorkerDirNameFlag)
	if (sdkVersion == "") == (dirName == "") {
		return fmt.Errorf("%s needs exactly one of the options %s and %s", info.ScenarioName, PythonSDKVersionFlag,
			PythonWorkerDirNameFlag)
	}
	// Each worker process loads the worker from this directory.
	baseDir := workerctl.BaseDir(info.RootPath, clioptions.LangPython)
	if dirName == "" {
		var err error
		if dirName, err = buildPythonWorker(ctx, info.Logger, baseDir, sdkVersion); err != nil {
			return err
		}
		defer os.RemoveAll(filepath.Join(baseDir, dirName))
	}

	executor := &loadgen.GenericExecutor{
		Execute: func(ctx context.Context, run *loadgen.Run) error {
			return executeIteration(ctx, run, baseDir, dirName)
		},
	}
	return executor.Run(ctx, info)
}

// workerSessionsTaskQueue is the iteration's task queue: concurrent iterations sharing one would take each other's
// workflow tasks.
func workerSessionsTaskQueue(run *loadgen.Run) string {
	return fmt.Sprintf("%s-%s-%d", run.TaskQueue(), run.ExecutionID, run.Iteration)
}

// workerSessionsName names a worker or deployment of the iteration. Like workflow IDs, it includes the execution ID:
// a later execution with the same run ID (a restarted runner) reuses iteration numbers while the registry still lists
// the earlier execution's dead workers.
func workerSessionsName(run *loadgen.Run, suffix string) string {
	return fmt.Sprintf("%s-%s-%d-%s", run.RunID, run.ExecutionID, run.Iteration, suffix)
}

// buildPythonWorker builds the Python worker from sdkVersion in a new directory in baseDir and returns the directory's
// name; the caller removes it.
func buildPythonWorker(ctx context.Context, logger *zap.SugaredLogger, baseDir, sdkVersion string) (string, error) {
	dir, err := os.MkdirTemp(baseDir, "omes-temp-sessions-")
	if err != nil {
		return "", fmt.Errorf("failed creating Python worker directory: %w", err)
	}
	builder := workerctl.Builder{
		DirName:    filepath.Base(dir),
		SdkOptions: clioptions.SdkOptions{Language: clioptions.LangPython, Version: sdkVersion},
		Logger:     logger.Named("python-builder"),
	}
	if _, err := builder.Build(ctx, baseDir); err != nil {
		return "", errors.Join(fmt.Errorf("failed building Python worker: %w", err), os.RemoveAll(dir))
	}
	return builder.DirName, nil
}

func (e workerSessionsExecutor) executeIteration(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
) (err error) {
	names := newWorkerSessionNames(run)
	iteration := newWorkerSessionsIteration(ctx, run, baseDir, dirName)
	defer func() { err = iteration.finish(err, names.Bound, names.Other) }()
	startWorker, step := iteration.startWorker, iteration.step
	sessionWorkerFlags := map[string]string{
		"worker-session-stable-identity": names.StableIdentity,
		"worker-heartbeat-interval":      workerSessionsHeartbeatInterval.String(),
	}

	stopFirst, _, err := startWorker(names.FirstProcess, names.TaskQueue, sessionWorkerFlags)
	if err != nil {
		return err
	}
	options := run.DefaultStartWorkflowOptions()
	options.TaskQueue = names.TaskQueue
	var boundRun client.WorkflowRun
	if err := step("acquisition by "+names.FirstProcess, workerSessionsStepTimeout, func(ctx context.Context) (err error) {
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
	if _, _, err := startWorker(names.Plain, names.PlainTaskQueue, map[string]string{
		"worker-activities-only":    "true",
		"worker-heartbeat-interval": workerSessionsHeartbeatInterval.String(),
	}); err != nil {
		return err
	}
	if err := step("waiting for "+names.Plain+" to poll", workerSessionsStepTimeout, func(ctx context.Context) error {
		return awaitPollers(ctx, run, names.PlainTaskQueue, enumspb.TASK_QUEUE_TYPE_ACTIVITY, names.Plain)
	}); err != nil {
		return err
	}

	if err := step("starting workflow "+names.Other, workerSessionsStepTimeout, func(ctx context.Context) error {
		options.ID = names.Other
		_, err := run.Client.ExecuteWorkflow(ctx, options, "kitchenSink", &kitchensink.WorkflowInput{})
		return err
	}); err != nil {
		return err
	}
	if err := step("session activity on "+names.FirstProcess, workerSessionsStepTimeout, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(newWorkflowSession(), 1))
	}); err != nil {
		return err
	}
	// Only the plain worker polls the plain task queue, so only it can run this activity.
	if err := step("activity outside the session", workerSessionsStepTimeout, func(ctx context.Context) error {
		actions := noopActivitySet(nil, 1)
		actions.Actions[0].GetExecActivity().TaskQueue = names.PlainTaskQueue
		return doActionsUpdate(ctx, run.Client, names.Bound, actions)
	}); err != nil {
		return err
	}
	// The other workflow's task waits on the normal task queue while the single-session worker polls, so it could
	// have taken it.
	if err := step("waiting for workflow "+names.Other+" to be backlogged", workerSessionsStepTimeout, func(ctx context.Context) error {
		return awaitTaskQueue(ctx, run.Client, &workflowservice.DescribeTaskQueueRequest{
			Namespace:     run.Namespace,
			TaskQueue:     &taskqueuepb.TaskQueue{Name: names.TaskQueue, Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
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
	// The SDK sent ShutdownWorker while shutting down; sending it again after the process has exited means no poll
	// still in flight can have reloaded the worker queue.
	if err := step("shutting down "+names.FirstProcess, workerSessionsStepTimeout, func(ctx context.Context) error {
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
	if _, _, err := startWorker(names.SecondProcess, names.TaskQueue, sessionWorkerFlags); err != nil {
		return err
	}
	if err := step("session activity after restart", workerSessionsStepTimeout, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(newWorkflowSession(), 1))
	}); err != nil {
		return err
	}

	var nextRunID string
	if err := step("continue-as-new", workerSessionsStepTimeout, func(ctx context.Context) (err error) {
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
	if err := step("session activity after continue-as-new", workerSessionsStepTimeout, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Bound, noopActivitySet(newWorkflowSession(), 1))
	}); err != nil {
		return err
	}
	if err := step("completing workflow "+names.Bound, workerSessionsStepTimeout, func(ctx context.Context) error {
		return completeWorkflow(ctx, run.Client, names.Bound, nextRunID)
	}); err != nil {
		return err
	}

	// The other workflow outlives the bound one: the single-session worker stays bound after its workflow closes.
	return step("terminating workflow "+names.Other, workerSessionsStepTimeout, func(ctx context.Context) error {
		return run.Client.TerminateWorkflow(ctx, names.Other, "", "worker_sessions: isolation checked")
	})
}

// workerSessionsIteration runs the steps of one iteration and owns its worker processes.
type workerSessionsIteration struct {
	// ctx is canceled with the cause when a worker exits on its own, so the iteration fails instead of leaving a
	// step waiting.
	ctx              context.Context
	cancel           context.CancelCauseFunc
	run              *loadgen.Run
	baseDir, dirName string
	stops            []func() error
}

func newWorkerSessionsIteration(ctx context.Context, run *loadgen.Run, baseDir, dirName string) *workerSessionsIteration {
	ctx, cancel := context.WithCancelCause(ctx)
	return &workerSessionsIteration{ctx: ctx, cancel: cancel, run: run, baseDir: baseDir, dirName: dirName}
}

// awaitWorkerExit calls exit, which makes a worker exit on its own, and waits until the worker has exited cleanly.
type awaitWorkerExit func(ctx context.Context, exit func(context.Context) error) error

// startWorker starts a worker process on taskQueue that finish stops.
func (i *workerSessionsIteration) startWorker(
	identity, taskQueue string,
	workerFlags map[string]string,
) (stop func() error, awaitExit awaitWorkerExit, err error) {
	stop, awaitExit, err = startWorkerProcess(i.ctx, i.cancel, i.run, i.baseDir, i.dirName, identity, taskQueue, workerFlags)
	if err == nil {
		i.stops = append(i.stops, stop)
	}
	return stop, awaitExit, err
}

// step runs fn with its own deadline, timeout from now.
func (i *workerSessionsIteration) step(name string, timeout time.Duration, fn func(ctx context.Context) error) error {
	ctx, cancelStep := context.WithTimeout(i.ctx, timeout)
	defer cancelStep()
	if err := fn(ctx); err != nil {
		return fmt.Errorf("%s: %w", name, withCause(ctx, err))
	}
	return nil
}

// finish terminates the workflows if the iteration failed with err, stops every worker, and returns err with any
// failure to stop.
func (i *workerSessionsIteration) finish(err error, workflowIDs ...string) error {
	if err != nil {
		terminateWorkerSessionsWorkflows(i.ctx, i.run, workflowIDs...)
	}
	for _, stop := range i.stops {
		err = errors.Join(err, stop())
	}
	i.cancel(nil)
	return err
}

// startWorkerProcess starts one worker process on taskQueue with these worker flags; stop shuts it down gracefully
// and waits for it to exit. stop can be called more than once. An exit through awaitExit does not fail the iteration.
func startWorkerProcess(
	ctx context.Context,
	failIteration context.CancelCauseFunc,
	run *loadgen.Run,
	baseDir, dirName, identity, taskQueue string,
	workerFlags map[string]string,
) (
	stop func() error,
	awaitExit awaitWorkerExit,
	err error,
) {
	runner := &workerctl.Runner{
		Builder: workerctl.Builder{
			DirName:    dirName,
			SdkOptions: clioptions.SdkOptions{Language: clioptions.LangPython},
			Logger:     run.Logger.Named(identity),
		},
		TaskQueueName:            taskQueue,
		GracefulShutdownDuration: workerSessionsShutdownTimeout,
		ScenarioID:               clioptions.ScenarioID{Scenario: run.ScenarioName, RunID: run.RunID},
		ClientOptions:            run.ClientOptions,
		LoggingOptions:           clioptions.LoggingOptions{PreparedLogger: run.Logger.Named(identity)},
	}
	if err := runner.WorkerOptions.FlagSet().Set("worker-identity", identity); err != nil {
		return nil, nil, err
	}
	for name, value := range workerFlags {
		if err := runner.WorkerOptions.FlagSet().Set(name, value); err != nil {
			return nil, nil, err
		}
	}

	workerCtx, stopWorker := context.WithCancel(ctx)
	var exitExpected atomic.Bool
	exited := make(chan struct{})
	var exitErr error
	go func() {
		err := runner.Run(workerCtx, baseDir)
		if exitExpected.Load() {
			// The runner reports any exit it did not cause as an error; only a non-zero exit status or a signal makes
			// the expected exit unclean.
			if !errors.As(err, new(*exec.ExitError)) {
				err = nil
			}
		} else if err != nil && workerCtx.Err() == nil {
			failIteration(fmt.Errorf("worker %s exited: %w", identity, err))
		}
		exitErr = err
		close(exited)
	}()
	stop = sync.OnceValue(func() error {
		stopWorker()
		select {
		case <-exited:
			return exitErr
		case <-time.After(2 * workerSessionsShutdownTimeout):
			return fmt.Errorf("timed out waiting for worker %s to exit", identity)
		}
	})
	awaitExit = func(ctx context.Context, exit func(context.Context) error) error {
		exitExpected.Store(true)
		if err := exit(ctx); err != nil {
			return err
		}
		select {
		case <-exited:
			if exitErr != nil {
				return fmt.Errorf("worker %s exited: %w", identity, exitErr)
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return stop, awaitExit, nil
}

// terminateWorkerSessionsWorkflows leaves no workflow of a failed iteration running (best effort).
func terminateWorkerSessionsWorkflows(ctx context.Context, run *loadgen.Run, workflowIDs ...string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workerSessionsStepTimeout)
	defer cancel()
	_ = forEachWorkflow(ctx, workflowIDs, func(ctx context.Context, _ int, workflowID string) error {
		if err := run.Client.TerminateWorkflow(ctx, workflowID, "", "worker_sessions: iteration failed"); err != nil {
			run.Logger.Warnf("Failed terminating workflow %s: %v", workflowID, err)
		}
		return nil
	})
}

// forEachWorkflow calls fn with the index and ID of every workflow, workerSessionsConcurrency at a time, and
// returns the first error.
func forEachWorkflow(ctx context.Context, workflowIDs []string, fn func(ctx context.Context, i int, workflowID string) error) error {
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(workerSessionsConcurrency)
	for i, workflowID := range workflowIDs {
		group.Go(func() error {
			if err := fn(ctx, i, workflowID); err != nil {
				return fmt.Errorf("workflow %s: %w", workflowID, err)
			}
			return nil
		})
	}
	return group.Wait()
}

// newWorkflowSession places activities in the workflow's session, on the worker the workflow is bound to.
func newWorkflowSession() *sessionpb.ActivitySessionOptions {
	return &sessionpb.ActivitySessionOptions{
		Placement: &sessionpb.ActivitySessionOptions_WorkflowSession{WorkflowSession: &emptypb.Empty{}},
	}
}

// noopActivitySet runs count no-op activities one after another.
func noopActivitySet(activitySession *sessionpb.ActivitySessionOptions, count int) *kitchensink.ActionSet {
	actions := make([]*kitchensink.Action, count)
	for i := range actions {
		actions[i] = &kitchensink.Action{Variant: &kitchensink.Action_ExecActivity{
			ExecActivity: &kitchensink.ExecuteActivityAction{
				ActivityType:        &kitchensink.ExecuteActivityAction_Noop{},
				StartToCloseTimeout: durationpb.New(5 * time.Second),
			},
		}}
	}
	return &kitchensink.ActionSet{Actions: actions, ActivitySession: activitySession}
}

func doActionsUpdate(ctx context.Context, c client.Client, workflowID string, actions *kitchensink.ActionSet) error {
	handle, err := startActionsUpdate(ctx, c, workflowID, actions, client.WorkflowUpdateStageCompleted)
	if err != nil {
		return err
	}
	return handle.Get(ctx, nil)
}

// startActionsUpdate sends an update that runs the actions and returns once it has reached waitForStage.
func startActionsUpdate(
	ctx context.Context,
	c client.Client,
	workflowID string,
	actions *kitchensink.ActionSet,
	waitForStage client.WorkflowUpdateStage,
) (client.WorkflowUpdateHandle, error) {
	return c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID:   workflowID,
		UpdateName:   "do_actions_update",
		WaitForStage: waitForStage,
		Args:         []any{&kitchensink.DoActionsUpdate{Variant: &kitchensink.DoActionsUpdate_DoActions{DoActions: actions}}},
	})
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

// awaitPollers waits until every worker with these identities reports in a heartbeat that the SDK has a poll for this
// type of task on the task queue in flight. DescribeTaskQueue would not do: it lists only the pollers of the root
// partition, which sees a poll on another partition only while that partition forwards it, one poll at a time.
func awaitPollers(
	ctx context.Context,
	run *loadgen.Run,
	taskQueue string,
	taskQueueType enumspb.TaskQueueType,
	identities ...string,
) error {
	for _, identity := range identities {
		if _, err := awaitWorkerHeartbeat(ctx, run.Client, run.Namespace, taskQueue, identity, func(heartbeat *workerpb.WorkerHeartbeat) bool {
			pollerInfo := heartbeat.GetWorkflowPollerInfo()
			if taskQueueType == enumspb.TASK_QUEUE_TYPE_ACTIVITY {
				pollerInfo = heartbeat.GetActivityPollerInfo()
			}
			return pollerInfo.GetCurrentPollers() > 0
		}); err != nil {
			return err
		}
	}
	return nil
}

// withCause reports why the iteration was canceled, e.g. a worker exiting, instead of a bare context error. A step
// that ran out of time keeps its own error, which says where it was waiting.
func withCause(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); err != nil && cause != nil && !errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return err
}

// completeWorkflow makes the workflow return and waits for the run to complete.
func completeWorkflow(ctx context.Context, c client.Client, workflowID, runID string) error {
	if err := signalInMain(ctx, c, workflowID, kitchensink.NewEmptyReturnResultAction()); err != nil {
		return err
	}
	return c.GetWorkflow(ctx, workflowID, runID).Get(ctx, nil)
}

// doActionsSignal is the kitchen sink workflow's signal that runs actions.
const doActionsSignal = "do_actions_signal"

func signalInMain(ctx context.Context, c client.Client, workflowID string, actions ...*kitchensink.Action) error {
	return c.SignalWorkflow(ctx, workflowID, "", doActionsSignal, &kitchensink.DoSignal_DoSignalActions{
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

// readWorkflowHistory returns every event of the run.
func readWorkflowHistory(ctx context.Context, c client.Client, workflowID, runID string) ([]*historypb.HistoryEvent, error) {
	var events []*historypb.HistoryEvent
	iter := c.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, nil
}

// eventIdentity returns the identity of the worker that started or completed the task the event records, or "".
func eventIdentity(event *historypb.HistoryEvent) string {
	switch {
	case event.GetWorkflowTaskStartedEventAttributes() != nil:
		return event.GetWorkflowTaskStartedEventAttributes().GetIdentity()
	case event.GetWorkflowTaskCompletedEventAttributes() != nil:
		return event.GetWorkflowTaskCompletedEventAttributes().GetIdentity()
	case event.GetActivityTaskStartedEventAttributes() != nil:
		return event.GetActivityTaskStartedEventAttributes().GetIdentity()
	case event.GetActivityTaskCompletedEventAttributes() != nil:
		return event.GetActivityTaskCompletedEventAttributes().GetIdentity()
	}
	return ""
}
