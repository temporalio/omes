package scenarios

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/internal/workertest"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
)

func testWorkerSessionsVersioning(t *testing.T, env workerSessionsTestEnv) {
	checks := map[string]func(t *testing.T, v workerSessionsVersioningCheck){
		"au":                       checkWorkerSessionsAutoUpgrade,
		"au-mid-switch":            checkWorkerSessionsAutoUpgradeMidSwitch,
		"pinned":                   checkWorkerSessionsPinned,
		"upgrade-on-can":           checkWorkerSessionsUpgradeOnContinueAsNew,
		"ramping":                  checkWorkerSessionsRamping,
		"unversioned-to-versioned": checkWorkerSessionsUnversionedToVersioned,
	}
	for _, mode := range workerSessionsVersioningModes {
		t.Run(mode.name, func(t *testing.T) {
			// Each mode has its own task queue, deployment and workers.
			t.Parallel()
			require.Contains(t, checks, mode.name)
			options := map[string]string{workerSessionsVersioningModeFlag: mode.name}
			maps.Copy(options, env.killOptions())
			c, run, result := runWorkerSessionsTest(t, env, "worker_sessions_versioning", workerSessionsVersioningExecutor{}, options)
			names := newWorkerSessionsVersioningNames(run, mode)
			requireNoDeployment(t, c, names.Deployment)
			v := workerSessionsVersioningCheck{c: c, names: names, result: result, queues: make(map[string]string)}
			// The SDK names a multi-session worker's worker queue after its instance key, which the scenario logs.
			for _, identity := range append(names.V1[:], names.V2) {
				v.queues[identity] = loggedInstanceKey(t, result, identity)
			}
			checks[mode.name](t, v)
		})
	}
}

// requireNoDeployment checks that the scenario deleted the mode's Worker Deployment.
func requireNoDeployment(t *testing.T, c client.Client, deployment string) {
	t.Helper()
	// Listing reads visibility, which can lag the deletion.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		deployments, err := c.WorkerDeploymentClient().List(t.Context(), client.WorkerDeploymentListOptions{})
		if !assert.NoError(collect, err) {
			return
		}
		for deployments.HasNext() {
			entry, err := deployments.Next()
			if !assert.NoError(collect, err) {
				return
			}
			assert.NotEqual(collect, deployment, entry.Name)
		}
	}, workerSessionsStepTimeout, workerSessionsPollInterval)
}

// workerSessionsVersioningCheck is what a mode's checks read.
type workerSessionsVersioningCheck struct {
	c      client.Client
	names  workerSessionsVersioningNames
	result workertest.TestResult
	// queues maps each worker to its worker queue.
	queues map[string]string
}

// checkWorkerSessionsAutoUpgrade: the workflow binds to a v1 worker A, moves to Z when v2 becomes Current, and binds to
// a v1 worker again after the rollback; the workflow pinned to v2 stays on Z.
func checkWorkerSessionsAutoUpgrade(t *testing.T, v workerSessionsVersioningCheck) {
	z := v.names.V2
	events := workflowHistory(t, v.c, v.names.Workflows[0], "")
	v.requireWorkflowTasks(t, events, autoUpgradeBehaviors(v.names), false)
	binders := workflowTaskBinders(events)
	require.Len(t, binders, 3, "workers that bound the workflow: %v", binders)
	first, rebinder := binders[0], binders[2]
	require.Contains(t, v.names.V1, first)
	require.Equal(t, z, binders[1])
	require.Contains(t, v.names.V1, rebinder)
	require.NoError(t, workertest.PartialHistoryMatcher(fmt.Sprintf(`
		WorkflowExecutionStarted
		WorkflowTaskScheduled
		WorkflowTaskStarted   {"identity":%[1]q,"sessionInfo":{"workerQueue":%[4]q}}  # binding on v1
		WorkflowTaskCompleted {"identity":%[1]q,"deploymentVersion":{"buildId":"v1"}}
		...
		ActivityTaskStarted   {"identity":%[1]q}
		...
		WorkflowTaskStarted   {"identity":%[2]q,"sessionInfo":{"workerQueue":%[5]q}}  # moved to v2 after it became Current
		WorkflowTaskCompleted {"identity":%[2]q,"deploymentVersion":{"buildId":"v2"}}
		...
		ActivityTaskStarted   {"identity":%[2]q}
		...
		WorkflowTaskStarted   {"identity":%[3]q,"sessionInfo":{"workerQueue":%[6]q}}  # moved back to v1 after the rollback
		WorkflowTaskCompleted {"identity":%[3]q,"deploymentVersion":{"buildId":"v1"}}
		...
		ActivityTaskStarted   {"identity":%[3]q}
		...
		WorkflowExecutionCompleted`, first, z, rebinder, v.queues[first], v.queues[z], v.queues[rebinder])).Match(t, events))
	require.Equal(t, slices.Concat(
		slices.Repeat([]string{first}, workerSessionsVersioningActivities),
		slices.Repeat([]string{z}, workerSessionsVersioningActivities),
		slices.Repeat([]string{rebinder}, workerSessionsVersioningActivities),
	), sessionActivitiesStartedBy(events))

	// The pinned workflow started while v2 was Current and stayed on Z across the rollback.
	pinned := workflowHistory(t, v.c, v.names.Workflows[1], "")
	v.requireWorkflowTasks(t, pinned, autoUpgradeBehaviors(v.names), false)
	require.Equal(t, []string{z}, workflowTaskBinders(pinned))
	require.Equal(t, slices.Repeat([]string{z}, 2*workerSessionsVersioningActivities), sessionActivitiesStartedBy(pinned))
	description, err := v.c.DescribeWorkflowExecution(t.Context(), v.names.Workflows[1], "")
	require.NoError(t, err)
	versioning := description.GetWorkflowExecutionInfo().GetVersioningInfo()
	require.Equal(t, workerSessionsV2, versioning.GetVersioningOverride().GetPinned().GetVersion().GetBuildId())
	require.Equal(t, workerSessionsV2, versioning.GetDeploymentVersion().GetBuildId())
}

