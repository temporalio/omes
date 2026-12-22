package scenarios

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/internal/workertest"
	"github.com/temporalio/omes/loadgen"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.uber.org/zap/zaptest"
)

// workerSessionsServerRef is the first server commit with worker sessions (temporalio/temporal#13381).
const workerSessionsServerRef = "de1c9e1338b5abe12e65abf7491d9ef64d79bb02"

// TestWorkerSessions needs a Python SDK with worker session support (temporalio/sdk-python#2190):
// set OMES_TEST_PYTHON_SDK to its checkout or version.
func TestWorkerSessions(t *testing.T) {
	sdkVersion := os.Getenv("OMES_TEST_PYTHON_SDK")
	if sdkVersion == "" {
		t.Skip("OMES_TEST_PYTHON_SDK is not set")
	}
	server := workertest.StartDevServer(t,
		workertest.WithServerRef(workerSessionsServerRef),
		workertest.WithDynamicConfig(map[string]any{
			"frontend.enableSingleSessionWorkers": true,
			"system.enableActivityEagerExecution": false,
		}),
	)
	env := workertest.SetupTestEnvironment(t,
		workertest.WithDevServer(server),
		workertest.WithExecutorTimeout(10*time.Minute))

	repoDir, err := filepath.Abs("..")
	require.NoError(t, err)
	info := loadgen.ScenarioInfo{
		ScenarioName: "worker_sessions",
		RunID:        fmt.Sprintf("worker-sessions-%d", time.Now().UnixNano()),
		ExecutionID:  "exec",
		// NewRun needs a logger; RunExecutorTest replaces it for the run.
		Logger:        zaptest.NewLogger(t).Sugar(),
		RootPath:      repoDir,
		Configuration: loadgen.RunConfiguration{Iterations: 1},
		Options: loadgen.MustResolveScenarioOptions("worker_sessions", map[string]string{
			PythonSDKVersionFlag: sdkVersion,
		}),
	}
	require.NoError(t, info.ClientOptions.FlagSet().Set("server-address", env.DevServerAddress()))
	require.NoError(t, info.ClientOptions.FlagSet().Set("namespace", env.Namespace()))
	_, err = env.RunExecutorTest(t, workerSessionsExecutor{}, info, clioptions.LangPython, workertest.WithoutWorker())
	require.NoError(t, err)

	names := newWorkerSessionNames(info.NewRun(1))
	c := env.TemporalClient()

	secondRun := workflowHistory(t, c, names.Bound, "")
	firstRun := workflowHistory(t, c, names.Bound,
		secondRun[0].GetWorkflowExecutionStartedEventAttributes().GetContinuedExecutionRunId())

	// First run: the first process acquires the workflow and runs a session activity, the second process keeps
	// the same binding after the restart, then the run continues as new.
	require.NoError(t, workertest.PartialHistoryMatcher(fmt.Sprintf(`
		WorkflowExecutionStarted
		WorkflowTaskScheduled
		WorkflowTaskStarted   {"identity":%[1]q,"sessionInfo":{"exclusiveWorker":true,"workerQueue":%[3]q}}  # acquisition
		...
		ActivityTaskScheduled {"sessionOptions":{"workflowSession":{}}}
		ActivityTaskStarted   {"identity":%[1]q}
		ActivityTaskCompleted
		...
		WorkflowTaskStarted   {"identity":%[2]q,"sessionInfo":{"exclusiveWorker":true,"workerQueue":%[3]q}}  # same binding after restart
		...
		ActivityTaskScheduled {"sessionOptions":{"workflowSession":{}}}
		ActivityTaskStarted   {"identity":%[2]q}
		ActivityTaskCompleted
		...
		WorkflowExecutionContinuedAsNew`, names.FirstProcess, names.SecondProcess, names.StableIdentity)).Match(t, firstRun))
	requireNoEventFrom(t, firstRun, names.FirstProcess, names.SecondProcess)
	// Kept, not lost and re-acquired: the first workflow task the second process ran was already on the worker queue.
	requireFirstWorkflowTaskOn(t, firstRun, names.SecondProcess, names.StableIdentity)

	// Second run: it starts bound to the same worker queue and stays on the second process.
	require.NoError(t, workertest.PartialHistoryMatcher(fmt.Sprintf(`
		WorkflowExecutionStarted {"inheritedSessionInfo":{"exclusiveWorker":true,"workerQueue":%[2]q}}
		WorkflowTaskScheduled
		WorkflowTaskStarted      {"identity":%[1]q,"sessionInfo":{"exclusiveWorker":true,"workerQueue":%[2]q}}
		...
		ActivityTaskScheduled    {"sessionOptions":{"workflowSession":{}}}
		ActivityTaskStarted      {"identity":%[1]q}
		...
		WorkflowExecutionCompleted`, names.SecondProcess, names.StableIdentity)).Match(t, secondRun))

	// Placement: the plain worker polled the normal task queue, yet every session activity ran on the single-session
	// worker, and every activity outside the session ran on the plain worker.
	for _, events := range [][]*historypb.HistoryEvent{firstRun, secondRun} {
		startedBy := activityStartedBy(events)
		for _, event := range events {
			scheduled := event.GetActivityTaskScheduledEventAttributes()
			if scheduled == nil {
				continue
			}
			if scheduled.GetSessionOptions() != nil {
				require.Containsf(t, []string{names.FirstProcess, names.SecondProcess}, startedBy[event.GetEventId()],
					"session activity scheduled at event %d", event.GetEventId())
			} else {
				// With eager execution off, the activity waits on the normal queue, which only the plain worker polls:
				// a single-session worker polls activities only on its own queue. If eager execution were on, the
				// single-session worker would start it eagerly.
				require.Equalf(t, names.Plain, startedBy[event.GetEventId()],
					"activity outside the session scheduled at event %d", event.GetEventId())
			}
		}
	}

	// Isolation: the other workflow was started while the worker held the bound one, and no process ever
	// started its workflow task, before or after the restart.
	require.NoError(t, workertest.FullHistoryMatcher(`
		WorkflowExecutionStarted
		WorkflowTaskScheduled
		WorkflowExecutionTerminated`).Match(t, workflowHistory(t, c, names.Other, "")))
}

