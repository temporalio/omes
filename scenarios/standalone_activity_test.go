package scenarios

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/internal/workertest"
	"github.com/temporalio/omes/loadgen"
	enumspb "go.temporal.io/api/enums/v1"
	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

type standaloneActivityTestClient struct {
	client.Client
	service workflowservice.WorkflowServiceClient
	execute func(context.Context, client.StartActivityOptions, any, ...any) (client.ActivityHandle, error)
}

func (c *standaloneActivityTestClient) WorkflowService() workflowservice.WorkflowServiceClient {
	return c.service
}

func (c *standaloneActivityTestClient) ExecuteActivity(ctx context.Context, options client.StartActivityOptions, activity any, args ...any) (client.ActivityHandle, error) {
	return c.execute(ctx, options, activity, args...)
}

type standaloneActivityTestService struct {
	workflowservice.WorkflowServiceClient
	supported bool
	err       error
}

func (s *standaloneActivityTestService) DescribeNamespace(context.Context, *workflowservice.DescribeNamespaceRequest, ...grpc.CallOption) (*workflowservice.DescribeNamespaceResponse, error) {
	return &workflowservice.DescribeNamespaceResponse{NamespaceInfo: &namespacepb.NamespaceInfo{
		Capabilities: &namespacepb.NamespaceInfo_Capabilities{StandaloneActivities: s.supported},
	}}, s.err
}

type standaloneActivityTestHandle struct {
	client.ActivityHandle
	runID string
	get   func(context.Context) error
}

func (h *standaloneActivityTestHandle) GetRunID() string {
	return h.runID
}

func (h *standaloneActivityTestHandle) Get(ctx context.Context, _ any) error {
	return h.get(ctx)
}

func standaloneActivityTestInfo(options map[string]string) loadgen.ScenarioInfo {
	return loadgen.ScenarioInfo{
		ScenarioName:   "standalone_activity",
		RunID:          "saa-test",
		ExecutionID:    "execution",
		Namespace:      "default",
		Logger:         zap.NewNop().Sugar(),
		MetricsHandler: client.MetricsNopHandler,
		Options:        loadgen.MustResolveScenarioOptions("standalone_activity", options),
		Configuration:  loadgen.RunConfiguration{Iterations: 1},
	}
}

func TestStandaloneActivityConfigure(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		e := &standaloneActivityExecutor{}
		require.NoError(t, e.Configure(standaloneActivityTestInfo(nil)))
		require.Equal(t, standaloneActivityExecutor{inputBytes: 256, outputBytes: 256, timeout: 30 * time.Second}, *e)
	})
	for _, tc := range []struct{ option, value string }{
		{standaloneActivityInputPayloadFlag, "-1"},
		{standaloneActivityOutputPayloadFlag, "-1"},
		{standaloneActivityInputPayloadFlag, "2147483648"},
		{standaloneActivityOutputPayloadFlag, "2147483648"},
		{standaloneActivityTimeoutFlag, "0s"},
		{standaloneActivityTimeoutFlag, "-1s"},
	} {
		t.Run(tc.option+"="+tc.value, func(t *testing.T) {
			info := standaloneActivityTestInfo(map[string]string{tc.option: tc.value})
			err := (&standaloneActivityExecutor{}).Configure(info)
			require.ErrorContains(t, err, tc.option)
		})
	}
}

func TestStandaloneActivityRunRejectsInvalidConfigBeforeConnecting(t *testing.T) {
	info := standaloneActivityTestInfo(map[string]string{standaloneActivityInputPayloadFlag: "-1"})
	err := (&standaloneActivityExecutor{}).Run(t.Context(), info)
	require.ErrorContains(t, err, standaloneActivityInputPayloadFlag)
}

