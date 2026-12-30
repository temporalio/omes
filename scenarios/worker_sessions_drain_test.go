package scenarios

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
)

// workerSessionsDrainTestWorkflows is the drain test's number of workflows, unless OMES_TEST_SESSIONS_DRAIN_WORKFLOWS
// sets it, e.g. for a sweep: OMES_TEST_SESSIONS_DRAIN_WORKFLOWS=1000 go test -run 'TestWorkerSessions/drain'.
// OMES_TEST_SESSIONS_DRAIN_SPARE_POLLERS sets the spare worker's workflow and activity pollers (spare-pollers).
const workerSessionsDrainTestWorkflows = "20"

func testWorkerSessionsDrain(t *testing.T, env workerSessionsTestEnv, killedWorkers, spareWorkers int) {
	workflows := os.Getenv("OMES_TEST_SESSIONS_DRAIN_WORKFLOWS")
	if workflows == "" {
		workflows = workerSessionsDrainTestWorkflows
	}
	options := map[string]string{
		workerSessionsDrainWorkflowsFlag:     workflows,
		workerSessionsDrainKilledWorkersFlag: fmt.Sprint(killedWorkers),
		workerSessionsDrainSpareWorkersFlag:  fmt.Sprint(spareWorkers),
	}
	if pollers := os.Getenv("OMES_TEST_SESSIONS_DRAIN_SPARE_POLLERS"); pollers != "" {
		options[workerSessionsDrainSparePollersFlag] = pollers
	}
	maps.Copy(options, env.killOptions())
	c, run, result := runWorkerSessionsTest(t, env, "worker_sessions_drain", workerSessionsDrainExecutor{}, options)
	names := newWorkerSessionsDrainNames(run)
	queues := make(map[string]string, killedWorkers+spareWorkers)
	for _, worker := range append(slices.Clone(names.Killed), names.Spare...) {
		queues[worker] = loggedInstanceKey(t, result, worker)
	}
	require.Len(t, slices.Compact(slices.Sorted(maps.Values(queues))), len(queues))

	// The scenario checked each queued activity's move; here every workflow is checked end to end: bound to a killed
	// worker by its first workflow task, then to a spare one, which ran its only session activity, and completed.
	histories := make([][]*historypb.HistoryEvent, len(names.Workflows))
	require.NoError(t, forEachWorkflow(t.Context(), names.Workflows, func(ctx context.Context, i int, workflowID string) (err error) {
		histories[i], err = readWorkflowHistory(ctx, c, workflowID, "")
		return err
	}))
	binders := make(map[string]bool, killedWorkers)
	for i, events := range histories {
		workflowID := names.Workflows[i]
		bound := slices.IndexFunc(events, func(e *historypb.HistoryEvent) bool {
			return e.GetWorkflowTaskCompletedEventAttributes() != nil
		})
		require.NotEqual(t, -1, bound, workflowID)
		require.Contains(t, names.Killed, eventIdentity(events[bound]), workflowID)
		binders[eventIdentity(events[bound])] = true
		started := sessionActivitiesStartedBy(events)
		require.Len(t, started, 1, workflowID)
		require.Contains(t, names.Spare, started[0], workflowID)
		requireWorkerBindings(t, events, queues)
		require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, events[len(events)-1].GetEventType(), workflowID)
	}
	require.Len(t, binders, killedWorkers, "every killed worker binds workflows")
	require.Len(t, result.ObservedLogs.FilterMessageSnippet("through the drain at shutdown").All(), 1)
	require.Len(t, result.ObservedLogs.FilterMessageSnippet("stalls 0").All(), 1)
}

func TestDrainedActivityFromHistory(t *testing.T) {
	names := workerSessionsDrainNames{Killed: []string{"killed-0", "killed-1"}, Spare: []string{"spare"}}
	base := time.Unix(1000, 0).UTC()
	// unbound: killed-0 bound the workflow and queued its session activity at 2s, and the drain unbound it at 3s.
	unbound := func() (*drainRaceHistory, int64) {
		h := newDrainRaceHistory(base).workflowTask(time.Second, enumspb.TASK_QUEUE_KIND_NORMAL, names.Killed[0])
		scheduled := h.scheduleActivity(2 * time.Second)
		return h.scheduleWorkflowTask(3*time.Second, enumspb.TASK_QUEUE_KIND_NORMAL), scheduled
	}

	t.Run("moved", func(t *testing.T) {
		h, scheduled := unbound()
		h.startWorkflowTask(3500*time.Millisecond, names.Spare[0])
		h.startActivity(4*time.Second, scheduled, names.Spare[0]).completeActivity(5*time.Second, scheduled)

		moved, err := drainedActivityFromHistory(h.events, names)
		require.NoError(t, err)
		require.Equal(t, drainedActivity{Unbound: base.Add(3 * time.Second), BindStarted: base.Add(3500 * time.Millisecond),
			Started: base.Add(4 * time.Second)}, moved)
	})

	t.Run("landed on a dying worker", func(t *testing.T) {
		// killed-1 had not exited yet: it started the unbind's workflow task, which timed out at 13s; the spare worker
		// started the retry, which bound the workflow.
		h, scheduled := unbound()
		h.timeOutWorkflowTask(13*time.Second, h.startWorkflowTask(3*time.Second, names.Killed[1])).
			workflowTask(13*time.Second, enumspb.TASK_QUEUE_KIND_NORMAL, names.Spare[0]).
			startActivity(14*time.Second, scheduled, names.Spare[0]).completeActivity(15*time.Second, scheduled)

		moved, err := drainedActivityFromHistory(h.events, names)
		require.NoError(t, err)
		require.Equal(t, drainedActivity{Unbound: base.Add(3 * time.Second), BindStarted: base.Add(13 * time.Second),
			Started: base.Add(14 * time.Second), LandingsOnDying: 1}, moved)
	})

	for name, tc := range map[string]struct {
		build func() *drainRaceHistory
		want  string
	}{
		"killed worker completes the workflow task": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, names.Killed[1])
			return h.workflowTask(3*time.Second, enumspb.TASK_QUEUE_KIND_NORMAL, names.Killed[1])
		}, "did not time out before event"},
		"spare worker starts while a killed worker holds the workflow task": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, names.Killed[1])
			h.startWorkflowTask(4*time.Second, names.Spare[0])
			return h
		}, "did not time out before event"},
		"killed worker's workflow task never times out": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, names.Killed[1])
			return h
		}, "did not time out"},
		"killed worker starts the activity": {func() *drainRaceHistory {
			h, scheduled := unbound()
			return h.startActivity(3*time.Second, scheduled, names.Killed[0])
		}, "came from killed-0"},
		"killed worker starts a workflow task after the spare one bound the workflow": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3500*time.Millisecond, names.Spare[0])
			h.startWorkflowTask(4*time.Second, names.Killed[1])
			return h
		}, "came from killed-1"},
		"killed worker starts a workflow task before the unbind": {func() *drainRaceHistory {
			h := newDrainRaceHistory(base).workflowTask(time.Second, enumspb.TASK_QUEUE_KIND_NORMAL, names.Killed[0])
			h.scheduleActivity(2 * time.Second)
			h.startWorkflowTask(3*time.Second, names.Killed[0])
			return h
		}, "came from killed-0"},
		"unknown worker starts the workflow task": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, "other")
			return h
		}, "came from other"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := drainedActivityFromHistory(tc.build().events, names)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
