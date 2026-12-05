package main

// remediation_evidence_test.go covers the owner-only remediation evidence of an adoption-refusal park
// (issue #4918): the closed-set reason and the one redacted finding the single-run read carries for a run
// parked at retained_recovery_adoption_failed with the secret_remediation_active or
// remediation_proof_unknown detail. The seams are the ones the surfaces use: the `uzi run get` rows, the
// recovery-pane lines of the TUI, the follow notice, and `uzi run recovery` (human and --json).

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

const remediationTestCommit = "0123456789ab"

// remediationRun is a run parked at an adoption refusal with the given detail and evidence. An empty
// reason leaves the reason absent, a nil finding leaves the finding absent.
func remediationRun(detail, reason string, finding *apitypes.RecoveryWaitFindingDTO) apitypes.RunDTO {
	r := retainedRecoveryRun("adoption/held")
	if detail != "" {
		r.RecoveryWaitDetail = strPtrT(detail)
	}
	if reason != "" {
		r.RecoveryWaitReason = strPtrT(reason)
	}
	r.RecoveryWaitFinding = finding
	return r
}

func activeRemediationRun(reason string, finding *apitypes.RecoveryWaitFindingDTO) apitypes.RunDTO {
	return remediationRun(recoveryDetailSecretRemediationActive, reason, finding)
}

func gitleaksFinding(attribution string) *apitypes.RecoveryWaitFindingDTO {
	return &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit, Detector: strPtrT("gitleaks_rule"),
		RuleID: strPtrT("generic-api-key"), Attribution: strPtrT(attribution)}
}

func exactFinding(rule, attribution string, variable *string) *apitypes.RecoveryWaitFindingDTO {
	return &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit, Detector: strPtrT("exact_value"),
		RuleID: strPtrT(rule), Attribution: strPtrT(attribution), Variable: variable}
}

func gitleaksWithRule(id string) *apitypes.RecoveryWaitFindingDTO {
	f := gitleaksFinding("object_history")
	f.RuleID = &id
	return f
}

func gitleaksWithCommit(commit string) *apitypes.RecoveryWaitFindingDTO {
	f := gitleaksFinding("commit_hit")
	f.Commit = commit
	return f
}

func withMore(f *apitypes.RecoveryWaitFindingDTO, n int) *apitypes.RecoveryWaitFindingDTO {
	f.More = &n
	return f
}

func commitOnly() *apitypes.RecoveryWaitFindingDTO {
	return &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit}
}

// flatTUI is the recovery pane's text with every row break read as a space, which is how a wrapped row
// reads back into the line it came from.
func flatTUI(r apitypes.RunDTO) string {
	return strings.Join(strings.Fields(strings.Join(recoveryDecisionTUILines(r), "\n")), " ")
}

// remediationRowValue returns the value of a REMEDIATION_* row and whether the row exists.
func remediationRowValue(r apitypes.RunDTO, label string) (string, bool) {
	for _, row := range remediationEvidenceRows(r) {
		if row[0] == label {
			return row[1], true
		}
	}
	return "", false
}

// requireNoControls fails on a control or format rune in text. A newline is the one line break the
// callers' own layout may contain.
func requireNoControls(t *testing.T, where, text string) {
	t.Helper()
	for _, r := range text {
		if r == '\n' {
			continue
		}
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			t.Errorf("%s carries the control or format rune %U: %q", where, r, text)
			return
		}
	}
}

const (
	remSentenceFinding    = "A secret-scan finding on the retained source."
	remSentenceReachable  = "A restricted commit is reachable from the retained source."
	remSentenceRelatedTip = "A restricted commit is reachable from a related tip the guard must prove."
	remSentenceProof      = "The remediation proof was unavailable (missing, untrusted, unknown or stale)."
)

// Every finding shape, attribution qualifier and fixed phrase, on every surface that draws the line.
func TestRemediationFindingLines(t *testing.T) {
	const gl = "Gitleaks rule generic-api-key"
	const at = "commit 0123456789ab"
	cases := []struct {
		name    string
		reason  string
		detail  string
		finding *apitypes.RecoveryWaitFindingDTO
		want    string
	}{
		{"object history", "finding_on_source", recoveryDetailSecretRemediationActive, gitleaksFinding("object_history"),
			gl + " · " + at + " · commit returned by object-history lookup · path withheld"},
		{"scanned tip", "finding_on_source", recoveryDetailSecretRemediationActive, gitleaksFinding("scanned_tip"),
			gl + " · " + at + " · scanned tip, introducing commit unknown · path withheld"},
		{"path change", "finding_on_source", recoveryDetailSecretRemediationActive, gitleaksFinding("path_change"),
			gl + " · " + at + " · commit changes this path, introducing commit unknown · path withheld"},
		{"commit hit has no qualifier", "finding_on_source", recoveryDetailSecretRemediationActive, gitleaksFinding("commit_hit"),
			gl + " · " + at + " · path withheld"},
		{"detector commit has no qualifier", "finding_on_source", recoveryDetailSecretRemediationActive, gitleaksFinding("detector_commit"),
			gl + " · " + at + " · path withheld"},
		{"provider key", "finding_on_source", recoveryDetailSecretRemediationActive, exactFinding("uzi-provider-key", "commit_hit", nil),
			"exact-value match of the provider key · " + at + " · path withheld"},
		{"run variable named", "finding_on_source", recoveryDetailSecretRemediationActive,
			exactFinding("uzi-run-env", "scanned_tip", strPtrT("DB_PASSWORD")),
			"exact-value match of run variable DB_PASSWORD · " + at + " · scanned tip, introducing commit unknown · path withheld"},
		{"run variable unnamed", "finding_on_source", recoveryDetailSecretRemediationActive, exactFinding("uzi-run-env", "commit_hit", nil),
			"exact-value match of a run variable · " + at + " · path withheld"},
		{"more", "finding_on_source", recoveryDetailSecretRemediationActive, withMore(gitleaksFinding("object_history"), 3),
			gl + " · " + at + " · commit returned by object-history lookup · path withheld · and 3 more"},
		{"more zero is not shown", "finding_on_source", recoveryDetailSecretRemediationActive, withMore(gitleaksFinding("commit_hit"), 0),
			gl + " · " + at + " · path withheld"},
		{"more 999 is shown", "finding_on_source", recoveryDetailSecretRemediationActive, withMore(gitleaksFinding("commit_hit"), 999),
			gl + " · " + at + " · path withheld · and 999 more"},
		{"more over the bound is not shown", "finding_on_source", recoveryDetailSecretRemediationActive, withMore(gitleaksFinding("commit_hit"), 1000),
			gl + " · " + at + " · path withheld"},
		{"restricted reachable with detector", "restricted_root_reachable", recoveryDetailSecretRemediationActive, gitleaksFinding("object_history"),
			"restricted commit 0123456789ab · earlier finding: " + gl + " · commit returned by object-history lookup · path withheld"},
		{"restricted related tip with detector and no qualifier", "restricted_root_on_related_tip", recoveryDetailSecretRemediationActive,
			exactFinding("uzi-provider-key", "commit_hit", nil),
			"restricted commit 0123456789ab · earlier finding: exact-value match of the provider key · path withheld"},
		{"restricted ignores more", "restricted_root_reachable", recoveryDetailSecretRemediationActive, withMore(gitleaksFinding("path_change"), 4),
			"restricted commit 0123456789ab · earlier finding: " + gl + " · commit changes this path, introducing commit unknown · path withheld"},
		{"restricted reachable commit only", "restricted_root_reachable", recoveryDetailSecretRemediationActive, commitOnly(),
			"restricted commit 0123456789ab · detector unavailable · path withheld"},
		{"restricted related tip commit only", "restricted_root_on_related_tip", recoveryDetailSecretRemediationActive, commitOnly(),
			"restricted commit 0123456789ab · detector unavailable · path withheld"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := remediationRun(tc.detail, tc.reason, tc.finding)
			if got, ok := remediationRowValue(r, "REMEDIATION_FINDING"); !ok || got != tc.want {
				t.Errorf("REMEDIATION_FINDING = %q (present %v), want %q", got, ok, tc.want)
			}
			if lines := remediationEvidenceLines(r); !slices.Contains(lines, tc.want) {
				t.Errorf("follow lines %q lack %q", lines, tc.want)
			}
			if !strings.Contains(flatTUI(r), tc.want) {
				t.Errorf("TUI pane %q lacks %q", recoveryDecisionTUILines(r), tc.want)
			}
		})
	}
}

