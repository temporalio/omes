package scenarios

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/dgryski/go-farm"
	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	sessionpb "go.temporal.io/api/session/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/durationpb"
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Measures how a multi-session worker's backlog moves when the worker shuts down gracefully: " +
			"binds the workflows option's number of workflows to a worker with two activity slots, holds them " +
			"with long activities so one session activity per workflow queues on the worker's queue, kills the " +
			"worker and checks that the server's drain moves every queued activity to a second worker exactly once. " +
			"Logs the drain duration, rate and per-activity move latency. Starts its own Python workers and kills " +
			"the first through a standalone activity on its control queue, so run it without a worker. Requires " +
			"the same dynamic config as worker_sessions_multi.",
		Options: func(o *loadgen.OptionSet) {
			pythonWorkerOptions(o)
			workerRegistryTTLOption(o)
			o.Int(workerSessionsDrainWorkflowsFlag, 100, "Number of workflows, each with one session activity "+
				"queued on the killed worker.")
			o.Float64(workerSessionsDrainRateFlag, 100, "The server's matching.sessionWorkerQueueDrainMaxRatePerSecond, "+
				"which sizes the drain's step timeout and prediction; this does not change it.")
			drainRaceOptions(o)
			o.Int(workerSessionsDrainSparePollersFlag, 0, "Workflow and activity pollers of each spare worker; 0 keeps "+
				"the harness default.")
			o.Int(workerSessionsDrainKilledWorkersFlag, 1, "Number of workers the workflows bind to, all killed at once.")
			o.Int(workerSessionsDrainSpareWorkersFlag, 1, "Number of workers that start once the backlog has formed and "+
				"take the moved work.")
			o.Int(workerSessionsDrainHistoryShardFlag, 0, "History shard all the workflows land on, so the drain's "+
				"unbinds all write to one shard; 0 spreads them. Needs history-shard-count.")
			o.Int(workerSessionsDrainHistoryShardCountFlag, 0, "The server's number of history shards, which "+
				"history-shard needs: the scenario cannot read it from the server, and a wrong count spreads the workflows.")
		},
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return &workerSessionsDrainExecutor{} },
	})
}

const (
	workerSessionsDrainWorkflowsFlag         = "workflows"
	workerSessionsDrainRateFlag              = "server-session-worker-queue-drain-rate"
	workerSessionsDrainSparePollersFlag      = "spare-pollers"
	workerSessionsDrainKilledWorkersFlag     = "killed-workers"
	workerSessionsDrainSpareWorkersFlag      = "spare-workers"
	workerSessionsDrainHistoryShardFlag      = "history-shard"
	workerSessionsDrainHistoryShardCountFlag = "history-shard-count"
	// workerSessionsDrainMaxWorkers bounds the killed and spare workers together: they all run in the runner's pod.
	workerSessionsDrainMaxWorkers = 6
	// workerSessionsDrainPerWorker is how much longer than workerSessionsStepTimeout a step that waits on every worker
	// may take per worker beyond the first killed and spare ones, since the workers share the runner's CPU.
	workerSessionsDrainPerWorker = 5 * time.Second
	// workerSessionsDrainPerWorkflow is how much longer than workerSessionsStepTimeout a step that touches every
	// workflow may take per workflow.
	workerSessionsDrainPerWorkflow = 50 * time.Millisecond
	// workerSessionsDrainFillerDelay is how long the activities that hold the first worker's activity slots run: longer
	// than the scenario, so only the kill ends them.
	workerSessionsDrainFillerDelay = time.Hour
)

type workerSessionsDrainExecutor struct {
	// namespaceID places the workflows on history-shard; it is empty without one.
	namespaceID string
}

// workerSessionsDrainNames are the names one iteration uses, shared with the test that checks its histories.
type workerSessionsDrainNames struct {
	// TaskQueue is the iteration's task queue; see workerSessionsTaskQueue.
	TaskQueue string
	// Killed are the workers the workflows are bound to first; the scenario kills them all at once. Spare start only
	// once the session activities are queued on Killed, so they never bind a workflow or take an activity before the kill.
	Killed, Spare []string
	// Workflows each queue one session activity on the killed worker they are bound to.
	Workflows []string
	// FillerPrefix names the filler workflows, which hold the killed workers' activity slots and are not measured.
	FillerPrefix string
}

