package trafficprofile

import (
	"context"
	"math/rand"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

const activityName = "traffic_activity"

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b) //nolint:staticcheck // no crypto needed
	return b
}

// trafficActivity's spec durations arrive already scaled (see startActivity).
func trafficActivity(ctx context.Context, spec ActivitySpec, _ []byte) ([]byte, error) {
	attempt := activity.GetInfo(ctx).Attempt
	if attempt <= spec.FailAttempts {
		if spec.FailMode == "heartbeat_timeout" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if err := runWithHeartbeats(ctx, time.Duration(spec.FailAfterMs)*time.Millisecond, spec.HeartbeatIntervalMs); err != nil {
			return nil, err
		}
		return nil, temporal.NewApplicationError("retryable error", "RetryableError", nil)
	}
	if err := runWithHeartbeats(ctx, time.Duration(spec.DurationMs)*time.Millisecond, spec.HeartbeatIntervalMs); err != nil {
		return nil, err
	}
	return randomBytes(spec.OutputBytes), nil
}

// runWithHeartbeats sleeps for d, heartbeating every intervalMs (never when 0).
func runWithHeartbeats(ctx context.Context, d time.Duration, intervalMs int64) error {
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	var tick <-chan time.Time
	if intervalMs > 0 {
		t := time.NewTicker(time.Duration(intervalMs) * time.Millisecond)
		defer t.Stop()
		tick = t.C
		activity.RecordHeartbeat(ctx)
	}
	for {
		select {
		case <-deadline.C:
			return nil
		case <-tick:
			activity.RecordHeartbeat(ctx)
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}
