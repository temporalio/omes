package scenarios

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/loadgen"
	commonpb "go.temporal.io/api/common/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/types/known/durationpb"
)

const standaloneActivityRPCTimeout = 10 * time.Second

var standaloneActivityDispatchOutcomes = [...]string{"requested", "granted", "fallback", "existing", "start_error"}

type standaloneActivityDispatchCounter struct {
	metric client.MetricsCounter
	total  atomic.Int64
}

type standaloneActivityRPC struct {
	service      workflowservice.WorkflowServiceClient
	client       client.Client
	logger       *zap.SugaredLogger
	converter    converter.DataConverter
	namespace    string
	identity     string
	activityType *commonpb.ActivityType
	input        *commonpb.Payloads
	eager        bool
	minDuration  time.Duration
	maxDuration  time.Duration
	startDelay   *durationpb.Duration
	skipResult   bool
	dispatch     map[string]*standaloneActivityDispatchCounter
}

func newStandaloneActivityRPC(
	info loadgen.ScenarioInfo,
	activityName string,
	args []any,
) (*standaloneActivityRPC, error) {
	dataConverter := clioptions.OmesDataConverter()
	input, err := dataConverter.ToPayloads(args...)
	if err != nil {
		return nil, fmt.Errorf("encode standalone activity input: %w", err)
	}

	host, err := os.Hostname()
	if err != nil {
		host = "Unknown"
	}
	rpc := &standaloneActivityRPC{
		service:      info.Client.WorkflowService(),
		client:       info.Client,
		logger:       info.Logger,
		converter:    dataConverter,
		namespace:    info.Namespace,
		identity:     fmt.Sprintf("%d@%s@", os.Getpid(), host),
		activityType: &commonpb.ActivityType{Name: activityName},
		input:        input,
		eager:        info.OptionBool(standaloneActivityEagerStartFlag),
		minDuration:  info.OptionDuration(standaloneActivityMinDurationFlag),
		maxDuration:  info.OptionDuration(standaloneActivityMaxDurationFlag),
		skipResult:   !info.OptionBool(standaloneActivityWaitFlag),
	}
	if delay := info.OptionDuration(standaloneActivityStartDelayFlag); delay > 0 {
		rpc.startDelay = durationpb.New(delay)
	}
	if rpc.eager {
		rpc.dispatch = make(map[string]*standaloneActivityDispatchCounter, len(standaloneActivityDispatchOutcomes))
		for _, outcome := range standaloneActivityDispatchOutcomes {
			rpc.dispatch[outcome] = &standaloneActivityDispatchCounter{
				metric: info.MetricsHandler.WithTags(map[string]string{"outcome": outcome}).
					Counter("omes_standalone_activity_eager_dispatch_total"),
			}
		}
	}
	return rpc, nil
}

func (r *standaloneActivityRPC) execute(ctx context.Context, options client.StartActivityOptions) error {
	if r.eager {
		r.recordDispatch("requested")
	}
	startCtx, cancel := context.WithTimeout(ctx, standaloneActivityRPCTimeout)
	response, err := r.service.StartActivityExecution(startCtx, &workflowservice.StartActivityExecutionRequest{
		Namespace:              r.namespace,
		Identity:               r.identity,
		RequestId:              uuid.NewString(),
		ActivityId:             options.ID,
		ActivityType:           r.activityType,
		TaskQueue:              &taskqueuepb.TaskQueue{Name: options.TaskQueue},
		Input:                  r.input,
		ScheduleToCloseTimeout: durationpb.New(options.ScheduleToCloseTimeout),
		StartToCloseTimeout:    durationpb.New(options.StartToCloseTimeout),
		RetryPolicy:            &commonpb.RetryPolicy{MaximumAttempts: options.RetryPolicy.MaximumAttempts},
		IdConflictPolicy:       options.ActivityIDConflictPolicy,
		IdReusePolicy:          options.ActivityIDReusePolicy,
		RequestEagerExecution:  r.eager,
		StartDelay:             r.startDelay,
	})
	cancel()
	if err == nil && response.GetRunId() == "" {
		err = errors.New("start response is missing an activity run ID")
	}
	if err != nil {
		if r.eager {
			r.recordDispatch("start_error")
		}
		return fmt.Errorf("start standalone activity %q: %w", options.ID, err)
	}

	task := response.GetEagerActivityTask()
	if r.eager {
		switch {
		case task != nil:
			r.recordDispatch("granted")
		case response.GetStarted():
			r.recordDispatch("fallback")
		default:
			r.recordDispatch("existing")
		}
	}
	handle := r.client.GetActivityHandle(client.GetActivityHandleOptions{
		ActivityID: options.ID,
		RunID:      response.GetRunId(),
	})

	if task == nil {
		if r.skipResult {
			return nil
		}
		err = handle.Get(ctx, nil)
	} else {
		err = r.waitForEagerCompletion(ctx, handle, task)
	}
	if err != nil {
		return fmt.Errorf("complete standalone activity %q (run %q): %w", options.ID, handle.GetRunID(), err)
	}
	return nil
}

