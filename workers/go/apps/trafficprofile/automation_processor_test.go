package trafficprofile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAutomationProcessor(t *testing.T) {
	got := runSample(t, "configs/profiles/AutomationProcessor.sample.json")
	require.Equal(t, sampleCounts{Activities: 5, TimersStarted: 4, TimersFired: 4, TimersCanceled: 0, LocalActivities: 14, Completed: true}, got)
}
