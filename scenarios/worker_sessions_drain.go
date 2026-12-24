package scenarios

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	sessionpb "go.temporal.io/api/session/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/sdk/client"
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
			o.Int(workerSessionsDrainSparePollersFlag, 0, "Workflow and activity pollers of the spare worker; 0 keeps "+
				"the harness default.")
		},
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return workerSessionsDrainExecutor{} },
	})
}

const (
	workerSessionsDrainWorkflowsFlag    = "workflows"
	workerSessionsDrainRateFlag         = "server-session-worker-queue-drain-rate"
	workerSessionsDrainSparePollersFlag = "spare-pollers"
	// workerSessionsDrainPerWorkflow is how much longer than workerSessionsStepTimeout a step that touches every
	// workflow may take per workflow.
	workerSessionsDrainPerWorkflow = 50 * time.Millisecond
	// workerSessionsDrainFillerDelay is how long the activities that hold the first worker's activity slots run: longer
	// than the scenario, so only the kill ends them.
	workerSessionsDrainFillerDelay = time.Hour
)

type workerSessionsDrainExecutor struct{}

// workerSessionsDrainNames are the names one iteration uses, shared with the test that checks its histories.
type workerSessionsDrainNames struct {
	// TaskQueue is the iteration's task queue; see workerSessionsTaskQueue.
	TaskQueue string
	// Killed is the worker every workflow is bound to first; the scenario kills it. Spare starts only once the session
	// activities are queued on Killed, so it never binds a workflow or takes an activity before the kill.
	Killed, Spare string
	// Workflows each queue one session activity on Killed. Filler holds Killed's activity slots; it is not measured.
	Workflows []string
	Filler    string
}

func newWorkerSessionsDrainNames(run *loadgen.Run) workerSessionsDrainNames {
	base := run.DefaultStartWorkflowOptions().ID
	workflows := make([]string, run.OptionInt(workerSessionsDrainWorkflowsFlag))
	for i := range workflows {
		workflows[i] = fmt.Sprintf("%s-%d", base, i)
	}
	return workerSessionsDrainNames{
		TaskQueue: workerSessionsTaskQueue(run),
		Killed:    fmt.Sprintf("%s-%d-killed", run.RunID, run.Iteration),
		Spare:     fmt.Sprintf("%s-%d-spare", run.RunID, run.Iteration),
		Workflows: workflows,
		Filler:    base + "-filler",
	}
}

func (e workerSessionsDrainExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	if info.OptionInt(workerSessionsDrainWorkflowsFlag) < 1 {
		return fmt.Errorf("%s needs at least one workflow", info.ScenarioName)
	}
	if info.OptionFloat64(workerSessionsDrainRateFlag) <= 0 {
		return fmt.Errorf("%s needs a positive %s", info.ScenarioName, workerSessionsDrainRateFlag)
	}
	if info.OptionInt(workerSessionsDrainSparePollersFlag) < 0 {
		return fmt.Errorf("%s needs a non-negative %s", info.ScenarioName, workerSessionsDrainSparePollersFlag)
	}
	if err := validateDrainRaceOptions(info); err != nil {
		return err
	}
	return runWorkerSessionsScenario(ctx, info, e.executeIteration)
}