func newWorkerSessionsDrainNames(run *loadgen.Run, namespaceID string) workerSessionsDrainNames {
	base := run.DefaultStartWorkflowOptions().ID
	shard, shards := run.OptionInt(workerSessionsDrainHistoryShardFlag), run.OptionInt(workerSessionsDrainHistoryShardCountFlag)
	workflows := make([]string, run.OptionInt(workerSessionsDrainWorkflowsFlag))
	for i := range workflows {
		workflows[i] = fmt.Sprintf("%s-%d", base, i)
		if shard > 0 {
			// About history-shard-count tries per workflow.
			for j := 0; workerSessionsDrainHistoryShard(namespaceID, workflows[i], shards) != shard; j++ {
				workflows[i] = fmt.Sprintf("%s-%d-%d", base, i, j)
			}
		}
	}
	workers := func(role, flag string) []string {
		names := make([]string, run.OptionInt(flag))
		for i := range names {
			names[i] = workerSessionsName(run, fmt.Sprintf("%s-%d", role, i))
		}
		return names
	}
	return workerSessionsDrainNames{
		TaskQueue:    workerSessionsTaskQueue(run),
		Killed:       workers("killed", workerSessionsDrainKilledWorkersFlag),
		Spare:        workers("spare", workerSessionsDrainSpareWorkersFlag),
		Workflows:    workflows,
		FillerPrefix: base + "-filler",
	}
}

func (e *workerSessionsDrainExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	if info.OptionInt(workerSessionsDrainWorkflowsFlag) < 1 {
		return fmt.Errorf("%s needs at least one workflow", info.ScenarioName)
	}
	if info.OptionFloat64(workerSessionsDrainRateFlag) <= 0 {
		return fmt.Errorf("%s needs a positive %s", info.ScenarioName, workerSessionsDrainRateFlag)
	}
	if info.OptionInt(workerSessionsDrainSparePollersFlag) < 0 {
		return fmt.Errorf("%s needs a non-negative %s", info.ScenarioName, workerSessionsDrainSparePollersFlag)
	}
	killed, spare := info.OptionInt(workerSessionsDrainKilledWorkersFlag), info.OptionInt(workerSessionsDrainSpareWorkersFlag)
	if killed < 1 {
		return fmt.Errorf("%s needs a %s above 0", info.ScenarioName, workerSessionsDrainKilledWorkersFlag)
	}
	if spare < 1 {
		return fmt.Errorf("%s needs a %s above 0", info.ScenarioName, workerSessionsDrainSpareWorkersFlag)
	}
	if killed+spare > workerSessionsDrainMaxWorkers {
		return fmt.Errorf("%s needs %s and %s of at most %d together", info.ScenarioName,
			workerSessionsDrainKilledWorkersFlag, workerSessionsDrainSpareWorkersFlag, workerSessionsDrainMaxWorkers)
	}
	if err := validateDrainRaceOptions(info); err != nil {
		return err
	}
	shard, shards := info.OptionInt(workerSessionsDrainHistoryShardFlag), info.OptionInt(workerSessionsDrainHistoryShardCountFlag)
	if shard < 0 {
		return fmt.Errorf("%s needs a non-negative %s", info.ScenarioName, workerSessionsDrainHistoryShardFlag)
	}
	if shard == 0 && info.OptionUserSpecified(workerSessionsDrainHistoryShardCountFlag) {
		return fmt.Errorf("%s: %s needs %s", info.ScenarioName, workerSessionsDrainHistoryShardCountFlag,
			workerSessionsDrainHistoryShardFlag)
	}
	if shard > 0 {
		if shards < shard {
			return fmt.Errorf("%s needs a %s of at least %s", info.ScenarioName, workerSessionsDrainHistoryShardCountFlag,
				workerSessionsDrainHistoryShardFlag)
		}
		var err error
		if e.namespaceID, err = workerSessionsDrainNamespaceID(ctx, info.Client, info.Namespace); err != nil {
			return err
		}
		info.Logger.Infof("Hot shard: namespace %s, %d history shards, %d workflows on shard %d", e.namespaceID, shards,
			info.OptionInt(workerSessionsDrainWorkflowsFlag), shard)
	}
	return runWorkerSessionsScenario(ctx, info, e.executeIteration)
}

