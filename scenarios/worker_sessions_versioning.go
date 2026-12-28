package scenarios

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	workerSessionsVersioningModeFlag = "mode"
	workerSessionsVersioningAllModes = "all"
	// workerSessionsVersioningActivities is how many session activities each step runs.
	workerSessionsVersioningActivities = 3
	// workerSessionsMidSwitchActivity is how long each session activity of au-mid-switch runs: long enough that the
	// ones started before the switch still run when it is done.
	workerSessionsMidSwitchActivity = 10 * time.Second

	workerSessionsV1 = "v1"
	workerSessionsV2 = "v2"
)

// workerSessionsVersioningModeSteps names a mode, says how many workflows it starts, and runs its steps.
type workerSessionsVersioningModeSteps struct {
	name      string
	workflows int
	run       func(*workerSessionsVersioningMode) error
}

// workerSessionsVersioningModes are the modes in the order mode=all runs them.
var workerSessionsVersioningModes = []workerSessionsVersioningModeSteps{
	{"au", 2, (*workerSessionsVersioningMode).autoUpgrade},
	{"au-mid-switch", 1, (*workerSessionsVersioningMode).autoUpgradeMidSwitch},
	{"pinned", 1, (*workerSessionsVersioningMode).pinned},
	{"upgrade-on-can", 1, (*workerSessionsVersioningMode).upgradeOnContinueAsNew},
	{"ramping", 20, (*workerSessionsVersioningMode).ramping},
	{"unversioned-to-versioned", 1, (*workerSessionsVersioningMode).unversionedToVersioned},
}

func init() {
	modes := make([]string, len(workerSessionsVersioningModes))
	for i, mode := range workerSessionsVersioningModes {
		modes[i] = mode.name
	}
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Checks Worker Deployment versioning with multi-session workers end to end in each iteration. " +
			"Each mode starts its own workers on its own deployment and task queue: two on build v1 and, mid-run, one " +
			"on build v2. au: an auto-upgrade workflow moves to v2 when it becomes Current and back to a v1 worker on " +
			"rollback, while a workflow pinned to v2 stays there. au-mid-switch: session activities started on v1 " +
			"before the switch finish there, and one not started yet runs on v2. pinned: a pinned workflow stays on " +
			"its v1 worker after v2 becomes Current and, when that worker dies, moves to the other v1 worker (which, " +
			"as in worker_sessions_multi, can take up to the server-worker-registry-ttl option). " +
			"upgrade-on-can: a pinned workflow moves to v2 by continuing as new with the auto-upgrade initial " +
			"behavior. ramping: workflows started with v2 ramping stay on a worker of their version. " +
			"unversioned-to-versioned: a workflow bound to an unversioned worker moves to v2 when it becomes Current. " +
			"Deletes each mode's deployment at the end, best effort. " +
			"Starts its own Python workers, so run it without a worker. Requires dynamic config " +
			"frontend.enableMultiSessionWorkers=true, system.enableActivityEagerExecution=false and " +
			"activity.enableStandalone=true on the namespace, and Worker Deployment versioning (on by default).",
		Options: func(o *loadgen.OptionSet) {
			pythonWorkerOptions(o)
			workerRegistryTTLOption(o)
			o.String(workerSessionsVersioningModeFlag, workerSessionsVersioningAllModes,
				"Mode to run, or all to run every mode: "+strings.Join(modes, ", ")+".")
		},
		DefaultConfiguration: &loadgen.RunConfiguration{Iterations: 1},
		ExecutorFn:           func() loadgen.Executor { return workerSessionsVersioningExecutor{} },
	})
}

type workerSessionsVersioningExecutor struct{}

// workerSessionsVersioningNames are the names one mode uses, shared with the test that checks its histories.
type workerSessionsVersioningNames struct {
	// Deployment is the mode's Worker Deployment, and TaskQueue the task queue its workers poll.
	Deployment string
	TaskQueue  string
	// V1 are the identities of the two workers on build v1, unversioned in unversioned-to-versioned. V2 is the
	// identity of the worker on build v2, started mid-run.
	V1 [2]string
	V2 string
	// Workflows are the mode's workflows. The first moves between the workers; au's second is pinned to v2, and ramping
	// starts twenty.
	Workflows []string
}