// The further-findings count is bounded the same way on every surface the CLI prints.
func TestRemediationFindingMoreBoundAllSurfaces(t *testing.T) {
	for _, tc := range []struct {
		n       int
		present bool
	}{{1000, false}, {999, true}} {
		tail := "and " + itoa(tc.n) + " more"
		r := remediationRun(recoveryDetailSecretRemediationActive, "finding_on_source", withMore(gitleaksFinding("commit_hit"), tc.n))
		row, ok := remediationRowValue(r, "REMEDIATION_FINDING")
		if !ok {
			t.Fatalf("more %d: REMEDIATION_FINDING row missing", tc.n)
		}
		for name, text := range map[string]string{
			"row":   row,
			"lines": strings.Join(remediationEvidenceLines(r), "\n"),
			"tui":   flatTUI(r),
		} {
			if got := strings.Contains(text, tail); got != tc.present {
				t.Errorf("more %d: %s contains %q = %v, want %v (%q)", tc.n, name, tail, got, tc.present, text)
			}
		}
	}
}

// Each reason has its exact sentence in the REMEDIATION_REASON cell (reason, then sentence) and as a
// TUI line. proof_unavailable takes no finding even when the server sent one.
func TestRemediationReasonSentences(t *testing.T) {
	for _, tc := range []struct {
		reason, detail, sentence string
		finding                  bool
	}{
		{"finding_on_source", recoveryDetailSecretRemediationActive, remSentenceFinding, true},
		{"restricted_root_reachable", recoveryDetailSecretRemediationActive, remSentenceReachable, true},
		{"restricted_root_on_related_tip", recoveryDetailSecretRemediationActive, remSentenceRelatedTip, true},
		{"proof_unavailable", recoveryDetailRemediationProofUnknown, remSentenceProof, false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			r := remediationRun(tc.detail, tc.reason, gitleaksFinding("commit_hit"))
			if got, _ := remediationRowValue(r, "REMEDIATION_REASON"); got != tc.reason+" · "+tc.sentence {
				t.Errorf("REMEDIATION_REASON = %q, want %q", got, tc.reason+" · "+tc.sentence)
			}
			tui := recoveryDecisionTUILines(r)
			if !strings.Contains(flatTUI(r), tc.sentence) {
				t.Errorf("TUI lines %q lack the sentence", tui)
			}
			_, hasFinding := remediationRowValue(r, "REMEDIATION_FINDING")
			if hasFinding != tc.finding {
				t.Errorf("finding row present = %v, want %v", hasFinding, tc.finding)
			}
			joined := strings.Join(tui, "\n")
			if strings.Contains(joined, "path withheld") != tc.finding || strings.Contains(joined, remediationTestCommit) != tc.finding {
				t.Errorf("TUI finding presence = %v, want %v:\n%s", strings.Contains(joined, "path withheld"), tc.finding, joined)
			}
		})
	}
}