func workerSessionsDrainNamespaceID(ctx context.Context, c client.Client, namespace string) (string, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	response, err := c.WorkflowService().DescribeNamespace(probeCtx,
		&workflowservice.DescribeNamespaceRequest{Namespace: namespace})
	cancel()
	if err != nil {
		return "", fmt.Errorf("describe namespace %s: %w", namespace, err)
	}
	return response.GetNamespaceInfo().GetId(), nil
}

// workerSessionsDrainHistoryShard is the history shard the server puts a workflow on, as its
// common.WorkflowIDToHistoryShard does.
func workerSessionsDrainHistoryShard(namespaceID, workflowID string, shards int) int {
	return int(farm.Fingerprint32([]byte(namespaceID+"_"+workflowID))%uint32(shards)) + 1
}

func (e *workerSessionsDrainExecutor) executeIteration(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
) (err error) {
	names := newWorkerSessionsDrainNames(run, e.namespaceID)
	iteration := newWorkerSessionsIteration(ctx, run, baseDir, dirName)
	// A workflow binds to whichever killed worker takes its first workflow task, so fillers start until each killed
	// worker has bound one; fillers are all the ones started.
	var fillers []string
	defer func() { err = iteration.finish(err, append(slices.Clone(names.Workflows), fillers...)...) }()
	startWorker, step := iteration.startWorker, iteration.step
	n := len(names.Workflows)
	queued := drainQueuedWorkflows(run, names.Workflows)
	bulkTimeout := workerSessionsStepTimeout + time.Duration(n)*workerSessionsDrainPerWorkflow
	workersTimeout := workerSessionsStepTimeout +
		time.Duration(len(names.Killed)+len(names.Spare)-2)*workerSessionsDrainPerWorker

	// startWorkers starts these workers, waits for them to poll and logs their instance keys for the test, like the
	// versioning scenario's startWorkers.
	startWorkers := func(flags map[string]string, identities ...string) ([]awaitWorkerExit, error) {
		awaitExits := make([]awaitWorkerExit, len(identities))
		for i, identity := range identities {
			var err error
			if _, awaitExits[i], err = startWorker(identity, names.TaskQueue, flags); err != nil {
				return nil, err
			}
		}
		return awaitExits, step("waiting for "+strings.Join(identities, ", ")+" to poll", workersTimeout, func(ctx context.Context) error {
			if err := awaitPollers(ctx, run, names.TaskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, identities...); err != nil {
				return err
			}
			return logInstanceKeys(ctx, run, names.TaskQueue, identities...)
		})
	}

	// The fewest activity slots a multi-session worker can have, so two filler activities stop it polling activities.
	killedFlags := multiSessionWorkerFlags()
	killedFlags["worker-max-concurrent-activities"] = "2"
	awaitKilledExits, err := startWorkers(killedFlags, names.Killed...)
	if err != nil {
		return err
	}
	fillerOf := make(map[string]string, len(names.Killed))
	if err := step("binding a filler workflow to each killed worker", workersTimeout, func(ctx context.Context) error {
		for len(fillerOf) < len(names.Killed) {
			options := run.DefaultStartWorkflowOptions()
			options.ID = fmt.Sprintf("%s-%d", names.FillerPrefix, len(fillers))
			options.TaskQueue = names.TaskQueue
			fillers = append(fillers, options.ID)
			_, binder, err := startBoundWorkflow(ctx, run.Client, options)
			if err != nil {
				return err
			}
			if !slices.Contains(names.Killed, binder) {
				return fmt.Errorf("workflow %s was bound by %q", options.ID, binder)
			}
			if _, ok := fillerOf[binder]; !ok {
				fillerOf[binder] = options.ID
			}
		}
		return nil
	}); err != nil {
		return err
	}
	binders := make([]string, n)
	if err := step(fmt.Sprintf("binding %d workflows to the killed workers", n), bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, names.Workflows, func(ctx context.Context, i int, workflowID string) (err error) {
			options := run.DefaultStartWorkflowOptions()
			options.ID = workflowID
			options.TaskQueue = names.TaskQueue
			_, binders[i], err = startBoundWorkflow(ctx, run.Client, options)
			if err == nil && !slices.Contains(names.Killed, binders[i]) {
				err = fmt.Errorf("workflow %s was bound by %q", workflowID, binders[i])
			}
			return err
		})
	}); err != nil {
		return err
	}

	// A multi-session worker polls its worker queue and the normal queue, each poll holding an activity slot. Each
	// filler's activity on its worker's queue takes one slot; only once they have all started does each filler start
	// one on the normal queue, so each killed worker takes exactly one of those with its last slot and polls neither.
	if err := step("filling the killed workers' activity slots", workersTimeout, func(ctx context.Context) error {
		for started, activitySession := range []*sessionpb.ActivitySessionOptions{newWorkflowSession(), nil} {
			for _, fillerID := range fillerOf {
				filler := noopActivitySet(activitySession, 1)
				activity := filler.Actions[0].GetExecActivity()
				activity.ActivityType = &kitchensink.ExecuteActivityAction_Delay{Delay: durationpb.New(workerSessionsDrainFillerDelay)}
				activity.StartToCloseTimeout = durationpb.New(workerSessionsDrainFillerDelay)
				// The kill fails the attempt; a retry would wait on the dead worker's queue.
				activity.RetryPolicy = &commonpb.RetryPolicy{MaximumAttempts: 1}
				if _, err := startActionsUpdate(ctx, run.Client, fillerID, filler, client.WorkflowUpdateStageAccepted); err != nil {
					return err
				}
			}
			for _, fillerID := range fillerOf {
				if err := awaitPendingActivities(ctx, run.Client, fillerID, started+1, enumspb.PENDING_ACTIVITY_STATE_STARTED, false); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// Each update is accepted by the workflow task that schedules its activity, which then waits on its killed worker's
	// queue behind the filler.
	updates := make([]client.WorkflowUpdateHandle, len(queued))
	if err := step(fmt.Sprintf("queueing %d session activities on the killed workers", len(queued)), bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, queued, func(ctx context.Context, i int, workflowID string) (err error) {
			updates[i], err = startActionsUpdate(ctx, run.Client, workflowID, noopActivitySet(newWorkflowSession(), 1),
				client.WorkflowUpdateStageAccepted)
			return err
		})
	}); err != nil {
		return err
	}
	// The spare workers start only now: they poll the normal queue, so before the fill they could have taken a plain
	// filler activity. They start before the kill, so moved work does not wait for them to start polling.
	spareFlags := multiSessionWorkerFlags()
	if pollers := run.OptionInt(workerSessionsDrainSparePollersFlag); pollers > 0 {
		spareFlags["worker-max-concurrent-workflow-pollers"] = fmt.Sprint(pollers)
		spareFlags["worker-max-concurrent-activity-pollers"] = fmt.Sprint(pollers)
	}
	if _, err := startWorkers(spareFlags, names.Spare...); err != nil {
		return err
	}

	if err := step("checking the backlog", bulkTimeout, func(ctx context.Context) error {
		return checkDrainBacklog(ctx, run, queued)
	}); err != nil {
		return err
	}

	signals, err := startDrainRace(iteration.ctx, run, step, names.Workflows)
	if signals != nil {
		defer func() {
			if err != nil {
				_, signalErr := signals.stop()
				err = errors.Join(err, signalErr)
			}
		}()
	}
	if err != nil {
		return err
	}
	if err := step("killing "+strings.Join(names.Killed, ", "), workersTimeout, func(ctx context.Context) error {
		group, ctx := errgroup.WithContext(ctx)
		for i, killed := range names.Killed {
			group.Go(func() error { return killWorker(ctx, run, names.TaskQueue, killed, awaitKilledExits[i]) })
		}
		return group.Wait()
	}); err != nil {
		return err
	}
	exited := time.Now()
	drainTime := time.Duration(float64(len(queued)) / run.OptionFloat64(workerSessionsDrainRateFlag) * float64(time.Second))
	if signals != nil {
		return runDrainRace(run, step, names, fillers, len(queued), signals, exited, drainTime, bulkTimeout)
	}
	if err := step("waiting for the session activities on the spare workers", workerSessionsMoveTimeout(run)+drainTime+bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, queued, func(ctx context.Context, i int, _ string) error {
			return updates[i].Get(ctx, nil)
		})
	}); err != nil {
		return err
	}

	moves := make([]drainedActivity, n)
	if err := step("reading histories", bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, names.Workflows, func(ctx context.Context, i int, workflowID string) (err error) {
			moves[i], err = readDrainedActivity(ctx, run.Client, workflowID, names)
			return err
		})
	}); err != nil {
		return err
	}
	logDrain(run, names, binders, moves, exited)
	for i, move := range moves {
		if elapsed := move.Unbound.Sub(exited); movedByRegistryEviction(run, elapsed) {
			return fmt.Errorf("workflow %s moved %v after the killed workers exited, through registry eviction rather "+
				"than the drain at shutdown", names.Workflows[i], elapsed.Round(time.Millisecond))
		}
	}
	return finishDrainIteration(run, step, names.Workflows, fillers, bulkTimeout)
}

