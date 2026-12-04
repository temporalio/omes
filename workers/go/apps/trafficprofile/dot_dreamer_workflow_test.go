package trafficprofile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDotDreamerWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/DotDreamerWorkflow.sample.json")
	require.Equal(t, sampleCounts{Activities: 1, TimersStarted: 2, TimersFired: 1, TimersCanceled: 1, LocalActivities: 8, Completed: true}, got)
}