// checkWorkerSessionsAutoUpgradeMidSwitch: the session activities A had started at the switch ran on A, the others on
// Z, which bound the workflow after the switch.
func checkWorkerSessionsAutoUpgradeMidSwitch(t *testing.T, v workerSessionsVersioningCheck) {
	z := v.names.V2
	events := workflowHistory(t, v.c, v.names.Workflows[0], "")
	v.requireWorkflowTasks(t, events, autoUpgradeBehaviors(v.names), false)
	binders := workflowTaskBinders(events)
	require.Len(t, binders, 2, "workers that bound the workflow: %v", binders)
	first := binders[0]
	require.Contains(t, v.names.V1, first)
	require.Equal(t, z, binders[1])

	started := loggedActivityIDs(t, v.result, "started")
	notStarted := loggedActivityIDs(t, v.result, "not started")
	require.NotEmpty(t, started)
	require.NotEmpty(t, notStarted)
	require.Len(t, sessionActivitiesStartedBy(events), workerSessionsVersioningActivities)
	startedBy, err := activitiesStartedBy(t.Context(), v.c, v.names.Workflows[0])
	require.NoError(t, err)
	var ids []string
	for _, activity := range startedBy {
		ids = append(ids, activity.id)
		want := z
		if slices.Contains(started, activity.id) {
			want = first
		}
		require.Equalf(t, want, activity.identity, "worker that ran session activity %s", activity.id)
	}
	require.ElementsMatch(t, slices.Concat(started, notStarted), ids)
	var completed int
	for _, event := range events {
		if event.GetActivityTaskCompletedEventAttributes() != nil {
			completed++
		}
	}
	require.Equal(t, workerSessionsVersioningActivities, completed)
}

// checkWorkerSessionsPinned: the pinned workflow stays on its v1 worker A after v2 becomes Current, moves to the other
// v1 worker when A dies, and never runs on Z.
func checkWorkerSessionsPinned(t *testing.T, v workerSessionsVersioningCheck) {
	events := workflowHistory(t, v.c, v.names.Workflows[0], "")
	v.requireWorkflowTasks(t, events, map[string]enumspb.VersioningBehavior{
		v.names.V1[0]: enumspb.VERSIONING_BEHAVIOR_PINNED,
		v.names.V1[1]: enumspb.VERSIONING_BEHAVIOR_PINNED,
	}, true)
	binders := workflowTaskBinders(events)
	require.Len(t, binders, 2, "workers that bound the workflow: %v", binders)
	first := binders[0]
	require.Contains(t, v.names.V1, first)
	second := v.names.otherV1(first)
	require.Equal(t, second, binders[1])
	require.Equal(t, slices.Concat(
		slices.Repeat([]string{first}, 2*workerSessionsVersioningActivities),
		slices.Repeat([]string{second}, workerSessionsVersioningActivities),
	), sessionActivitiesStartedBy(events))
	// The workflow task after the first worker's last session activity is still its own, so the move came only after
	// it died: the next workflow task after its last event is the second worker's.
	lastActivityOnFirst, lastEventFromFirst := lastEventsFrom(events, first)
	requireWorkflowTaskAfter(t, events, lastActivityOnFirst, first, v.queues[first])
	requireWorkflowTaskAfter(t, events, lastEventFromFirst, second, v.queues[second])
}