// finishDrainIteration completes these workflows and terminates the fillers, which are not measured and never completed.
func finishDrainIteration(
	run *loadgen.Run,
	step func(string, time.Duration, func(context.Context) error) error,
	workflowIDs, fillers []string,
	bulkTimeout time.Duration,
) error {
	if err := step(fmt.Sprintf("completing %d workflows", len(workflowIDs)), bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, workflowIDs, func(ctx context.Context, _ int, workflowID string) error {
			return completeWorkflow(ctx, run.Client, workflowID, "")
		})
	}); err != nil {
		return err
	}
	return step(fmt.Sprintf("terminating %d filler workflows", len(fillers)), workerSessionsStepTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, fillers, func(ctx context.Context, _ int, workflowID string) error {
			return run.Client.TerminateWorkflow(ctx, workflowID, "", "worker_sessions_drain: done")
		})
	})
}

// errWorkflowNotRunning is awaitPendingActivities' error for a workflow that closed while it waited.
var errWorkflowNotRunning = errors.New("workflow is not running")

// awaitPendingActivities waits until the running workflow has count pending activities, all in this state, and, if
// noWorkflowTask, no pending workflow task. It returns errWorkflowNotRunning if the workflow closes first.
func awaitPendingActivities(
	ctx context.Context,
	c client.Client,
	workflowID string,
	count int,
	state enumspb.PendingActivityState,
	noWorkflowTask bool,
) error {
	for {
		description, err := c.DescribeWorkflowExecution(ctx, workflowID, "")
		if err != nil {
			return err
		}
		if status := description.GetWorkflowExecutionInfo().GetStatus(); status != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING {
			return fmt.Errorf("%w: %v", errWorkflowNotRunning, status)
		}
		pending := description.GetPendingActivities()
		if len(pending) == count && !slices.ContainsFunc(pending, func(activity *workflowpb.PendingActivityInfo) bool {
			return activity.GetState() != state
		}) && (!noWorkflowTask || description.GetPendingWorkflowTask() == nil) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(workerSessionsPollInterval):
		}
	}
}

