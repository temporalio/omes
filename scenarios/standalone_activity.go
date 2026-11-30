package scenarios

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/temporalio/omes/loadgen"
	"github.com/temporalio/omes/loadgen/kitchensink"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

const (
	standaloneActivityInputPayloadFlag  = "input-payload-bytes"
	standaloneActivityOutputPayloadFlag = "output-payload-bytes"
	standaloneActivityTimeoutFlag       = "activity-timeout"
)

func init() {
	loadgen.MustRegisterScenario(loadgen.Scenario{
		Description: "Start one standalone payload activity per iteration and wait for completion, without creating workflows. " +
			"The iteration rate controls activity starts per second; activity retries are disabled.",
		Options: func(o *loadgen.OptionSet) {
			o.Int(standaloneActivityInputPayloadFlag, 256, "Activity input payload size in bytes.")
			o.Int(standaloneActivityOutputPayloadFlag, 256, "Activity output payload size in bytes.")
			o.Duration(standaloneActivityTimeoutFlag, 30*time.Second, "Activity schedule-to-close and start-to-close timeout, including queueing.")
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
	for _, size := range []struct {
		name  string
		value int
	}{{standaloneActivityInputPayloadFlag, input}, {standaloneActivityOutputPayloadFlag, output}} {
		if size.value < 0 || size.value > math.MaxInt32 {
			return fmt.Errorf("%s must be between 0 and %d", size.name, math.MaxInt32)
		}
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
	info.Configuration.DoNotRegisterSearchAttributes = true
	var completed atomic.Int64
	start := time.Now()
	defer func() {
		elapsed := time.Since(start)
		info.Logger.Infow("Standalone activity load summary", "completed", completed.Load(),
			"elapsed", elapsed, "activities_per_second", float64(completed.Load())/elapsed.Seconds())
	}()

	executor := loadgen.GenericExecutor{
		Execute: func(ctx context.Context, run *loadgen.Run) error {
			handle, err := info.Client.ExecuteActivity(ctx, client.StartActivityOptions{
				ID:                     fmt.Sprintf("standalone-activity-%s-%s", run.ExecutionID, uuid.NewString()),
				TaskQueue:              run.TaskQueue(),
				ScheduleToCloseTimeout: e.timeout,
				StartToCloseTimeout:    e.timeout,
				RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 1},
			}, activityName, args...)
			if err != nil {
				return fmt.Errorf("start standalone activity: %w", err)
			}
			if err := handle.Get(ctx, nil); err != nil {
				return fmt.Errorf("complete standalone activity: %w", err)
			}
			completed.Add(1)
			return nil
		},
	}
	return executor.Run(ctx, info)
}