// The fallbacks: no reason, an unknown reason, an active reason without a finding and a finding record
// the client cannot read. None prints a raw value, and a finding row exists only with an active reason.
func TestRemediationFallbacks(t *testing.T) {
	const unavailable = "Reason not shown: not recorded for this hold, or visible to the run owner only."
	const missing = "Finding not recorded (detector and commit unavailable)."
	const malformed = "Finding record in an unrecognised format."
	t.Run("no reason on either detail", func(t *testing.T) {
		for _, detail := range []string{recoveryDetailSecretRemediationActive, recoveryDetailRemediationProofUnknown} {
			r := remediationRun(detail, "", nil)
			if got, ok := remediationRowValue(r, "REMEDIATION_REASON"); !ok || got != unavailable {
				t.Errorf("%s: REMEDIATION_REASON = %q (present %v), want the fallback alone", detail, got, ok)
			}
			if _, ok := remediationRowValue(r, "REMEDIATION_FINDING"); ok {
				t.Errorf("%s: a finding row without a reason", detail)
			}
			if !strings.Contains(flatTUI(r), unavailable) {
				t.Errorf("%s: TUI lines lack the fallback", detail)
			}
		}
	})
	t.Run("finding without a reason is not shown", func(t *testing.T) {
		r := activeRemediationRun("", gitleaksFinding("commit_hit"))
		if _, ok := remediationRowValue(r, "REMEDIATION_FINDING"); ok {
			t.Error("a finding row without a reason")
		}
		if joined := strings.Join(recoveryDecisionTUILines(r), "\n"); strings.Contains(joined, "path withheld") || strings.Contains(joined, "generic-api-key") {
			t.Errorf("a finding without a reason reached the TUI: %s", joined)
		}
	})
	t.Run("unknown reason reads as absent", func(t *testing.T) {
		r := activeRemediationRun("brand_new_reason", gitleaksFinding("commit_hit"))
		got, _ := remediationRowValue(r, "REMEDIATION_REASON")
		if got != unavailable {
			t.Errorf("REMEDIATION_REASON = %q, want the fallback alone", got)
		}
		if _, ok := remediationRowValue(r, "REMEDIATION_FINDING"); ok {
			t.Error("a finding row for an unknown reason")
		}
		all := strings.Join(slices.Concat(remediationEvidenceLines(r), recoveryDecisionTUILines(r)), "\n")
		if strings.Contains(all, "brand_new_reason") || strings.Contains(all, "path withheld") {
			t.Errorf("unknown reason printed or its finding shown: %s", all)
		}
	})
	t.Run("active reason without a finding", func(t *testing.T) {
		for _, reason := range []string{"finding_on_source", "restricted_root_reachable", "restricted_root_on_related_tip"} {
			r := activeRemediationRun(reason, nil)
			if got, ok := remediationRowValue(r, "REMEDIATION_FINDING"); !ok || got != missing {
				t.Errorf("%s: REMEDIATION_FINDING = %q (present %v), want %q", reason, got, ok, missing)
			}
			if !strings.Contains(flatTUI(r), missing) {
				t.Errorf("%s: TUI lines lack %q", reason, missing)
			}
		}
	})
	t.Run("unrecognised finding record", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			reason  string
			finding *apitypes.RecoveryWaitFindingDTO
		}{
			{"unknown detector", "finding_on_source", &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit,
				Detector: strPtrT("future_detector"), RuleID: strPtrT("generic-api-key"), Attribution: strPtrT("commit_hit")}},
			{"unknown attribution", "finding_on_source", &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit,
				Detector: strPtrT("gitleaks_rule"), RuleID: strPtrT("generic-api-key"), Attribution: strPtrT("future_kind")}},
			{"detector without rule and attribution", "finding_on_source", &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit,
				Detector: strPtrT("gitleaks_rule")}},
			{"rule without detector", "restricted_root_reachable", &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit,
				RuleID: strPtrT("generic-api-key"), Attribution: strPtrT("commit_hit")}},
			{"attribution alone", "restricted_root_on_related_tip", &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit,
				Attribution: strPtrT("scanned_tip")}},
			{"unknown exact-value rule", "finding_on_source", exactFinding("uzi-future-rule", "commit_hit", nil)},
			{"finding on source without a detector", "finding_on_source", commitOnly()},
			{"commit outside the grammar", "finding_on_source", &apitypes.RecoveryWaitFindingDTO{Commit: "not-a-commit",
				Detector: strPtrT("gitleaks_rule"), RuleID: strPtrT("generic-api-key"), Attribution: strPtrT("commit_hit")}},
			{"empty commit", "restricted_root_reachable", &apitypes.RecoveryWaitFindingDTO{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := activeRemediationRun(tc.reason, tc.finding)
				if got, ok := remediationRowValue(r, "REMEDIATION_FINDING"); !ok || got != malformed {
					t.Errorf("REMEDIATION_FINDING = %q (present %v), want %q", got, ok, malformed)
				}
				joined := strings.Join(slices.Concat(remediationEvidenceLines(r), recoveryDecisionTUILines(r)), "\n")
				for _, raw := range []string{"future_detector", "future_kind", "uzi-future-rule", "not-a-commit", "path withheld"} {
					if strings.Contains(joined, raw) {
						t.Errorf("unrecognised record printed %q: %s", raw, joined)
					}
				}
			})
		}
	})
}

// A park that carries no evidence keeps its generic copy byte for byte, whatever the evidence fields hold:
// a NULL or unknown detail, source_end_declined, another cause with the detail, and a run no longer parked.
// Each is paired with the same run at an applying detail, so the absence is not an inert fixture.
func TestRemediationEvidenceOnlyForTheTwoDetails(t *testing.T) {
	finding := gitleaksFinding("object_history")
	bare := func(detail string) apitypes.RunDTO {
		r := retainedRecoveryRun("adoption/held")
		if detail != "" {
			r.RecoveryWaitDetail = strPtrT(detail)
		}
		return r
	}
	withEvidence := func(r apitypes.RunDTO) apitypes.RunDTO {
		r.RecoveryWaitReason = strPtrT("finding_on_source")
		r.RecoveryWaitFinding = finding
		return r
	}
	for _, tc := range []struct {
		name string
		run  apitypes.RunDTO
	}{
		{"null detail", bare("")},
		{"unrecognised detail", bare("raw-new-value")},
		{"source end declined", bare(recoveryDetailSourceEndDeclined)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirty := withEvidence(tc.run)
			if rows := remediationEvidenceRows(dirty); rows != nil {
				t.Errorf("evidence rows for a park without the detail: %v", rows)
			}
			if lines := remediationEvidenceLines(dirty); lines != nil {
				t.Errorf("evidence lines for a park without the detail: %v", lines)
			}
			if !reflect.DeepEqual(recoveryDecisionTUILines(dirty), recoveryDecisionTUILines(tc.run)) {
				t.Errorf("generic TUI copy changed:\n%q\nvs\n%q", recoveryDecisionTUILines(dirty), recoveryDecisionTUILines(tc.run))
			}
			if !reflect.DeepEqual(workerExhaustionRows(dirty), workerExhaustionRows(tc.run)) ||
				recoveryDecisionLine(dirty) != recoveryDecisionLine(tc.run) {
				t.Error("generic rows or line changed")
			}
		})
	}
	t.Run("other cause with the detail", func(t *testing.T) {
		r := withEvidence(retainedRecoveryRun("held"))
		r.RecoveryWaitDetail = strPtrT(recoveryDetailSecretRemediationActive)
		if remediationEvidenceRows(r) != nil || remediationEvidenceLines(r) != nil {
			t.Error("evidence shown for a retained_recovery_exhausted park")
		}
	})
	t.Run("run no longer parked", func(t *testing.T) {
		r := withEvidence(bare(recoveryDetailSecretRemediationActive))
		r.Status = "running"
		if remediationEvidenceRows(r) != nil || remediationEvidenceLines(r) != nil {
			t.Error("evidence shown for a running run")
		}
	})
	for _, detail := range []string{recoveryDetailSecretRemediationActive, recoveryDetailRemediationProofUnknown} {
		t.Run("positive control "+detail, func(t *testing.T) {
			r := withEvidence(bare(detail))
			evidence := remediationEvidenceTUILines(r)
			if remediationEvidenceRows(r) == nil || len(evidence) == 0 {
				t.Fatal("the applying detail shows no evidence")
			}
			// The pane ends with the historical recovery evidence and then the remediation evidence.
			pane := recoveryDecisionTUILines(r)
			head := pane[:len(pane)-len(evidence)]
			history := workerExhaustionEvidence(r)
			if !reflect.DeepEqual(pane[len(head):], evidence) || len(head) < len(history) ||
				!reflect.DeepEqual(head[len(head)-len(history):], history) {
				t.Errorf("pane does not end with the historical then the remediation evidence:\n%q", pane)
			}
		})
	}
}