func newWorkerSessionsVersioningNames(run *loadgen.Run, mode workerSessionsVersioningModeSteps) workerSessionsVersioningNames {
	prefix := workerSessionsName(run, mode.name)
	workflowPrefix := run.DefaultStartWorkflowOptions().ID + "-" + mode.name
	workflows := make([]string, mode.workflows)
	for i := range workflows {
		workflows[i] = fmt.Sprintf("%s-%d", workflowPrefix, i)
	}
	return workerSessionsVersioningNames{
		Deployment: prefix,
		TaskQueue:  workerSessionsTaskQueue(run) + "-" + mode.name,
		V1:         [2]string{prefix + "-X", prefix + "-Y"},
		V2:         prefix + "-Z",
		Workflows:  workflows,
	}
}

// otherV1 returns the v1 worker that is not identity.
func (n workerSessionsVersioningNames) otherV1(identity string) string {
	if identity == n.V1[0] {
		return n.V1[1]
	}
	return n.V1[0]
}

func (e workerSessionsVersioningExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	if mode := info.OptionString(workerSessionsVersioningModeFlag); mode != workerSessionsVersioningAllModes &&
		!slices.ContainsFunc(workerSessionsVersioningModes, func(m workerSessionsVersioningModeSteps) bool { return m.name == mode }) {
		return fmt.Errorf("unknown %s %q", workerSessionsVersioningModeFlag, mode)
	}
	return runWorkerSessionsScenario(ctx, info, e.executeIteration)
}

// executeIteration runs the chosen modes one after another, each with fresh workers, and fails with the modes that
// failed.
func (e workerSessionsVersioningExecutor) executeIteration(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
) error {
	chosen := run.OptionString(workerSessionsVersioningModeFlag)
	var errs []error
	for _, mode := range workerSessionsVersioningModes {
		if chosen != workerSessionsVersioningAllModes && chosen != mode.name {
			continue
		}
		if ctx.Err() != nil {
			errs = append(errs, fmt.Errorf("mode %s: %w", mode.name, ctx.Err()))
			continue
		}
		if err := runWorkerSessionsVersioningMode(ctx, run, baseDir, dirName, mode); err != nil {
			run.Logger.Errorf("Mode %s failed: %v", mode.name, err)
			errs = append(errs, fmt.Errorf("mode %s: %w", mode.name, err))
		} else {
			run.Logger.Infof("Mode %s passed", mode.name)
		}
	}
	return errors.Join(errs...)
}

// workerSessionsVersioningMode runs the steps of one mode and owns its worker processes.
type workerSessionsVersioningMode struct {
	*workerSessionsIteration
	names workerSessionsVersioningNames
}

func runWorkerSessionsVersioningMode(
	ctx context.Context,
	run *loadgen.Run,
	baseDir, dirName string,
	mode workerSessionsVersioningModeSteps,
) (err error) {
	m := &workerSessionsVersioningMode{
		workerSessionsIteration: newWorkerSessionsIteration(ctx, run, baseDir, dirName),
		names:                   newWorkerSessionsVersioningNames(run, mode),
	}
	defer func() {
		err = m.finish(err, m.names.Workflows...)
		m.deleteDeployment()
	}()
	return mode.run(m)
}

// autoUpgrade: an auto-upgrade workflow bound to a v1 worker moves to the v2 worker when v2 becomes Current, since
// Matching refuses its task on the v1 worker's queue, and to a v1 worker again when Current rolls back to v1. A
// workflow pinned to v2 while v2 is Current stays on the v2 worker after the rollback.
func (m *workerSessionsVersioningMode) autoUpgrade() error {
	workflow, pinnedWorkflow := m.names.Workflows[0], m.names.Workflows[1]
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV1, "auto-upgrade"), m.names.V1[:]...); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV1); err != nil {
		return err
	}
	_, first, err := m.bind(m.startOptions(workflow), m.names.V1[:]...)
	if err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, first); err != nil {
		return err
	}

	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV2, "auto-upgrade"), m.names.V2); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV2); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, m.names.V2); err != nil {
		return err
	}
	pinnedOptions := m.startOptions(pinnedWorkflow)
	pinnedOptions.VersioningOverride = &client.PinnedVersioningOverride{
		Version: worker.WorkerDeploymentVersion{DeploymentName: m.names.Deployment, BuildID: workerSessionsV2},
	}
	if _, _, err := m.bind(pinnedOptions, m.names.V2); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, pinnedWorkflow, m.names.V2); err != nil {
		return err
	}

	if err := m.setCurrent(workerSessionsV1); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, m.names.V1[:]...); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, pinnedWorkflow, m.names.V2); err != nil {
		return err
	}
	return m.complete(m.names.Workflows...)
}