// checkWorkerSessionsUpgradeOnContinueAsNew: the first run stays pinned on its v1 worker after v2 becomes Current and
// continues as new with the auto-upgrade initial behavior; the new run starts unbound, and Z binds it and keeps it,
// pinned to v2.
func checkWorkerSessionsUpgradeOnContinueAsNew(t *testing.T, v workerSessionsVersioningCheck) {
	z := v.names.V2
	pinned := map[string]enumspb.VersioningBehavior{
		v.names.V1[0]: enumspb.VERSIONING_BEHAVIOR_PINNED,
		v.names.V1[1]: enumspb.VERSIONING_BEHAVIOR_PINNED,
		z:             enumspb.VERSIONING_BEHAVIOR_PINNED,
	}
	secondRun := workflowHistory(t, v.c, v.names.Workflows[0], "")
	firstRun := workflowHistory(t, v.c, v.names.Workflows[0],
		secondRun[0].GetWorkflowExecutionStartedEventAttributes().GetContinuedExecutionRunId())
	v.requireWorkflowTasks(t, firstRun, pinned, false)
	v.requireWorkflowTasks(t, secondRun, pinned, false)

	binders := workflowTaskBinders(firstRun)
	require.Len(t, binders, 1, "workers that bound the first run: %v", binders)
	first := binders[0]
	require.Contains(t, v.names.V1, first)
	require.Equal(t, slices.Repeat([]string{first}, workerSessionsVersioningActivities), sessionActivitiesStartedBy(firstRun))

	// A run that upgrades on continue-as-new inherits neither the pinned version nor the binding
	// (temporalio/temporal#13544).
	started := secondRun[0].GetWorkflowExecutionStartedEventAttributes()
	require.Nil(t, started.GetInheritedPinnedVersion())
	require.Nil(t, started.GetInheritedSessionInfo())
	require.NoError(t, workertest.PartialHistoryMatcher(fmt.Sprintf(`
		WorkflowExecutionStarted
		WorkflowTaskScheduled
		WorkflowTaskStarted   {"identity":%[1]q,"sessionInfo":{"workerQueue":%[2]q}}  # binding on v2
		WorkflowTaskCompleted {"identity":%[1]q,"deploymentVersion":{"buildId":"v2"},"versioningBehavior":"VERSIONING_BEHAVIOR_PINNED"}
		...
		WorkflowExecutionCompleted`, z, v.queues[z])).Match(t, secondRun))
	require.Equal(t, []string{z}, workflowTaskBinders(secondRun))
	require.Equal(t, slices.Repeat([]string{z}, 2*workerSessionsVersioningActivities), sessionActivitiesStartedBy(secondRun))
}

// checkWorkerSessionsRamping: each workflow stays on the worker that bound it, whose version its workflow tasks
// report, and the ramp sent workflows to both versions.
func checkWorkerSessionsRamping(t *testing.T, v workerSessionsVersioningCheck) {
	var onV2 int
	for _, workflowID := range v.names.Workflows {
		events := workflowHistory(t, v.c, workflowID, "")
		v.requireWorkflowTasks(t, events, autoUpgradeBehaviors(v.names), false)
		binders := workflowTaskBinders(events)
		require.Len(t, binders, 1, "workers that bound workflow %s: %v", workflowID, binders)
		require.Equal(t, slices.Repeat(binders, workerSessionsVersioningActivities), sessionActivitiesStartedBy(events))
		if binders[0] == v.names.V2 {
			onV2++
		}
	}
	// Each workflow's version follows from its ID, so all of them land on one version with probability 2^-9.
	require.NotZero(t, onV2, "no workflow on the ramping version")
	require.NotEqual(t, len(v.names.Workflows), onV2, "no workflow on the Current version")
}

// checkWorkerSessionsUnversionedToVersioned: the workflow binds to an unversioned worker and moves to Z when v2 becomes
// Current.
func checkWorkerSessionsUnversionedToVersioned(t *testing.T, v workerSessionsVersioningCheck) {
	z := v.names.V2
	events := workflowHistory(t, v.c, v.names.Workflows[0], "")
	v.requireWorkflowTasks(t, events, map[string]enumspb.VersioningBehavior{
		v.names.V1[0]: enumspb.VERSIONING_BEHAVIOR_UNSPECIFIED,
		v.names.V1[1]: enumspb.VERSIONING_BEHAVIOR_UNSPECIFIED,
		z:             enumspb.VERSIONING_BEHAVIOR_AUTO_UPGRADE,
	}, false)
	binders := workflowTaskBinders(events)
	require.Len(t, binders, 2, "workers that bound the workflow: %v", binders)
	first := binders[0]
	require.Contains(t, v.names.V1, first)
	require.Equal(t, z, binders[1])
	require.Equal(t, slices.Concat(
		slices.Repeat([]string{first}, workerSessionsVersioningActivities),
		slices.Repeat([]string{z}, workerSessionsVersioningActivities),
	), sessionActivitiesStartedBy(events))
}

