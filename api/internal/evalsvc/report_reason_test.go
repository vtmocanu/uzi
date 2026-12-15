package evalsvc

import "testing"

func TestPublicTrialFailureReasonKeepsKnownReasons(t *testing.T) {
	// wall_extension_unapplied is written by the server (issue #5142), never sent by a worker; the public view
	// must show it, not collapse it into the generic failure.
	for _, reason := range []string{"artifact_capture", "unsupported_base", ArtifactDiffTooLarge, "worker_lost", "wall_extension_unapplied"} {
		if got := publicTrialFailureReason(reason); got != reason {
			t.Fatalf("publicTrialFailureReason(%q) = %q", reason, got)
		}
	}
	if got := publicTrialFailureReason("internal: secret detail"); got != "eval_trial_failed" {
		t.Fatalf("unknown reason = %q", got)
	}
}
