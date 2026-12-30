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
	"github.com/temporalio/omes/loadgen"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
)

// workerSessionsDrainTestWorkflows is the drain test's number of workflows, unless OMES_TEST_SESSIONS_DRAIN_WORKFLOWS
// sets it, e.g. for a sweep: OMES_TEST_SESSIONS_DRAIN_WORKFLOWS=1000 go test -run 'TestWorkerSessions/drain'.
// OMES_TEST_SESSIONS_DRAIN_SPARE_POLLERS sets the spare worker's workflow and activity pollers (spare-pollers).
const workerSessionsDrainTestWorkflows = "20"

// workerSessionsDrainTestHistoryShards is the history shard count the hot-shard drain test passes. The dev server may
// have fewer shards; the test checks the workflow IDs land on the asked shard, not the server's load.
const workerSessionsDrainTestHistoryShards = 4

// testWorkerSessionsDrain runs the drain scenario; a shard above 0 places the workflows on that history shard.
func testWorkerSessionsDrain(t *testing.T, env workerSessionsTestEnv, killedWorkers, spareWorkers, shard int) {
	workflows := os.Getenv("OMES_TEST_SESSIONS_DRAIN_WORKFLOWS")
	if workflows == "" {
		workflows = workerSessionsDrainTestWorkflows
	}
	options := map[string]string{
		workerSessionsDrainWorkflowsFlag:     workflows,
		workerSessionsDrainKilledWorkersFlag: fmt.Sprint(killedWorkers),
		workerSessionsDrainSpareWorkersFlag:  fmt.Sprint(spareWorkers),
	}
	if shard > 0 {
		options[workerSessionsDrainHistoryShardFlag] = fmt.Sprint(shard)
		options[workerSessionsDrainHistoryShardCountFlag] = fmt.Sprint(workerSessionsDrainTestHistoryShards)
	}
	if pollers := os.Getenv("OMES_TEST_SESSIONS_DRAIN_SPARE_POLLERS"); pollers != "" {
		options[workerSessionsDrainSparePollersFlag] = pollers
	}
	maps.Copy(options, env.killOptions())
	c, run, result := runWorkerSessionsTest(t, env, "worker_sessions_drain", &workerSessionsDrainExecutor{}, options)
	// A hot-shard run places its workflows by namespace ID, so the test reads it the same way to rebuild the names.
	var namespaceID string
	if shard > 0 {
		var err error
		namespaceID, err = workerSessionsDrainNamespaceID(t.Context(), c, run.Namespace)
		require.NoError(t, err)
		require.Len(t, result.ObservedLogs.FilterMessageSnippet("Hot shard: namespace "+namespaceID).All(), 1)
	}
	names := newWorkerSessionsDrainNames(run, namespaceID)
	if shard > 0 {
		for _, workflowID := range names.Workflows {
			require.Equal(t, shard, workerSessionsDrainHistoryShard(namespaceID, workflowID, workerSessionsDrainTestHistoryShards), workflowID)
		}
	}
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

	t.Run("landed on a dying worker that completed the workflow task", func(t *testing.T) {
		// killed-1 had not exited yet: it started and completed the unbind's workflow task, which bound the workflow to
		// it; the server unbound it again at 5s and the spare worker bound it.
		h, scheduled := unbound()
		h.completeWorkflowTask(3*time.Second, h.startWorkflowTask(3*time.Second, names.Killed[1]), names.Killed[1]).
			scheduleWorkflowTask(5*time.Second, enumspb.TASK_QUEUE_KIND_NORMAL)
		h.startWorkflowTask(6*time.Second, names.Spare[0])
		h.startActivity(6*time.Second, scheduled, names.Spare[0]).completeActivity(7*time.Second, scheduled)

		moved, err := drainedActivityFromHistory(h.events, names)
		require.NoError(t, err)
		require.Equal(t, drainedActivity{Unbound: base.Add(3 * time.Second), BindStarted: base.Add(6 * time.Second),
			Started: base.Add(6 * time.Second), LandingsOnDying: 1}, moved)
	})

	for name, tc := range map[string]struct {
		build func() *drainRaceHistory
		want  string
	}{
		"workflow task scheduled while a killed worker holds the workflow task": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, names.Killed[1])
			return h.workflowTask(3*time.Second, enumspb.TASK_QUEUE_KIND_NORMAL, names.Killed[1])
		}, "did not time out or complete before event"},
		"spare worker starts while a killed worker holds the workflow task": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, names.Killed[1])
			h.startWorkflowTask(4*time.Second, names.Spare[0])
			return h
		}, "did not time out or complete before event"},
		"killed worker's workflow task never times out": {func() *drainRaceHistory {
			h, _ := unbound()
			h.startWorkflowTask(3*time.Second, names.Killed[1])
			return h
		}, "did not time out or complete"},
		"killed worker completes the workflow task and keeps the workflow": {func() *drainRaceHistory {
			h, scheduled := unbound()
			h.completeWorkflowTask(3*time.Second, h.startWorkflowTask(3*time.Second, names.Killed[1]), names.Killed[1])
			return h.startActivity(4*time.Second, scheduled, names.Killed[1])
		}, "was not unbound again before event"},
		"killed worker completes the workflow task and its sticky queue gets the next one": {func() *drainRaceHistory {
			h, _ := unbound()
			h.completeWorkflowTask(3*time.Second, h.startWorkflowTask(3*time.Second, names.Killed[1]), names.Killed[1])
			return h.scheduleWorkflowTask(4*time.Second, enumspb.TASK_QUEUE_KIND_STICKY)
		}, "was not unbound again before event"},
		"killed worker completes a workflow task it did not start": {func() *drainRaceHistory {
			h, _ := unbound()
			started := h.startWorkflowTask(3*time.Second, names.Killed[1])
			return h.completeWorkflowTask(3*time.Second, started-1, names.Killed[1])
		}, "did not time out or complete before event"},
		"killed worker completes the workflow task and nothing follows": {func() *drainRaceHistory {
			h, _ := unbound()
			return h.completeWorkflowTask(3*time.Second, h.startWorkflowTask(3*time.Second, names.Killed[1]), names.Killed[1])
		}, "was not unbound again"},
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

// TestWorkerSessionsDrainHistoryShard checks values computed with the server's common.WorkflowIDToHistoryShard.
func TestWorkerSessionsDrainHistoryShard(t *testing.T) {
	require.Equal(t, 4, workerSessionsDrainHistoryShard("ns-id", "w-run-exec-0-0", 4))
	require.Equal(t, 556, workerSessionsDrainHistoryShard("ns-id", "w-run-exec-0-0", 1024))
}

func TestWorkerSessionsDrainHistoryShardOptions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options map[string]string
		err     string
	}{
		{"negative shard", map[string]string{workerSessionsDrainHistoryShardFlag: "-1"}, "non-negative history-shard"},
		{"count without shard", map[string]string{workerSessionsDrainHistoryShardCountFlag: "4"}, "history-shard-count needs history-shard"},
		{"shard without count", map[string]string{workerSessionsDrainHistoryShardFlag: "1"}, "history-shard-count of at least history-shard"},
		{"shard above count", map[string]string{workerSessionsDrainHistoryShardFlag: "5", workerSessionsDrainHistoryShardCountFlag: "4"},
			"history-shard-count of at least history-shard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := loadgen.ScenarioInfo{
				ScenarioName: "worker_sessions_drain",
				Options:      loadgen.MustResolveScenarioOptions("worker_sessions_drain", tc.options),
			}
			require.ErrorContains(t, (&workerSessionsDrainExecutor{}).Run(t.Context(), info), tc.err)
		})
	}
}