func workflowHistory(t *testing.T, c client.Client, workflowID, runID string) []*historypb.HistoryEvent {
	var events []*historypb.HistoryEvent
	iter := c.GetWorkflowHistory(t.Context(), workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		event, err := iter.Next()
		require.NoError(t, err)
		events = append(events, event)
	}
	return events
}

// requireNoEventFrom checks that no task went to the wrong process: nothing from the second process before the
// restart, and nothing from the first process after it.
func requireNoEventFrom(t *testing.T, events []*historypb.HistoryEvent, before, after string) {
	t.Helper()
	restarted := false
	for _, event := range events {
		identity := eventIdentity(event)
		if identity == after {
			restarted = true
		}
		if restarted {
			require.NotEqualf(t, before, identity, "event %d came from %s after the restart", event.GetEventId(), before)
		}
	}
	require.True(t, restarted, "no event came from %s", after)
}

// requireFirstWorkflowTaskOn checks the task queue of the first workflow task that identity started.
func requireFirstWorkflowTaskOn(t *testing.T, events []*historypb.HistoryEvent, identity, taskQueue string) {
	t.Helper()
	for _, event := range events {
		if started := event.GetWorkflowTaskStartedEventAttributes(); started.GetIdentity() == identity {
			// Event IDs of a full history start at 1 and have no gaps.
			scheduled := events[started.GetScheduledEventId()-1].GetWorkflowTaskScheduledEventAttributes()
			require.Equalf(t, taskQueue, scheduled.GetTaskQueue().GetName(),
				"queue of the workflow task %s started at event %d", identity, event.GetEventId())
			return
		}
	}
	require.Failf(t, "no workflow task", "%s started no workflow task", identity)
}

// activityStartedBy maps the ActivityTaskScheduled event of each started activity to the identity that started it.
func activityStartedBy(events []*historypb.HistoryEvent) map[int64]string {
	startedBy := make(map[int64]string)
	for _, event := range events {
		if started := event.GetActivityTaskStartedEventAttributes(); started != nil {
			startedBy[started.GetScheduledEventId()] = started.GetIdentity()
		}
	}
	return startedBy
}

func eventIdentity(event *historypb.HistoryEvent) string {
	switch {
	case event.GetWorkflowTaskStartedEventAttributes() != nil:
		return event.GetWorkflowTaskStartedEventAttributes().GetIdentity()
	case event.GetWorkflowTaskCompletedEventAttributes() != nil:
		return event.GetWorkflowTaskCompletedEventAttributes().GetIdentity()
	case event.GetActivityTaskStartedEventAttributes() != nil:
		return event.GetActivityTaskStartedEventAttributes().GetIdentity()
	case event.GetActivityTaskCompletedEventAttributes() != nil:
		return event.GetActivityTaskCompletedEventAttributes().GetIdentity()
	}
	return ""
}
