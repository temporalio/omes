package scenarios

import (
	"context"
	"errors"
	"fmt"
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
	"go.temporal.io/sdk/client"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

type standaloneActivityTestClient struct {
	client.Client
	service   workflowservice.WorkflowServiceClient
	execute   func(context.Context, client.StartActivityOptions, any, ...any) (client.ActivityHandle, error)
	getHandle func(client.GetActivityHandleOptions) client.ActivityHandle
}

func (c *standaloneActivityTestClient) WorkflowService() workflowservice.WorkflowServiceClient {
	return c.service
}

func (c *standaloneActivityTestClient) ExecuteActivity(ctx context.Context, options client.StartActivityOptions, activity any, args ...any) (client.ActivityHandle, error) {
	return c.execute(ctx, options, activity, args...)
}

func (c *standaloneActivityTestClient) GetActivityHandle(options client.GetActivityHandleOptions) client.ActivityHandle {
	return c.getHandle(options)
}

type standaloneActivityTestService struct {
	workflowservice.WorkflowServiceClient
	supported bool
}

func (s *standaloneActivityTestService) DescribeNamespace(context.Context, *workflowservice.DescribeNamespaceRequest, ...grpc.CallOption) (*workflowservice.DescribeNamespaceResponse, error) {
	return &workflowservice.DescribeNamespaceResponse{NamespaceInfo: &namespacepb.NamespaceInfo{
		Capabilities: &namespacepb.NamespaceInfo_Capabilities{StandaloneActivities: s.supported},
	}}, nil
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

func TestStandaloneActivityConfigureDuration(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		e := &standaloneActivityExecutor{}
		require.NoError(t, e.Configure(standaloneActivityTestInfo(map[string]string{
			standaloneActivityEagerStartFlag:  "true",
			standaloneActivityTimeoutFlag:     "3m",
			standaloneActivityMinDurationFlag: "1s",
			standaloneActivityMaxDurationFlag: "1m",
		})))
		require.Equal(t, time.Second, e.minDuration)
		require.Equal(t, time.Minute, e.maxDuration)
	})
	for name, tc := range map[string]struct {
		options map[string]string
		err     string
	}{
		"negative min": {
			options: map[string]string{standaloneActivityMinDurationFlag: "-1s"},
			err:     standaloneActivityMinDurationFlag,
		},
		"max below min": {
			options: map[string]string{
				standaloneActivityEagerStartFlag:  "true",
				standaloneActivityMinDurationFlag: "10s",
				standaloneActivityMaxDurationFlag: "5s",
			},
			err: "must be at least",
		},
		"eager unset": {
			options: map[string]string{standaloneActivityMaxDurationFlag: "10s"},
			err:     "requires eager-start=true",
		},
		"eager false": {
			options: map[string]string{
				standaloneActivityEagerStartFlag:  "false",
				standaloneActivityMaxDurationFlag: "10s",
			},
			err: "requires eager-start=true",
		},
		"max not below timeout": {
			options: map[string]string{
				standaloneActivityEagerStartFlag:  "true",
				standaloneActivityMaxDurationFlag: "30s",
			},
			err: "must be shorter than",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&standaloneActivityExecutor{}).Configure(standaloneActivityTestInfo(tc.options))
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestStandaloneActivityRun(t *testing.T) {
	for _, sizes := range [][2]int{{1024, 4096}, {0, 0}} {
		t.Run(fmt.Sprintf("%d-in-%d-out", sizes[0], sizes[1]), func(t *testing.T) {
			info := standaloneActivityTestInfo(map[string]string{
				standaloneActivityInputPayloadFlag:  fmt.Sprint(sizes[0]),
				standaloneActivityOutputPayloadFlag: fmt.Sprint(sizes[1]),
				standaloneActivityTimeoutFlag:       "5s",
			})
			info.Configuration.Iterations = 2
			info.Configuration.MaxConcurrent = 1
			type call struct {
				options  client.StartActivityOptions
				activity any
				args     []any
			}
			var calls []call
			info.Client = &standaloneActivityTestClient{
				service: &standaloneActivityTestService{supported: true},
				execute: func(_ context.Context, options client.StartActivityOptions, activity any, args ...any) (client.ActivityHandle, error) {
					calls = append(calls, call{options, activity, args})
					return &standaloneActivityTestHandle{get: func(context.Context) error { return nil }}, nil
				},
			}
			require.NoError(t, loadgen.GetScenario("standalone_activity").ExecutorFn().Run(t.Context(), info))
			require.Len(t, calls, 2)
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
			}
		})
	}
}

func TestStandaloneActivityFailures(t *testing.T) {
	failure := errors.New("test failure")
	for _, stage := range []string{"unsupported", "start", "get"} {
		t.Run(stage, func(t *testing.T) {
			info := standaloneActivityTestInfo(nil)
			var activityID string
			info.Client = &standaloneActivityTestClient{
				service: &standaloneActivityTestService{supported: stage != "unsupported"},
				execute: func(_ context.Context, options client.StartActivityOptions, _ any, _ ...any) (client.ActivityHandle, error) {
					activityID = options.ID
					if stage == "start" {
						return nil, failure
					}
					return &standaloneActivityTestHandle{runID: "activity-run", get: func(context.Context) error { return failure }}, nil
				},
			}
			err := (&standaloneActivityExecutor{}).Run(t.Context(), info)
			if stage == "unsupported" {
				require.ErrorContains(t, err, "does not report standalone activity support")
				require.Empty(t, activityID)
			} else {
				require.ErrorIs(t, err, failure)
				require.ErrorContains(t, err, activityID)
				if stage == "get" {
					require.ErrorContains(t, err, "activity-run")
				}
			}
		})
	}
}

func TestStandaloneActivityIntegration(t *testing.T) {
	for _, eagerEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("server-eager-%t", eagerEnabled), func(t *testing.T) {
			server := workertest.StartDevServer(t, workertest.WithDynamicConfig(map[string]any{
				"activity.enableStandalone":               true,
				"activity.enableEagerStart":               eagerEnabled,
				"system.enableActivityEagerDispatchCheck": false,
			}))
			env := workertest.SetupTestEnvironment(t, workertest.WithDevServer(server))
			modes := []string{"true"}
			if eagerEnabled {
				modes = []string{"sdk", "false", "true"}
			}
			for _, mode := range modes {
				t.Run(mode, func(t *testing.T) {
					options := map[string]string{
						standaloneActivityInputPayloadFlag:  "1024",
						standaloneActivityOutputPayloadFlag: "4096",
					}
					if mode != "sdk" {
						options[standaloneActivityEagerStartFlag] = mode
					}
					info := standaloneActivityTestInfo(options)
					info.RunID = "saa-test-" + mode
					info.Configuration.Iterations = 3
					info.Configuration.MaxConcurrent = 2
					info.Configuration.MaxIterationsPerSecond = 10
					var completed atomic.Int64
					info.Configuration.OnCompletion = func(context.Context, *loadgen.Run) { completed.Add(1) }
					result, err := env.RunExecutorTest(t, &standaloneActivityExecutor{}, info, clioptions.LangGo)
					require.NoError(t, err)
					require.EqualValues(t, 3, completed.Load())
					if mode == "true" {
						logs := result.ObservedLogs.FilterMessage("Standalone activity load summary").All()
						require.Len(t, logs, 1)
						summary := logs[0].ContextMap()
						require.EqualValues(t, 3, summary["eager_requested"])
						if eagerEnabled {
							require.EqualValues(t, 3, summary["eager_granted"])
							require.EqualValues(t, 0, summary["eager_fallback"])
						} else {
							require.EqualValues(t, 0, summary["eager_granted"])
							require.EqualValues(t, 3, summary["eager_fallback"])
						}
					}
				})
			}

			count, err := env.TemporalClient().CountWorkflow(t.Context(), &workflowservice.CountWorkflowExecutionsRequest{Namespace: env.Namespace()})
			require.NoError(t, err)
			require.Zero(t, count.Count, "standalone activity load must not create workflows")
		})
	}
}

