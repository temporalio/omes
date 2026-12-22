package scenarios

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/internal/workertest"
	historypb "go.temporal.io/api/history/v1"
)

func TestWorkerSessionsMulti(t *testing.T) {
	c, run, result := runWorkerSessionsTest(t, "worker_sessions_multi", workerSessionsMultiExecutor{}, map[string]any{
		"frontend.enableMultiSessionWorkers":  true,
		"system.enableActivityEagerExecution": false,
		"activity.enableStandalone":           true,
	}, nil)
	names := newWorkerSessionsMultiNames(run)

	secondRun := workflowHistory(t, c, names.Workflow, "")
	firstRun := workflowHistory(t, c, names.Workflow,
		secondRun[0].GetWorkflowExecutionStartedEventAttributes().GetContinuedExecutionRunId())

	// The worker that completed the first workflow task is A; the scenario killed it.
	first, err := firstWorkflowTaskCompletedBy(t.Context(), c, names.Workflow,
		secondRun[0].GetWorkflowExecutionStartedEventAttributes().GetContinuedExecutionRunId())
	require.NoError(t, err)
	require.Contains(t, names.Workers, first)
	second := names.otherWorker(first)
	// The SDK names a multi-session worker's worker queue after its instance key, which the scenario logs.
	firstQueue := loggedInstanceKey(t, result, first)
	secondQueue := loggedInstanceKey(t, result, second)
	require.NotEqual(t, firstQueue, secondQueue)

	// First run: the first worker binds the workflow and keeps it for session activities while the second worker
	// polls; after the first worker dies the second worker binds it and runs session activities, then the run
	// continues as new.
	require.NoError(t, workertest.PartialHistoryMatcher(fmt.Sprintf(`
		WorkflowExecutionStarted
		WorkflowTaskScheduled
		WorkflowTaskStarted   {"identity":%[1]q,"sessionInfo":{"workerQueue":%[3]q}}  # binding
		...
		ActivityTaskScheduled {"sessionOptions":{"workflowSession":{}}}
		ActivityTaskStarted   {"identity":%[1]q}  # stays on the live worker while the second one polls
		ActivityTaskCompleted
		...
		WorkflowTaskStarted   {"identity":%[2]q}  # moved after the first worker died
		...
		ActivityTaskScheduled {"sessionOptions":{"workflowSession":{}}}
		ActivityTaskStarted   {"identity":%[2]q}
		ActivityTaskCompleted
		...
		WorkflowExecutionContinuedAsNew`, first, second, firstQueue)).Match(t, firstRun))
	requireNoEventFrom(t, firstRun, first, second)
	// The workflow task after the first worker's last session activity is still the first worker's, so the move
	// happened only after it died: the next workflow task after its last event is the second worker's.
	lastActivityOnFirst, lastEventFromFirst := lastEventsFrom(firstRun, first)
	requireWorkflowTaskAfter(t, firstRun, lastActivityOnFirst, first, firstQueue)
	requireWorkflowTaskAfter(t, firstRun, lastEventFromFirst, second, secondQueue)
	// Placement: every session activity ran on the worker the workflow was bound to, never on the other one.
	require.Equal(t, append(
		slices.Repeat([]string{first}, workerSessionsMultiActivities),
		slices.Repeat([]string{second}, workerSessionsMultiActivities)...,
	), sessionActivitiesStartedBy(firstRun))

	// Second run: it starts bound to the second worker and stays there.
	require.NoError(t, workertest.PartialHistoryMatcher(fmt.Sprintf(`
		WorkflowExecutionStarted {"inheritedSessionInfo":{"workerQueue":%[2]q}}
		WorkflowTaskScheduled
		WorkflowTaskStarted      {"identity":%[1]q}
		...
		ActivityTaskScheduled    {"sessionOptions":{"workflowSession":{}}}
		ActivityTaskStarted      {"identity":%[1]q}
		...
		WorkflowExecutionCompleted`, second, secondQueue)).Match(t, secondRun))
	require.False(t, secondRun[0].GetWorkflowExecutionStartedEventAttributes().GetInheritedSessionInfo().GetExclusiveWorker())

	queues := map[string]string{first: firstQueue, second: secondQueue}
	for _, events := range [][]*historypb.HistoryEvent{firstRun, secondRun} {
		for _, event := range events {
			if identity := eventIdentity(event); identity != "" {
				require.Containsf(t, queues, identity, "event %d came from an unknown worker", event.GetEventId())
			}
		}
		requireWorkerBindings(t, events, queues)
	}
}

