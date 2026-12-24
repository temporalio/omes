package scenarios

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	enumspb "go.temporal.io/api/enums/v1"
	workerpb "go.temporal.io/api/worker/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Checks multi-session workers end to end in each iteration: a workflow bound to one of two " +
			"workers stays on it while the other polls, moves to the other worker when the first shuts down " +
			"gracefully (at once if the next push comes while the first worker's queue drains, otherwise once the " +
			"server's worker registry evicts the first worker: the server-worker-registry-ttl option, plus up to an " +
			"eviction interval), and keeps the new worker across continue-as-new. Starts its own Python workers " +
			"and kills the first through a standalone activity on its control queue, so run it without a worker. " +
			"Requires dynamic config frontend.enableMultiSessionWorkers=true, system.enableActivityEagerExecution=false and " +
			"activity.enableStandalone=true on the namespace; with eager activities on, session activities skip " +
			"Matching and their placement is not exercised.",
		Options: func(o *loadgen.OptionSet) {
			pythonWorkerOptions(o)
			workerRegistryTTLOption(o)
		},
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return workerSessionsMultiExecutor{} },
	})
}

const (
	// workerSessionsMultiActivities is how many session activities run while the workflow is bound to each worker.
	workerSessionsMultiActivities = 10

	workerSessionsRegistryTTLFlag = "server-worker-registry-ttl"
	// workerSessionsMoveMargin is how much longer than the worker registry TTL a step that moves a workflow off a
	// killed worker may take: the registry evicts the worker at its next eviction run after the TTL
	// (matching.workerRegistryEvictionInterval, default 1m), then the step's own work follows.
	workerSessionsMoveMargin = 3 * time.Minute
)

// workerRegistryTTLOption declares the server's worker registry TTL, which bounds how long a workflow takes to move
// off a worker the scenario killed.
func workerRegistryTTLOption(o *loadgen.OptionSet) {
	o.Duration(workerSessionsRegistryTTLFlag, 5*time.Minute, "The server's matching.workerRegistryEntryTTL; this "+
		"does not change it.")
}

type workerSessionsMultiExecutor struct{}