func TestStandaloneActivityRun(t *testing.T) {
	for _, sizes := range [][2]int{{1024, 4096}, {0, 4096}, {1024, 0}, {0, 0}} {
		t.Run(fmt.Sprintf("%d-in-%d-out", sizes[0], sizes[1]), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				info := standaloneActivityTestInfo(map[string]string{
					standaloneActivityInputPayloadFlag:  fmt.Sprint(sizes[0]),
					standaloneActivityOutputPayloadFlag: fmt.Sprint(sizes[1]),
					standaloneActivityTimeoutFlag:       "5s",
				})
				info.Configuration.Iterations = 3
				info.Configuration.MaxConcurrent = 2
				info.Configuration.MaxIterationsPerSecond = 5
				var callbacks atomic.Int64
				info.Configuration.OnCompletion = func(context.Context, *loadgen.Run) { callbacks.Add(1) }
				type call struct {
					options  client.StartActivityOptions
					activity any
					args     []any
					at       time.Time
				}
				var mu sync.Mutex
				var calls []call
				var active, maxActive, completed int
				info.Client = &standaloneActivityTestClient{
					service: &standaloneActivityTestService{supported: true},
					execute: func(_ context.Context, options client.StartActivityOptions, activity any, args ...any) (client.ActivityHandle, error) {
						mu.Lock()
						calls = append(calls, call{options, activity, args, time.Now()})
						active++
						maxActive = max(maxActive, active)
						mu.Unlock()
						return &standaloneActivityTestHandle{get: func(ctx context.Context) error {
							time.Sleep(time.Second)
							mu.Lock()
							active--
							completed++
							mu.Unlock()
							return ctx.Err()
						}}, nil
					},
				}
				require.NoError(t, loadgen.GetScenario("standalone_activity").ExecutorFn().Run(t.Context(), info))
				require.Len(t, calls, 3)
				require.Equal(t, 3, completed)
				require.EqualValues(t, 3, callbacks.Load())
				require.Equal(t, 2, maxActive)
				ids := make(map[string]bool)
				for i, call := range calls {
					require.Equal(t, "payload", call.activity)
					require.Len(t, call.args[0].([]byte), sizes[0])
					require.EqualValues(t, sizes[1], call.args[1])
					require.Equal(t, "omes-saa-test", call.options.TaskQueue)
					require.Equal(t, 5*time.Second, call.options.ScheduleToCloseTimeout)
					require.Equal(t, 5*time.Second, call.options.StartToCloseTimeout)
					require.EqualValues(t, 1, call.options.RetryPolicy.MaximumAttempts)
					require.Equal(t, fmt.Sprintf("standalone-activity-saa-test-execution-%d", i+1), call.options.ID)
					require.Equal(t, enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING, call.options.ActivityIDConflictPolicy)
					require.Equal(t, enumspb.ACTIVITY_ID_REUSE_POLICY_ALLOW_DUPLICATE, call.options.ActivityIDReusePolicy)
					require.False(t, ids[call.options.ID])
					ids[call.options.ID] = true
					if i > 0 {
						require.GreaterOrEqual(t, call.at.Sub(calls[i-1].at), 200*time.Millisecond)
					}
				}
			})
		})
	}
}

func TestStandaloneActivityFailures(t *testing.T) {
	failure := errors.New("test failure")
	for _, tc := range []struct {
		name                              string
		supported                         bool
		probeErr, startErr, completionErr error
		message                           string
		starts                            int
	}{
		{name: "unsupported", message: "does not report standalone activity support"},
		{name: "probe", supported: true, probeErr: failure, message: "check standalone activity support"},
		{name: "start", supported: true, startErr: failure, message: "start standalone activity", starts: 1},
		{name: "completion", supported: true, completionErr: failure, message: "complete standalone activity", starts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := standaloneActivityTestInfo(nil)
			var starts atomic.Int64
			var activityID string
			info.Client = &standaloneActivityTestClient{
				service: &standaloneActivityTestService{supported: tc.supported, err: tc.probeErr},
				execute: func(_ context.Context, options client.StartActivityOptions, _ any, _ ...any) (client.ActivityHandle, error) {
					starts.Add(1)
					activityID = options.ID
					return &standaloneActivityTestHandle{runID: "activity-run", get: func(context.Context) error { return tc.completionErr }}, tc.startErr
				},
			}
			err := (&standaloneActivityExecutor{}).Run(t.Context(), info)
			require.ErrorContains(t, err, tc.message)
			if tc.supported {
				require.ErrorIs(t, err, failure)
			}
			require.EqualValues(t, tc.starts, starts.Load())
			if tc.starts > 0 {
				require.ErrorContains(t, err, activityID)
			}
			if tc.completionErr != nil {
				require.ErrorContains(t, err, "activity-run")
			}
		})
	}
}