// `uzi run get` human rows and --json, and a non-owner read that carries the detail without the evidence.
func TestRemediationEvidenceRunGet(t *testing.T) {
	get := func(t *testing.T, r apitypes.RunDTO, args ...string) (string, string) {
		t.Helper()
		out, errout, code := runCLI(t, fakeEnv(&uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{"r1": r}}), append([]string{"run", "get", "r1"}, args...)...)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errout)
		}
		return out, errout
	}
	t.Run("owner read", func(t *testing.T) {
		r := activeRemediationRun("finding_on_source", withMore(gitleaksFinding("scanned_tip"), 2))
		out, _ := get(t, r)
		requireWorkerCopy(t, out, "REMEDIATION_REASON", "finding_on_source · "+remSentenceFinding, "REMEDIATION_FINDING",
			"Gitleaks rule generic-api-key · commit 0123456789ab · scanned tip, introducing commit unknown · path withheld · and 2 more")
	})
	t.Run("proof unknown has no finding row", func(t *testing.T) {
		r := remediationRun(recoveryDetailRemediationProofUnknown, "proof_unavailable", nil)
		out, _ := get(t, r)
		requireWorkerCopy(t, out, "REMEDIATION_REASON", "proof_unavailable · "+remSentenceProof)
		if strings.Contains(out, "REMEDIATION_FINDING") {
			t.Errorf("finding row for proof_unavailable: %s", out)
		}
	})
	t.Run("non-owner read carries the fallback", func(t *testing.T) {
		r := activeRemediationRun("", nil)
		out, _ := get(t, r)
		requireWorkerCopy(t, out, "REMEDIATION_REASON", "Reason not shown: not recorded for this hold, or visible to the run owner only.")
		if strings.Contains(out, "REMEDIATION_FINDING") {
			t.Errorf("finding row without evidence: %s", out)
		}
		js, _ := get(t, r, "--json")
		if strings.Contains(js, "recovery_wait_reason") || strings.Contains(js, "recovery_wait_finding") {
			t.Errorf("--json invented evidence fields: %s", js)
		}
	})
	t.Run("null detail keeps the generic rows", func(t *testing.T) {
		r := remediationRun("", "finding_on_source", gitleaksFinding("commit_hit"))
		out, _ := get(t, r)
		requireWorkerCopy(t, out, "RETAINED_RECOVERY", "another recovery episode")
		if strings.Contains(out, "REMEDIATION_") {
			t.Errorf("remediation rows for a NULL detail: %s", out)
		}
	})
	t.Run("json carries the DTO values", func(t *testing.T) {
		r := activeRemediationRun("future_reason", withMore(exactFinding("uzi-run-env", "path_change", strPtrT("API_KEY")), 5))
		js, _ := get(t, r, "--json")
		var got apitypes.RunDTO
		if err := json.Unmarshal([]byte(js), &got); err != nil {
			t.Fatal(err)
		}
		if got.RecoveryWaitReason == nil || *got.RecoveryWaitReason != "future_reason" ||
			!reflect.DeepEqual(got.RecoveryWaitFinding, r.RecoveryWaitFinding) {
			t.Errorf("--json altered the evidence: %s", js)
		}
	})
}

// The follow notice prints the evidence once the hold is observed, after the generic evidence lines.
func TestRemediationEvidenceFollowNotice(t *testing.T) {
	old := logsPollInterval
	logsPollInterval = time.Millisecond
	t.Cleanup(func() { logsPollInterval = old })
	for _, tc := range []struct {
		name string
		run  apitypes.RunDTO
		want []string
		deny []string
	}{
		{"active", activeRemediationRun("finding_on_source", gitleaksFinding("commit_hit")),
			[]string{remSentenceFinding, "Gitleaks rule generic-api-key · commit 0123456789ab · path withheld"}, nil},
		{"proof unknown", remediationRun(recoveryDetailRemediationProofUnknown, "proof_unavailable", nil),
			[]string{remSentenceProof}, []string{"path withheld"}},
		{"null detail", remediationRun("", "finding_on_source", gitleaksFinding("commit_hit")),
			[]string{"integrity hold"}, []string{remSentenceFinding, "path withheld"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			polls, mutation := 0, false
			srv := workerExhaustionServer(t, []apitypes.RunDTO{tc.run}, &polls, &mutation)
			defer srv.Close()
			_, errout, code := runCLI(t, httpEnv(srv), "run", "logs", "r1", "--follow")
			if code != 0 || mutation {
				t.Fatalf("exit %d mutation %v: %s", code, mutation, errout)
			}
			requireWorkerCopy(t, errout, tc.want...)
			for _, d := range tc.deny {
				if strings.Contains(errout, d) {
					t.Errorf("unexpected %q in follow notice: %s", d, errout)
				}
			}
		})
	}
}

func remediationPane(t *testing.T, r apitypes.RunDTO, width, height int) string {
	t.Helper()
	m := tuiTestModel(t, &uzicli.FakeClient{}, r.ID)
	m.width, m.height = width, height
	m = step(m, tea.ColorProfileMsg{Profile: colorprofile.Ascii})
	m = applyDetail(m, r, nil)
	m = step(m, tea.WindowSizeMsg{Width: width, Height: height})
	return m.View().Content
}

