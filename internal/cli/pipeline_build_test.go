package cli

import "testing"

func TestABuildStepSaysWhatItPushed(t *testing.T) {
	step := pipelineStep{
		State:     "passed",
		Platforms: []string{"linux/amd64", "linux/arm64"},
		Pushes:    []string{"ghcr.io/acme/app:1"},
	}
	want := "passed, pushed ghcr.io/acme/app:1 for linux/amd64 and linux/arm64"
	if got := stepStatus(step); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	step.State = "running"
	if got := stepStatus(step); got != "running" {
		t.Fatalf("got %q", got)
	}
}
