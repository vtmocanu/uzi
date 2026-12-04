package evalsvc

import "testing"

func TestTrialHoldoutResultEvidence(t *testing.T) {
	zero, one := int32(0), int32(1)
	success := &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: &zero, DeclaredCase: "passed"}
	failure := &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: &one, DeclaredCase: "failed"}
	mismatch := &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: &zero, DeclaredCase: "failed"}
	invalid := &HoldoutVerificationEvidence{BuildSucceeded: true, ExitCode: &zero, DeclaredCase: "invalid"}

	for _, tc := range []struct {
		name, verdict, reason string
		evidence              *HoldoutVerificationEvidence
		valid                 bool
	}{
		{"pass", "pass", "", success, true},
		{"assertion failure", "fail", "", failure, true},
		{"compile failure", "fail", "compile_failed", &HoldoutVerificationEvidence{BuildFailure: "compile_failed"}, true},
		{"dependency unavailable", "ungradable", "dependency_unavailable", &HoldoutVerificationEvidence{BuildFailure: "dependency_unavailable"}, true},
		{"overlay conflict", "ungradable", "overlay_conflict", nil, true},
		{"setup failed", "ungradable", "setup_failed", nil, true},
		{"report invalid", "ungradable", "setup_failed", invalid, true},
		{"timeout", "ungradable", "timeout", nil, true},
		{"oom", "ungradable", "oom", nil, true},
		{"report mismatch", "ungradable", "inconsistent_result", mismatch, true},
		{"pass with no proof", "pass", "", nil, false},
		{"incorrect exit status", "fail", "", mismatch, false},
		{"generic build diagnostic", "fail", "compile_failed", nil, false},
		{"unlabelled compiler failure", "fail", "", &HoldoutVerificationEvidence{BuildFailure: "compile_failed"}, false},
		{"unconfirmed dependency", "ungradable", "dependency_unavailable", nil, false},
		{"base-only verdict", "red", "", failure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := HoldoutVerificationResult{Verdict: tc.verdict, Reason: tc.reason, Evidence: tc.evidence}
			if got := result.validTrial(); got != tc.valid {
				t.Fatalf("valid=%t, want %t", got, tc.valid)
			}
		})
	}
}