// checkDrainBacklog checks that every workflow's session activity is scheduled and not started, so it waits on the
// killed worker's queue, and that no workflow task is pending. The server reports no backlog for a multi-session
// worker's queue, so this cannot see an activity whose dispatch to the queue is still in flight; the drain would refuse
// it and History move it without the rate limit.
func checkDrainBacklog(ctx context.Context, run *loadgen.Run, workflowIDs []string) error {
	err := forEachWorkflow(ctx, workflowIDs, func(ctx context.Context, _ int, workflowID string) error {
		description, err := run.Client.DescribeWorkflowExecution(ctx, workflowID, "")
		if err != nil {
			return err
		}
		pending := description.GetPendingActivities()
		if len(pending) != 1 || pending[0].GetState() != enumspb.PENDING_ACTIVITY_STATE_SCHEDULED {
			return fmt.Errorf("want one scheduled activity, have %v", pending)
		}
		// readDrainedActivity expects the drain to schedule the workflow's next workflow task; one queued on the killed
		// worker would be moved instead.
		if pendingTask := description.GetPendingWorkflowTask(); pendingTask != nil {
			return fmt.Errorf("want no pending workflow task, have %v", pendingTask)
		}
		return nil
	})
	if err == nil {
		run.Logger.Infof("Backlog formed: %d session activities scheduled and not started, no workflow task pending",
			len(workflowIDs))
	}
	return err
}