// autoUpgradeMidSwitch: v2 becomes Current while an auto-upgrade workflow bound to a v1 worker has session activities
// in flight. Those the v1 worker started finish on it; Matching refuses the one still waiting on the v1 worker's
// queue, and it runs on the v2 worker once that binds the workflow. The v1 workers have two activity slots, so of
// three session activities at least one waits.
func (m *workerSessionsVersioningMode) autoUpgradeMidSwitch() error {
	workflow := m.names.Workflows[0]
	v1Flags := m.deploymentFlags(workerSessionsV1, "auto-upgrade")
	v1Flags["worker-max-concurrent-activities"] = "2"
	if _, err := m.startWorkers(v1Flags, m.names.V1[:]...); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV1); err != nil {
		return err
	}
	_, first, err := m.bind(m.startOptions(workflow), m.names.V1[:]...)
	if err != nil {
		return err
	}
	// The v2 worker polls before the activities start, so the switch takes only the routing change.
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV2, "auto-upgrade"), m.names.V2); err != nil {
		return err
	}

	activities := noopActivitySet(newWorkflowSession(), workerSessionsVersioningActivities)
	activities.Concurrent = true
	for _, action := range activities.GetActions() {
		action.GetExecActivity().ActivityType = &kitchensink.ExecuteActivityAction_Delay{
			Delay: durationpb.New(workerSessionsMidSwitchActivity),
		}
		action.GetExecActivity().StartToCloseTimeout = durationpb.New(workerSessionsStepTimeout)
	}
	var update client.WorkflowUpdateHandle
	if err := m.step("starting session activities on "+first, workerSessionsStepTimeout, func(ctx context.Context) (err error) {
		update, err = startActionsUpdate(ctx, m.run.Client, workflow, activities, client.WorkflowUpdateStageAccepted)
		return err
	}); err != nil {
		return err
	}
	if err := m.step("waiting for "+first+" to start a session activity", workerSessionsStepTimeout, func(ctx context.Context) error {
		for {
			started, _, err := m.pendingActivitiesStartedBy(ctx, workflow, first)
			if err != nil || len(started) > 0 {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(workerSessionsPollInterval):
			}
		}
	}); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV2); err != nil {
		return err
	}
	// Once the task queues have the new routing, an activity the v1 worker has not started can no longer start there.
	var started, notStarted []string
	if err := m.step("listing the session activities at the switch", workerSessionsStepTimeout, func(ctx context.Context) (err error) {
		started, notStarted, err = m.pendingActivitiesStartedBy(ctx, workflow, first)
		return err
	}); err != nil {
		return err
	}
	if len(started) == 0 || len(notStarted) == 0 || len(started)+len(notStarted) != workerSessionsVersioningActivities {
		return fmt.Errorf("at the switch, %s had started session activities %v and not %v; want both, %d in all",
			first, started, notStarted, workerSessionsVersioningActivities)
	}
	m.run.Logger.Infof("Session activities started at the switch: %s", strings.Join(started, ","))
	m.run.Logger.Infof("Session activities not started at the switch: %s", strings.Join(notStarted, ","))
	if err := m.step("waiting for the session activities", workerSessionsStepTimeout, func(ctx context.Context) error {
		if err := update.Get(ctx, nil); err != nil {
			return err
		}
		startedBy, err := activitiesStartedBy(ctx, m.run.Client, workflow)
		if err != nil {
			return err
		}
		for _, activity := range startedBy {
			want := m.names.V2
			if slices.Contains(started, activity.id) {
				want = first
			}
			if activity.identity != want {
				return fmt.Errorf("session activity %s ran on %s, want %s", activity.id, activity.identity, want)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return m.complete(workflow)
}

// pinned: a pinned workflow bound to a v1 worker stays on it after v2 becomes Current and, when that worker dies, moves
// to the other v1 worker, never to the v2 worker.
func (m *workerSessionsVersioningMode) pinned() error {
	workflow := m.names.Workflows[0]
	awaitExits, err := m.startWorkers(m.deploymentFlags(workerSessionsV1, "pinned"), m.names.V1[:]...)
	if err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV1); err != nil {
		return err
	}
	_, first, err := m.bind(m.startOptions(workflow), m.names.V1[:]...)
	if err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, first); err != nil {
		return err
	}
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV2, "pinned"), m.names.V2); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV2); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, first); err != nil {
		return err
	}
	if err := m.step("killing "+first, workerSessionsStepTimeout, func(ctx context.Context) error {
		return killWorker(ctx, m.run, m.names.TaskQueue, first, awaitExits[first])
	}); err != nil {
		return err
	}
	exited := time.Now()
	if err := m.sessionActivities(workerSessionsMoveTimeout(m.run), workflow, m.names.otherV1(first)); err != nil {
		return err
	}
	logMove(m.run, workflow, first, exited, time.Now())
	return m.complete(workflow)
}

