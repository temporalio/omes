package scenarios

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/temporalio/omes/clioptions"
	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"github.com/temporalio/omes/scenarios/collectionpb"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

const (
	standaloneActivityInputPayloadFlag  = "input-payload-bytes"
	standaloneActivityOutputPayloadFlag = "output-payload-bytes"
	standaloneActivityTimeoutFlag       = "activity-timeout"
	standaloneActivityEagerStartFlag    = "eager-start"
	standaloneActivityFanoutFlag        = "fanout-batch-size"
	standaloneActivityMinDurationFlag   = "activity-min-duration"
	standaloneActivityMaxDurationFlag   = "activity-max-duration"
	standaloneActivityStartDelayFlag    = "start-delay"
	standaloneActivityWaitFlag          = "wait-for-result"
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Start standalone payload activities and wait for completion, without creating workflows. " +
			"Each iteration submits one activity or one fan-out batch; activity retries are disabled.",
		Options: func(o *loadgen.OptionSet) {
			o.Int(standaloneActivityInputPayloadFlag, 256, "Activity input payload size in bytes.")
			o.Int(standaloneActivityOutputPayloadFlag, 256, "Activity output payload size in bytes.")
			o.Duration(standaloneActivityTimeoutFlag, 30*time.Second, "Activity schedule-to-close and start-to-close timeout, including queueing.")
			o.Bool(standaloneActivityEagerStartFlag, false, "Request eager dispatch. Explicit false selects the matching RPC path with queued dispatch.")
			o.Int(standaloneActivityFanoutFlag, 0, "Items per experimental fan-out submission (1–100). Zero submits independent activities.")
			o.Duration(standaloneActivityMinDurationFlag, 0, "Shortest time an eager activity runs before the driver completes it.")
			o.Duration(standaloneActivityMaxDurationFlag, 0, "Longest time an eager activity runs before the driver completes it. "+
				"Each activity runs a uniformly random duration between the min and max. Requires eager-start=true.")
			o.Duration(standaloneActivityStartDelayFlag, 0, "Time the server waits before dispatching each activity. Requires eager-start=false.")
			o.Bool(standaloneActivityWaitFlag, true, "Wait for each activity's result. With false, an iteration ends once its activity is "+
				"scheduled and the driver counts it as completed. Requires eager-start=false.")
		},
		ExecutorFn: func() loadgen.Executor { return &standaloneActivityExecutor{} },
	})
}

type standaloneActivityExecutor struct {
	inputBytes  int32
	outputBytes int32
	timeout     time.Duration
	batchSize   int
	minDuration time.Duration
	maxDuration time.Duration
	startDelay  time.Duration
	skipResult  bool
}

var _ loadgen.Configurable = (*standaloneActivityExecutor)(nil)