// drainedActivity is when the drain moved one workflow's queued session activity.
type drainedActivity struct {
	// Unbound is when the drain unbound the workflow: History scheduled a workflow task on the normal queue.
	Unbound time.Time
	// BindStarted is when a spare worker started its first workflow task after the unbind, which binds the workflow.
	BindStarted time.Time
	// Started is when a spare worker started the activity.
	Started time.Time
	// LandingsOnDying counts the workflow tasks that killed workers which had not exited yet started before a spare
	// worker bound the workflow; each made the workflow wait for that task to time out, or, if the worker completed it
	// and so bound the workflow, for the server to unbind it again. Killing several workers at once opens this window:
	// the first one's drain runs while the others still poll. A landing on a retried workflow task leaves no events
	// (History records a retry only once it completes), so this can undercount.
	LandingsOnDying int
}

// readDrainedActivity reads the workflow's history and returns drainedActivityFromHistory's answer.
func readDrainedActivity(ctx context.Context, c client.Client, workflowID string, names workerSessionsDrainNames) (drainedActivity, error) {
	events, err := readWorkflowHistory(ctx, c, workflowID, "")
	if err != nil {
		return drainedActivity{}, err
	}
	return drainedActivityFromHistory(events, names)
}

// drainedActivityFromHistory checks from the workflow's history that the drain moved its queued session activity to
// the spare workers and that the activity ran once, and returns when that happened. The drain unbinds the workflow and
// drops the queued task; History schedules a workflow task on the normal queue, and the worker that starts it binds the
// workflow and gets the activity again. The only thing a killed worker may do after the activity was queued is start
// a workflow task after the unbind and before a spare worker binds the workflow, which then times out, or completes and
// is followed by another unbind (LandingsOnDying).
func drainedActivityFromHistory(events []*historypb.HistoryEvent, names workerSessionsDrainNames) (drainedActivity, error) {
	scheduled := slices.IndexFunc(events, func(e *historypb.HistoryEvent) bool {
		return e.GetActivityTaskScheduledEventAttributes().GetSessionOptions() != nil
	})
	if scheduled == -1 {
		return drainedActivity{}, fmt.Errorf("no session activity")
	}
	var moved drainedActivity
	var activityStarts, workflowTasksScheduled int
	// startedOnKilled is the workflow task started event a killed worker wrote; the next event must time out or
	// complete that task.
	var startedOnKilled int64
	// completedOnKilled is the workflow task completed event a killed worker wrote; the next event must be the server
	// unbinding the workflow again.
	var completedOnKilled int64
	for _, event := range events[scheduled+1:] {
		if startedOnKilled != 0 {
			switch {
			case event.GetWorkflowTaskTimedOutEventAttributes().GetStartedEventId() == startedOnKilled:
				// The workflow task retries on the normal queue.
			case event.GetWorkflowTaskCompletedEventAttributes().GetStartedEventId() == startedOnKilled:
				completedOnKilled = event.GetEventId()
			default:
				return drainedActivity{}, fmt.Errorf("the workflow task a killed worker started at event %d did not time out "+
					"or complete before event %d", startedOnKilled, event.GetEventId())
			}
			startedOnKilled = 0
			moved.LandingsOnDying++
			continue
		}
		if completedOnKilled != 0 {
			if kind := event.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue().GetKind(); kind != enumspb.TASK_QUEUE_KIND_NORMAL {
				return drainedActivity{}, fmt.Errorf("the workflow a killed worker bound at event %d was not unbound again "+
					"before event %d (%v, on a %v queue)", completedOnKilled, event.GetEventId(), event.GetEventType(), kind)
			}
			completedOnKilled = 0
		}
		if identity := eventIdentity(event); identity != "" && !slices.Contains(names.Spare, identity) {
			landing := slices.Contains(names.Killed, identity) && event.GetWorkflowTaskStartedEventAttributes() != nil &&
				workflowTasksScheduled > 0 && moved.BindStarted.IsZero()
			if !landing {
				return drainedActivity{}, fmt.Errorf("event %d came from %s after the activity was queued", event.GetEventId(), identity)
			}
			startedOnKilled = event.GetEventId()
			continue
		}
		switch {
		case event.GetWorkflowTaskScheduledEventAttributes() != nil:
			workflowTasksScheduled++
			if workflowTasksScheduled == 1 {
				if kind := event.GetWorkflowTaskScheduledEventAttributes().GetTaskQueue().GetKind(); kind != enumspb.TASK_QUEUE_KIND_NORMAL {
					return drainedActivity{}, fmt.Errorf("the workflow task scheduled at event %d is on a %v queue, not the normal queue",
						event.GetEventId(), kind)
				}
				moved.Unbound = event.GetEventTime().AsTime()
			}
		case event.GetWorkflowTaskStartedEventAttributes() != nil:
			if moved.BindStarted.IsZero() {
				moved.BindStarted = event.GetEventTime().AsTime()
			}
		case event.GetActivityTaskStartedEventAttributes().GetScheduledEventId() == events[scheduled].GetEventId():
			activityStarts++
			if attempt := event.GetActivityTaskStartedEventAttributes().GetAttempt(); attempt != 1 {
				return drainedActivity{}, fmt.Errorf("the activity started at event %d is attempt %d", event.GetEventId(), attempt)
			}
			moved.Started = event.GetEventTime().AsTime()
		}
	}
	if startedOnKilled != 0 {
		return drainedActivity{}, fmt.Errorf("the workflow task a killed worker started at event %d did not time out "+
			"or complete", startedOnKilled)
	}
	if completedOnKilled != 0 {
		return drainedActivity{}, fmt.Errorf("the workflow a killed worker bound at event %d was not unbound again",
			completedOnKilled)
	}
	if activityStarts != 1 || moved.Unbound.IsZero() {
		return drainedActivity{}, fmt.Errorf("want one activity start after an unbind, have %d starts and %d workflow tasks",
			activityStarts, workflowTasksScheduled)
	}
	return moved, nil
}

