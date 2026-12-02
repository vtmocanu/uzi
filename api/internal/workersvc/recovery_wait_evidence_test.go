package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const evidenceTestCommit = "0123456789ab"

// evidenceRequest is an adoption-refusal park request. detail, reason and finding are RAW wire
// text (a JSON string needs its quotes) so a case can send null, a number or a truncated value;
// an empty argument leaves that field absent.
func evidenceRequest(detail, reason, finding string) StateRequest {
	req := StateRequest{
		State:           "recovery_wait",
		RecoveryCause:   strPtr(recoveryCauseRetainedRecoveryAdoptionFailed),
		ClaimGeneration: i64Ptr(3),
	}
	if detail != "" {
		req.RecoveryDetail = strPtr(detail)
	}
	if reason != "" {
		req.RecoveryDetailReason = json.RawMessage(reason)
	}
	if finding != "" {
		req.RecoveryDetailFinding = json.RawMessage(finding)
	}
	return req
}

func evidenceFinding(members ...string) string {
	return `{"commit":"` + evidenceTestCommit + `"` + strings.Join(append([]string{""}, members...), ",") + `}`
}

// glpatShaped assembles a GitLab-token-shaped string at runtime, so no token-shaped literal sits in source.
func glpatShaped() string { return "glpat" + "-" + "abcdefghij" + "klmnopqrst" }

func TestRecoveryWaitEvidenceOfAbsentFieldsMakeNoEvidence(t *testing.T) {
	for name, req := range map[string]StateRequest{
		"plain adoption park":      evidenceRequest("", "", ""),
		"detail only":              evidenceRequest(RecoveryDetailSecretRemediationActive, "", ""),
		"not a recovery_wait park": {State: "running"},
	} {
		t.Run(name, func(t *testing.T) {
			ev, code := recoveryWaitEvidenceOf(req)
			if ev != nil || code != "" {
				t.Fatalf("got (%+v, %q), want (nil, \"\"): no evidence is the ordinary park", ev, code)
			}
		})
	}
}

func TestRecoveryWaitEvidenceOfAccepts(t *testing.T) {
	active, unknown := RecoveryDetailSecretRemediationActive, RecoveryDetailRemediationProofUnknown
	long := func(prefix string, n int) string { return prefix + strings.Repeat("A", n-len(prefix)) }
	cases := []struct {
		name                    string
		detail, reason, finding string
		want                    RecoveryWaitEvidence
	}{
		{"reason only, active", active, `"finding_on_source"`, "", RecoveryWaitEvidence{Reason: "finding_on_source"}},
		{"reason only, proof unavailable", unknown, `"proof_unavailable"`, "", RecoveryWaitEvidence{Reason: "proof_unavailable"}},
		{"gitleaks rule", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`, `"more":3`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "gitleaks_rule", RuleID: "generic-api-key", Attribution: "detector_commit", More: 3}}},
		{"run env exact value with variable and the top more", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"object_history"`, `"variable":"MY_SECRET"`, `"more":999`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-run-env", Attribution: "object_history", Variable: "MY_SECRET", More: 999}}},
		{"provider key at the scanned tip", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-provider-key"`, `"attribution":"scanned_tip"`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-provider-key", Attribution: "scanned_tip"}}},
		{"run env path change", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"path_change"`, `"more":1`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-run-env", Attribution: "path_change", More: 1}}},
		{"run env commit hit", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"commit_hit"`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-run-env", Attribution: "commit_hit"}}},
		{"a restricted root is a commit alone (reachable)", active, `"restricted_root_reachable"`, evidenceFinding(),
			RecoveryWaitEvidence{Reason: "restricted_root_reachable", Finding: &RecoveryWaitFinding{Commit: evidenceTestCommit}}},
		{"a restricted root is a commit alone (related tip)", active, `"restricted_root_on_related_tip"`, evidenceFinding(),
			RecoveryWaitEvidence{Reason: "restricted_root_on_related_tip", Finding: &RecoveryWaitFinding{Commit: evidenceTestCommit}}},
		{"null optional members read as absent", active, `"restricted_root_reachable"`,
			evidenceFinding(`"detector":null`, `"rule_id":null`, `"attribution":null`, `"variable":null`, `"more":null`),
			RecoveryWaitEvidence{Reason: "restricted_root_reachable", Finding: &RecoveryWaitFinding{Commit: evidenceTestCommit}}},
		{"whitespace around the raw values", active, "  \"finding_on_source\"\n", " " + evidenceFinding() + " ",
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{Commit: evidenceTestCommit}}},
		{"a 64 character rule id", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"`+strings.Repeat("a", 64)+`"`, `"attribution":"detector_commit"`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "gitleaks_rule", RuleID: strings.Repeat("a", 64), Attribution: "detector_commit"}}},
		{"a 128 character variable", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"commit_hit"`, `"variable":"`+long("_", 128)+`"`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-run-env", Attribution: "commit_hit", Variable: long("_", 128)}}},
		{"dots and underscores in a rule id", active, `"finding_on_source"`,
			evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"A.b_c-1"`, `"attribution":"detector_commit"`),
			RecoveryWaitEvidence{Reason: "finding_on_source", Finding: &RecoveryWaitFinding{
				Commit: evidenceTestCommit, Detector: "gitleaks_rule", RuleID: "A.b_c-1", Attribution: "detector_commit"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, code := recoveryWaitEvidenceOf(evidenceRequest(c.detail, c.reason, c.finding))
			if code != "" || ev == nil || !reflect.DeepEqual(*ev, c.want) {
				t.Fatalf("got (%+v, %q), want (%+v, \"\")", ev, code, c.want)
			}
		})
	}

	// Real gitleaks rule ids are not token-shaped, so the scrub leaves every one of them alone.
	for _, rule := range []string{"generic-api-key", "aws-access-token", "github-pat", "gitlab-pat", "slack-bot-token", "private-key", "stripe-access-token", "jwt", "openai-api-key", "uzi-runtime-key"} {
		ev, code := recoveryWaitEvidenceOf(evidenceRequest(active, `"finding_on_source"`,
			evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"`+rule+`"`, `"attribution":"detector_commit"`)))
		if code != "" || ev == nil || ev.Finding == nil || ev.Finding.RuleID != rule {
			t.Errorf("rule %q: got (%+v, %q), want it kept", rule, ev, code)
		}
	}
}