func (e *standaloneActivityExecutor) Configure(info loadgen.ScenarioInfo) error {
	input := info.OptionInt(standaloneActivityInputPayloadFlag)
	output := info.OptionInt(standaloneActivityOutputPayloadFlag)
	if input < 0 || input > math.MaxInt32 {
		return fmt.Errorf("%s must be between 0 and %d", standaloneActivityInputPayloadFlag, math.MaxInt32)
	}
	if output < 0 || output > math.MaxInt32 {
		return fmt.Errorf("%s must be between 0 and %d", standaloneActivityOutputPayloadFlag, math.MaxInt32)
	}
	e.timeout = info.OptionDuration(standaloneActivityTimeoutFlag)
	if e.timeout <= 0 {
		return fmt.Errorf("%s must be positive", standaloneActivityTimeoutFlag)
	}
	e.batchSize = info.OptionInt(standaloneActivityFanoutFlag)
	if e.batchSize < 0 || e.batchSize > 100 {
		return fmt.Errorf("%s must be between 0 and 100", standaloneActivityFanoutFlag)
	}
	if e.batchSize > 0 && info.OptionBool(standaloneActivityEagerStartFlag) {
		return fmt.Errorf("%s requires %s=false", standaloneActivityFanoutFlag, standaloneActivityEagerStartFlag)
	}
	e.minDuration = info.OptionDuration(standaloneActivityMinDurationFlag)
	e.maxDuration = info.OptionDuration(standaloneActivityMaxDurationFlag)
	if e.minDuration < 0 {
		return fmt.Errorf("%s must not be negative", standaloneActivityMinDurationFlag)
	}
	if e.maxDuration < e.minDuration {
		return fmt.Errorf("%s must be at least %s", standaloneActivityMaxDurationFlag, standaloneActivityMinDurationFlag)
	}
	if e.maxDuration > 0 {
		if !info.OptionUserSpecified(standaloneActivityEagerStartFlag) || !info.OptionBool(standaloneActivityEagerStartFlag) {
			return fmt.Errorf("%s requires %s=true", standaloneActivityMaxDurationFlag, standaloneActivityEagerStartFlag)
		}
		if e.maxDuration >= e.timeout {
			return fmt.Errorf("%s must be shorter than %s", standaloneActivityMaxDurationFlag, standaloneActivityTimeoutFlag)
		}
	}
	e.startDelay = info.OptionDuration(standaloneActivityStartDelayFlag)
	e.skipResult = !info.OptionBool(standaloneActivityWaitFlag)
	if e.startDelay < 0 {
		return fmt.Errorf("%s must not be negative", standaloneActivityStartDelayFlag)
	}
	for _, queuedOnly := range []struct {
		option string
		set    bool
	}{
		{standaloneActivityStartDelayFlag, e.startDelay > 0},
		{standaloneActivityWaitFlag + "=false", e.skipResult},
	} {
		if !queuedOnly.set {
			continue
		}
		if !info.OptionUserSpecified(standaloneActivityEagerStartFlag) || info.OptionBool(standaloneActivityEagerStartFlag) {
			return fmt.Errorf("%s requires %s=false", queuedOnly.option, standaloneActivityEagerStartFlag)
		}
		if e.batchSize > 0 {
			return fmt.Errorf("%s does not support %s", queuedOnly.option, standaloneActivityFanoutFlag)
		}
	}
	e.inputBytes, e.outputBytes = int32(input), int32(output)
	return nil
}