// The drawn pane shows the evidence for both details and keeps every row inside a narrow terminal with
// no fact clipped (the longest finding wraps into three rows), and adds nothing for a park without it.
func TestRemediationEvidenceTUIPane(t *testing.T) {
	long := withMore(gitleaksFinding("path_change"), 3)
	for _, tc := range []struct {
		name string
		run  apitypes.RunDTO
		want []string
	}{
		{"active", activeRemediationRun("finding_on_source", long),
			[]string{remSentenceFinding,
				"Gitleaks rule generic-api-key · commit 0123456789ab · commit changes this path, introducing commit unknown · path withheld · and 3 more"}},
		{"restricted", activeRemediationRun("restricted_root_on_related_tip", long),
			[]string{remSentenceRelatedTip,
				"restricted commit 0123456789ab · earlier finding: Gitleaks rule generic-api-key · commit changes this path, introducing commit unknown · path withheld"}},
		{"proof unknown", remediationRun(recoveryDetailRemediationProofUnknown, "proof_unavailable", nil),
			[]string{remSentenceProof}},
		{"no reason", activeRemediationRun("", nil),
			[]string{"Reason not shown: not recorded for this hold, or visible to the run owner only."}},
	} {
		for _, width := range []int{120, 60} {
			t.Run(tc.name+"/"+itoa(width), func(t *testing.T) {
				out := stripANSI(remediationPane(t, tc.run, width, 40))
				flat := strings.Join(strings.Fields(out), " ")
				for _, w := range tc.want {
					if !strings.Contains(flat, w) {
						t.Errorf("width %d: missing %q in:\n%s", width, w, out)
					}
				}
				for _, line := range strings.Split(out, "\n") {
					if visualWidth(line) > width {
						t.Errorf("width %d: overflow %q", width, line)
					}
				}
			})
		}
	}
	const (
		pane60UUID  = "0b9f6c2e-3d4a-4f6b-9c1d-2e3f4a5b6c7d"
		pointer     = "Before Cancel, see the steps: uzi run recovery"
		cancelFirst = "Cancel: uzi run cancel"
	)
	withUUID := func(r apitypes.RunDTO) apitypes.RunDTO {
		r.ID = pane60UUID
		return r
	}
	t.Run("pointer survives a 60x30 pane", func(t *testing.T) {
		r := withUUID(activeRemediationRun("restricted_root_on_related_tip", long))
		lines := strings.Split(stripANSI(remediationPane(t, r, 60, 30)), "\n")
		if len(lines) > 30 {
			lines = lines[:30]
		}
		out := strings.Join(lines, "\n")
		for _, w := range []string{cancelFirst, "esc back", pointer} {
			if !strings.Contains(out, w) {
				t.Errorf("60x30 pane missing %q:\n%s", w, out)
			}
		}
		if strings.Index(out, pointer) > strings.Index(out, cancelFirst) {
			t.Errorf("pointer is not above the Cancel row:\n%s", out)
		}
	})
	t.Run("pointer in a 60x40 pane", func(t *testing.T) {
		for name, r := range map[string]apitypes.RunDTO{
			"finding_on_source":              withUUID(activeRemediationRun("finding_on_source", long)),
			"restricted_root_on_related_tip": withUUID(activeRemediationRun("restricted_root_on_related_tip", long)),
			"no_reason":                      withUUID(activeRemediationRun("", nil)),
		} {
			lines := strings.Split(stripANSI(remediationPane(t, r, 60, 40)), "\n")
			if len(lines) > 40 {
				lines = lines[:40]
			}
			out := strings.Join(lines, "\n")
			for _, w := range []string{pointer, cancelFirst, "esc back"} {
				if !strings.Contains(out, w) {
					t.Errorf("%s: 60x40 pane missing %q:\n%s", name, w, out)
				}
			}
			if strings.Index(out, pointer) > strings.Index(out, cancelFirst) {
				t.Errorf("%s: pointer is not above the Cancel row:\n%s", name, out)
			}
		}
	})
	t.Run("null detail draws no evidence", func(t *testing.T) {
		out := stripANSI(remediationPane(t, remediationRun("", "finding_on_source", long), 120, 40))
		requireWorkerCopy(t, out, "Integrity hold", "another recovery episode")
		if strings.Contains(out, "path withheld") || strings.Contains(out, remSentenceFinding) {
			t.Errorf("evidence drawn for a NULL detail:\n%s", out)
		}
	})
}

// The TUI wraps a finding at its " · " joins, so each row stays within the pane's row width and the rows
// read back into the exact line; a sentence wraps at spaces.
func TestRemediationEvidenceTUIRows(t *testing.T) {
	r := activeRemediationRun("finding_on_source", withMore(gitleaksFinding("path_change"), 3))
	wantRows := []string{
		remSentenceFinding,
		"Gitleaks rule generic-api-key · commit 0123456789ab ·",
		"commit changes this path, introducing commit unknown ·",
		"path withheld · and 3 more",
	}
	if got := remediationEvidenceTUILines(r); !reflect.DeepEqual(got, wantRows) {
		t.Errorf("rows = %q, want %q", got, wantRows)
	}
	for _, reason := range []string{"finding_on_source", "restricted_root_reachable", "restricted_root_on_related_tip", "proof_unavailable", ""} {
		for _, finding := range []*apitypes.RecoveryWaitFindingDTO{nil, commitOnly(), gitleaksFinding("scanned_tip"), withMore(exactFinding("uzi-run-env", "path_change", strPtrT("DB_PASSWORD")), 12)} {
			r := activeRemediationRun(reason, finding)
			rows := remediationEvidenceTUILines(r)
			for _, row := range rows {
				if n := len([]rune(row)); n > remediationTUIRowMax {
					t.Errorf("%s: row of %d runes exceeds %d: %q", reason, n, remediationTUIRowMax, row)
				}
			}
			// Positive control: the rows exist, and read back into exactly the lines they came from.
			if len(rows) == 0 || strings.Join(rows, " ") != strings.Join(remediationEvidenceLines(r), " ") {
				t.Errorf("%s: rows %q do not read back into %q", reason, rows, remediationEvidenceLines(r))
			}
		}
	}
}

func recoveryEvidenceClient(r apitypes.RunDTO) *uzicli.FakeClient {
	r.ID = recoveryHeldRunID
	return &uzicli.FakeClient{
		RecoveryHoldsResult: apitypes.RecoveryCustodyHoldsDTO{Holds: []apitypes.RecoveryCustodyHoldDTO{
			{ID: "hold-1", RunID: recoveryHeldRunID, Generation: 2, State: "open", Attention: "needs_action"},
			{ID: "hold-2", RunID: recoveryHeldRunID, Generation: 1, State: "open", Attention: "source_only"},
		}},
		RunByID:           map[string]apitypes.RunDTO{recoveryHeldRunID: r},
		RecoverySummaries: map[string]apitypes.RecoveryArchiveSummaryDTO{recoveryHeldRunID: {Supported: true}},
	}
}

// holdRowsJSON decodes the hold rows of either `run recovery` JSON shape: a list for one run, an
// object with a holds list for the owner-wide view.
func holdRowsJSON(t *testing.T, out string) []map[string]json.RawMessage {
	t.Helper()
	var list []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &list); err == nil {
		return list
	}
	var wrapped struct {
		Holds []map[string]json.RawMessage `json:"holds"`
	}
	if err := json.Unmarshal([]byte(out), &wrapped); err != nil {
		t.Fatalf("not a recovery JSON shape: %v: %s", err, out)
	}
	return wrapped.Holds
}

