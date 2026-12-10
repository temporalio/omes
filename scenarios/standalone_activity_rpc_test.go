package scenarios

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/metrics"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type standaloneActivityRPCTestService struct {
	standaloneActivityTestService
	start    func(context.Context, *workflowservice.StartActivityExecutionRequest) (*workflowservice.StartActivityExecutionResponse, error)
	complete func(context.Context, *workflowservice.RespondActivityTaskCompletedRequest) error
	fail     func(*workflowservice.RespondActivityTaskFailedRequest)
}

func (s *standaloneActivityRPCTestService) StartActivityExecution(
	ctx context.Context,
	request *workflowservice.StartActivityExecutionRequest,
	_ ...grpc.CallOption,
) (*workflowservice.StartActivityExecutionResponse, error) {
	return s.start(ctx, request)
}

func (s *standaloneActivityRPCTestService) RespondActivityTaskCompleted(
	ctx context.Context,
	request *workflowservice.RespondActivityTaskCompletedRequest,
	_ ...grpc.CallOption,
) (*workflowservice.RespondActivityTaskCompletedResponse, error) {
	return &workflowservice.RespondActivityTaskCompletedResponse{}, s.complete(ctx, request)
}

func (s *standaloneActivityRPCTestService) RespondActivityTaskFailed(
	_ context.Context,
	request *workflowservice.RespondActivityTaskFailedRequest,
	_ ...grpc.CallOption,
) (*workflowservice.RespondActivityTaskFailedResponse, error) {
	s.fail(request)
	return &workflowservice.RespondActivityTaskFailedResponse{}, nil
}

func TestStandaloneActivityRPCModes(t *testing.T) {
	for _, size := range []int{0, 256} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			startRequests := make(map[bool]*workflowservice.StartActivityExecutionRequest)
			for _, eager := range []bool{false, true} {
				info := standaloneActivityTestInfo(map[string]string{
					"eager-start":                       fmt.Sprint(eager),
					standaloneActivityInputPayloadFlag:  fmt.Sprint(size),
					standaloneActivityOutputPayloadFlag: fmt.Sprint(size),
					standaloneActivityTimeoutFlag:       "5s",
				})
				var waitedFor client.GetActivityHandleOptions
				info.Client = &standaloneActivityTestClient{
					service: &standaloneActivityRPCTestService{
						standaloneActivityTestService: standaloneActivityTestService{supported: true},
						start: func(_ context.Context, request *workflowservice.StartActivityExecutionRequest) (*workflowservice.StartActivityExecutionResponse, error) {
							startRequests[eager] = proto.CloneOf(request)
							return &workflowservice.StartActivityExecutionResponse{RunId: "activity-run", Started: true}, nil
						},
					},
					getHandle: func(options client.GetActivityHandleOptions) client.ActivityHandle {
						return &standaloneActivityTestHandle{get: func(context.Context) error {
							waitedFor = options
							return nil
						}}
					},
				}
				require.NoError(t, loadgen.GetScenario("standalone_activity").ExecutorFn().Run(t.Context(), info))
				require.Equal(t, client.GetActivityHandleOptions{
					ActivityID: "standalone-activity-saa-test-execution-1",
					RunID:      "activity-run",
				}, waitedFor)
			}

			control, eager := startRequests[false], startRequests[true]
			require.NotEmpty(t, control.GetRequestId())
			require.NotEmpty(t, eager.GetRequestId())
			require.False(t, control.GetRequestEagerExecution())
			require.True(t, eager.GetRequestEagerExecution())
			eager.RequestId = control.RequestId
			eager.RequestEagerExecution = false
			require.True(t, proto.Equal(control, eager))
			require.Equal(t, "standalone-activity-saa-test-execution-1", control.GetActivityId())
			require.Equal(t, "default", control.GetNamespace())
			require.Equal(t, "payload", control.GetActivityType().GetName())
			require.Equal(t, "omes-saa-test", control.GetTaskQueue().GetName())
			require.Equal(t, 5*time.Second, control.GetScheduleToCloseTimeout().AsDuration())
			require.Equal(t, 5*time.Second, control.GetStartToCloseTimeout().AsDuration())
			require.EqualValues(t, 1, control.GetRetryPolicy().GetMaximumAttempts())
			require.Equal(t, enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING, control.GetIdConflictPolicy())
			require.Equal(t, enumspb.ACTIVITY_ID_REUSE_POLICY_ALLOW_DUPLICATE, control.GetIdReusePolicy())
			var input []byte
			var output int32
			require.NoError(t, clioptions.OmesDataConverter().FromPayloads(control.GetInput(), &input, &output))
			require.Len(t, input, size)
			require.EqualValues(t, size, output)
		})
	}
}

