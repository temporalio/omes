package trafficprofile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOrbitVmOnDemandWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/OrbitVmOnDemandWorkflow.sample.json")
	require.Equal(t, sampleCounts{Activities: 34, TimersStarted: 18, TimersFired: 10, TimersCanceled: 7, LocalActivities: 0, Completed: true}, got)
}