// `uzi run recovery`, both for one run and owner-wide: human lines once per run, DTO values in --json.
func TestRemediationEvidenceRunRecovery(t *testing.T) {
	views := map[string][]string{"one run": {"run", "recovery", recoveryHeldRunID}, "owner wide": {"run", "recovery"}}
	for view, args := range views {
		run := func(t *testing.T, r apitypes.RunDTO, extra ...string) (string, string) {
			t.Helper()
			out, errb, code := runCLI(t, fakeEnv(recoveryEvidenceClient(r)), append(slices.Clone(args), extra...)...)
			if code != 0 {
				t.Fatalf("exit %d: %s %s", code, out, errb)
			}
			return out, errb
		}
		t.Run(view+"/human", func(t *testing.T) {
			out, _ := run(t, activeRemediationRun("restricted_root_reachable", gitleaksFinding("object_history")))
			requireWorkerCopy(t, out,
				"run "+recoveryHeldRunID+" remediation reason: restricted_root_reachable · "+remSentenceReachable+"\n",
				"run "+recoveryHeldRunID+" remediation finding: restricted commit 0123456789ab · earlier finding: Gitleaks rule generic-api-key · commit returned by object-history lookup · path withheld\n")
			if n := strings.Count(out, "remediation reason:"); n != 1 {
				t.Errorf("two holds of one run printed the reason %d times: %s", n, out)
			}
		})
		t.Run(view+"/guidance line", func(t *testing.T) {
			const (
				s1 = "Before Cancel, check that the exported archive or the operator recovery contains the work you need."
				s2 = "After Cancel, remove every flagged value from the recovered work locally, including from every unpublished commit that would be pushed (not just the working tree), and verify the resulting history no longer contains any of them before publishing. Then continue from the clean result: push the cleaned branch, or start a new run. A new run for the same issue is refused while the held run is open."
			)
			out, _ := run(t, activeRemediationRun("finding_on_source", gitleaksFinding("commit_hit")))
			var line string
			for _, l := range strings.Split(out, "\n") {
				if strings.Contains(l, "guidance:") {
					line = strings.Join(strings.Fields(l), " ")
				}
			}
			if line == "" {
				t.Fatalf("no guidance line: %s", out)
			}
			if !strings.Contains(line, "may omit later work kept on the worker") {
				t.Errorf("guidance lacks the archive caveat: %s", line)
			}
			i1 := strings.Index(line, s1)
			if i1 < 0 {
				t.Fatalf("guidance lacks S1: %s", line)
			}
			ic := strings.Index(line[i1+len(s1):], "Cancel ends the run.")
			if ic < 0 {
				t.Fatalf("no Cancel ends the run. after S1: %s", line)
			}
			if i2 := strings.Index(line, s2); i2 <= i1+len(s1)+ic {
				t.Errorf("S2 missing or out of order: %s", line)
			}
			out, _ = run(t, remediationRun(recoveryDetailRemediationProofUnknown, "proof_unavailable", nil))
			if strings.Contains(out, "guidance:") {
				t.Errorf("guidance line for an unknown proof: %s", out)
			}
			js, _ := run(t, activeRemediationRun("finding_on_source", gitleaksFinding("commit_hit")), "--json")
			if strings.Contains(js, "guidance") {
				t.Errorf("JSON carries guidance: %s", js)
			}
		})
		t.Run(view+"/human fallbacks", func(t *testing.T) {
			out, _ := run(t, activeRemediationRun("", nil))
			requireWorkerCopy(t, out, "remediation reason: Reason not shown: not recorded for this hold, or visible to the run owner only.")
			if strings.Contains(out, "remediation finding:") {
				t.Errorf("finding line without a reason: %s", out)
			}
			out, _ = run(t, remediationRun(recoveryDetailRemediationProofUnknown, "proof_unavailable", gitleaksFinding("commit_hit")))
			requireWorkerCopy(t, out, "remediation reason: proof_unavailable · "+remSentenceProof)
			if strings.Contains(out, "remediation finding:") || strings.Contains(out, "path withheld") {
				t.Errorf("finding for proof_unavailable: %s", out)
			}
			out, _ = run(t, activeRemediationRun("finding_on_source", nil))
			requireWorkerCopy(t, out, "remediation finding: Finding not recorded (detector and commit unavailable).")
		})
		t.Run(view+"/null detail is unchanged", func(t *testing.T) {
			out, errb := run(t, remediationRun("", "finding_on_source", gitleaksFinding("commit_hit")))
			if strings.Contains(out+errb, "remediation") || strings.Contains(out+errb, "path withheld") {
				t.Errorf("evidence for a NULL detail: %s %s", out, errb)
			}
			js, _ := run(t, remediationRun("", "finding_on_source", gitleaksFinding("commit_hit")), "--json")
			if strings.Contains(js, "recovery_wait_") {
				t.Errorf("evidence keys for a NULL detail: %s", js)
			}
			// The same fixture with an applying detail does show it, so the absence above is real.
			out, _ = run(t, activeRemediationRun("finding_on_source", gitleaksFinding("commit_hit")))
			requireWorkerCopy(t, out, "remediation reason:")
		})
		t.Run(view+"/json", func(t *testing.T) {
			r := activeRemediationRun("finding_on_source", withMore(gitleaksFinding("scanned_tip"), 7))
			js, _ := run(t, r, "--json")
			rows := holdRowsJSON(t, js)
			if len(rows) != 2 {
				t.Fatalf("want 2 hold rows, got %d: %s", len(rows), js)
			}
			for _, row := range rows {
				var reason string
				var finding apitypes.RecoveryWaitFindingDTO
				if err := json.Unmarshal(row["recovery_wait_reason"], &reason); err != nil || reason != "finding_on_source" {
					t.Errorf("recovery_wait_reason = %s (%v)", row["recovery_wait_reason"], err)
				}
				if err := json.Unmarshal(row["recovery_wait_finding"], &finding); err != nil || !reflect.DeepEqual(&finding, r.RecoveryWaitFinding) {
					t.Errorf("recovery_wait_finding = %s (%v)", row["recovery_wait_finding"], err)
				}
			}
			// DTO values travel untouched, including a reason this client would not print.
			js, _ = run(t, activeRemediationRun("future_reason", nil), "--json")
			var reason string
			if err := json.Unmarshal(holdRowsJSON(t, js)[0]["recovery_wait_reason"], &reason); err != nil || reason != "future_reason" {
				t.Errorf("JSON altered the reason: %s", js)
			}
			js, _ = run(t, activeRemediationRun("", nil), "--json")
			if strings.Contains(js, "recovery_wait_") {
				t.Errorf("JSON invented evidence for a read without it: %s", js)
			}
		})
	}
}