func TestStandaloneActivityCancellation(t *testing.T) {
	info := standaloneActivityTestInfo(nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	info.Client = &standaloneActivityTestClient{
		service: &standaloneActivityTestService{supported: true},
		execute: func(context.Context, client.StartActivityOptions, any, ...any) (client.ActivityHandle, error) {
			return &standaloneActivityTestHandle{get: func(ctx context.Context) error {
				cancel()
				<-ctx.Done()
				return ctx.Err()
			}}, nil
		},
	}
	require.ErrorIs(t, (&standaloneActivityExecutor{}).Run(ctx, info), context.Canceled)
}

func TestStandaloneActivityIntegration(t *testing.T) {
	server := workertest.StartDevServer(t, workertest.WithDynamicConfig(map[string]any{
		"activity.enableStandalone": true,
	}))
	env := workertest.SetupTestEnvironment(t, workertest.WithDevServer(server))
	info := standaloneActivityTestInfo(map[string]string{
		standaloneActivityInputPayloadFlag:  "1024",
		standaloneActivityOutputPayloadFlag: "4096",
	})
	info.Configuration.Iterations = 3
	info.Configuration.MaxConcurrent = 2
	info.Configuration.MaxIterationsPerSecond = 10
	var completed atomic.Int64
	info.Configuration.OnCompletion = func(context.Context, *loadgen.Run) { completed.Add(1) }
	_, err := env.RunExecutorTest(t, &standaloneActivityExecutor{}, info, clioptions.LangGo)
	require.NoError(t, err)
	require.EqualValues(t, 3, completed.Load())
	count, err := env.TemporalClient().CountWorkflow(t.Context(), &workflowservice.CountWorkflowExecutionsRequest{Namespace: env.Namespace()})
	require.NoError(t, err)
	require.Zero(t, count.Count, "standalone activity load must not create workflows")
}

func TestStandaloneActivityIterationRetry(t *testing.T) {
	for _, failure := range []string{"start", "get"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				info := standaloneActivityTestInfo(nil)
				info.Configuration.Iterations = 2
				info.Configuration.MaxConcurrent = 1
				info.Configuration.MaxIterationAttempts = 2
				var calls []client.StartActivityOptions
				info.Client = &standaloneActivityTestClient{
					service: &standaloneActivityTestService{supported: true},
					execute: func(_ context.Context, options client.StartActivityOptions, _ any, _ ...any) (client.ActivityHandle, error) {
						calls = append(calls, options)
						first := len(calls) == 1
						if first && failure == "start" {
							return nil, serviceerror.NewUnavailable("start response lost")
						}
						return &standaloneActivityTestHandle{get: func(context.Context) error {
							if first && failure == "get" {
								return serviceerror.NewUnavailable("result fetch failed")
							}
							return nil
						}}, nil
					},
				}
				require.NoError(t, (&standaloneActivityExecutor{}).Run(t.Context(), info))
				require.Len(t, calls, 3)
				require.Equal(t, calls[0].ID, calls[1].ID)
				require.NotEqual(t, calls[1].ID, calls[2].ID)
				for _, call := range calls {
					require.Equal(t, enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING, call.ActivityIDConflictPolicy)
					require.Equal(t, enumspb.ACTIVITY_ID_REUSE_POLICY_ALLOW_DUPLICATE, call.ActivityIDReusePolicy)
				}
			})
		})
	}
}

func TestStandaloneActivityRetryIntegration(t *testing.T) {
	server := workertest.StartDevServer(t, workertest.WithDynamicConfig(map[string]any{
		"activity.enableStandalone": true,
	}))
	env := workertest.SetupTestEnvironment(t, workertest.WithDevServer(server))
	for _, failure := range []string{"start", "get", "closed"} {
		t.Run(failure, func(t *testing.T) {
			info := standaloneActivityTestInfo(nil)
			info.RunID += "-retry-" + failure
			info.Client = env.TemporalClient()
			info.Configuration.MaxConcurrent = 1
			info.Configuration.MaxIterationAttempts = 2
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			entered := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var executions atomic.Int64
			w := worker.New(info.Client, loadgen.TaskQueueForRun(info.RunID), worker.Options{})
			w.RegisterActivityWithOptions(func(ctx context.Context, _ []byte, outputSize int32) ([]byte, error) {
				if executions.Add(1) == 1 {
					close(entered)
				}
				select {
				case <-release:
					return make([]byte, outputSize), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}, activity.RegisterOptions{Name: "payload"})
			require.NoError(t, w.Start())
			t.Cleanup(func() { unblock(); w.Stop() })
			underlying := info.Client
			var runIDs []string
			info.Client = &standaloneActivityTestClient{
				Client: underlying, service: underlying.WorkflowService(),
				execute: func(ctx context.Context, options client.StartActivityOptions, activity any, args ...any) (client.ActivityHandle, error) {
					handle, err := underlying.ExecuteActivity(ctx, options, activity, args...)
					if err != nil {
						return nil, err
					}
					runIDs = append(runIDs, handle.GetRunID())
					if len(runIDs) == 1 {
						select {
						case <-entered:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						if failure == "start" {
							return nil, serviceerror.NewUnavailable("start response lost")
						}
						if failure == "closed" {
							unblock()
							if err := handle.Get(ctx, nil); err != nil {
								return nil, err
							}
						}
						return &standaloneActivityTestHandle{
							ActivityHandle: handle, runID: handle.GetRunID(),
							get: func(context.Context) error { return serviceerror.NewUnavailable("result fetch failed") },
						}, nil
					}
					unblock()
					return handle, nil
				},
			}
			require.NoError(t, (&standaloneActivityExecutor{}).Run(ctx, info))
			require.Len(t, runIDs, 2)
			require.NotEmpty(t, runIDs[0])
			if failure == "closed" {
				require.NotEqual(t, runIDs[0], runIDs[1])
				require.EqualValues(t, 2, executions.Load())
			} else {
				require.Equal(t, runIDs[0], runIDs[1])
				require.EqualValues(t, 1, executions.Load())
			}
		})
	}
}