// workerSessionsMultiNames are the names one iteration uses, shared with the test that checks its histories.
type workerSessionsMultiNames struct {
	// TaskQueue is the iteration's task queue; see workerSessionsTaskQueue.
	TaskQueue string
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
		TaskQueue: workerSessionsTaskQueue(run),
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
	awaitExits := make(map[string]awaitWorkerExit)
	for _, identity := range names.Workers {
		_, awaitExit, err := startWorker(identity, names.TaskQueue, multiSessionWorkerFlags())
		if err != nil {
			return err
		}
		awaitExits[identity] = awaitExit
	}
	if err := step("waiting for both workers to poll", workerSessionsStepTimeout, func(ctx context.Context) error {
		return awaitPollers(ctx, run, names.TaskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, names.Workers[:]...)
	}); err != nil {
		return err
	}

	// Both workers poll the task queue, so either can bind the workflow; it becomes the first worker.
	var workflowRun client.WorkflowRun
	var first string
	if err := step("binding", workerSessionsStepTimeout, func(ctx context.Context) (err error) {
		options := run.DefaultStartWorkflowOptions()
		options.TaskQueue = names.TaskQueue
		workflowRun, first, err = startBoundWorkflow(ctx, run.Client, options)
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
	if err := step("waiting for heartbeats from both workers", workerSessionsStepTimeout, func(ctx context.Context) error {
		return logInstanceKeys(ctx, run, names.TaskQueue, names.Workers[:]...)
	}); err != nil {
		return err
	}
	// The second worker polls the normal task queue, yet the bound workflow's tasks stay on the live first worker.
	if err := step("session activities on "+first+" while "+second+" polls", workerSessionsStepTimeout, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Workflow, noopActivitySet(newWorkflowSession(), workerSessionsMultiActivities))
	}); err != nil {
		return err
	}

	if err := step("killing "+first, workerSessionsStepTimeout, func(ctx context.Context) error {
		return killWorker(ctx, run, names.TaskQueue, first, awaitExits[first])
	}); err != nil {
		return err
	}
	exited := time.Now()
	if err := step("session activities on "+second, workerSessionsMoveTimeout(run), func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Workflow, noopActivitySet(newWorkflowSession(), workerSessionsMultiActivities))
	}); err != nil {
		return err
	}
	logMove(run, names.Workflow, first, exited, time.Now())

	var nextRunID string
	if err := step("continue-as-new", workerSessionsStepTimeout, func(ctx context.Context) (err error) {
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
	if err := step("session activity after continue-as-new", workerSessionsStepTimeout, func(ctx context.Context) error {
		return doActionsUpdate(ctx, run.Client, names.Workflow, noopActivitySet(newWorkflowSession(), 1))
	}); err != nil {
		return err
	}
	return step("completing workflow "+names.Workflow, workerSessionsStepTimeout, func(ctx context.Context) error {
		return completeWorkflow(ctx, run.Client, names.Workflow, nextRunID)
	})
}

// multiSessionWorkerFlags are the flags of a multi-session worker that can be killed through its control queue.
func multiSessionWorkerFlags() map[string]string {
	return map[string]string{
		"worker-multi-session":      "true",
		"worker-control-queue":      "true",
		"worker-heartbeat-interval": workerSessionsHeartbeatInterval.String(),
	}
}

// startBoundWorkflow starts a kitchen sink workflow and returns its run and the worker that bound it with the first
// workflow task.
func startBoundWorkflow(ctx context.Context, c client.Client, options client.StartWorkflowOptions) (client.WorkflowRun, string, error) {
	workflowRun, err := c.ExecuteWorkflow(ctx, options, "kitchenSink", &kitchensink.WorkflowInput{})
	if err != nil {
		return nil, "", err
	}
	if err := doActionsUpdate(ctx, c, options.ID, &kitchensink.ActionSet{}); err != nil {
		return nil, "", err
	}
	binder, err := firstWorkflowTaskCompletedBy(ctx, c, options.ID, workflowRun.GetRunID())
	return workflowRun, binder, err
}

// logInstanceKeys waits for a heartbeat from each multi-session worker and logs its instance key, which names its
// worker queue, for the test.
func logInstanceKeys(ctx context.Context, run *loadgen.Run, taskQueue string, identities ...string) error {
	for _, identity := range identities {
		heartbeat, err := awaitWorkerHeartbeat(ctx, run.Client, run.Namespace, taskQueue, identity,
			func(*workerpb.WorkerHeartbeat) bool { return true })
		if err != nil {
			return err
		}
		if heartbeat.GetSessionOptions().GetMultiSession() == nil {
			return fmt.Errorf("worker %s heartbeats without multi-session options: %v", identity, heartbeat.GetSessionOptions())
		}
		run.Logger.Infof("Multi-session worker %s has instance key %s", identity, heartbeat.GetWorkerInstanceKey())
	}
	return nil
}

// killWorker runs the die activity on the worker's control queue, which sends SIGTERM to its process, and waits for
// the process to exit. The harness then shuts the SDK worker down, which sends ShutdownWorker with its final heartbeat
// and so starts draining the worker queue; the process exits only after ShutdownWorker returns. A push that comes while
// the drain runs moves the workflow at once, since the draining queue refuses it. A later push waits on the dead
// worker's queue: the server counts the worker as alive until its registry entry expires, because the SDK's final
// heartbeat says shutting down, and only then drains the queue again.
func killWorker(ctx context.Context, run *loadgen.Run, taskQueue, identity string, awaitExit awaitWorkerExit) error {
	run.Logger.Infof("Killing worker %s: unless the next push comes while its queue drains, its workflow moves only "+
		"once the server's worker registry evicts the worker, after the registry TTL (%v)", identity,
		run.OptionDuration(workerSessionsRegistryTTLFlag))
	return awaitExit(ctx, func(ctx context.Context) error {
		_, err := run.Client.ExecuteActivity(ctx, client.StartActivityOptions{
			ID:                  "die-" + identity,
			TaskQueue:           taskQueue + "-ctl-" + identity,
			StartToCloseTimeout: workerSessionsStepTimeout,
			// The process dies with the attempt, so a retry would only wait on a queue nobody polls.
			RetryPolicy: &temporal.RetryPolicy{MaximumAttempts: 1},
		}, "die")
		return err
	})
}

// workerSessionsMoveTimeout bounds a step that moves a workflow off a worker the scenario killed.
func workerSessionsMoveTimeout(run *loadgen.Run) time.Duration {
	return run.OptionDuration(workerSessionsRegistryTTLFlag) + workerSessionsMoveMargin
}

// logMove logs how the workflow moved off the killed worker: moved is when it had moved, at the latest, and exited is
// when the scenario saw the worker exit. The registry evicts the worker no earlier than a TTL after the final heartbeat
// the worker sent while shutting down, shortly before it exited. A drain at shutdown moves the workflow within seconds,
// so half the TTL tells the two apart, even with moved read from a server clock.
func logMove(run *loadgen.Run, workflowID, killed string, exited, moved time.Time) {
	elapsed := moved.Sub(exited)
	path := "the drain at shutdown"
	if movedByRegistryEviction(run, elapsed) {
		path = "registry eviction"
	}
	run.Logger.Infof("Workflow %s moved off killed worker %s through %s, within %v of the worker's exit (registry TTL %v)",
		workflowID, killed, path, elapsed.Round(time.Millisecond), run.OptionDuration(workerSessionsRegistryTTLFlag))
}

// movedByRegistryEviction reports whether a move that took this long after the worker's exit came from registry
// eviction rather than the drain at shutdown; see logMove.
func movedByRegistryEviction(run *loadgen.Run, elapsed time.Duration) bool {
	return elapsed >= run.OptionDuration(workerSessionsRegistryTTLFlag)/2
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

// awaitWorkerHeartbeat waits until the worker registry has a heartbeat that done accepts from the worker with this
// identity on this task queue, and returns it. The task queue tells it apart from the worker on its control queue.
func awaitWorkerHeartbeat(
	ctx context.Context,
	c client.Client,
	namespace, taskQueue, identity string,
	done func(*workerpb.WorkerHeartbeat) bool,
) (*workerpb.WorkerHeartbeat, error) {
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
			if heartbeat := worker.GetWorkerInfo().GetWorkerHeartbeat(); done(heartbeat) {
				return heartbeat, nil
			}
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