// requireWorkerBindings checks that every workflow task binds the workflow to the worker queue of the worker that
// started it, without exclusivity.
func requireWorkerBindings(t *testing.T, events []*historypb.HistoryEvent, queues map[string]string) {
	t.Helper()
	for _, event := range events {
		if started := event.GetWorkflowTaskStartedEventAttributes(); started != nil {
			require.Equalf(t, queues[started.GetIdentity()], started.GetSessionInfo().GetWorkerQueue(),
				"worker queue of the workflow task started at event %d", event.GetEventId())
			require.Falsef(t, started.GetSessionInfo().GetExclusiveWorker(),
				"exclusive binding at event %d", event.GetEventId())
		}
	}
}

// requireWorkflowTaskAfter checks that the first workflow task started after events[after] was started and completed
// by identity, and bound the workflow to its worker queue.
func requireWorkflowTaskAfter(t *testing.T, events []*historypb.HistoryEvent, after int, identity, workerQueue string) {
	t.Helper()
	for _, event := range events[after+1:] {
		started := event.GetWorkflowTaskStartedEventAttributes()
		if started == nil {
			continue
		}
		require.Equalf(t, identity, started.GetIdentity(), "identity of the workflow task started at event %d", event.GetEventId())
		require.Equalf(t, workerQueue, started.GetSessionInfo().GetWorkerQueue(),
			"worker queue of the workflow task started at event %d", event.GetEventId())
		completed := slices.IndexFunc(events, func(e *historypb.HistoryEvent) bool {
			return e.GetWorkflowTaskCompletedEventAttributes().GetStartedEventId() == event.GetEventId()
		})
		require.NotEqualf(t, -1, completed, "the workflow task started at event %d was not completed", event.GetEventId())
		require.Equalf(t, identity, events[completed].GetWorkflowTaskCompletedEventAttributes().GetIdentity(),
			"identity that completed the workflow task started at event %d", event.GetEventId())
		return
	}
	require.Failf(t, "no workflow task", "no workflow task started after event %d", events[after].GetEventId())
}

// sessionActivitiesStartedBy lists the workers that started the run's session activities, in the order they were
// scheduled.
func sessionActivitiesStartedBy(events []*historypb.HistoryEvent) []string {
	startedBy := activityStartedBy(events)
	var identities []string
	for _, event := range events {
		if event.GetActivityTaskScheduledEventAttributes().GetSessionOptions() != nil {
			identities = append(identities, startedBy[event.GetEventId()])
		}
	}
	return identities
}

// lastEventsFrom returns the indexes of the last activity identity completed and of its last event.
func lastEventsFrom(events []*historypb.HistoryEvent, identity string) (lastActivity, lastEvent int) {
	for i, event := range events {
		if eventIdentity(event) == identity {
			lastEvent = i
			if event.GetActivityTaskCompletedEventAttributes() != nil {
				lastActivity = i
			}
		}
	}
	return lastActivity, lastEvent
}

func loggedInstanceKey(t *testing.T, result workertest.TestResult, identity string) string {
	t.Helper()
	snippet := fmt.Sprintf("Multi-session worker %s has instance key ", identity)
	logs := result.ObservedLogs.FilterMessageSnippet(snippet).All()
	require.Len(t, logs, 1)
	return strings.TrimPrefix(logs[0].Message, snippet)
}
