package scenarios

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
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

// workerSessionsServerRef is temporalio/temporal main with #13637 (activities outside the session of a single-session
// bound workflow go to another queue), #13476 (multi-session queries on worker death) and #13544 (versioning for
// multi-session workers).
const workerSessionsServerRef = "c10d4207d3483a28ed070d5edf2a0ea9e46d938c"

func TestWorkerSessions(t *testing.T) {
	c, run, _ := runWorkerSessionsTest(t, "worker_sessions", workerSessionsExecutor{}, map[string]any{
		"frontend.enableSingleSessionWorkers": true,
		"system.enableActivityEagerExecution": false,
	}, nil)
	names := newWorkerSessionNames(run)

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

	// Placement: every session activity ran on the single-session worker, and every activity outside the session ran on
	// the plain worker.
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
				// The activity waits on the plain task queue, which only the plain worker polls.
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

// runWorkerSessionsTest runs the scenario's single iteration with these options against a dev server with worker
// sessions and this dynamic config, and returns a client, the iteration's run and the scenario's logs. It needs a Python
// SDK with worker session support (temporalio/sdk-python#2190): set OMES_TEST_PYTHON_SDK to its checkout or version.
// With OMES_TEST_SERVER_ADDRESS set, it runs against that server instead, which must already have this dynamic config;
// see useExistingServer. Run these tests with go test -timeout 30m: a step after a kill alone can take
// workerSessionsMoveTimeout, beyond the go test default of 10m.
func runWorkerSessionsTest(
	t *testing.T,
	scenarioName string,
	executor loadgen.Executor,
	dynamicConfig map[string]any,
	scenarioOptions map[string]string,
) (client.Client, *loadgen.Run, workertest.TestResult) {
	sdkVersion := os.Getenv("OMES_TEST_PYTHON_SDK")
	if sdkVersion == "" {
		t.Skip("OMES_TEST_PYTHON_SDK is not set")
	}
	options := map[string]string{PythonSDKVersionFlag: sdkVersion}
	maps.Copy(options, scenarioOptions)
	repoDir, err := filepath.Abs("..")
	require.NoError(t, err)
	info := loadgen.ScenarioInfo{
		ScenarioName: scenarioName,
		RunID:        fmt.Sprintf("%s-%d", strings.ReplaceAll(scenarioName, "_", "-"), time.Now().UnixNano()),
		ExecutionID:  "exec",
		// NewRun needs a logger; RunExecutorTest replaces it for the run.
		Logger:        zaptest.NewLogger(t).Sugar(),
		RootPath:      repoDir,
		Configuration: loadgen.RunConfiguration{Iterations: 1},
		Options:       loadgen.MustResolveScenarioOptions(scenarioName, options),
	}

	// A step after a kill can take workerSessionsMoveTimeout, on top of the worker build and every other step.
	envOptions := []workertest.TestEnvOption{workertest.WithExecutorTimeout(15 * time.Minute)}
	if address := os.Getenv("OMES_TEST_SERVER_ADDRESS"); address != "" {
		useExistingServer(t, &info.ClientOptions, address)
		// A Cloud namespace rejects AddSearchAttributes from its own clients; its owner adds them instead.
		info.Configuration.DoNotRegisterSearchAttributes = true
		t.Logf("Not starting a dev server: %s must run %s or later with this dynamic config: %v, and the "+
			"namespace must have the Keyword search attribute %s", address, workerSessionsServerRef, dynamicConfig,
			loadgen.OmesExecutionIDSearchAttribute)
		envOptions = append(envOptions, workertest.WithServer(&info.ClientOptions))
	} else {
		server := workertest.StartDevServer(t,
			workertest.WithServerRef(workerSessionsServerRef),
			workertest.WithDynamicConfig(dynamicConfig),
		)
		require.NoError(t, info.ClientOptions.FlagSet().Set("server-address", server.FrontendHostPort()))
		envOptions = append(envOptions, workertest.WithDevServer(server))
	}
	env := workertest.SetupTestEnvironment(t, envOptions...)
	info.Namespace = env.Namespace()
	require.NoError(t, info.ClientOptions.FlagSet().Set("namespace", env.Namespace()))
	result, err := env.RunExecutorTest(t, executor, info, clioptions.LangPython, workertest.WithoutWorker())
	require.NoError(t, err)
	return env.TemporalClient(), info.NewRun(1), result
}

// useExistingServer points options, which the scenario's workers and the test's client share, at address and the
// namespace in OMES_TEST_NAMESPACE. It authenticates with the client certificate in OMES_TEST_TLS_CERT_PATH and
// OMES_TEST_TLS_KEY_PATH, or with the API key in OMES_TEST_API_KEY.
func useExistingServer(t *testing.T, options *clioptions.ClientOptions, address string) {
	namespace := os.Getenv("OMES_TEST_NAMESPACE")
	require.NotEmpty(t, namespace, "OMES_TEST_NAMESPACE must be set with OMES_TEST_SERVER_ADDRESS")
	flags := map[string]string{
		"server-address": address,
		"namespace":      namespace,
		"tls-cert-path":  os.Getenv("OMES_TEST_TLS_CERT_PATH"),
		"tls-key-path":   os.Getenv("OMES_TEST_TLS_KEY_PATH"),
	}
	if apiKey := os.Getenv("OMES_TEST_API_KEY"); apiKey != "" {
		flags["auth-header"] = "Bearer " + apiKey
		// API keys need TLS, which the client certificate otherwise turns on.
		flags["tls"] = "true"
	}
	for name, value := range flags {
		if value != "" {
			require.NoError(t, options.FlagSet().Set(name, value))
		}
	}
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
