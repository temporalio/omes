package trafficprofile

import "testing"

func TestFloraWorkspaceSetupWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/FloraWorkspaceSetupWorkflow.sample.json")
	if want := (sampleCounts{Activities: 1, Completed: true}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestOrbitRootRecoveryWorkflow(t *testing.T) {
	got := runSample(t, "configs/profiles/OrbitRootRecoveryWorkflow.sample.json")
	if want := (sampleCounts{Activities: 1, Completed: true}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