func TestRecoveryWaitEvidenceOfDrops(t *testing.T) {
	active, unknown := RecoveryDetailSecretRemediationActive, RecoveryDetailRemediationProofUnknown
	gitleaks := func(extra ...string) string {
		return evidenceFinding(append([]string{`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`}, extra...)...)
	}
	exact := func(rule, attribution string, extra ...string) string {
		return evidenceFinding(append([]string{`"detector":"exact_value"`, `"rule_id":"` + rule + `"`, `"attribution":"` + attribution + `"`}, extra...)...)
	}
	active1 := func(finding string) StateRequest { return evidenceRequest(active, `"finding_on_source"`, finding) }
	mutate := func(req StateRequest, f func(*StateRequest)) StateRequest { f(&req); return req }

	cases := []struct {
		name string
		req  StateRequest
		code string
	}{
		// The request itself.
		{"state is not recovery_wait", mutate(active1(""), func(r *StateRequest) { r.State = "running" }), evidenceDropDetailNotAccepted},
		{"another park cause", mutate(active1(""), func(r *StateRequest) { r.RecoveryCause = strPtr(recoveryCauseRetainedRecoveryExhausted) }), evidenceDropDetailNotAccepted},
		{"no claim generation", mutate(active1(""), func(r *StateRequest) { r.ClaimGeneration = nil }), evidenceDropDetailNotAccepted},
		{"a detail outside the closed set", evidenceRequest("anything_else", `"finding_on_source"`, ""), evidenceDropDetailNotAccepted},
		{"source_end_declined carries no evidence", mutate(evidenceRequest(RecoveryDetailSourceEndDeclined, `"finding_on_source"`, ""), func(r *StateRequest) { r.RegisterNonce = "n" }), evidenceDropPairing},
		{"evidence without a detail", evidenceRequest("", `"finding_on_source"`, ""), evidenceDropDetailAbsent},
		{"a finding without a detail", evidenceRequest("", "", evidenceFinding()), evidenceDropDetailAbsent},

		// The reason.
		{"a finding without a reason", evidenceRequest(active, "", evidenceFinding()), evidenceDropReasonAbsent},
		{"a null reason", evidenceRequest(active, `null`, ""), evidenceDropReasonNotString},
		{"a numeric reason", evidenceRequest(active, `1`, ""), evidenceDropReasonNotString},
		{"an object reason", evidenceRequest(active, `{"reason":"finding_on_source"}`, ""), evidenceDropReasonNotString},
		{"a truncated reason string", evidenceRequest(active, `"finding_on_source`, ""), evidenceDropReasonNotString},
		{"an oversize reason", evidenceRequest(active, `"`+strings.Repeat("a", 2100)+`"`, ""), evidenceDropReasonOversize},
		{"an unknown reason", evidenceRequest(active, `"other"`, ""), evidenceDropReasonUnknown},
		{"a reason of the wrong case", evidenceRequest(active, `"Finding_On_Source"`, ""), evidenceDropReasonUnknown},
		{"an empty reason", evidenceRequest(active, `""`, ""), evidenceDropReasonUnknown},

		// The reason / detail pairing.
		{"proof_unavailable under the active detail", evidenceRequest(active, `"proof_unavailable"`, ""), evidenceDropPairing},
		{"finding_on_source under the proof detail", evidenceRequest(unknown, `"finding_on_source"`, ""), evidenceDropPairing},
		{"restricted_root_reachable under the proof detail", evidenceRequest(unknown, `"restricted_root_reachable"`, evidenceFinding()), evidenceDropPairing},
		{"restricted_root_on_related_tip under the proof detail", evidenceRequest(unknown, `"restricted_root_on_related_tip"`, ""), evidenceDropPairing},
		{"a finding with proof_unavailable", evidenceRequest(unknown, `"proof_unavailable"`, evidenceFinding()), evidenceDropFindingNotAllowed},

		// The finding as a JSON value.
		{"a null finding", active1(`null`), evidenceDropFindingNull},
		{"an oversize finding", active1(`{"commit":"` + evidenceTestCommit + `","variable":"` + strings.Repeat("A", 2100) + `"}`), evidenceDropFindingOversize},
		{"an array finding", active1(`[]`), evidenceDropFindingNotObject},
		{"a string finding", active1(`"x"`), evidenceDropFindingNotObject},
		{"a numeric finding", active1(`1`), evidenceDropFindingNotObject},
		{"a boolean finding", active1(`true`), evidenceDropFindingNotObject},
		{"an unknown key", active1(evidenceFinding(`"extra":"x"`)), evidenceDropFindingUnknownField},
		{"a path key is an unknown key", active1(evidenceFinding(`"path":"secrets/prod.env"`)), evidenceDropFindingUnknownField},
		{"a file key is an unknown key", active1(evidenceFinding(`"file":"a.txt"`)), evidenceDropFindingUnknownField},
		{"a truncated finding", active1(`{"commit":`), evidenceDropFindingMalformed},
		{"two values", active1(evidenceFinding() + ` ` + evidenceFinding()), evidenceDropFindingMalformed},
		{"a numeric commit", active1(`{"commit":123456789012}`), evidenceDropFindingMalformed},
		{"a string more", active1(gitleaks(`"more":"3"`)), evidenceDropFindingMalformed},
		{"a fractional more", active1(gitleaks(`"more":1.5`)), evidenceDropFindingMalformed},
		{"an exponent more", active1(gitleaks(`"more":1e2`)), evidenceDropFindingMalformed},

		// The commit.
		{"no commit", active1(`{}`), evidenceDropCommit},
		{"a null commit", active1(`{"commit":null}`), evidenceDropCommit},
		{"detector members without a commit", active1(`{"detector":"gitleaks_rule","rule_id":"generic-api-key","attribution":"detector_commit"}`), evidenceDropCommit},
		{"an upper case commit", active1(`{"commit":"0123456789AB"}`), evidenceDropCommit},
		{"an 11 character commit", active1(`{"commit":"0123456789a"}`), evidenceDropCommit},
		{"a 13 character commit", active1(`{"commit":"0123456789abc"}`), evidenceDropCommit},
		{"a non-hex commit", active1(`{"commit":"0123456789ag"}`), evidenceDropCommit},
		{"a commit with a trailing newline", active1(`{"commit":"0123456789ab\n"}`), evidenceDropCommit},
		{"a full 40 character sha", active1(`{"commit":"0123456789abcdef0123456789abcdef01234567"}`), evidenceDropCommit},

		// The detector group and its members.
		{"a detector alone", active1(evidenceFinding(`"detector":"gitleaks_rule"`)), evidenceDropDetectorGroup},
		{"a rule id alone", active1(evidenceFinding(`"rule_id":"generic-api-key"`)), evidenceDropDetectorGroup},
		{"an attribution alone", active1(evidenceFinding(`"attribution":"commit_hit"`)), evidenceDropDetectorGroup},
		{"a detector and a rule id without an attribution", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`)), evidenceDropDetectorGroup},
		{"a rule id and an attribution without a detector", active1(evidenceFinding(`"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`)), evidenceDropDetectorGroup},
		{"an unknown detector", active1(evidenceFinding(`"detector":"x"`, `"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`)), evidenceDropDetector},
		{"an empty rule id", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":""`, `"attribution":"detector_commit"`)), evidenceDropRuleID},
		{"a rule id with a space", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"a b"`, `"attribution":"detector_commit"`)), evidenceDropRuleID},
		{"a 65 character rule id", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"`+strings.Repeat("a", 65)+`"`, `"attribution":"detector_commit"`)), evidenceDropRuleID},
		{"a non-ASCII rule id", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"régle"`, `"attribution":"detector_commit"`)), evidenceDropRuleID},
		{"a rule id with a trailing newline", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key\n"`, `"attribution":"detector_commit"`)), evidenceDropRuleID},
		{"an object_change attribution", active1(exact("uzi-run-env", "object_change")), evidenceDropAttribution},
		{"an empty attribution", active1(exact("uzi-run-env", "")), evidenceDropAttribution},
		{"exact_value with a gitleaks rule id", active1(exact("generic-api-key", "commit_hit")), evidenceDropDetectorRule},
		{"gitleaks_rule with the run env rule id", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"uzi-run-env"`, `"attribution":"detector_commit"`)), evidenceDropDetectorRule},
		{"gitleaks_rule with the provider key rule id", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"uzi-provider-key"`, `"attribution":"detector_commit"`)), evidenceDropDetectorRule},
		{"exact_value with detector_commit", active1(exact("uzi-run-env", "detector_commit")), evidenceDropAttributionDetector},
		{"gitleaks_rule with path_change", active1(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`, `"attribution":"path_change"`)), evidenceDropAttributionDetector},

		// The variable.
		{"a lower case variable", active1(exact("uzi-run-env", "commit_hit", `"variable":"my_secret"`)), evidenceDropVariable},
		{"a variable starting with a digit", active1(exact("uzi-run-env", "commit_hit", `"variable":"1SECRET"`)), evidenceDropVariable},
		{"an empty variable", active1(exact("uzi-run-env", "commit_hit", `"variable":""`)), evidenceDropVariable},
		{"a 129 character variable", active1(exact("uzi-run-env", "commit_hit", `"variable":"`+strings.Repeat("A", 129)+`"`)), evidenceDropVariable},
		{"a variable with a hyphen", active1(exact("uzi-run-env", "commit_hit", `"variable":"MY-SECRET"`)), evidenceDropVariable},
		{"a variable with a trailing newline", active1(exact("uzi-run-env", "commit_hit", `"variable":"MY_SECRET\n"`)), evidenceDropVariable},
		{"a variable on a gitleaks finding", active1(gitleaks(`"variable":"MY_SECRET"`)), evidenceDropVariableRule},
		{"a variable on the provider key rule", active1(exact("uzi-provider-key", "commit_hit", `"variable":"MY_SECRET"`)), evidenceDropVariableRule},
		{"a variable alone", active1(evidenceFinding(`"variable":"MY_SECRET"`)), evidenceDropVariableRule},

		// The more count.
		{"more alone", active1(evidenceFinding(`"more":1`)), evidenceDropMoreDetector},
		{"more 0", active1(gitleaks(`"more":0`)), evidenceDropMore},
		{"more 1000", active1(gitleaks(`"more":1000`)), evidenceDropMore},
		{"more -1", active1(gitleaks(`"more":-1`)), evidenceDropMore},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev, code := recoveryWaitEvidenceOf(c.req)
			if ev != nil || code != c.code {
				t.Fatalf("got (%+v, %q), want (nil, %q)", ev, code, c.code)
			}
		})
	}
}

func TestRecoveryWaitEvidenceOfScrubDropsAreWhatTheyName(t *testing.T) {
	active := RecoveryDetailSecretRemediationActive
	// A rule id is untrusted free text: a token-shaped one drops the finding and keeps the reason.
	for name, rule := range map[string]string{
		"a GitLab token shape":    glpatShaped(),
		"a GitHub token shape":    "ghp" + "_" + "abcdefghij" + "klmnopqrst" + "uvwxyz0123",
		"a Slack token shape":     "xoxb" + "-" + "123456789012" + "-" + "abcdefghij",
		"an Anthropic key shape":  "sk" + "-ant-" + "abcdefghijklmnop",
		"a uzi CLI token shape":   "uzc" + "_" + "abcdefghij" + "klmnopqrst",
		"a GitHub fine-grained":   "github" + "_pat_" + "abcdefghij" + "klmnopqrst",
		"a token inside the rule": "rule-" + glpatShaped(),
	} {
		t.Run(name, func(t *testing.T) {
			req := evidenceRequest(active, `"finding_on_source"`,
				evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"`+rule+`"`, `"attribution":"detector_commit"`, `"more":2`))
			ev, code := recoveryWaitEvidenceOf(req)
			if code != evidenceDropRuleIDScrubbed {
				t.Fatalf("code = %q, want %q", code, evidenceDropRuleIDScrubbed)
			}
			if ev == nil || ev.Reason != "finding_on_source" || ev.Finding != nil {
				t.Fatalf("evidence = %+v, want the reason kept and the whole finding dropped", ev)
			}
			if got := fmt.Sprintf("%+v", ev); strings.Contains(got, rule) {
				t.Fatalf("the dropped rule id survived in the evidence: %s", got)
			}
		})
	}

	// scrubEvidenceFinding's variable arm: a token-shaped name is cleared and the rest kept.
	f := &RecoveryWaitFinding{Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-run-env", Attribution: "commit_hit", Variable: glpatShaped(), More: 4}
	keep, code := scrubEvidenceFinding(f)
	if !keep || code != evidenceDropVariableScrubbed || f.Variable != "" || f.More != 4 || f.RuleID != "uzi-run-env" {
		t.Fatalf("scrubEvidenceFinding = (%t, %q, %+v), want the variable cleared and the rest kept", keep, code, f)
	}
	clean := &RecoveryWaitFinding{Commit: evidenceTestCommit, Detector: "exact_value", RuleID: "uzi-run-env", Attribution: "commit_hit", Variable: "MY_SECRET"}
	if keep, code := scrubEvidenceFinding(clean); !keep || code != "" || clean.Variable != "MY_SECRET" {
		t.Fatalf("a clean finding changed: (%t, %q, %+v)", keep, code, clean)
	}

	// The variable arm is out of reach of the wire today: the grammar admits no lowercase letter and
	// no hyphen, and the scrub leaves every grammar-valid name alone.
	for _, name := range []string{"MY_SECRET", "_", "A", "GITHUB_TOKEN", "API_KEY_2", "X" + strings.Repeat("0", 127)} {
		if !evidenceVariableRE.MatchString(name) || ScrubUntrustedText(name) != name {
			t.Errorf("variable %q: grammar-valid %t, scrub-stable %t; want both true", name, evidenceVariableRE.MatchString(name), ScrubUntrustedText(name) == name)
		}
	}
}