func TestStandaloneActivityRPCCompletion(t *testing.T) {
	completionErr := errors.New("eager completion failed")
	getErr := errors.New("eager result wait failed")
	for _, outcome := range []string{"success", "completion error", "get error", "cancel", "missing token", "malformed input"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				info := standaloneActivityTestInfo(map[string]string{"eager-start": "true"})
				polling := make(chan struct{})
				completing := make(chan struct{})
				completed := make(chan struct{})
				var completion *workflowservice.RespondActivityTaskCompletedRequest
				var failure *workflowservice.RespondActivityTaskFailedRequest
				var successes int
				info.Configuration.OnCompletion = func(context.Context, *loadgen.Run) { successes++ }
				input, err := clioptions.OmesDataConverter().ToPayloads([]byte{1, 2}, int32(23))
				require.NoError(t, err)
				task := &workflowservice.PollActivityTaskQueueResponse{
					TaskToken:    []byte("eager-token"),
					ActivityId:   "standalone-activity-saa-test-execution-1",
					ActivityType: &commonpb.ActivityType{Name: "payload"},
					Input:        input,
				}
				switch outcome {
				case "missing token":
					task.TaskToken = nil
				case "malformed input":
					task.Input, err = clioptions.OmesDataConverter().ToPayloads([]byte{1, 2}, int32(-1))
					require.NoError(t, err)
				}
				info.Client = &standaloneActivityTestClient{
					service: &standaloneActivityRPCTestService{
						standaloneActivityTestService: standaloneActivityTestService{supported: true},
						start: func(context.Context, *workflowservice.StartActivityExecutionRequest) (*workflowservice.StartActivityExecutionResponse, error) {
							return &workflowservice.StartActivityExecutionResponse{
								RunId:             "activity-run",
								Started:           true,
								EagerActivityTask: task,
							}, nil
						},
						complete: func(ctx context.Context, request *workflowservice.RespondActivityTaskCompletedRequest) error {
							select {
							case <-polling:
							case <-ctx.Done():
								return ctx.Err()
							}
							completion = request
							close(completing)
							switch outcome {
							case "completion error":
								return completionErr
							case "get error":
								<-ctx.Done()
								return ctx.Err()
							case "cancel":
								cancel()
								<-ctx.Done()
								return ctx.Err()
							}
							close(completed)
							return nil
						},
						fail: func(request *workflowservice.RespondActivityTaskFailedRequest) { failure = request },
					},
					getHandle: func(options client.GetActivityHandleOptions) client.ActivityHandle {
						return &standaloneActivityTestHandle{
							runID: options.RunID,
							get: func(ctx context.Context) error {
								close(polling)
								if outcome == "get error" {
									<-completing
									return getErr
								}
								select {
								case <-completed:
									return nil
								case <-ctx.Done():
									return ctx.Err()
								}
							},
						}
					},
				}
				err = (&standaloneActivityExecutor{}).Run(ctx, info)
				if outcome == "success" {
					require.NoError(t, err)
					require.Equal(t, 1, successes)
					require.Equal(t, []byte("eager-token"), completion.GetTaskToken())
					require.Equal(t, "default", completion.GetNamespace())
					require.Equal(t, task.GetActivityId(), completion.GetResourceId())
					var result []byte
					require.NoError(t, clioptions.OmesDataConverter().FromPayloads(completion.GetResult(), &result))
					require.Len(t, result, 23)
					return
				}
				require.ErrorContains(t, err, "activity-run")
				require.Zero(t, successes)
				switch outcome {
				case "completion error":
					require.ErrorIs(t, err, completionErr)
				case "get error":
					require.ErrorIs(t, err, getErr)
				case "cancel":
					require.ErrorIs(t, err, context.Canceled)
				case "missing token":
					require.Nil(t, completion)
					require.Nil(t, failure)
				case "malformed input":
					require.Nil(t, completion)
					require.Equal(t, []byte("eager-token"), failure.GetTaskToken())
				}
			})
		})
	}
}

func TestStandaloneActivityRPCDuration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		info := standaloneActivityTestInfo(map[string]string{
			standaloneActivityEagerStartFlag:  "true",
			standaloneActivityTimeoutFlag:     "1m",
			standaloneActivityMinDurationFlag: "10s",
			standaloneActivityMaxDurationFlag: "10s",
		})
		input, err := clioptions.OmesDataConverter().ToPayloads([]byte{1}, int32(1))
		require.NoError(t, err)
		started := time.Now()
		var elapsed time.Duration
		completed := make(chan struct{})
		info.Client = &standaloneActivityTestClient{
			service: &standaloneActivityRPCTestService{
				standaloneActivityTestService: standaloneActivityTestService{supported: true},
				start: func(context.Context, *workflowservice.StartActivityExecutionRequest) (*workflowservice.StartActivityExecutionResponse, error) {
					return &workflowservice.StartActivityExecutionResponse{
						RunId:   "activity-run",
						Started: true,
						EagerActivityTask: &workflowservice.PollActivityTaskQueueResponse{
							TaskToken:    []byte("eager-token"),
							ActivityType: &commonpb.ActivityType{Name: "payload"},
							Input:        input,
						},
					}, nil
				},
				complete: func(context.Context, *workflowservice.RespondActivityTaskCompletedRequest) error {
					elapsed = time.Since(started)
					close(completed)
					return nil
				},
			},
			getHandle: func(options client.GetActivityHandleOptions) client.ActivityHandle {
				return &standaloneActivityTestHandle{
					runID: options.RunID,
					get: func(ctx context.Context) error {
						select {
						case <-completed:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					},
				}
			},
		}
		require.NoError(t, (&standaloneActivityExecutor{}).Run(t.Context(), info))
		require.Equal(t, 10*time.Second, elapsed)
	})
}

