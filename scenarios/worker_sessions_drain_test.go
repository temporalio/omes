package scenarios

import (
	"context"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
)

// workerSessionsDrainTestWorkflows is the drain test's number of workflows, unless OMES_TEST_SESSIONS_DRAIN_WORKFLOWS
// sets it, e.g. for a sweep: OMES_TEST_SESSIONS_DRAIN_WORKFLOWS=1000 go test -run 'TestWorkerSessions/drain'.
// OMES_TEST_SESSIONS_DRAIN_SPARE_POLLERS sets the spare worker's workflow and activity pollers (spare-pollers).
const workerSessionsDrainTestWorkflows = "20"

func testWorkerSessionsDrain(t *testing.T, env workerSessionsTestEnv) {
	workflows := os.Getenv("OMES_TEST_SESSIONS_DRAIN_WORKFLOWS")
	if workflows == "" {
		workflows = workerSessionsDrainTestWorkflows
	}
	options := map[string]string{workerSessionsDrainWorkflowsFlag: workflows}
	if pollers := os.Getenv("OMES_TEST_SESSIONS_DRAIN_SPARE_POLLERS"); pollers != "" {
		options[workerSessionsDrainSparePollersFlag] = pollers
	}
	maps.Copy(options, env.killOptions())
	c, run, result := runWorkerSessionsTest(t, env, "worker_sessions_drain", workerSessionsDrainExecutor{}, options)
	names := newWorkerSessionsDrainNames(run)
	queues := map[string]string{
		names.Killed: loggedInstanceKey(t, result, names.Killed),
		names.Spare:  loggedInstanceKey(t, result, names.Spare),
	}
	require.NotEqual(t, queues[names.Killed], queues[names.Spare])

	// The scenario checked each queued activity's move; here every workflow is checked end to end: bound to the killed
	// worker by its first workflow task, then to the spare one, which ran its only session activity, and completed.
	histories := make([][]*historypb.HistoryEvent, len(names.Workflows))
	require.NoError(t, forEachWorkflow(t.Context(), names.Workflows, func(ctx context.Context, i int, workflowID string) (err error) {
		histories[i], err = readWorkflowHistory(ctx, c, workflowID, "")
		return err
	}))
	for i, events := range histories {
		workflowID := names.Workflows[i]
		bound := slices.IndexFunc(events, func(e *historypb.HistoryEvent) bool {
			return e.GetWorkflowTaskCompletedEventAttributes() != nil
		})
		require.NotEqual(t, -1, bound, workflowID)
		require.Equal(t, names.Killed, eventIdentity(events[bound]), workflowID)
		require.Equal(t, []string{names.Spare}, sessionActivitiesStartedBy(events), workflowID)
		requireWorkerBindings(t, events, queues)
		require.Equal(t, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, events[len(events)-1].GetEventType(), workflowID)
	}
	require.Len(t, result.ObservedLogs.FilterMessageSnippet("through the drain at shutdown").All(), 1)
	require.Len(t, result.ObservedLogs.FilterMessageSnippet("stalls 0").All(), 1)
}