// logDrain logs how the drain moved the backlog: which path moved it (logMove, from the first unbind), the span and
// rate of its unbinds against the rate limit's prediction, and how long each activity took to start after the drain's
// first unbind and after its own. These come from server event times only; the duration from the killed worker's exit
// to the last start compares them with the scenario's clock. The drain's rate limiter starts with a burst of one
// second's worth, so the prediction is the rest at the rate. A gap between two unbinds that logMove would put down to
// registry eviction means the drain stopped and eviction moved the rest. Each killed worker's queue drains on its own,
// so each gets a line with its unbinds' absolute times, which line up drains from different runners to count how many
// ran at once.
func logDrain(run *loadgen.Run, names workerSessionsDrainNames, binders []string, moves []drainedActivity, exited time.Time) {
	first := 0
	for i, move := range moves {
		if move.Unbound.Before(moves[first].Unbound) {
			first = i
		}
	}
	logMove(run, names.Workflows[first], binders[first], exited, moves[first].Unbound)
	perWorker := make(map[string]int, len(names.Killed))
	for _, binder := range binders {
		perWorker[binder]++
	}
	run.Logger.Infof("Killed workers at once: %d, spare workers: %d; workflows per killed worker %v", len(names.Killed),
		len(names.Spare), perWorker)
	unbinds := make([]time.Time, len(moves))
	fromDrainStart := make([]time.Duration, len(moves))
	fromUnbind := make([]time.Duration, len(moves))
	toBind := make([]time.Duration, len(moves))
	bindToStart := make([]time.Duration, len(moves))
	landingsOnDying := 0
	queueUnbinds := make(map[string][]time.Time, len(names.Killed))
	for i, move := range moves {
		landingsOnDying += move.LandingsOnDying
		queueUnbinds[binders[i]] = append(queueUnbinds[binders[i]], move.Unbound)
		unbinds[i] = move.Unbound
		fromDrainStart[i] = move.Started.Sub(moves[first].Unbound)
		fromUnbind[i] = move.Started.Sub(move.Unbound)
		toBind[i] = move.BindStarted.Sub(move.Unbound)
		bindToStart[i] = move.Started.Sub(move.BindStarted)
	}
	for _, worker := range names.Killed {
		if queue := queueUnbinds[worker]; len(queue) > 0 {
			run.Logger.Infof("Drain of %s: %d unbinds, first at %d, last at %d", worker, len(queue),
				slices.MinFunc(queue, time.Time.Compare).UnixMilli(), slices.MaxFunc(queue, time.Time.Compare).UnixMilli())
		}
	}
	slices.Sort(toBind)
	slices.Sort(bindToStart)
	slices.SortFunc(unbinds, time.Time.Compare)
	slices.Sort(fromDrainStart)
	slices.Sort(fromUnbind)
	stalls := 0
	for i := 1; i < len(unbinds); i++ {
		if movedByRegistryEviction(run, unbinds[i].Sub(unbinds[i-1])) {
			stalls++
		}
	}
	drainRate := run.OptionFloat64(workerSessionsDrainRateFlag)
	// Each killed worker's queue drains under its own rate limit, so the busiest one sets the span.
	busiest := slices.Max(slices.Collect(maps.Values(perWorker)))
	predicted := time.Duration(max(0, float64(busiest)-drainRate) / drainRate * float64(time.Second))
	span := unbinds[len(unbinds)-1].Sub(unbinds[0])
	rate := "n/a"
	if span > 0 {
		rate = fmt.Sprintf("%.1f/s", float64(len(unbinds)-1)/span.Seconds())
	}
	ms := func(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
	last := fromDrainStart[len(fromDrainStart)-1]
	run.Logger.Infof("Drained %d session activities from %s to %s: unbind span %v (rate %s; predicted %v at %v/s), "+
		"stalls %d, landings on dying workers %d; start after the first unbind p50 %v p90 %v p99 %v max %v; start after "+
		"its own unbind p50 %v p90 %v p99 %v max %v; exit to last start %v (first unbind %v after exit; negative: the "+
		"drain started at ShutdownWorker, before the scenario saw the exit)",
		len(moves), strings.Join(names.Killed, ", "), strings.Join(names.Spare, ", "), ms(span), rate, ms(predicted),
		drainRate, stalls, landingsOnDying,
		percentile(fromDrainStart, 0.5), percentile(fromDrainStart, 0.9), percentile(fromDrainStart, 0.99), ms(last),
		percentile(fromUnbind, 0.5), percentile(fromUnbind, 0.9), percentile(fromUnbind, 0.99), ms(fromUnbind[len(fromUnbind)-1]),
		ms(moves[first].Unbound.Add(last).Sub(exited)), ms(moves[first].Unbound.Sub(exited)))
	run.Logger.Infof("Spare pollers %d: unbind to bind workflow task start p50 %v max %v; bind workflow task start to "+
		"activity start p50 %v max %v", run.OptionInt(workerSessionsDrainSparePollersFlag),
		percentile(toBind, 0.5), ms(toBind[len(toBind)-1]), percentile(bindToStart, 0.5), ms(bindToStart[len(bindToStart)-1]))
}

// percentile returns the p-th percentile (nearest rank) of sorted, rounded to the millisecond.
func percentile(sorted []time.Duration, p float64) time.Duration {
	return sorted[int(math.Ceil(p*float64(len(sorted))))-1].Round(time.Millisecond)
}