func TestStandaloneActivityRPCRandomDuration(t *testing.T) {
	r := &standaloneActivityRPC{minDuration: time.Second, maxDuration: time.Minute}
	seen := map[time.Duration]bool{}
	for range 1000 {
		d := r.activityDuration()
		require.GreaterOrEqual(t, d, time.Second)
		require.LessOrEqual(t, d, time.Minute)
		seen[d] = true
	}
	require.Greater(t, len(seen), 1)
}

func TestStandaloneActivityRPCFallbackAndReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		info := standaloneActivityTestInfo(map[string]string{"eager-start": "true"})
		info.Configuration.Iterations = 2
		info.Configuration.MaxConcurrent = 1
		info.Configuration.MaxIterationAttempts = 2
		m := metrics.Metrics{Registry: prometheus.NewRegistry(), Cache: make(map[string]any)}
		info.MetricsHandler = m.NewHandler()
		var ids []string
		var waitedFor []string
		info.Client = &standaloneActivityTestClient{
			service: &standaloneActivityRPCTestService{
				standaloneActivityTestService: standaloneActivityTestService{supported: true},
				start: func(_ context.Context, request *workflowservice.StartActivityExecutionRequest) (*workflowservice.StartActivityExecutionResponse, error) {
					ids = append(ids, request.GetActivityId())
					switch len(ids) {
					case 1:
						return nil, errors.New("start response lost")
					case 2:
						return &workflowservice.StartActivityExecutionResponse{RunId: "existing"}, nil
					default:
						return &workflowservice.StartActivityExecutionResponse{RunId: "queued", Started: true}, nil
					}
				},
			},
			getHandle: func(options client.GetActivityHandleOptions) client.ActivityHandle {
				return &standaloneActivityTestHandle{get: func(context.Context) error {
					waitedFor = append(waitedFor, options.RunID)
					return nil
				}}
			},
		}
		require.NoError(t, (&standaloneActivityExecutor{}).Run(t.Context(), info))
		require.Len(t, ids, 3)
		require.Equal(t, ids[0], ids[1])
		require.NotEqual(t, ids[1], ids[2])
		require.Equal(t, []string{"existing", "queued"}, waitedFor)
		families, err := m.Registry.Gather()
		require.NoError(t, err)
		counts := make(map[string]float64)
		for _, family := range families {
			if family.GetName() != "omes_standalone_activity_eager_dispatch_total" {
				continue
			}
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "outcome" {
						counts[label.GetValue()] = metric.GetCounter().GetValue()
					}
				}
			}
		}
		require.Equal(t, map[string]float64{"requested": 3, "granted": 0, "existing": 1, "fallback": 1, "start_error": 1}, counts)
	})
}

func TestStandaloneActivityRPCStartDelay(t *testing.T) {
	for _, wait := range []bool{true, false} {
		t.Run(fmt.Sprintf("wait=%v", wait), func(t *testing.T) {
			info := standaloneActivityTestInfo(map[string]string{
				standaloneActivityEagerStartFlag: "false",
				standaloneActivityStartDelayFlag: "30m",
				standaloneActivityWaitFlag:       fmt.Sprint(wait),
			})
			var request *workflowservice.StartActivityExecutionRequest
			var waited bool
			info.Client = &standaloneActivityTestClient{
				service: &standaloneActivityRPCTestService{
					standaloneActivityTestService: standaloneActivityTestService{supported: true},
					start: func(_ context.Context, r *workflowservice.StartActivityExecutionRequest) (*workflowservice.StartActivityExecutionResponse, error) {
						request = proto.CloneOf(r)
						return &workflowservice.StartActivityExecutionResponse{RunId: "activity-run", Started: true}, nil
					},
				},
				getHandle: func(options client.GetActivityHandleOptions) client.ActivityHandle {
					return &standaloneActivityTestHandle{runID: options.RunID, get: func(context.Context) error {
						waited = true
						return nil
					}}
				},
			}
			require.NoError(t, loadgen.GetScenario("standalone_activity").ExecutorFn().Run(t.Context(), info))
			require.Equal(t, 30*time.Minute, request.GetStartDelay().AsDuration())
			require.False(t, request.GetRequestEagerExecution())
			require.Equal(t, wait, waited)
		})
	}
}