// upgradeOnContinueAsNew: a pinned workflow bound to a v1 worker stays on it after v2 becomes Current, then continues
// as new with the auto-upgrade initial behavior. The new run starts unbound, the v2 worker binds it, and it stays there
// pinned to v2.
func (m *workerSessionsVersioningMode) upgradeOnContinueAsNew() error {
	workflow := m.names.Workflows[0]
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV1, "pinned"), m.names.V1[:]...); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV1); err != nil {
		return err
	}
	firstRun, first, err := m.bind(m.startOptions(workflow), m.names.V1[:]...)
	if err != nil {
		return err
	}
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV2, "pinned"), m.names.V2); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV2); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, first); err != nil {
		return err
	}
	if err := m.step("continue-as-new with upgrade", workerSessionsStepTimeout, func(ctx context.Context) error {
		if err := signalInMain(ctx, m.run.Client, workflow, &kitchensink.Action{
			Variant: &kitchensink.Action_ContinueAsNew{ContinueAsNew: &kitchensink.ContinueAsNewAction{
				InitialVersioningBehavior: enumspb.CONTINUE_AS_NEW_VERSIONING_BEHAVIOR_AUTO_UPGRADE,
			}},
		}); err != nil {
			return err
		}
		_, err := awaitContinuedAsNew(ctx, m.run.Client, workflow, firstRun.GetRunID())
		return err
	}); err != nil {
		return err
	}
	for range 2 {
		if err := m.sessionActivities(workerSessionsStepTimeout, workflow, m.names.V2); err != nil {
			return err
		}
	}
	return m.complete(workflow)
}

// ramping: with v2 ramping at 50%, each workflow binds to a worker of the version it is assigned and stays there.
func (m *workerSessionsVersioningMode) ramping() error {
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV1, "auto-upgrade"), m.names.V1[:]...); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV1); err != nil {
		return err
	}
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV2, "auto-upgrade"), m.names.V2); err != nil {
		return err
	}
	if err := m.setRamping(workerSessionsV2, 50); err != nil {
		return err
	}
	binders := make([]string, len(m.names.Workflows))
	for i, workflow := range m.names.Workflows {
		var err error
		if _, binders[i], err = m.bind(m.startOptions(workflow), append(m.names.V1[:], m.names.V2)...); err != nil {
			return err
		}
	}
	for i, workflow := range m.names.Workflows {
		if err := m.sessionActivities(workerSessionsStepTimeout, workflow, binders[i]); err != nil {
			return err
		}
	}
	// Each workflow's version follows from its ID, so all of them land on one version with probability 2^-19: rare
	// enough for a soak that runs this mode thousands of times a day.
	if !slices.Contains(binders, m.names.V2) || !slices.ContainsFunc(binders, func(binder string) bool { return binder != m.names.V2 }) {
		return fmt.Errorf("the ramp sent every workflow to one version: %v", binders)
	}
	return m.complete(m.names.Workflows...)
}