// awsKeyIDShaped assembles an AWS access-key-id shape at runtime from fragments, so no token-shaped
// literal sits in source: prefix is "AK" (long-term) or "AS" (temporary), then IA and a 16 character body.
func awsKeyIDShaped(prefix, body string) string { return prefix + "IA" + body }

// A variable name containing an AWS access-key-id shape is omitted and the rest of the finding kept,
// by the validator's own deterministic check: ScrubUntrustedText has no AWS family, so the scrub step
// leaves every one of these names alone (asserted per row, so no row can pass through the scrub).
func TestRecoveryWaitEvidenceOfOmitsAnAWSKeyShapedVariable(t *testing.T) {
	const body = "IOSFODNN7EXAMPLE" // 16 characters
	cases := []struct {
		name     string
		variable string
		dropped  bool
	}{
		{"a long-term key id", awsKeyIDShaped("AK", body), true},
		{"a temporary key id", awsKeyIDShaped("AS", body), true},
		{"a key id inside a longer name", "MY_" + awsKeyIDShaped("AK", body) + "_SUFFIX", true},
		{"a temporary key id inside a longer name", "X" + awsKeyIDShaped("AS", body) + "9", true},
		{"a key id that runs on into more characters", awsKeyIDShaped("AK", body) + "EXTRA", true},
		{"a body one character short", awsKeyIDShaped("AK", body[:15]), false},
		{"another prefix", awsKeyIDShaped("AB", body), false},
		{"a prefix split by an underscore", "AK_IA" + body, false},
		{"an ordinary secret name", "AWS_ACCESS_KEY_ID", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !evidenceVariableRE.MatchString(c.variable) || ScrubUntrustedText(c.variable) != c.variable {
				t.Fatalf("the fixture must be a grammar-valid name the scrub leaves alone, so only the AWS check can drop it: %q", c.variable)
			}
			req := evidenceRequest(RecoveryDetailSecretRemediationActive, `"finding_on_source"`,
				evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"object_history"`, `"variable":"`+c.variable+`"`, `"more":4`))
			ev, code := recoveryWaitEvidenceOf(req)
			if ev == nil || ev.Reason != "finding_on_source" || ev.Finding == nil {
				t.Fatalf("evidence = %+v, want the reason and the finding kept", ev)
			}
			f := ev.Finding
			if f.Commit != evidenceTestCommit || f.Detector != "exact_value" || f.RuleID != "uzi-run-env" || f.Attribution != "object_history" || f.More != 4 {
				t.Fatalf("finding = %+v, want every member but the variable kept", f)
			}
			if c.dropped {
				if code != evidenceDropVariableKeyShaped || f.Variable != "" {
					t.Fatalf("got (variable %q, code %q), want the variable omitted under %q", f.Variable, code, evidenceDropVariableKeyShaped)
				}
				return
			}
			if code != "" || f.Variable != c.variable {
				t.Fatalf("got (variable %q, code %q), want the variable kept", f.Variable, code)
			}
		})
	}
}

// evidenceViolation is one wire form that breaks exactly the rule the CHECK constraint named by its
// map key enforces.
type evidenceViolation struct{ detail, reason, finding string }

// rrweWireViolations maps every CHECK constraint of migration 00593_run_recovery_wait_evidence.sql to
// the wire forms that violate it. The store LiveDB test recovery_wait_evidence_migration_livedb_test.go
// inserts the column forms of the same violations and asserts the constraint name.
func rrweWireViolations() map[string][]evidenceViolation {
	active, unknown := RecoveryDetailSecretRemediationActive, RecoveryDetailRemediationProofUnknown
	on := func(finding string) evidenceViolation {
		return evidenceViolation{active, `"finding_on_source"`, finding}
	}
	g := func(rule, attribution string, extra ...string) string {
		return evidenceFinding(append([]string{`"detector":"gitleaks_rule"`, `"rule_id":"` + rule + `"`, `"attribution":"` + attribution + `"`}, extra...)...)
	}
	x := func(rule, attribution string, extra ...string) string {
		return evidenceFinding(append([]string{`"detector":"exact_value"`, `"rule_id":"` + rule + `"`, `"attribution":"` + attribution + `"`}, extra...)...)
	}
	return map[string][]evidenceViolation{
		"rrwe_reason_check": {{active, `"other"`, ""}, {active, `""`, ""}},
		"rrwe_commit_check": {
			on(`{"commit":"0123456789AB"}`), on(`{"commit":"0123456789a"}`), on(`{"commit":"0123456789abc"}`), on(`{"commit":"0123456789ag"}`),
		},
		"rrwe_detector_check": {on(evidenceFinding(`"detector":"x"`, `"rule_id":"generic-api-key"`, `"attribution":"commit_hit"`))},
		"rrwe_rule_id_check": {
			on(g("a b", "detector_commit")), on(g("", "detector_commit")), on(g(strings.Repeat("a", 65), "detector_commit")),
		},
		"rrwe_attribution_check": {on(x("uzi-run-env", "object_change"))},
		"rrwe_variable_check": {
			on(x("uzi-run-env", "commit_hit", `"variable":"my_secret"`)), on(x("uzi-run-env", "commit_hit", `"variable":"1A"`)),
			on(x("uzi-run-env", "commit_hit", `"variable":"`+strings.Repeat("A", 129)+`"`)),
		},
		"rrwe_more_check":             {on(g("generic-api-key", "detector_commit", `"more":0`)), on(g("generic-api-key", "detector_commit", `"more":1000`))},
		"rrwe_proof_no_finding_check": {{unknown, `"proof_unavailable"`, evidenceFinding()}},
		"rrwe_commit_required_check": {
			on(`{"detector":"gitleaks_rule","rule_id":"generic-api-key","attribution":"detector_commit"}`),
			on(`{"more":1}`), on(`{"variable":"MY_SECRET"}`),
		},
		"rrwe_detector_group_check": {
			on(evidenceFinding(`"detector":"gitleaks_rule"`)),
			on(evidenceFinding(`"detector":"gitleaks_rule"`, `"rule_id":"generic-api-key"`)),
			on(evidenceFinding(`"rule_id":"generic-api-key"`, `"attribution":"detector_commit"`)),
			on(evidenceFinding(`"attribution":"commit_hit"`)),
		},
		"rrwe_more_detector_check": {on(evidenceFinding(`"more":1`))},
		"rrwe_variable_rule_check": {
			on(g("generic-api-key", "detector_commit", `"variable":"MY_SECRET"`)),
			on(x("uzi-provider-key", "commit_hit", `"variable":"MY_SECRET"`)),
			on(evidenceFinding(`"variable":"MY_SECRET"`)),
		},
		"rrwe_exact_value_rule_check": {
			on(x("generic-api-key", "commit_hit")), on(g("uzi-run-env", "detector_commit")), on(g("uzi-provider-key", "detector_commit")),
		},
		"rrwe_detector_commit_check": {on(x("uzi-run-env", "detector_commit")), on(g("generic-api-key", "path_change"))},
	}
}

// rrweWireExempt names the constraints no wire member can violate, each with its reason.
var rrweWireExempt = map[string]string{
	"rrwe_count_check": "recovery_wait_count is the park's own episode, stamped by the server from the RETURNING row; no wire member carries it",
}

func rrweMigrationText(t *testing.T) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "store", "migrations", "*_run_recovery_wait_evidence.sql"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("migration run_recovery_wait_evidence: paths=%v err=%v, want exactly one file", paths, err)
	}
	b, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRecoveryWaitEvidenceOfRejectsEveryCheckViolation is the parity guard between the worker-input
// validator and the table's CHECKs: every named constraint of the migration has violating wire forms,
// each is refused by the validator before it can reach the table, and a constraint added to the
// migration without a fixture here fails the test.
func TestRecoveryWaitEvidenceOfRejectsEveryCheckViolation(t *testing.T) {
	violations := rrweWireViolations()
	named := regexp.MustCompile(`CONSTRAINT (rrwe_[a-z0-9_]+) CHECK`).FindAllStringSubmatch(rrweMigrationText(t), -1)
	if len(named) == 0 {
		t.Fatal("no rrwe_* constraint found in the migration")
	}
	var inMigration []string
	for _, m := range named {
		inMigration = append(inMigration, m[1])
		if _, ok := violations[m[1]]; !ok && rrweWireExempt[m[1]] == "" {
			t.Errorf("constraint %s has no violating wire fixture and no documented exemption", m[1])
		}
	}
	sort.Strings(inMigration)
	for name := range violations {
		if i := sort.SearchStrings(inMigration, name); i == len(inMigration) || inMigration[i] != name {
			t.Errorf("fixture names constraint %s, which the migration does not define", name)
		}
	}
	for name := range rrweWireExempt {
		if i := sort.SearchStrings(inMigration, name); i == len(inMigration) || inMigration[i] != name {
			t.Errorf("exemption names constraint %s, which the migration does not define", name)
		}
	}
	for name, list := range violations {
		for i, v := range list {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				ev, code := recoveryWaitEvidenceOf(evidenceRequest(v.detail, v.reason, v.finding))
				if ev != nil || code == "" {
					t.Fatalf("a %s violation reached the table: got (%+v, %q), want it refused", name, ev, code)
				}
			})
		}
	}
}

// TestRecoveryWaitEvidenceGrammarsMatchTheMigration keeps each Go grammar equal to the regular
// expression of its CHECK, character for character.
func TestRecoveryWaitEvidenceGrammarsMatchTheMigration(t *testing.T) {
	sql := rrweMigrationText(t)
	for column, re := range map[string]*regexp.Regexp{
		"finding_commit":   evidenceCommitRE,
		"finding_rule_id":  evidenceRuleIDRE,
		"finding_variable": evidenceVariableRE,
	} {
		m := regexp.MustCompile(column + ` ~ '([^']+)'`).FindStringSubmatch(sql)
		if m == nil {
			t.Fatalf("no regular-expression CHECK on %s in the migration", column)
		}
		if m[1] != re.String() {
			t.Errorf("%s: the migration CHECK is %q, the Go grammar is %q", column, m[1], re.String())
		}
	}
}

