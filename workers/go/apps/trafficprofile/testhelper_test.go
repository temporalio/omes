package trafficprofile

import (
	"context"
	"encoding/json"
	"go.temporal.io/sdk/converter"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

type sampleCounts struct {
	Activities, TimersStarted, TimersFired, TimersCanceled, LocalActivities int
	Completed                                                               bool
}

type profileFile struct {
	Type       string `json:"type"`
	InputBytes int    `json:"input_bytes"`
	External   []struct {
		OffsetMs int64  `json:"offset_ms"`
		Kind     string `json:"kind"`
		Name     string `json:"name"`
		Bytes    int    `json:"bytes"`
	} `json:"external"`
	Params json.RawMessage `json:"params"`
}

// runSample runs the profile's workflow at time_scale 1 with traffic_activity mocked to
// succeed at once, delivers its external entries, and returns the counts.
func runSample(t *testing.T, profilePath string) sampleCounts {
	t.Helper()
	raw, err := os.ReadFile(profilePath)
	require.NoError(t, err)
	var p profileFile
	require.NoError(t, json.Unmarshal(raw, &p))

	var ws testsuite.WorkflowTestSuite
	env := ws.NewTestWorkflowEnvironment()
	var mu sync.Mutex
	var c sampleCounts
	ids := map[string]bool{}
	env.SetOnTimerScheduledListener(func(string, time.Duration) { mu.Lock(); c.TimersStarted++; mu.Unlock() })
	env.SetOnTimerFiredListener(func(string) { mu.Lock(); c.TimersFired++; mu.Unlock() })
	env.SetOnTimerCanceledListener(func(string) { mu.Lock(); c.TimersCanceled++; mu.Unlock() })
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		mu.Lock()
		ids[info.ActivityID] = true
		mu.Unlock()
	})
	env.SetOnLocalActivityStartedListener(func(*activity.Info, context.Context, []any) { mu.Lock(); c.LocalActivities++; mu.Unlock() })

	env.RegisterActivityWithOptions(trafficActivity, activity.RegisterOptions{Name: activityName})
	env.OnActivity(activityName, mock.Anything, mock.Anything, mock.Anything).Return([]byte(nil), nil)
	for _, r := range registrations {
		if r.name == p.Type {
			env.RegisterWorkflowWithOptions(r.fn, workflow.RegisterOptions{Name: r.name})
		}
	}
	for _, e := range p.External {
		e := e
		payload := make([]byte, e.Bytes)
		env.RegisterDelayedCallback(func() {
			switch e.Kind {
			case "update":
				env.UpdateWorkflow(e.Name, "", &testsuite.TestUpdateCallback{
					OnAccept:   func() {},
					OnReject:   func(error) {},
					OnComplete: func(any, error) {},
				}, payload)
			default: // signal, signal_with_start
				env.SignalWorkflow(e.Name, payload)
			}
		}, time.Duration(e.OffsetMs)*time.Millisecond)
	}

	env.ExecuteWorkflow(p.Type, Input{TimeScale: 1, Params: p.Params, Padding: make([]byte, p.InputBytes)})
	mu.Lock()
	defer mu.Unlock()
	c.Activities = len(ids)
	c.Completed = env.IsWorkflowCompleted() && env.GetWorkflowError() == nil
	return c
}