// unversionedToVersioned: a workflow bound to an unversioned worker moves to the v2 worker when v2 becomes Current.
func (m *workerSessionsVersioningMode) unversionedToVersioned() error {
	workflow := m.names.Workflows[0]
	if _, err := m.startWorkers(nil, m.names.V1[:]...); err != nil {
		return err
	}
	_, first, err := m.bind(m.startOptions(workflow), m.names.V1[:]...)
	if err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, first); err != nil {
		return err
	}
	if _, err := m.startWorkers(m.deploymentFlags(workerSessionsV2, "auto-upgrade"), m.names.V2); err != nil {
		return err
	}
	if err := m.setCurrent(workerSessionsV2); err != nil {
		return err
	}
	if err := m.sessionActivities(workerSessionsStepTimeout, workflow, m.names.V2); err != nil {
		return err
	}
	return m.complete(workflow)
}

// deploymentFlags put a worker on buildID of the mode's deployment, with this default versioning behavior.
func (m *workerSessionsVersioningMode) deploymentFlags(buildID, behavior string) map[string]string {
	return map[string]string{
		"deployment-name":             m.names.Deployment,
		"deployment-build-id":         buildID,
		"default-versioning-behavior": behavior,
	}
}

// startWorkers starts multi-session workers with these extra flags on the mode's task queue, waits until they poll,
// and logs their instance keys for the test.
func (m *workerSessionsVersioningMode) startWorkers(extraFlags map[string]string, identities ...string) (map[string]awaitWorkerExit, error) {
	awaitExits := make(map[string]awaitWorkerExit)
	for _, identity := range identities {
		flags := multiSessionWorkerFlags()
		maps.Copy(flags, extraFlags)
		_, awaitExit, err := m.startWorker(identity, m.names.TaskQueue, flags)
		if err != nil {
			return nil, err
		}
		awaitExits[identity] = awaitExit
	}
	return awaitExits, m.step("waiting for "+strings.Join(identities, ", ")+" to poll", workerSessionsStepTimeout, func(ctx context.Context) error {
		if err := awaitPollers(ctx, m.run, m.names.TaskQueue, enumspb.TASK_QUEUE_TYPE_WORKFLOW, identities...); err != nil {
			return err
		}
		return logInstanceKeys(ctx, m.run, m.names.TaskQueue, identities...)
	})
}

func (m *workerSessionsVersioningMode) setCurrent(buildID string) error {
	return m.step("making "+buildID+" Current", workerSessionsStepTimeout, func(ctx context.Context) error {
		return m.route(ctx, func(handle client.WorkerDeploymentHandle) error {
			_, err := handle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{BuildID: buildID})
			return err
		})
	})
}

func (m *workerSessionsVersioningMode) setRamping(buildID string, percentage float32) error {
	return m.step(fmt.Sprintf("ramping %s to %v%%", buildID, percentage), workerSessionsStepTimeout, func(ctx context.Context) error {
		return m.route(ctx, func(handle client.WorkerDeploymentHandle) error {
			_, err := handle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{
				BuildID:    buildID,
				Percentage: percentage,
			})
			return err
		})
	})
}

// route changes the deployment's routing, retrying while the server does not know the version on every task queue
// yet, since workers register it as they poll, and waits until the change has reached the task queues.
func (m *workerSessionsVersioningMode) route(ctx context.Context, change func(client.WorkerDeploymentHandle) error) error {
	handle := m.run.Client.WorkerDeploymentClient().GetHandle(m.names.Deployment)
	if err := retryWhileNotReady(ctx, func() error { return change(handle) }); err != nil {
		return fmt.Errorf("setting routing: %w", err)
	}
	var state enumspb.RoutingConfigUpdateState
	for {
		response, err := m.run.Client.WorkflowService().DescribeWorkerDeployment(ctx, &workflowservice.DescribeWorkerDeploymentRequest{
			Namespace:      m.run.Namespace,
			DeploymentName: m.names.Deployment,
		})
		if err != nil {
			return fmt.Errorf("waiting for propagation (last state %v): %w", state, err)
		}
		state = response.GetWorkerDeploymentInfo().GetRoutingConfigUpdateState()
		if state == enumspb.ROUTING_CONFIG_UPDATE_STATE_COMPLETED {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for propagation (last state %v): %w", state, ctx.Err())
		case <-time.After(workerSessionsPollInterval):
		}
	}
}

