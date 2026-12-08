package trafficprofile

import "testing"

func TestChatGPTAutomationWorkflows(t *testing.T) {
	want := sampleCounts{Activities: 4, TimersStarted: 3, TimersFired: 3, LocalActivities: 5, Completed: true}
	for _, path := range []string{
		"configs/profiles/ChatGPTAutomationPaidWorkflow.sample.json",
		"configs/profiles/ChatGPTAutomationFreeWorkflow.sample.json",
	} {
		if got := runSample(t, path); got != want {
			t.Fatalf("%s: got %+v, want %+v", path, got, want)
		}
	}
}