func (e workerSessionsDrainExecutor) executeIteration(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
) (err error) {
	names := newWorkerSessionsDrainNames(run)
	allWorkflows := append(slices.Clone(names.Workflows), names.Filler)
	iteration := newWorkerSessionsIteration(ctx, run, baseDir, dirName)
	defer func() { err = iteration.finish(err, allWorkflows...) }()
	startWorker, step := iteration.startWorker, iteration.step
	n := len(names.Workflows)
	queued := drainQueuedWorkflows(run, names.Workflows)
	bulkTimeout := workerSessionsStepTimeout + time.Duration(n)*workerSessionsDrainPerWorkflow

	// The fewest activity slots a multi-session worker can have, so two filler activities stop it polling activities.
	killedFlags := multiSessionWorkerFlags()
	killedFlags["worker-max-concurrent-activities"] = "2"
	_, awaitKilledExit, err := startWorker(names.Killed, names.TaskQueue, killedFlags)
	if err != nil {
		return err
	}
	if err := step("waiting for "+names.Killed+" to poll", workerSessionsStepTimeout, func(ctx context.Context) error {
		return awaitPollers(ctx, run, names.TaskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, names.Killed)
	}); err != nil {
		return err
	}
	if err := step(fmt.Sprintf("binding %d workflows to %s", n+1, names.Killed), bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, allWorkflows, func(ctx context.Context, _ int, workflowID string) error {
			options := run.DefaultStartWorkflowOptions()
			options.ID = workflowID
			options.TaskQueue = names.TaskQueue
			_, binder, err := startBoundWorkflow(ctx, run.Client, options)
			if err == nil && binder != names.Killed {
				err = fmt.Errorf("workflow %s was bound by %q", workflowID, binder)
			}
			return err
		})
	}); err != nil {
		return err
	}

	// A multi-session worker polls its worker queue and the normal queue, each poll holding an activity slot: a filler
	// activity on each queue holds both slots, so the worker polls neither.
	if err := step("filling "+names.Killed+"'s activity slots", workerSessionsStepTimeout, func(ctx context.Context) error {
		for _, activitySession := range []*sessionpb.ActivitySessionOptions{newWorkflowSession(), nil} {
			filler := noopActivitySet(activitySession, 1)
			activity := filler.Actions[0].GetExecActivity()
			activity.ActivityType = &kitchensink.ExecuteActivityAction_Delay{Delay: durationpb.New(workerSessionsDrainFillerDelay)}
			activity.StartToCloseTimeout = durationpb.New(workerSessionsDrainFillerDelay)
			// The kill fails the attempt; a retry would wait on the dead worker's queue.
			activity.RetryPolicy = &commonpb.RetryPolicy{MaximumAttempts: 1}
			if _, err := startActionsUpdate(ctx, run.Client, names.Filler, filler, client.WorkflowUpdateStageAccepted); err != nil {
				return err
			}
		}
		return awaitPendingActivities(ctx, run.Client, names.Filler, 2, enumspb.PENDING_ACTIVITY_STATE_STARTED, false)
	}); err != nil {
		return err
	}
	// Each update is accepted by the workflow task that schedules its activity, which then waits on the killed worker's
	// queue behind the filler.
	updates := make([]client.WorkflowUpdateHandle, len(queued))
	if err := step(fmt.Sprintf("queueing %d session activities on %s", len(queued), names.Killed), bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, queued, func(ctx context.Context, i int, workflowID string) (err error) {
			updates[i], err = startActionsUpdate(ctx, run.Client, workflowID, noopActivitySet(newWorkflowSession(), 1),
				client.WorkflowUpdateStageAccepted)
			return err
		})
	}); err != nil {
		return err
	}
	// The spare worker starts only now: it polls the normal queue, so before the fill it could have taken the plain filler
	// activity. It starts before the kill, so moved work does not wait for it to start polling.
	spareFlags := multiSessionWorkerFlags()
	if pollers := run.OptionInt(workerSessionsDrainSparePollersFlag); pollers > 0 {
		spareFlags["worker-max-concurrent-workflow-pollers"] = fmt.Sprint(pollers)
		spareFlags["worker-max-concurrent-activity-pollers"] = fmt.Sprint(pollers)
	}
	if _, _, err := startWorker(names.Spare, names.TaskQueue, spareFlags); err != nil {
		return err
	}
	if err := step("waiting for "+names.Spare+" to poll", workerSessionsStepTimeout, func(ctx context.Context) error {
		return awaitPollers(ctx, run, names.TaskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, names.Spare)
	}); err != nil {
		return err
	}
	// The test reads both workers' instance keys from the log, since the killed worker is gone by then.
	if err := step("waiting for heartbeats from both workers", workerSessionsStepTimeout, func(ctx context.Context) error {
		return logInstanceKeys(ctx, run, names.TaskQueue, names.Killed, names.Spare)
	}); err != nil {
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
	if err := step("killing "+names.Killed, workerSessionsStepTimeout, func(ctx context.Context) error {
		return killWorker(ctx, run, names.TaskQueue, names.Killed, awaitKilledExit)
	}); err != nil {
		return err
	}
	exited := time.Now()
	drainTime := time.Duration(float64(len(queued)) / run.OptionFloat64(workerSessionsDrainRateFlag) * float64(time.Second))
	if signals != nil {
		return runDrainRace(run, step, names, len(queued), signals, exited, drainTime, bulkTimeout)
	}
	if err := step(fmt.Sprintf("waiting for the session activities on %s", names.Spare), workerSessionsMoveTimeout(run)+drainTime+bulkTimeout, func(ctx context.Context) error {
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
	logDrain(run, names, moves, exited)
	return finishDrainIteration(run, step, names, names.Workflows, bulkTimeout)
}

// finishDrainIteration completes these workflows and terminates the filler, which is not measured and never completed.
func finishDrainIteration(
	run *loadgen.Run,
	step func(string, time.Duration, func(context.Context) error) error,
	names workerSessionsDrainNames,
	workflowIDs []string,
	bulkTimeout time.Duration,
) error {
	if err := step(fmt.Sprintf("completing %d workflows", len(workflowIDs)), bulkTimeout, func(ctx context.Context) error {
		return forEachWorkflow(ctx, workflowIDs, func(ctx context.Context, _ int, workflowID string) error {
			return completeWorkflow(ctx, run.Client, workflowID, "")
		})
	}); err != nil {
		return err
	}
	return step("terminating workflow "+names.Filler, workerSessionsStepTimeout, func(ctx context.Context) error {
		return run.Client.TerminateWorkflow(ctx, names.Filler, "", "worker_sessions_drain: done")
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
	// BindStarted is when the spare worker started the workflow task the unbind scheduled, which binds the workflow.
	BindStarted time.Time
	// Started is when the spare worker started the activity.
	Started time.Time
}

// readDrainedActivity checks from the workflow's history that the drain moved its queued session activity to the
// spare worker and that the activity ran once, and returns when that happened. The drain unbinds the workflow and
// drops the queued task; History schedules a workflow task on the normal queue, and the worker that starts it binds the
// workflow and gets the activity again.
func readDrainedActivity(ctx context.Context, c client.Client, workflowID string, names workerSessionsDrainNames) (drainedActivity, error) {
	events, err := readWorkflowHistory(ctx, c, workflowID, "")
	if err != nil {
		return drainedActivity{}, err
	}
	scheduled := slices.IndexFunc(events, func(e *historypb.HistoryEvent) bool {
		return e.GetActivityTaskScheduledEventAttributes().GetSessionOptions() != nil
	})
	if scheduled == -1 {
		return drainedActivity{}, fmt.Errorf("no session activity")
	}
	var moved drainedActivity
	var activityStarts, workflowTasksScheduled int
	for _, event := range events[scheduled+1:] {
		if identity := eventIdentity(event); identity != "" && identity != names.Spare {
			return drainedActivity{}, fmt.Errorf("event %d came from %s after the activity was queued", event.GetEventId(), identity)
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
			if workflowTasksScheduled == 1 && moved.BindStarted.IsZero() {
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
// registry eviction means the drain stopped and eviction moved the rest.
func logDrain(run *loadgen.Run, names workerSessionsDrainNames, moves []drainedActivity, exited time.Time) {
	first := 0
	for i, move := range moves {
		if move.Unbound.Before(moves[first].Unbound) {
			first = i
		}
	}
	logMove(run, names.Workflows[first], names.Killed, exited, moves[first].Unbound)
	unbinds := make([]time.Time, len(moves))
	fromDrainStart := make([]time.Duration, len(moves))
	fromUnbind := make([]time.Duration, len(moves))
	toBind := make([]time.Duration, len(moves))
	bindToStart := make([]time.Duration, len(moves))
	for i, move := range moves {
		unbinds[i] = move.Unbound
		fromDrainStart[i] = move.Started.Sub(moves[first].Unbound)
		fromUnbind[i] = move.Started.Sub(move.Unbound)
		toBind[i] = move.BindStarted.Sub(move.Unbound)
		bindToStart[i] = move.Started.Sub(move.BindStarted)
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
	predicted := time.Duration(max(0, float64(len(moves))-drainRate) / drainRate * float64(time.Second))
	span := unbinds[len(unbinds)-1].Sub(unbinds[0])
	rate := "n/a"
	if span > 0 {
		rate = fmt.Sprintf("%.1f/s", float64(len(unbinds)-1)/span.Seconds())
	}
	ms := func(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
	last := fromDrainStart[len(fromDrainStart)-1]
	run.Logger.Infof("Drained %d session activities from %s to %s: unbind span %v (rate %s; predicted %v at %v/s), "+
		"stalls %d; start after the first unbind p50 %v p90 %v p99 %v max %v; start after its own unbind p50 %v "+
		"p90 %v p99 %v max %v; exit to last start %v (first unbind %v after exit; negative: the drain started at "+
		"ShutdownWorker, before the scenario saw the exit)",
		len(moves), names.Killed, names.Spare, ms(span), rate, ms(predicted), drainRate, stalls,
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
