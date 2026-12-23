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
	"github.com/temporalio/omes/devserver"
	"github.com/temporalio/omes/internal/workerctl"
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

// workerSessionsDynamicConfig is the dynamic config the worker session scenarios need between them.
var workerSessionsDynamicConfig = map[string]any{
	"frontend.enableSingleSessionWorkers": true,
	"frontend.enableMultiSessionWorkers":  true,
	"system.enableActivityEagerExecution": false,
	"activity.enableStandalone":           true,
}

const (
	// workerSessionsRegistryTTL is the dev server's worker registry TTL: a workflow on a killed worker moves within
	// it plus an eviction interval, instead of the default 5m plus 1m. It is 20 heartbeat intervals, so the registry
	// never evicts a live worker.
	workerSessionsRegistryTTL              = 20 * workerSessionsHeartbeatInterval
	workerSessionsRegistryEvictionInterval = 2 * time.Second
)

// workerSessionsTestEnv is the server and the Python worker build that the worker session tests share.
type workerSessionsTestEnv struct {
	// server is the dev server, or nil when the tests run against the existing server at serverAddress; see
	// useExistingServer.
	server        *devserver.Server
	serverAddress string
	// dirName is the Python worker's directory in workers/python.
	dirName string
}

// TestWorkerSessions runs the worker session scenarios against one server, with one Python worker build. It needs a
// Python SDK with worker session support (temporalio/sdk-python#2190): set OMES_TEST_PYTHON_SDK to its checkout or
// version. It starts a dev server with workerSessionsDynamicConfig, unless OMES_TEST_SERVER_ADDRESS is set; see
// useExistingServer. Run it with go test -timeout 30m: against an existing server, a step after a kill alone can take
// up to the server's default worker registry TTL (5m) plus workerSessionsMoveMargin, beyond the go test default of 10m.
func TestWorkerSessions(t *testing.T) {
	sdkVersion := os.Getenv("OMES_TEST_PYTHON_SDK")
	if sdkVersion == "" {
		t.Skip("OMES_TEST_PYTHON_SDK is not set")
	}
	var env workerSessionsTestEnv
	if env.serverAddress = os.Getenv("OMES_TEST_SERVER_ADDRESS"); env.serverAddress != "" {
		t.Logf("Not starting a dev server: %s must run %s or later with this dynamic config: %v, and the namespace "+
			"must have the Keyword search attribute %s", env.serverAddress, workerSessionsServerRef, workerSessionsDynamicConfig,
			loadgen.OmesExecutionIDSearchAttribute)
	} else {
		dynamicConfig := map[string]any{
			"matching.workerRegistryEntryTTL":         workerSessionsRegistryTTL.String(),
			"matching.workerRegistryEvictionInterval": workerSessionsRegistryEvictionInterval.String(),
		}
		maps.Copy(dynamicConfig, workerSessionsDynamicConfig)
		env.server = workertest.StartDevServer(t,
			workertest.WithServerRef(workerSessionsServerRef),
			workertest.WithDynamicConfig(dynamicConfig),
		)
		// Registered once: the versioning modes run in parallel, and concurrent AddSearchAttributes calls on one
		// namespace race on a SQL server.
		c, err := client.Dial(client.Options{HostPort: env.server.FrontendHostPort()})
		require.NoError(t, err)
		defer c.Close()
		info := loadgen.ScenarioInfo{Client: c, Namespace: client.DefaultNamespace}
		require.NoError(t, info.RegisterDefaultSearchAttributes(t.Context()))
	}
	repoDir, err := filepath.Abs("..")
	require.NoError(t, err)
	baseDir := workerctl.BaseDir(repoDir, clioptions.LangPython)
	env.dirName, err = buildPythonWorker(t.Context(), zaptest.NewLogger(t).Sugar(), baseDir, sdkVersion)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(filepath.Join(baseDir, env.dirName))) })

	t.Run("single", func(t *testing.T) { testWorkerSessionsSingle(t, env) })
	t.Run("multi", func(t *testing.T) { testWorkerSessionsMulti(t, env) })
	t.Run("versioning", func(t *testing.T) { testWorkerSessionsVersioning(t, env) })
}

// killOptions are the scenario options of a scenario that kills a worker: on the dev server, its worker registry TTL.
// An existing server's TTL is the scenario's default, the server default.
func (env workerSessionsTestEnv) killOptions() map[string]string {
	if env.server == nil {
		return nil
	}
	return map[string]string{workerSessionsRegistryTTLFlag: workerSessionsRegistryTTL.String()}
}

func testWorkerSessionsSingle(t *testing.T, env workerSessionsTestEnv) {
	c, run, _ := runWorkerSessionsTest(t, env, "worker_sessions", workerSessionsExecutor{}, nil)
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

// runWorkerSessionsTest runs the scenario's single iteration with these options on the shared server and worker build,
// and returns a client, the iteration's run and the scenario's logs.
func runWorkerSessionsTest(
	t *testing.T,
	env workerSessionsTestEnv,
	scenarioName string,
	executor loadgen.Executor,
	scenarioOptions map[string]string,
) (client.Client, *loadgen.Run, workertest.TestResult) {
	options := map[string]string{PythonWorkerDirNameFlag: env.dirName}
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
	}

	// A step after a kill can take workerSessionsMoveTimeout, on top of every other step.
	envOptions := []workertest.TestEnvOption{workertest.WithExecutorTimeout(15 * time.Minute)}
	// TestWorkerSessions registered the search attributes on the dev server. A Cloud namespace rejects
	// AddSearchAttributes from its own clients; its owner adds them instead.
	info.Configuration.DoNotRegisterSearchAttributes = true
	if env.server == nil {
		useExistingServer(t, &info.ClientOptions, env.serverAddress)
		envOptions = append(envOptions, workertest.WithServer(&info.ClientOptions))
	} else {
		require.NoError(t, info.ClientOptions.FlagSet().Set("server-address", env.server.FrontendHostPort()))
		envOptions = append(envOptions, workertest.WithDevServer(env.server))
	}
	info.Options = loadgen.MustResolveScenarioOptions(scenarioName, options)
	testEnv := workertest.SetupTestEnvironment(t, envOptions...)
	info.Namespace = testEnv.Namespace()
	require.NoError(t, info.ClientOptions.FlagSet().Set("namespace", testEnv.Namespace()))
	result, err := testEnv.RunExecutorTest(t, executor, info, clioptions.LangPython, workertest.WithoutWorker())
	require.NoError(t, err)
	return testEnv.TemporalClient(), info.NewRun(1), result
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