// retryWhileNotReady calls fn until the server neither misses what fn needs nor rejects fn's precondition.
func retryWhileNotReady(ctx context.Context, fn func() error) error {
	for {
		err := fn()
		var notFound *serviceerror.NotFound
		var failedPrecondition *serviceerror.FailedPrecondition
		if !errors.As(err, &notFound) && !errors.As(err, &failedPrecondition) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-time.After(workerSessionsPollInterval):
		}
	}
}

// deleteDeployment deletes the mode's Worker Deployment once its workers have stopped, so that runs do not use up the
// namespace's deployments (matching.maxDeployments, default 100). It is best effort: a failure is only logged.
func (m *workerSessionsVersioningMode) deleteDeployment() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.ctx), workerSessionsStepTimeout)
	defer cancel()
	if err := m.deleteDeploymentAndVersions(ctx); err != nil {
		m.run.Logger.Warnf("Failed deleting Worker Deployment %s: %v", m.names.Deployment, err)
	} else {
		m.run.Logger.Infof("Deleted Worker Deployment %s", m.names.Deployment)
	}
}

// deleteDeploymentAndVersions takes every version of the deployment out of its routing, deletes the versions, which
// the server refuses while one is Current or Ramping or still has pollers, and then deletes the deployment, which the
// server refuses while it has versions.
func (m *workerSessionsVersioningMode) deleteDeploymentAndVersions(ctx context.Context) error {
	deployments := m.run.Client.WorkerDeploymentClient()
	handle := deployments.GetHandle(m.names.Deployment)
	description, err := handle.Describe(ctx, client.WorkerDeploymentDescribeOptions{})
	if err != nil {
		// A mode that failed before a worker registered the deployment has none.
		return ignoreNotFound(err)
	}
	routing := description.Info.RoutingConfig
	if routing.RampingVersion != nil {
		if err := m.route(ctx, func(handle client.WorkerDeploymentHandle) error {
			_, err := handle.SetRampingVersion(ctx, client.WorkerDeploymentSetRampingVersionOptions{})
			return err
		}); err != nil {
			return fmt.Errorf("unsetting the Ramping version: %w", err)
		}
	}
	if routing.CurrentVersion != nil {
		if err := m.route(ctx, func(handle client.WorkerDeploymentHandle) error {
			// No unversioned worker polls any more, so nothing would take the deployment's task queues.
			_, err := handle.SetCurrentVersion(ctx, client.WorkerDeploymentSetCurrentVersionOptions{IgnoreMissingTaskQueues: true})
			return err
		}); err != nil {
			return fmt.Errorf("unsetting the Current version: %w", err)
		}
	}
	for _, version := range description.Info.VersionSummaries {
		buildID := version.Version.BuildID
		if err := retryWhileNotReady(ctx, func() error {
			// The mode's workflows are closed, so draining would wait for nothing.
			_, err := handle.DeleteVersion(ctx, client.WorkerDeploymentDeleteVersionOptions{BuildID: buildID, SkipDrainage: true})
			return ignoreNotFound(err)
		}); err != nil {
			return fmt.Errorf("deleting version %s: %w", buildID, err)
		}
	}
	return retryWhileNotReady(ctx, func() error {
		_, err := deployments.Delete(ctx, client.WorkerDeploymentDeleteOptions{Name: m.names.Deployment})
		return ignoreNotFound(err)
	})
}

// ignoreNotFound treats a version or deployment that is already gone as deleted.
func ignoreNotFound(err error) error {
	if errors.As(err, new(*serviceerror.NotFound)) {
		return nil
	}
	return err
}

func (m *workerSessionsVersioningMode) startOptions(workflowID string) client.StartWorkflowOptions {
	options := m.run.DefaultStartWorkflowOptions()
	options.ID = workflowID
	options.TaskQueue = m.names.TaskQueue
	return options
}