func (r *standaloneActivityRPC) recordDispatch(outcome string) {
	counter := r.dispatch[outcome]
	counter.metric.Inc(1)
	counter.total.Add(1)
}

func (r *standaloneActivityRPC) logSummary(message string, fields ...any) {
	if r.eager {
		for _, outcome := range standaloneActivityDispatchOutcomes {
			fields = append(fields, "eager_"+outcome, r.dispatch[outcome].total.Load())
		}
	}
	r.logger.Infow(message, fields...)
}

func (r *standaloneActivityRPC) waitForEagerCompletion(
	ctx context.Context,
	handle client.ActivityHandle,
	task *workflowservice.PollActivityTaskQueueResponse,
) error {
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { return handle.Get(ctx, nil) })
	group.Go(func() error { return r.completeEagerTask(ctx, task) })
	return group.Wait()
}

func (r *standaloneActivityRPC) completeEagerTask(ctx context.Context, task *workflowservice.PollActivityTaskQueueResponse) error {
	if len(task.GetTaskToken()) == 0 {
		return errors.New("eager activity task is missing its task token")
	}
	if err := sleepContext(ctx, r.activityDuration()); err != nil {
		return err
	}
	result, err := r.eagerTaskResult(task)
	rpcCtx, cancel := context.WithTimeout(ctx, standaloneActivityRPCTimeout)
	defer cancel()
	if err != nil {
		_, reportErr := r.service.RespondActivityTaskFailed(rpcCtx, &workflowservice.RespondActivityTaskFailedRequest{
			Namespace:  r.namespace,
			Identity:   r.identity,
			TaskToken:  task.GetTaskToken(),
			ResourceId: task.GetActivityId(),
			Failure:    temporal.GetDefaultFailureConverter().ErrorToFailure(err),
		})
		return errors.Join(err, reportErr)
	}

	_, err = r.service.RespondActivityTaskCompleted(rpcCtx, &workflowservice.RespondActivityTaskCompletedRequest{
		Namespace:  r.namespace,
		Identity:   r.identity,
		TaskToken:  task.GetTaskToken(),
		ResourceId: task.GetActivityId(),
		Result:     result,
	})
	if err != nil {
		return fmt.Errorf("report eager activity completion: %w", err)
	}
	return nil
}

func (r *standaloneActivityRPC) activityDuration() time.Duration {
	if r.maxDuration <= r.minDuration {
		return r.minDuration
	}
	return r.minDuration + time.Duration(rand.Int63n(int64(r.maxDuration-r.minDuration)+1))
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *standaloneActivityRPC) eagerTaskResult(task *workflowservice.PollActivityTaskQueueResponse) (*commonpb.Payloads, error) {
	if task.GetActivityType().GetName() != r.activityType.GetName() {
		return nil, fmt.Errorf("unexpected eager activity type %q", task.GetActivityType().GetName())
	}
	if len(task.GetInput().GetPayloads()) != 2 {
		return nil, errors.New("eager payload activity requires two arguments")
	}
	var input []byte
	var outputSize int32
	if err := r.converter.FromPayloads(task.GetInput(), &input, &outputSize); err != nil {
		return nil, fmt.Errorf("decode eager activity input: %w", err)
	}
	if outputSize < 0 {
		return nil, fmt.Errorf("eager payload activity output size must be nonnegative, got %d", outputSize)
	}

	output := make([]byte, outputSize)
	_, _ = rand.Read(output)
	return r.converter.ToPayloads(output)
}