// The admin run debug views of another user's holds (`run recovery <id>` without an own hold, and
// `--user`) keep their pre-#4918 output: no remediation line, human or JSON, even when the run read
// carries a parked detail, while the other per-run notes (a failed run's reason, a forge-auth hold)
// still print. The same run read through the owner's view does print the evidence, so the absence
// is read off a render path that ran.
func TestRemediationEvidenceAdminDebugViewsUnchanged(t *testing.T) {
	// SYNTHETIC: the api never returns an adoption-refusal park that is also a forge-auth publication
	// hold (the publication phase is cleared for any cause but forge_unreachable). The combination only
	// gives the filter a sibling note to keep: dropping the evidence must keep the forge-auth note, and a
	// second, failed run must keep its failure reason.
	parked := activeRemediationRun("finding_on_source", gitleaksFinding("commit_hit"))
	parked.ID = recoveryHeldRunID
	parked.RecoveryWaitPhase = strPtrT(publicationPhase)
	parked.PublicationHoldReason = strPtrT(pubHoldForgeAuthRejected)
	const failedRunID = "f0f0f0f0-0000-4000-8000-0000000000aa"
	failed := apitypes.RunDTO{ID: failedRunID, Status: "failed", FailureReason: strPtrT("boom: gate red")}
	forgeAuthLine := "run " + recoveryHeldRunID + ": " + pubForgeAuthRejectedCopy
	failedLine := "run " + failedRunID + ": boom: gate red"
	owner, _, code := runCLI(t, fakeEnv(recoveryEvidenceClient(parked)), "run", "recovery", recoveryHeldRunID)
	if code != uzicli.ExitOK || !strings.Contains(owner, "remediation reason:") {
		t.Fatalf("control: the owner view did not print the evidence (exit %d): %s", code, owner)
	}
	views := map[string]struct {
		fc   *uzicli.FakeClient
		args []string
	}{
		"foreign run without an own hold": {&uzicli.FakeClient{
			RecoveryHoldsResult:       recoveryHoldsFixtureOtherRunOnly(),
			RecoveryHoldsScopedResult: apitypes.RecoveryCustodyHoldsDTO{OwnerID: debugOwnerID, Holds: []apitypes.RecoveryCustodyHoldDTO{debugHold("hold-foreign", recoveryHeldRunID)}},
			RecoverySummaries:         map[string]apitypes.RecoveryArchiveSummaryDTO{recoveryHeldRunID: {Supported: true, AdminDebugRead: true}},
			RunByID:                   map[string]apitypes.RunDTO{recoveryHeldRunID: parked},
		}, []string{"run", "recovery", recoveryHeldRunID}},
		"--user": {&uzicli.FakeClient{
			RecoveryHoldsScopedResult: apitypes.RecoveryCustodyHoldsDTO{OwnerID: debugOwnerID, Holds: []apitypes.RecoveryCustodyHoldDTO{
				debugHold("hold-theirs", recoveryHeldRunID), debugHold("hold-failed", failedRunID)}},
			RunByID: map[string]apitypes.RunDTO{recoveryHeldRunID: parked, failedRunID: failed},
		}, []string{"run", "recovery", "--user", debugOwnerID}},
	}
	for name, v := range views {
		t.Run(name, func(t *testing.T) {
			out, errb, code := runCLI(t, fakeEnv(v.fc), v.args...)
			if code != uzicli.ExitOK || !strings.Contains(out, "hold-") {
				t.Fatalf("exit %d, hold not listed: %s %s", code, out, errb)
			}
			if strings.Contains(out+errb, "remediation") || strings.Contains(out+errb, "path withheld") {
				t.Errorf("an admin debug view printed remediation evidence: %s %s", out, errb)
			}
			if !strings.Contains(out, forgeAuthLine) {
				t.Errorf("the forge-auth note was dropped with the evidence: %s", out)
			}
			if name == "--user" && !strings.Contains(out, failedLine) {
				t.Errorf("the failed run's reason was dropped with the evidence: %s", out)
			}
			js, _, code := runCLI(t, fakeEnv(v.fc), append(slices.Clone(v.args), "--json")...)
			if code != uzicli.ExitOK || !strings.Contains(js, "hold-") {
				t.Fatalf("json: exit %d: %s", code, js)
			}
			if strings.Contains(js, "recovery_wait_reason") || strings.Contains(js, "recovery_wait_finding") {
				t.Errorf("an admin debug view carried evidence keys: %s", js)
			}
			if name == "--user" && !strings.Contains(js, `"failure_reason": "boom: gate red"`) && !strings.Contains(js, `"failure_reason":"boom: gate red"`) {
				t.Errorf("the failed run's failure_reason left the JSON: %s", js)
			}
		})
	}
}

// remediationHostile are values a hostile or buggy server could put in the free-text members of a
// finding. Each is built from escapes at runtime; none may reach a surface as a control byte or as text.
func remediationHostile() []struct {
	name    string
	reason  string
	finding *apitypes.RecoveryWaitFindingDTO
	markers []string
} {
	esc, bel, rlo, lri := "\x1b", "\x07", "\u202e", "\u2066"
	rule := gitleaksWithRule
	variable := func(name string) *apitypes.RecoveryWaitFindingDTO {
		return exactFinding("uzi-run-env", "commit_hit", &name)
	}
	commit := gitleaksWithCommit
	return []struct {
		name    string
		reason  string
		finding *apitypes.RecoveryWaitFindingDTO
		markers []string
	}{
		{"rule id SGR and bidi", "finding_on_source", rule("evilrule" + esc + "[31m" + rlo), []string{"evilrule", "[31m"}},
		{"rule id newline", "finding_on_source", rule("evilrule\nINJECTED line"), []string{"evilrule", "INJECTED"}},
		{"rule id C0 and C1", "restricted_root_reachable", rule("evilrule" + bel + "\x01\u009b"), []string{"evilrule"}},
		{"rule id path", "finding_on_source", rule("../../etc/evilrule"), []string{"evilrule", "../"}},
		{"variable OSC", "finding_on_source", variable("EVILVAR" + esc + "]0;pwned" + bel), []string{"EVILVAR", "pwned"}},
		{"variable bidi and newline", "restricted_root_on_related_tip", variable("EVILVAR" + lri + "\nINJECTED"), []string{"EVILVAR", "INJECTED"}},
		{"variable path", "finding_on_source", variable("/srv/worker/clone/EVILVAR.env"), []string{"EVILVAR", "/srv/worker"}},
		{"commit SGR", "finding_on_source", commit("0123456789" + esc + "[0m"), []string{"0123456789", "[0m"}},
		{"commit newline", "finding_on_source", commit("0123456789a\n"), []string{"0123456789a"}},
		{"commit bidi", "restricted_root_reachable", commit(rlo + "123456789ab"), []string{"123456789ab"}},
		{"detector with control", "finding_on_source", &apitypes.RecoveryWaitFindingDTO{Commit: remediationTestCommit,
			Detector: strPtrT("gitleaks_rule" + esc + "[31m"), RuleID: strPtrT("generic-api-key"), Attribution: strPtrT("commit_hit")}, []string{"[31m"}},
		{"reason with control", "finding_on_source" + esc + "[31m", gitleaksFinding("commit_hit"), []string{"[31m"}},
	}
}

