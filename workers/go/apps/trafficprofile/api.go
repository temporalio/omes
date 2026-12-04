package trafficprofile

import (
	"encoding/json"
	"math/rand"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Input is the single argument of every traffic workflow.
type Input struct {
	TimeScale float64         `json:"time_scale"`
	Params    json.RawMessage `json:"params"`
	Padding   []byte          `json:"padding"` // sized by the profile's input_bytes
}

// ActivitySpec configures one traffic_activity call. Durations are unscaled milliseconds.
type ActivitySpec struct {
	DurationMs          int64   `json:"duration_ms"`
	InputBytes          int     `json:"input_bytes"`
	OutputBytes         int     `json:"output_bytes"`
	FailAttempts        int32   `json:"fail_attempts"`         // attempts 1..FailAttempts fail
	FailMode            string  `json:"fail_mode"`             // "retryable" or "heartbeat_timeout"
	FailAfterMs         int64   `json:"fail_after_ms"`         // retryable: run this long, then fail
	HeartbeatIntervalMs int64   `json:"heartbeat_interval_ms"` // 0 = never heartbeat
	StartToCloseMs      int64   `json:"start_to_close_ms"`
	ScheduleToCloseMs   int64   `json:"schedule_to_close_ms"`
	HeartbeatTimeoutMs  int64   `json:"heartbeat_timeout_ms"`
	RetryInitialMs      int64   `json:"retry_initial_ms"`
	RetryBackoff        float64 `json:"retry_backoff"`
	RetryMaxIntervalMs  int64   `json:"retry_max_interval_ms"`
	RetryMaxAttempts    int32   `json:"retry_max_attempts"` // 0 = unlimited
}

type registration struct {
	name string
	fn   any
}

var registrations []registration

// register adds a workflow under name; call from init().
func register(name string, workflowFunc any) {
	registrations = append(registrations, registration{name, workflowFunc})
}

func decodeParams(in Input, out any) error { return json.Unmarshal(in.Params, out) }

func scaled(ms int64, scale float64) time.Duration {
	return time.Duration(float64(ms) * scale * float64(time.Millisecond))
}

// scaledFloor1s scales a timeout or retry interval; nonzero values are floored at 1 s.
func scaledFloor1s(ms int64, scale float64) time.Duration {
	if ms <= 0 {
		return 0
	}
	return max(scaled(ms, scale), time.Second)
}

// scaledDeadline scales a start- or schedule-to-close timeout, floored at min(unscaled, 10 s).
// No source trace relies on these firing, and a 1 s floor would fail workflows on ordinary
// queueing delay (e.g. a 60 s schedule-to-close at time_scale 0.0081).
func scaledDeadline(ms int64, scale float64) time.Duration {
	if ms <= 0 {
		return 0
	}
	return max(scaled(ms, scale), min(time.Duration(ms)*time.Millisecond, 10*time.Second))
}

// startActivity schedules traffic_activity with durations scaled by scale.
func startActivity(ctx workflow.Context, scale float64, spec ActivitySpec) workflow.Future {
	opts := workflow.ActivityOptions{
		StartToCloseTimeout:    scaledDeadline(spec.StartToCloseMs, scale),
		ScheduleToCloseTimeout: scaledDeadline(spec.ScheduleToCloseMs, scale),
		HeartbeatTimeout:       scaledFloor1s(spec.HeartbeatTimeoutMs, scale),
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    scaledFloor1s(spec.RetryInitialMs, scale),
			BackoffCoefficient: spec.RetryBackoff,
			MaximumInterval:    scaledFloor1s(spec.RetryMaxIntervalMs, scale),
			MaximumAttempts:    spec.RetryMaxAttempts,
		},
	}
	if opts.StartToCloseTimeout == 0 && opts.ScheduleToCloseTimeout == 0 {
		opts.StartToCloseTimeout = 10 * time.Minute // the SDK requires one of the two
	}
	spec.DurationMs = int64(scaled(spec.DurationMs, scale) / time.Millisecond)
	spec.FailAfterMs = int64(scaled(spec.FailAfterMs, scale) / time.Millisecond)
	spec.HeartbeatIntervalMs = int64(scaled(spec.HeartbeatIntervalMs, scale) / time.Millisecond)
	return workflow.ExecuteActivity(workflow.WithActivityOptions(ctx, opts), activityName, spec, randomBytes(spec.InputBytes))
}

// runLocalActivity runs a local traffic_activity of scaled durationMs and waits; 0 ms still records a marker.
func runLocalActivity(ctx workflow.Context, scale float64, durationMs int64) error {
	ctx = workflow.WithLocalActivityOptions(ctx, workflow.LocalActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 1},
	})
	spec := ActivitySpec{DurationMs: int64(scaled(durationMs, scale) / time.Millisecond)}
	return workflow.ExecuteLocalActivity(ctx, activityName, spec, []byte(nil)).Get(ctx, nil)
}

// newTimer starts a durable timer of scaled ms. Nonzero timers are floored at 1 ms,
// because the SDK completes a zero-length timer without creating one on the server.
func newTimer(ctx workflow.Context, scale float64, ms int64) workflow.Future {
	d := scaled(ms, scale)
	if ms > 0 {
		d = max(d, time.Millisecond)
	}
	return workflow.NewTimer(ctx, d)
}

// version records one MARKER_RECORDED event, as a source patch marker does. It uses
// SideEffect, not GetVersion: Go's GetVersion also upserts the TemporalChangeVersion
// search attribute, an extra event and visibility write the source SDK never makes.
func version(ctx workflow.Context, changeID string) {
	_ = workflow.SideEffect(ctx, func(workflow.Context) any { return changeID })
}

// result returns n deterministic incompressible bytes, so stored results are not shrunk by
// persistence compression the way zero bytes would be. Deterministic, so replay-safe.
func result(n int) []byte {
	b := make([]byte, n)
	for i := 0; i < n; i += len(incompressible) {
		copy(b[i:], incompressible)
	}
	return b
}

var incompressible = func() []byte {
	b := make([]byte, 64<<10)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}()

type singleActivityParams struct {
	Activity    ActivitySpec `json:"activity"`
	ResultBytes int          `json:"result_bytes"`
}

// singleActivity runs params.Activity once and returns result(params.ResultBytes).
func singleActivity(ctx workflow.Context, in Input) ([]byte, error) {
	var p singleActivityParams
	if err := decodeParams(in, &p); err != nil {
		return nil, err
	}
	if err := startActivity(ctx, in.TimeScale, p.Activity).Get(ctx, nil); err != nil {
		return nil, err
	}
	return result(p.ResultBytes), nil
}
