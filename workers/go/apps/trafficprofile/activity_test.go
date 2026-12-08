package trafficprofile

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
)

func activityEnv() *testsuite.TestActivityEnvironment {
	var s testsuite.WorkflowTestSuite
	env := s.NewTestActivityEnvironment()
	env.RegisterActivityWithOptions(trafficActivity, activity.RegisterOptions{Name: activityName})
	return env
}

func TestActivityRetryableFailureThenSuccess(t *testing.T) {
	// The activity environment always reports attempt 1, so attempt 1 fails here and the
	// workflow environment below proves attempt 2 succeeds under the real retry policy.
	_, err := activityEnv().ExecuteActivity(activityName, ActivitySpec{FailAttempts: 1, FailMode: "retryable"}, []byte(nil))
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	require.False(t, appErr.NonRetryable())

	var s testsuite.WorkflowTestSuite
	env := s.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(trafficActivity, activity.RegisterOptions{Name: activityName})
	env.RegisterWorkflow(singleActivity)
	params, _ := json.Marshal(singleActivityParams{Activity: ActivitySpec{
		FailAttempts: 1, FailMode: "retryable", StartToCloseMs: 10000, RetryInitialMs: 1000, RetryBackoff: 2, RetryMaxAttempts: 2,
	}})
	started := 0
	env.SetOnActivityStartedListener(func(*activity.Info, context.Context, converter.EncodedValues) { started++ })
	env.ExecuteWorkflow(singleActivity, Input{TimeScale: 1, Params: params})
	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, 2, started)
}

func TestActivityHeartbeatTimeoutBlocksUntilCancel(t *testing.T) {
	// Wrap the activity to cancel its context after 100 ms, standing in for the server's timeout.
	env := activityEnv()
	env.RegisterActivityWithOptions(func(ctx context.Context, spec ActivitySpec) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := trafficActivity(ctx, spec, nil)
		if time.Since(start) < 90*time.Millisecond {
			return nil, errors.New("returned before cancel")
		}
		return nil, err
	}, activity.RegisterOptions{Name: "wrapped"})
	_, err := env.ExecuteActivity("wrapped", ActivitySpec{FailAttempts: 1, FailMode: "heartbeat_timeout"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "returned before cancel")
}

func TestActivityOutputSizeAndScaledDuration(t *testing.T) {
	// startActivity hands the activity scaled values; 1000 ms at scale 0.05 is 50 ms.
	start := time.Now()
	val, err := activityEnv().ExecuteActivity(activityName, ActivitySpec{DurationMs: 50, OutputBytes: 104}, make([]byte, 7))
	require.NoError(t, err)
	var out []byte
	require.NoError(t, val.Get(&out))
	require.Len(t, out, 104)
	require.GreaterOrEqual(t, time.Since(start), 50*time.Millisecond)
	require.Less(t, time.Since(start), 900*time.Millisecond)
}
