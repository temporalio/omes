package trafficprofile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDotAutomationWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/DotAutomationWorkflow.sample.json")
	require.Equal(t, sampleCounts{Activities: 5, TimersStarted: 2, TimersFired: 2, TimersCanceled: 0, LocalActivities: 12, Completed: true}, got)
}