// evidenceStore is a Store whose evidence upsert is observable and can be made to fail, hang or panic.
type evidenceStore struct {
	Store
	params   []store.UpsertRunRecoveryWaitEvidenceParams
	deadline []time.Time
	hadErr   []error
	rows     int64
	err      error
	panics   bool
	block    bool
}

func (s *evidenceStore) UpsertRunRecoveryWaitEvidence(ctx context.Context, p store.UpsertRunRecoveryWaitEvidenceParams) (int64, error) {
	s.params = append(s.params, p)
	d, _ := ctx.Deadline()
	s.deadline = append(s.deadline, d)
	s.hadErr = append(s.hadErr, ctx.Err())
	if s.panics {
		panic("boom")
	}
	if s.block {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return s.rows, s.err
}

// The after-response job is a best-effort side effect: whatever its write does, it never panics out of
// the job, runs under its own deadline whatever the request's context did, and writes the stamp and
// columns it was handed.
func TestQueueRecoveryWaitEvidenceJobContract(t *testing.T) {
	parked := store.Run{ID: uuid.New(), RecoveryWaitCount: 4}
	req := evidenceRequest(RecoveryDetailSecretRemediationActive, `"finding_on_source"`,
		evidenceFinding(`"detector":"exact_value"`, `"rule_id":"uzi-run-env"`, `"attribution":"object_history"`, `"variable":"MY_SECRET"`, `"more":7`))
	setup := func(st *evidenceStore) (*Service, *recordingRunner) {
		rr := &recordingRunner{}
		return &Service{q: st, background: rr.dispatch}, rr
	}

	t.Run("writes the park's own stamp and every column after the flush", func(t *testing.T) {
		st := &evidenceStore{rows: 1}
		s, rr := setup(st)
		ctx, flush := WithAfterResponse(context.Background())
		s.queueRecoveryWaitEvidence(ctx, req, parked)
		if len(st.params) != 0 || rr.count() != 0 {
			t.Fatalf("the job ran or was dispatched before the flush: writes=%d dispatched=%d", len(st.params), rr.count())
		}
		flush()
		rr.runAll()
		if len(st.params) != 1 {
			t.Fatalf("%d write(s), want 1", len(st.params))
		}
		p := st.params[0]
		if p.RunID != parked.ID || p.Stamp != 4 || p.Reason != "finding_on_source" || p.FindingCommit.String != evidenceTestCommit ||
			p.FindingDetector.String != "exact_value" || p.FindingRuleID.String != "uzi-run-env" || p.FindingAttribution.String != "object_history" ||
			p.FindingVariable.String != "MY_SECRET" || !p.FindingMore.Valid || p.FindingMore.Int32 != 7 {
			t.Fatalf("params = %+v", p)
		}
	})

	t.Run("a reason-only record leaves every finding column NULL", func(t *testing.T) {
		st := &evidenceStore{rows: 1}
		s, rr := setup(st)
		s.queueRecoveryWaitEvidence(context.Background(), evidenceRequest(RecoveryDetailRemediationProofUnknown, `"proof_unavailable"`, ""), parked)
		rr.runAll()
		if len(st.params) != 1 {
			t.Fatalf("%d write(s), want 1", len(st.params))
		}
		p := st.params[0]
		if p.Reason != "proof_unavailable" || p.FindingCommit.Valid || p.FindingDetector.Valid || p.FindingRuleID.Valid || p.FindingAttribution.Valid || p.FindingVariable.Valid || p.FindingMore.Valid {
			t.Fatalf("params = %+v", p)
		}
	})

	t.Run("no job without evidence, with a refused value or for another cause", func(t *testing.T) {
		other := req
		other.RecoveryCause = strPtr(recoveryCauseRetainedRecoveryExhausted)
		for name, r := range map[string]StateRequest{
			"no evidence":   evidenceRequest(RecoveryDetailSecretRemediationActive, "", ""),
			"a bad reason":  evidenceRequest(RecoveryDetailSecretRemediationActive, `"other"`, ""),
			"a pairing":     evidenceRequest(RecoveryDetailRemediationProofUnknown, `"finding_on_source"`, ""),
			"another cause": other,
		} {
			st := &evidenceStore{rows: 1}
			s, rr := setup(st)
			s.queueRecoveryWaitEvidence(context.Background(), r, parked)
			if rr.count() != 0 || len(st.params) != 0 {
				t.Errorf("%s: dispatched=%d writes=%d, want no job", name, rr.count(), len(st.params))
			}
		}
	})

	t.Run("a cancelled request cannot cancel the write, which carries its own short deadline", func(t *testing.T) {
		st := &evidenceStore{rows: 1}
		s, rr := setup(st)
		ctx, cancel := context.WithCancel(context.Background())
		s.queueRecoveryWaitEvidence(ctx, req, parked)
		cancel()
		start := time.Now()
		rr.runAll()
		if len(st.params) != 1 || st.hadErr[0] != nil {
			t.Fatalf("writes=%d ctx errors=%v, want one write whose context was not cancelled", len(st.params), st.hadErr)
		}
		if d := st.deadline[0]; d.IsZero() || d.Sub(start) > recoveryWaitEvidenceTimeout+time.Second {
			t.Fatalf("the write's deadline = %v, want about %v from the start", d, recoveryWaitEvidenceTimeout)
		}
	})

	t.Run("an error, a no-op, a timeout and a panic never escape the job", func(t *testing.T) {
		for name, st := range map[string]*evidenceStore{
			"error":   {err: errors.New("boom")},
			"no-op":   {rows: 0},
			"panic":   {panics: true},
			"timeout": {block: true},
		} {
			s, rr := setup(st)
			s.queueRecoveryWaitEvidence(context.Background(), req, parked)
			done := make(chan struct{})
			go func() {
				defer close(done)
				rr.runAll()
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: the job did not return", name)
			}
			if len(st.params) != 1 {
				t.Errorf("%s: %d write(s), want exactly one and no retry", name, len(st.params))
			}
		}
	})
}

// A serialization failure (SQLSTATE 40001) of the evidence write means the run moved under it: it is
// logged as the no-op it is, never as a failed write. Every other error keeps the failed-write
// message. Whatever the error, the log carries the run id and none of the error's text.
func TestStoreRecoveryWaitEvidenceLogsASerializationFailureAsANoOp(t *testing.T) {
	const noOpMessage = "write was a no-op (serialization failure)"
	const failedMessage = "recovery wait evidence: write failed"
	const errorText = "sentinel-error-text-that-must-not-be-logged"
	parked := store.Run{ID: uuid.New(), RecoveryWaitCount: 2}
	req := evidenceRequest(RecoveryDetailRemediationProofUnknown, `"proof_unavailable"`, "")
	logsOf := func(err error) string {
		t.Helper()
		var logs bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(old)
		rr := &recordingRunner{}
		s := &Service{q: &evidenceStore{err: err}, background: rr.dispatch}
		s.queueRecoveryWaitEvidence(context.Background(), req, parked)
		rr.runAll()
		return logs.String()
	}

	for name, err := range map[string]error{
		"a bare 40001":    &pgconn.PgError{Code: "40001", Message: errorText},
		"a wrapped 40001": fmt.Errorf("upsert: %w", &pgconn.PgError{Code: "40001", Message: errorText}),
	} {
		t.Run(name, func(t *testing.T) {
			got := logsOf(err)
			if !strings.Contains(got, noOpMessage) {
				t.Fatalf("a 40001 was not logged as a no-op: %s", got)
			}
			if strings.Contains(got, failedMessage) {
				t.Errorf("a 40001 was logged as a failed write: %s", got)
			}
			if !strings.Contains(got, parked.ID.String()) || strings.Contains(got, errorText) {
				t.Errorf("the log must carry the run id and not the error text: %s", got)
			}
		})
	}

	// The paired controls: another SQLSTATE and a plain error stay a failed write.
	for name, err := range map[string]error{
		"another SQLSTATE": &pgconn.PgError{Code: "23503", Message: errorText},
		"a plain error":    errors.New(errorText),
	} {
		t.Run(name, func(t *testing.T) {
			got := logsOf(err)
			if !strings.Contains(got, failedMessage) {
				t.Fatalf("the error was not logged as a failed write: %s", got)
			}
			if strings.Contains(got, noOpMessage) {
				t.Errorf("a non-40001 error was logged as a no-op: %s", got)
			}
			if !strings.Contains(got, parked.ID.String()) || strings.Contains(got, errorText) {
				t.Errorf("the log must carry the run id and not the error text: %s", got)
			}
		})
	}
}
