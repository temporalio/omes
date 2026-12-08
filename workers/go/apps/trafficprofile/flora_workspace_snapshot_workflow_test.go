package trafficprofile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFloraWorkspaceSnapshotWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/FloraWorkspaceSnapshotWorkflow.sample.json")
	require.Equal(t, sampleCounts{Activities: 74, TimersStarted: 75, TimersFired: 74, TimersCanceled: 0, LocalActivities: 0, Completed: true}, got)
}
