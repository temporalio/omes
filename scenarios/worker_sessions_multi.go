package scenarios

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	enumspb "go.temporal.io/api/enums/v1"
	sessionpb "go.temporal.io/api/session/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workerpb "go.temporal.io/api/worker/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/types/known/emptypb"
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Checks multi-session workers end to end in a single iteration: a workflow bound to one of two " +
			"workers stays on it while the other polls, moves to the other worker when the first shuts down " +
			"gracefully, and keeps the new worker across continue-as-new. Starts its own Python workers and kills the " +
			"first through a standalone activity on its control queue, so run it without a worker. Requires dynamic " +
			"config frontend.enableMultiSessionWorkers=true, system.enableActivityEagerExecution=false and " +
			"activity.enableStandalone=true on the namespace; with eager activities on, session activities skip " +
			"Matching and their placement is not exercised.",
		Options: func(o *loadgen.OptionSet) {
			o.String(PythonSDKVersionFlag, "", "Python SDK version, or path to an SDK checkout, with worker session support.")
			o.MarkRequired(PythonSDKVersionFlag)
		},
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return workerSessionsMultiExecutor{} },
	})
}

// workerSessionsMultiActivities is how many session activities run while the workflow is bound to each worker.
const workerSessionsMultiActivities = 10

type workerSessionsMultiExecutor struct{}

// workerSessionsMultiNames are the names one iteration uses, shared with the test that checks its histories.
type workerSessionsMultiNames struct {
	// Workers are the identities of the two multi-session workers. Whichever binds the workflow first is A, the other
	// is B: the workflow is bound to A until A dies, then to B.
	Workers [2]string
	// Workflow is the workflow that moves between them.
	Workflow string
}

// otherWorker returns the worker that is not identity.
func (n workerSessionsMultiNames) otherWorker(identity string) string {
	if identity == n.Workers[0] {
		return n.Workers[1]
	}
	return n.Workers[0]
}

func newWorkerSessionsMultiNames(run *loadgen.Run) workerSessionsMultiNames {
	return workerSessionsMultiNames{
		Workers: [2]string{
			fmt.Sprintf("%s-%d-1", run.RunID, run.Iteration),
			fmt.Sprintf("%s-%d-2", run.RunID, run.Iteration),
		},
		Workflow: run.DefaultStartWorkflowOptions().ID,
	}
}

func (e workerSessionsMultiExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	return runWorkerSessionsScenario(ctx, info, e.executeIteration)
}