func TestStandaloneActivityIterationRetry(t *testing.T) {
	for _, failure := range []string{"start", "get"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				info := standaloneActivityTestInfo(nil)
				info.Configuration.Iterations = 2
				info.Configuration.MaxConcurrent = 1
				info.Configuration.MaxIterationAttempts = 2
				var ids []string
				info.Client = &standaloneActivityTestClient{
					service: &standaloneActivityTestService{supported: true},
					execute: func(_ context.Context, options client.StartActivityOptions, _ any, _ ...any) (client.ActivityHandle, error) {
						ids = append(ids, options.ID)
						first := len(ids) == 1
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
				require.Len(t, ids, 3)
				require.Equal(t, ids[0], ids[1])
				require.NotEqual(t, ids[1], ids[2])
			})
		})
	}
}

func TestStandaloneActivityConfigureStartDelay(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		e := &standaloneActivityExecutor{}
		require.NoError(t, e.Configure(standaloneActivityTestInfo(map[string]string{
			standaloneActivityEagerStartFlag: "false",
			standaloneActivityStartDelayFlag: "30m",
			standaloneActivityWaitFlag:       "false",
		})))
		require.Equal(t, 30*time.Minute, e.startDelay)
		require.True(t, e.skipResult)
	})
	for name, tc := range map[string]struct {
		options map[string]string
		err     string
	}{
		"negative delay": {
			options: map[string]string{standaloneActivityStartDelayFlag: "-1s"},
			err:     "start-delay must not be negative",
		},
		"delay with eager unset": {
			options: map[string]string{standaloneActivityStartDelayFlag: "1m"},
			err:     "start-delay requires eager-start=false",
		},
		"delay with eager": {
			options: map[string]string{
				standaloneActivityEagerStartFlag: "true",
				standaloneActivityStartDelayFlag: "1m",
			},
			err: "start-delay requires eager-start=false",
		},
		"skip result with eager": {
			options: map[string]string{
				standaloneActivityEagerStartFlag: "true",
				standaloneActivityWaitFlag:       "false",
			},
			err: "wait-for-result=false requires eager-start=false",
		},
		"skip result with fanout": {
			options: map[string]string{
				standaloneActivityEagerStartFlag: "false",
				standaloneActivityFanoutFlag:     "10",
				standaloneActivityWaitFlag:       "false",
			},
			err: "wait-for-result=false does not support fanout-batch-size",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := (&standaloneActivityExecutor{}).Configure(standaloneActivityTestInfo(tc.options))
			require.ErrorContains(t, err, tc.err)
		})
	}
}