// bind starts the workflow and returns its run and the worker that bound it, which must be one of workers.
func (m *workerSessionsVersioningMode) bind(options client.StartWorkflowOptions, workers ...string) (client.WorkflowRun, string, error) {
	var workflowRun client.WorkflowRun
	var binder string
	if err := m.step("binding "+options.ID, workerSessionsStepTimeout, func(ctx context.Context) (err error) {
		workflowRun, binder, err = startBoundWorkflow(ctx, m.run.Client, options)
		return err
	}); err != nil {
		return nil, "", err
	}
	if !slices.Contains(workers, binder) {
		return nil, "", fmt.Errorf("workflow %s was bound by %q, not by one of %v", options.ID, binder, workers)
	}
	m.run.Logger.Infof("Worker %s bound workflow %s", binder, options.ID)
	return workflowRun, binder, nil
}

// sessionActivities runs session activities on the workflow within timeout and checks that one of workers ran them all.
func (m *workerSessionsVersioningMode) sessionActivities(timeout time.Duration, workflowID string, workers ...string) error {
	return m.step(fmt.Sprintf("session activities of %s on %s", workflowID, strings.Join(workers, " or ")), timeout, func(ctx context.Context) error {
		if err := doActionsUpdate(ctx, m.run.Client, workflowID, noopActivitySet(newWorkflowSession(), workerSessionsVersioningActivities)); err != nil {
			return err
		}
		startedBy, err := activitiesStartedBy(ctx, m.run.Client, workflowID)
		if err != nil {
			return err
		}
		if len(startedBy) < workerSessionsVersioningActivities {
			return fmt.Errorf("%d activities started, want at least %d", len(startedBy), workerSessionsVersioningActivities)
		}
		var ranOn string
		for _, activity := range startedBy[len(startedBy)-workerSessionsVersioningActivities:] {
			if ranOn == "" {
				ranOn = activity.identity
			}
			if activity.identity != ranOn || !slices.Contains(workers, activity.identity) {
				return fmt.Errorf("session activity %s ran on %s", activity.id, activity.identity)
			}
		}
		return nil
	})
}

// pendingActivitiesStartedBy lists the IDs of the workflow's pending activities that identity has started, and of the
// others.
func (m *workerSessionsVersioningMode) pendingActivitiesStartedBy(
	ctx context.Context,
	workflowID, identity string,
) (started, others []string, err error) {
	description, err := m.run.Client.DescribeWorkflowExecution(ctx, workflowID, "")
	if err != nil {
		return nil, nil, err
	}
	for _, activity := range description.GetPendingActivities() {
		if activity.GetState() == enumspb.PENDING_ACTIVITY_STATE_STARTED && activity.GetLastWorkerIdentity() == identity {
			started = append(started, activity.GetActivityId())
		} else {
			others = append(others, activity.GetActivityId())
		}
	}
	return started, others, nil
}

func (m *workerSessionsVersioningMode) complete(workflowIDs ...string) error {
	for _, workflowID := range workflowIDs {
		if err := m.step("completing workflow "+workflowID, workerSessionsStepTimeout, func(ctx context.Context) error {
			return completeWorkflow(ctx, m.run.Client, workflowID, "")
		}); err != nil {
			return err
		}
	}
	return nil
}

// startedActivity is an activity of a run and the worker that started its last attempt.
type startedActivity struct {
	id, identity string
}

// activitiesStartedBy returns the started activities of the workflow's current run, in the order of their started
// events.
func activitiesStartedBy(ctx context.Context, c client.Client, workflowID string) ([]startedActivity, error) {
	ids := make(map[int64]string)
	var activities []startedActivity
	events := c.GetWorkflowHistory(ctx, workflowID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for events.HasNext() {
		event, err := events.Next()
		if err != nil {
			return nil, err
		}
		if scheduled := event.GetActivityTaskScheduledEventAttributes(); scheduled != nil {
			ids[event.GetEventId()] = scheduled.GetActivityId()
		}
		if started := event.GetActivityTaskStartedEventAttributes(); started != nil {
			activities = append(activities, startedActivity{id: ids[started.GetScheduledEventId()], identity: started.GetIdentity()})
		}
	}
	return activities, nil
}