func (e *standaloneActivityExecutor) Run(ctx context.Context, info loadgen.ScenarioInfo) error {
	if err := e.Configure(info); err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	namespace, err := info.Client.WorkflowService().DescribeNamespace(probeCtx,
		&workflowservice.DescribeNamespaceRequest{Namespace: info.Namespace})
	cancel()
	if err != nil {
		return fmt.Errorf("check standalone activity support: %w", err)
	}
	if !namespace.GetNamespaceInfo().GetCapabilities().GetStandaloneActivities() {
		return fmt.Errorf("namespace %q does not report standalone activity support", info.Namespace)
	}

	// Reuse incompressible input bytes so payload generation does not throttle the driver.
	activityName, args := kitchensink.ActivityNameAndArgs(&kitchensink.ExecuteActivityAction{
		ActivityType: &kitchensink.ExecuteActivityAction_Payload{
			Payload: &kitchensink.ExecuteActivityAction_PayloadActivity{
				BytesToReceive: e.inputBytes,
				BytesToReturn:  e.outputBytes,
			},
		},
	})

	executeActivity := func(ctx context.Context, options client.StartActivityOptions) error {
		handle, err := info.Client.ExecuteActivity(ctx, options, activityName, args...)
		if err != nil {
			return fmt.Errorf("start standalone activity %q: %w", options.ID, err)
		}
		if err := handle.Get(ctx, nil); err != nil {
			return fmt.Errorf("complete standalone activity %q (run %q): %w", options.ID, handle.GetRunID(), err)
		}
		return nil
	}
	logSummary := info.Logger.Infow
	var collections collectionpb.ActivityCollectionServiceClient
	var collectionInput *commonpb.Payloads
	if e.batchSize > 0 {
		collectionInput, err = clioptions.OmesDataConverter().ToPayloads(args...)
		if err != nil {
			return fmt.Errorf("encode collection activity input: %w", err)
		}
		connection, err := info.ClientOptions.DialGRPC()
		if err != nil {
			return fmt.Errorf("dial activity collection service: %w", err)
		}
		defer connection.Close()
		collections = collectionpb.NewActivityCollectionServiceClient(connection)
	} else if info.OptionUserSpecified(standaloneActivityEagerStartFlag) {
		rpc, err := newStandaloneActivityRPC(info, activityName, args)
		if err != nil {
			return err
		}
		executeActivity = rpc.execute
		logSummary = rpc.logSummary
	}

	info.Configuration.DoNotRegisterSearchAttributes = true
	var submitted, completed, failed, completedBatches atomic.Int64
	countItems := func(outcome string) client.MetricsCounter {
		return info.MetricsHandler.WithTags(map[string]string{"outcome": outcome}).
			Counter("omes_standalone_activity_items_total")
	}
	submittedMetric := countItems("submitted")
	completedMetric := countItems("succeeded")
	failedMetric := countItems("failed")
	itemsPerIteration := int64(max(1, e.batchSize))
	recordOutcomes := func(successes, failures int64) {
		completed.Add(successes)
		completedMetric.Inc(successes)
		failed.Add(failures)
		failedMetric.Inc(failures)
	}
	onFailure := info.Configuration.OnIterationFailure
	info.Configuration.OnIterationFailure = func(ctx context.Context, run *loadgen.Run, err error) {
		var batchError *activityCollectionIterationError
		var successes int64
		if errors.As(err, &batchError) {
			successes = batchError.succeeded
			if batchError.succeeded+batchError.failed == itemsPerIteration {
				completedBatches.Add(1)
			}
		}
		recordOutcomes(successes, itemsPerIteration-successes)
		if onFailure != nil {
			onFailure(ctx, run, err)
		} else if info.Configuration.ContinueOnIterationFailure {
			run.Logger.Error(err)
		}
	}
	start := time.Now()
	defer func() {
		elapsed := time.Since(start)
		logSummary("Standalone activity load summary", "submitted", submitted.Load(),
			"completed", completed.Load(), "failed", failed.Load(), "completed_batches", completedBatches.Load(),
			"elapsed", elapsed, "activities_per_second", float64(completed.Load())/elapsed.Seconds())
	}()

	executor := loadgen.GenericExecutor{
		Execute: func(ctx context.Context, run *loadgen.Run) error {
			activityID := fmt.Sprintf("standalone-activity-%s-%s-%d", run.RunID, run.ExecutionID, run.Iteration)
			options := client.StartActivityOptions{
				ID:                       activityID,
				TaskQueue:                run.TaskQueue(),
				ScheduleToCloseTimeout:   e.timeout,
				StartToCloseTimeout:      e.timeout,
				RetryPolicy:              &temporal.RetryPolicy{MaximumAttempts: 1},
				ActivityIDConflictPolicy: enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING,
				ActivityIDReusePolicy:    enumspb.ACTIVITY_ID_REUSE_POLICY_ALLOW_DUPLICATE,
			}
			submitted.Add(itemsPerIteration)
			submittedMetric.Inc(itemsPerIteration)
			if collections == nil {
				if err := executeActivity(ctx, options); err != nil {
					return err
				}
				recordOutcomes(1, 0)
				return nil
			}

			succeeded, terminalFailures, err := executeActivityCollection(
				ctx, collections, info.Namespace, activityName, collectionInput, options, e.batchSize,
			)
			if err != nil {
				// The generic executor can retry the same iteration. Report partial
				// outcomes only if this remains its final error.
				return &activityCollectionIterationError{
					error:     err,
					succeeded: succeeded,
					failed:    terminalFailures,
				}
			}
			recordOutcomes(succeeded, 0)
			completedBatches.Add(1)
			return nil
		},
	}
	return executor.Run(ctx, info)
}
