package ai

import (
	"strings"
	"testing"
)

func TestAmbiguousReasonsProposeNoChange(t *testing.T) {
	for _, reason := range []string{"CrashLoopBackOff", "Unknown", "OOMKilled"} {
		if advice := Diagnose(reason); advice.Action != "investigate" {
			t.Errorf("%s authorized %q", reason, advice.Action)
		}
	}
}

func TestImageAdvicePreservesApplicationIdentity(t *testing.T) {
	advice := Diagnose("ImagePullFailure")
	if advice.Action != "fix_image" || strings.Contains(advice.Suggestion, "nginx:latest") {
		t.Fatalf("unexpected image advice: %+v", advice)
	}
}