func (e workerSessionsMultiExecutor) executeIteration(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
) (err error) {
	names := newWorkerSessionsMultiNames(run)
	iteration := newWorkerSessionsIteration(ctx, run, baseDir, dirName)
	defer func() { err = iteration.finish(err, names.Workflow) }()
	startWorker, step := iteration.startWorker, iteration.step
	workerFlags := map[string]string{
		"worker-multi-session": "true",
		"worker-control-queue": "true",
		// A worker's first heartbeat can take a full interval, so the SDK default (60s) would not fit in a step.
		"worker-heartbeat-interval": "1s",
	}
	workflowSession := &sessionpb.ActivitySessionOptions{
		Placement: &sessionpb.ActivitySessionOptions_WorkflowSession{WorkflowSession: &emptypb.Empty{}},
	}

	awaitExits := make(map[string]func(ctx context.Context, exit func(context.Context) error) error)
	for _, identity := range names.Workers {
		_, awaitExit, err := startWorker(identity, run.TaskQueue(), workerFlags)
		if err != nil {
			return err
		}
		awaitExits[identity] = awaitExit
	}
	if err := step("waiting for both workers to poll", func(ctx context.Context) error {
		return awaitTaskQueue(ctx, run.Client, &workflowservice.DescribeTaskQueueRequest{
			Namespace:     run.Namespace,
			TaskQueue:     &taskqueuepb.TaskQueue{Name: run.TaskQueue(), Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
			TaskQueueType: enumspb.TASK_QUEUE_TYPE_WORKFLOW,
		}, func(response *workflowservice.DescribeTaskQueueResponse) bool {
			for _, identity := range names.Workers {
				if !slices.ContainsFunc(response.GetPollers(), func(poller *taskqueuepb.PollerInfo) bool {
					return poller.GetIdentity() == identity
				}) {
					return false
				}
			}
			return true
		})
	}); err != nil {
		return err
	}

	// Both workers poll the task queue, so either can bind the workflow; it becomes the first worker.
	var workflowRun client.WorkflowRun
	var first string
	if err := step("binding", func(ctx context.Context) (err error) {
		if workflowRun, err = run.Client.ExecuteWorkflow(ctx, run.DefaultStartWorkflowOptions(), "kitchenSink", &kitchensink.WorkflowInput{}); err != nil {
			return err
		}
		if err := doActionsUpdate(ctx, run.Client, names.Workflow, &kitchensink.ActionSet{}); err != nil {
			return err
		}
		first, err = firstWorkflowTaskCompletedBy(ctx, run.Client, names.Workflow, workflowRun.GetRunID())
		return err
	}); err != nil {
		return err
	}
	if !slices.Contains(names.Workers[:], first) {
		return fmt.Errorf("workflow %s was bound by unknown worker %q", names.Workflow, first)
	}
	second := names.otherWorker(first)
	run.Logger.Infof("Worker %s bound workflow %s", first, names.Workflow)

	// The test reads both workers' instance keys from the log, since the first worker is gone by then.
	if err := step("waiting for heartbeats from both workers", func(ctx context.Context) error {
		for _, identity := range names.Workers {
			heartbeat, err := awaitWorkerHeartbeat(ctx, run.Client, run.Namespace, run.TaskQueue(), identity)
			if err != nil {
				return err
			}
			run.Logger.Infof("Multi-session worker %s has instance key %s", identity, heartbeat.GetWorkerInstanceKey())
		}
		return nil
	}); err != nil {
		return err
	}
	// The second worker polls the normal task queue, yet the bound workflow's tasks stay on the live first worker.
	if err := step("session activities on "+first+" while "+second+" polls", func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Workflow, noopActivitySet(workflowSession, workerSessionsMultiActivities))
	}); err != nil {
		return err
	}

	// The die activity runs only on the first worker's control queue and sends SIGTERM to its process. The harness
	// then shuts the SDK worker down, which sends ShutdownWorker with its final heartbeat and so starts draining the
	// worker queue; the process exits only after ShutdownWorker returns. The next push must come while the drain
	// runs, since the draining queue refuses it and the workflow moves: afterwards the server still counts the
	// worker as alive until its registry entry expires, because the SDK's final heartbeat says shutting down.
	if err := step("killing "+first, func(ctx context.Context) error {
		return awaitExits[first](ctx, func(ctx context.Context) error {
			_, err := run.Client.ExecuteActivity(ctx, client.StartActivityOptions{
				ID:                  "die-" + first,
				TaskQueue:           run.TaskQueue() + "-ctl-" + first,
				StartToCloseTimeout: workerSessionsStepTimeout,
				// The process dies with the attempt, so a retry would only wait on a queue nobody polls.
				RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1},
			}, "die")
			return err
		})
	}); err != nil {
		return err
	}
	if err := step("session activities on "+second, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Workflow, noopActivitySet(workflowSession, workerSessionsMultiActivities))
	}); err != nil {
		return err
	}

	var nextRunID string
	if err := step("continue-as-new", func(ctx context.Context) (err error) {
		if err := signalInMain(ctx, run.Client, names.Workflow, &kitchensink.Action{
			Variant: &kitchensink.Action_ContinueAsNew{ContinueAsNew: &kitchensink.ContinueAsNewAction{}},
		}); err != nil {
			return err
		}
		nextRunID, err = awaitContinuedAsNew(ctx, run.Client, names.Workflow, workflowRun.GetRunID())
		return err
	}); err != nil {
		return err
	}
	if err := step("session activity after continue-as-new", func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Workflow, noopActivitySet(workflowSession, 1))
	}); err != nil {
		return err
	}
	return step("completing workflow "+names.Workflow, func(ctx context.Context) error {
		if err := signalInMain(ctx, run.Client, names.Workflow, kitchensink.NewEmptyReturnResultAction()); err != nil {
			return err
		}
		return run.Client.GetWorkflow(ctx, names.Workflow, nextRunID).Get(ctx, nil)
	})
}

// firstWorkflowTaskCompletedBy returns the identity of the worker that completed the run's first workflow task, which
// bound the run to it; an attempt that failed or timed out on another worker did not.
func firstWorkflowTaskCompletedBy(ctx context.Context, c client.Client, workflowID, runID string) (string, error) {
	events := c.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		event, err := events.Next()
		if err != nil {
			return "", err
		}
		if completed := event.GetWorkflowTaskCompletedEventAttributes(); completed != nil {
			return completed.GetIdentity(), nil
		}
	}
	return "", fmt.Errorf("run %s completed no workflow task", runID)
}

// awaitWorkerHeartbeat waits until the worker registry has a heartbeat from the multi-session worker with this
// identity on this task queue, and returns it. The task queue tells it apart from the worker on its control queue.
func awaitWorkerHeartbeat(ctx context.Context, c client.Client, namespace, taskQueue, identity string) (*workerpb.WorkerHeartbeat, error) {
	for {
		workers, err := c.WorkflowService().ListWorkers(ctx, &workflowservice.ListWorkersRequest{
			Namespace: namespace,
			Query:     fmt.Sprintf("WorkerIdentity = '%s' AND TaskQueue = '%s'", identity, taskQueue),
		})
		if err != nil {
			return nil, err
		}
		switch len(workers.GetWorkers()) {
		case 0:
		case 1:
			worker, err := c.WorkflowService().DescribeWorker(ctx, &workflowservice.DescribeWorkerRequest{
				Namespace:         namespace,
				WorkerInstanceKey: workers.GetWorkers()[0].GetWorkerInstanceKey(),
			})
			if err != nil {
				return nil, err
			}
			heartbeat := worker.GetWorkerInfo().GetWorkerHeartbeat()
			if heartbeat.GetSessionOptions().GetMultiSession() == nil {
				return nil, fmt.Errorf("worker %s heartbeats without multi-session options: %v", identity, heartbeat.GetSessionOptions())
			}
			return heartbeat, nil
		default:
			return nil, fmt.Errorf("%d workers have identity %s", len(workers.GetWorkers()), identity)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(workerSessionsPollInterval):
		}
	}
}