// A hostile free-text member is neutralised on every human surface: no control or format rune reaches
// the output and none of its text is printed. Each surface also renders the clean control, so the
// absence is read off a render path that ran.
func TestRemediationEvidenceHostileValuesNeutralised(t *testing.T) {
	const malformed = "Finding record in an unrecognised format."
	surfaces := func(t *testing.T, r apitypes.RunDTO) map[string]string {
		t.Helper()
		get, _, code := runCLI(t, fakeEnv(&uzicli.FakeClient{RunByID: map[string]apitypes.RunDTO{"r1": r}}), "run", "get", "r1")
		if code != 0 {
			t.Fatalf("run get exit %d", code)
		}
		rec, recErr, code := runCLI(t, fakeEnv(recoveryEvidenceClient(r)), "run", "recovery", recoveryHeldRunID)
		if code != 0 {
			t.Fatalf("run recovery exit %d: %s", code, recErr)
		}
		view := remediationPane(t, r, 120, 40)
		assertNoRawControls(t, "detail pane", view)
		return map[string]string{
			"run get":       get,
			"run recovery":  rec + recErr,
			"follow lines":  strings.Join(remediationEvidenceLines(r), "\n"),
			"TUI lines":     strings.Join(recoveryDecisionTUILines(r), "\n"),
			"TUI pane":      stripANSI(view),
			"evidence rows": rowsText(remediationEvidenceRows(r)),
		}
	}
	t.Run("clean control", func(t *testing.T) {
		for where, text := range surfaces(t, activeRemediationRun("finding_on_source", gitleaksFinding("commit_hit"))) {
			if !strings.Contains(text, "generic-api-key") || !strings.Contains(text, remediationTestCommit) {
				t.Errorf("%s: the clean finding did not render its values: %s", where, text)
			}
		}
	})
	for _, tc := range remediationHostile() {
		t.Run(tc.name, func(t *testing.T) {
			// An unknown reason reads as absent: the fallback sentence, never the raw value.
			r := activeRemediationRun(tc.reason, tc.finding)
			for where, text := range surfaces(t, r) {
				requireNoControls(t, where, text)
				for _, marker := range tc.markers {
					if strings.Contains(text, marker) {
						t.Errorf("%s printed hostile text %q: %s", where, marker, text)
					}
				}
				if where == "run get" || where == "TUI pane" {
					// Positive control: the evidence block itself rendered on this surface.
					want := malformed
					if tc.name == "reason with control" {
						want = "Reason not shown"
					}
					if !strings.Contains(text, want) {
						t.Errorf("%s: the evidence block did not render (want %q): %s", where, want, text)
					}
				}
			}
		})
	}
}

func rowsText(rows [][]string) string {
	var lines []string
	for _, row := range rows {
		lines = append(lines, strings.Join(row, " | "))
	}
	return strings.Join(lines, "\n")
}

// The evidence is drawn from the DTO's own members and the fixed copy only: no path from anywhere
// else on the run, and none from a hostile member, reaches a line, and a valid record renders exactly
// its expected line and nothing more.
func TestRemediationEvidenceDTOOnlyNoPath(t *testing.T) {
	r := activeRemediationRun("finding_on_source", exactFinding("uzi-run-env", "scanned_tip", strPtrT("DB_PASSWORD")))
	r.RepoPath = "/srv/uzi/clones/acme/repo"
	r.Branch = strPtrT("agent/issue-4918")
	tip := "refs/uzi-checkpoints/agent/issue-4918"
	r.WorkerRecovery = &apitypes.WorkerRecoveryDTO{Evidence: &apitypes.WorkerRecoveryEvidenceDTO{CheckpointTip: &tip}}
	want := []string{
		remSentenceFinding,
		"exact-value match of run variable DB_PASSWORD · commit 0123456789ab · scanned tip, introducing commit unknown · path withheld",
	}
	if got := remediationEvidenceLines(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines = %q, want exactly %q", got, want)
	}
	if text := rowsText(remediationEvidenceRows(r)); strings.Contains(text, "/") {
		t.Errorf("a path-like character reached the rows: %s", text)
	}
	for _, hostile := range []*apitypes.RecoveryWaitFindingDTO{
		exactFinding("uzi-run-env", "commit_hit", strPtrT("/srv/worker/clone/.env")),
		exactFinding("uzi-run-env", "commit_hit", strPtrT("../../etc/passwd")),
		gitleaksWithRule("/tmp/rule"),
		gitleaksWithCommit("/tmp/clone/x"),
	} {
		h := activeRemediationRun("finding_on_source", hostile)
		h.RepoPath = r.RepoPath
		text := strings.Join(slices.Concat(remediationEvidenceLines(h), recoveryDecisionTUILines(h)), "\n")
		for _, line := range slices.Concat(remediationEvidenceLines(h), strings.Split(rowsText(remediationEvidenceRows(h)), "\n")) {
			if strings.Contains(line, "/") {
				t.Errorf("a path reached an evidence line %q", line)
			}
		}
		// The TUI pane also carries the generic owner copy, which names no path of this record.
		for _, leak := range []string{"/srv/worker", "etc/passwd", "/tmp/rule", "/tmp/clone"} {
			if strings.Contains(text, leak) {
				t.Errorf("hostile path %q printed: %s", leak, text)
			}
		}
		if !strings.Contains(text, "Finding record in an unrecognised format.") {
			t.Errorf("the hostile record was not reported as unrecognised: %s", text)
		}
	}
}