// requireWorkflowTasks checks what holds for every run of every mode: each event comes from a worker that may run the
// workflow (one in behaviors); each workflow task binds the workflow to the worker that started it, without
// exclusivity, and reports that worker's version and versioning behavior; and no task failed, timed out or was
// retried. With allowUnstartedTimeouts, a workflow task that never started may time out before it starts: after a kill,
// one can wait on the dead worker's queue until the server moves the workflow.
func (v workerSessionsVersioningCheck) requireWorkflowTasks(
	t *testing.T,
	events []*historypb.HistoryEvent,
	behaviors map[string]enumspb.VersioningBehavior,
	allowUnstartedTimeouts bool,
) {
	t.Helper()
	buildIDs := map[string]string{v.names.V1[0]: workerSessionsV1, v.names.V1[1]: workerSessionsV1, v.names.V2: workerSessionsV2}
	for _, event := range events {
		if identity := eventIdentity(event); identity != "" {
			require.Containsf(t, behaviors, identity, "event %d came from a worker that may not run the workflow", event.GetEventId())
		}
		switch event.GetEventType() {
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_TIMED_OUT:
			timedOut := event.GetWorkflowTaskTimedOutEventAttributes()
			started := slices.ContainsFunc(events, func(e *historypb.HistoryEvent) bool {
				return e.GetWorkflowTaskStartedEventAttributes().GetScheduledEventId() == timedOut.GetScheduledEventId()
			})
			if !allowUnstartedTimeouts || timedOut.GetTimeoutType() != enumspb.TIMEOUT_TYPE_SCHEDULE_TO_START || started {
				require.Failf(t, "task dropped", "event %d is %v (%v)", event.GetEventId(), event.GetEventType(), timedOut.GetTimeoutType())
			}
		case enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED, enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED, enumspb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT:
			require.Failf(t, "task dropped", "event %d is %v", event.GetEventId(), event.GetEventType())
		}
		// A retried attempt leaves no event, so an attempt lost or started on the wrong worker would hide behind a
		// later one.
		if started := event.GetActivityTaskStartedEventAttributes(); started != nil {
			require.EqualValuesf(t, 1, started.GetAttempt(), "attempt of the activity started at event %d", event.GetEventId())
		}
		if completed := event.GetWorkflowTaskCompletedEventAttributes(); completed != nil {
			identity := completed.GetIdentity()
			wantBuildID, wantDeployment := buildIDs[identity], v.names.Deployment
			if behaviors[identity] == enumspb.VERSIONING_BEHAVIOR_UNSPECIFIED {
				wantBuildID, wantDeployment = "", ""
			}
			require.Equalf(t, wantBuildID, completed.GetDeploymentVersion().GetBuildId(),
				"build ID of the workflow task completed at event %d", event.GetEventId())
			require.Equalf(t, wantDeployment, completed.GetDeploymentVersion().GetDeploymentName(),
				"deployment of the workflow task completed at event %d", event.GetEventId())
			require.Equalf(t, behaviors[identity], completed.GetVersioningBehavior(),
				"versioning behavior of the workflow task completed at event %d", event.GetEventId())
		}
	}
	requireWorkerBindings(t, events, v.queues)
}

// autoUpgradeBehaviors lets every worker of the mode run the workflow, as auto-upgrade.
func autoUpgradeBehaviors(names workerSessionsVersioningNames) map[string]enumspb.VersioningBehavior {
	return map[string]enumspb.VersioningBehavior{
		names.V1[0]: enumspb.VERSIONING_BEHAVIOR_AUTO_UPGRADE,
		names.V1[1]: enumspb.VERSIONING_BEHAVIOR_AUTO_UPGRADE,
		names.V2:    enumspb.VERSIONING_BEHAVIOR_AUTO_UPGRADE,
	}
}

// workflowTaskBinders lists the workers that started the run's workflow tasks, in order, each once per stretch of
// workflow tasks it started in a row.
func workflowTaskBinders(events []*historypb.HistoryEvent) []string {
	var binders []string
	for _, event := range events {
		if started := event.GetWorkflowTaskStartedEventAttributes(); started != nil {
			binders = append(binders, started.GetIdentity())
		}
	}
	return slices.Compact(binders)
}

// loggedActivityIDs reads the IDs of the session activities the scenario logged as started, or not, at the switch.
func loggedActivityIDs(t *testing.T, result workertest.TestResult, state string) []string {
	t.Helper()
	snippet := fmt.Sprintf("Session activities %s at the switch: ", state)
	logs := result.ObservedLogs.FilterMessageSnippet(snippet).All()
	require.Len(t, logs, 1)
	return strings.Split(strings.TrimPrefix(logs[0].Message, snippet), ",")
}
