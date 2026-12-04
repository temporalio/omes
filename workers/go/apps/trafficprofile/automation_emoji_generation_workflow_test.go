package trafficprofile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAutomationEmojiGenerationWorkflowSample(t *testing.T) {
	got := runSample(t, "configs/profiles/AutomationEmojiGenerationWorkflow.sample.json")
	require.Equal(t, sampleCounts{Activities: 1, Completed: true}, got)
}
