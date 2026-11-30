package evalsvc

import "testing"

func TestPublicTrialFailureReasonKeepsKnownReasons(t *testing.T) {
	for _, reason := range []string{"artifact_capture", "unsupported_base", ArtifactDiffTooLarge, "worker_lost"} {
		if got := publicTrialFailureReason(reason); got != reason {
			t.Fatalf("publicTrialFailureReason(%q) = %q", reason, got)
		}
	}
	if got := publicTrialFailureReason("internal: secret detail"); got != "eval_trial_failed" {
		t.Fatalf("unknown reason = %q", got)
	}
}
