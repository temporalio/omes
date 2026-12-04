package scenarios

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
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
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Start one standalone payload activity per iteration and wait for completion, without creating workflows. " +
			"The iteration rate controls activity starts per second; activity retries are disabled.",
		Options: func(o *loadgen.OptionSet) {
			o.Int(standaloneActivityInputPayloadFlag, 256, "Activity input payload size in bytes.")
			o.Int(standaloneActivityOutputPayloadFlag, 256, "Activity output payload size in bytes.")
			o.Duration(standaloneActivityTimeoutFlag, 30*time.Second, "Activity schedule-to-close and start-to-close timeout, including queueing.")
			o.Bool(standaloneActivityEagerStartFlag, false, "Request eager dispatch. Explicit false selects the matching RPC path with queued dispatch.")
		},
		ExecutorFn: func() loadgen.Executor { return &standaloneActivityExecutor{} },
	})
}

type standaloneActivityExecutor struct {
	inputBytes  int32
	outputBytes int32
	timeout     time.Duration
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
	if info.OptionUserSpecified(standaloneActivityEagerStartFlag) {
		rpc, err := newStandaloneActivityRPC(info, activityName, args)
		if err != nil {
			return err
		}
		executeActivity = rpc.execute
		logSummary = rpc.logSummary
	}

	info.Configuration.DoNotRegisterSearchAttributes = true
	var completed atomic.Int64
	start := time.Now()
	defer func() {
		elapsed := time.Since(start)
		logSummary("Standalone activity load summary", "completed", completed.Load(),
			"elapsed", elapsed, "activities_per_second", float64(completed.Load())/elapsed.Seconds())
	}()

	executor := loadgen.GenericExecutor{
		Execute: func(ctx context.Context, run *loadgen.Run) error {
			activityID := fmt.Sprintf("standalone-activity-%s-%s-%d", run.RunID, run.ExecutionID, run.Iteration)
			if err := executeActivity(ctx, client.StartActivityOptions{
				ID:                       activityID,
				TaskQueue:                run.TaskQueue(),
				ScheduleToCloseTimeout:   e.timeout,
				StartToCloseTimeout:      e.timeout,
				RetryPolicy:              &temporal.RetryPolicy{MaximumAttempts: 1},
				ActivityIDConflictPolicy: enumspb.ACTIVITY_ID_CONFLICT_POLICY_USE_EXISTING,
				ActivityIDReusePolicy:    enumspb.ACTIVITY_ID_REUSE_POLICY_ALLOW_DUPLICATE,
			}); err != nil {
				return err
			}
			completed.Add(1)
			return nil
		},
	}
	return executor.Run(ctx, info)
}
