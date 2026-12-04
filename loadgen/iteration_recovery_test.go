package loadgen

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.uber.org/zap"
)

func TestDefaultStartWorkflowOptionsIDPerAttempt(t *testing.T) {
	info := &ScenarioInfo{RunID: "run", ExecutionID: "exec", Logger: zap.NewNop().Sugar()}
	run := info.NewRun(27)
	require.Equal(t, "w-run-exec-27", run.DefaultStartWorkflowOptions().ID, "first attempt keeps the historical ID")

	run.attemptCount = 1
	require.Equal(t, "w-run-exec-27-a1", run.DefaultStartWorkflowOptions().ID)
	run.attemptCount = 2
	require.Equal(t, "w-run-exec-27-a2", run.DefaultStartWorkflowOptions().ID)

	info.Configuration.IgnoreAlreadyStarted = true
	require.Equal(t, "w-run-exec-27", run.DefaultStartWorkflowOptions().ID,
		"IgnoreAlreadyStarted retries re-attach to the first attempt's workflow")
}

func TestExecutorRecordsRecoveredAttempts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var attemptIDs []string
		counter := &RunCounter{}
		err := executeInfo(&GenericExecutor{
			Execute: func(ctx context.Context, run *Run) error {
				mu.Lock()
				defer mu.Unlock()
				attemptIDs = append(attemptIDs, run.DefaultStartWorkflowOptions().ID)
				if len(attemptIDs) == 1 {
					return errors.New("child workflow execution already started")
				}
				return nil
			},
		}, ScenarioInfo{
			RunID:       "run",
			ExecutionID: "exec",
			Configuration: RunConfiguration{
				Iterations:           1,
				MaxIterationAttempts: 2,
				Counter:              counter,
			},
		})
		require.NoError(t, err)
		require.Equal(t, []string{"w-run-exec-1", "w-run-exec-1-a1"}, attemptIDs)

		counts := counter.Snapshot()
		require.Equal(t, &IterationCounts{Started: 1, Succeeded: 1, Recovered: 1}, counts.Iterations)
		require.Equal(t, []IterationRecovery{{
			Iteration:   1,
			Attempt:     2,
			WorkflowIDs: []string{"w-run-exec-1"},
			Error:       "child workflow execution already started",
		}}, counts.Recoveries)
		require.Empty(t, counts.Failures)
	})
}

func TestExecutorDoesNotRecordRecoveryWithoutRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			name string
			fail bool
		}{
			{name: "first attempt succeeds"},
			{name: "every attempt fails", fail: true},
		} {
			counter := &RunCounter{}
			err := executeInfo(&GenericExecutor{
				Execute: func(context.Context, *Run) error {
					if tc.fail {
						return errors.New("boom")
					}
					return nil
				},
			}, ScenarioInfo{
				RunID:       "run",
				ExecutionID: "exec",
				Configuration: RunConfiguration{
					Iterations:           1,
					MaxIterationAttempts: 2,
					Counter:              counter,
				},
			})
			require.Equal(t, tc.fail, err != nil, tc.name)
			counts := counter.Snapshot()
			require.Zero(t, counts.Iterations.Recovered, tc.name)
			require.Empty(t, counts.Recoveries, tc.name)
		}
	})
}

func executeInfo(executor *GenericExecutor, info ScenarioInfo) error {
	info.MetricsHandler = client.MetricsNopHandler
	info.Logger = zap.NewNop().Sugar()
	info.Configuration.DoNotRegisterSearchAttributes = true
	return executor.Run(context.Background(), info)
}
