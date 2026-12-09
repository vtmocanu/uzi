package workersvc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_judge_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the judge lane of an
// organization-funded Codex source. The Codex twins of the Claude judge cells of
// operator_provider_claim_livedb_test.go (TestOperatorGrantedClaimDeliversOrgKeyLiveDB,
// TestOperatorJudgeAndJobSettleTerminallyAtBothDecisionsLiveDB) and of
// TestProviderJudgeClaimSignalScrubsKeyBeforeClipLiveDB, for a named grant and for all-users alone. The judge
// freezes the owner's Codex organization source when it is created and is claimed against that frozen binding
// on a worker that carries codex_provider_judge_v1 and codex_provider_operator_v1. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name ends
// LiveDB.

// withJudgeCapability advertises codex_provider_judge_v1 on the fixture's worker (the Codex provider set and
// codex_provider_operator_v1 are already there).
func (f *opClaim) withJudgeCapability() {
	f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.workerID,
		[]string{capability.CodexProviderJudgeV1})
}

// codexJudgeID is the id of the Codex judge enqueued for target.
func (f *opClaim) codexJudgeID(t *testing.T, target store.Run) uuid.UUID {
	t.Helper()
	jid, harness, ok := judgeForTarget(t, f.env, target.ID)
	if !ok || harness != harnessCodex {
		t.Fatalf("judge for the target = (%v, %q, %t), want a Codex judge", jid, harness, ok)
	}
	return jid
}

// wantCodexJudgeFailedTerminally asserts the judge settled as a terminal credential_unavailable failure with
// reasonPart in its reason: failed, never paused, no hold, a Codex judge with no vendor credential recorded.
// The caller asserts the frozen identity (opDef.wantBound), since a key rotation moves the definition's
// current custody identity away from the judge's.
func (f *opClaim) wantCodexJudgeFailedTerminally(t *testing.T, id uuid.UUID, reasonPart string) {
	t.Helper()
	r := mustRun(t, f.env, id)
	if r.Status != "failed" || r.FailOrigin.String != "credential_unavailable" || !strings.Contains(r.FailureReason.String, reasonPart) || r.HoldReason.Valid {
		t.Fatalf("judge %s: status=%s origin=%q reason=%q hold=%v, want failed/credential_unavailable containing %q (never paused)",
			id, r.Status, r.FailOrigin.String, r.FailureReason.String, r.HoldReason, reasonPart)
	}
	if r.Harness != harnessCodex || r.CodexSecretID.Valid || r.CodexAuthMode.Valid || r.AnthropicSecretID.Valid || r.CredentialOverrideSecretID.Valid {
		t.Fatalf("judge %s: harness=%q with a vendor credential recorded, want a Codex judge with none", id, r.Harness)
	}
	f.wantNoVendorWrites(t, r)
}

// TestCodexOperatorJudgeClaimDeliversTheOrganizationKeyLiveDB: the Codex judge of a granted owner froze the
// organization-funded definition when it was created, and its claim on a worker carrying the Codex judge and
// operator capabilities delivers the organization key as the provider credential through exactly one
// sealed-key read, with no per-user-key or vendor fallback, the Codex judge model, and its target.
func TestCodexOperatorJudgeClaimDeliversTheOrganizationKeyLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			f.withJudgeCapability()
			target := f.enqueueCodexJudge(t)
			f.wantJudgeBoundTo(t, target, f.d)
			jid := f.codexJudgeID(t, target)

			payload := f.wantCodexClaimDelivers(t, jid)
			if payload.Secrets.Provider.Credential != f.d.plain {
				t.Fatal("the judge claim's provider credential is not the organization key")
			}
			if payload.JudgeModel == nil || *payload.JudgeModel != agenttmpl.DefaultCodexJudgeModel {
				t.Fatalf("judge model = %v, want the Codex judge default %q", payload.JudgeModel, agenttmpl.DefaultCodexJudgeModel)
			}
			if payload.TargetRunID == nil || *payload.TargetRunID != target.ID.String() {
				t.Fatalf("judge target = %v, want %s", payload.TargetRunID, target.ID)
			}
			if got := mustRun(t, f.env, jid); got.Kind != "judge" || got.CodexMaterialRevision.Valid || len(got.CodexCapHash) != 0 {
				t.Fatalf("judge row = kind %s material=%t capability_hash=%t, want a judge with no vendor Codex authority", got.Kind, got.CodexMaterialRevision.Valid, len(got.CodexCapHash) != 0)
			}
		})
	}
}

// TestCodexOperatorJudgeSettlesTerminallyAtBothDecisionsLiveDB is the Codex twin of
// TestOperatorJudgeAndJobSettleTerminallyAtBothDecisionsLiveDB (judge cells): a revoke (the named grant
// deleted, or all-users switched off) and a key rotation, each at the preliminary decision (before assembly:
// zero opens) and at the final decision (after the one open, before the finisher: one open), fail the Codex
// judge TERMINALLY with the typed reason and deliver nothing. A judge is never parked, and never falls back to
// a vendor Codex judge.
func TestCodexOperatorJudgeSettlesTerminallyAtBothDecisionsLiveDB(t *testing.T) {
	changes := []struct {
		name, reason string
		apply        func(f *opClaim, admission string)
	}{
		{"revoked", "provider_not_granted", func(f *opClaim, admission string) { f.d.unadmit(admission) }},
		{"key rotated", "provider_binding_stale", func(f *opClaim, _ string) { f.d.replaceKey() }},
	}
	for _, admission := range codexAdmissions {
		for _, c := range changes {
			t.Run(admission+"/preliminary/"+c.name, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				f.withJudgeCapability()
				jid := f.codexJudgeID(t, f.enqueueCodexJudge(t))
				frozenID, frozenRev := f.d.custody, f.d.custRev
				c.apply(f, admission)
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
				}
				f.wantCodexJudgeFailedTerminally(t, jid, c.reason)
				if n := sinkReads(f.trace); n != 0 {
					t.Fatalf("sealed-key reads = %d, want zero opens at the preliminary decision", n)
				}
				wantNoFallback(t, f.trace)
				f.d.wantBound(jid, frozenID, frozenRev)
			})
			t.Run(admission+"/final/"+c.name, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				f.withJudgeCapability()
				jid := f.codexJudgeID(t, f.enqueueCodexJudge(t))
				frozenID, frozenRev := f.d.custody, f.d.custRev
				ran := 0
				f.afterAssembly(func() { ran++; c.apply(f, admission) })
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
				}
				if ran != 1 {
					t.Fatalf("the change hook ran %d times, want once (between assembly and the finisher)", ran)
				}
				f.wantCodexJudgeFailedTerminally(t, jid, c.reason)
				if n := sinkReads(f.trace); n != 1 {
					t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
				}
				f.d.wantBound(jid, frozenID, frozenRev)
			})
		}
	}
}

// TestCodexOperatorJudgeClaimSignalScrubsTheOrganizationKeyLiveDB is the Codex twin of
// TestProviderJudgeClaimSignalScrubsKeyBeforeClipLiveDB: the claim-produced judge_signal of an
// organization-funded Codex judge carries no key material. The target's trace reports a missing command whose
// token ends in the organization key, long enough that the pre-scan's evidence clip would cut the key, plus a
// plain jq miss as the control. The server scrubs the whole row first, so the key-bearing candidate never forms
// and only jq reaches the worker; and the organization key appears in the claim payload nowhere but the
// provider credential.
func TestCodexOperatorJudgeClaimSignalScrubsTheOrganizationKeyLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			f.withJudgeCapability()
			judgeSvc := judgeEnqueueSvc(f.env, f.userID)
			judgeSvc.p.ProviderAllowedBaseURLs = f.svc.p.ProviderAllowedBaseURLs
			target := seedJudgeTarget(t, f.env, f.userID, f.repoID, harnessCodex, freshIID())
			token := strings.Repeat("a", 170) + f.d.plain
			f.env.exec(`INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, 900, 'tool_result', $2)`,
				target.ID, `{"text":"bash: jq: command not found\nbash: `+token+`: command not found"}`)
			judgeSvc.maybeEnqueueJudge(f.env.ctx, target)
			f.wantJudgeBoundTo(t, target, f.d)

			payload := f.wantCodexClaimDelivers(t, f.codexJudgeID(t, target))
			if payload.JudgeSignal == nil || len(payload.JudgeSignal.MissingTools) != 1 || payload.JudgeSignal.MissingTools[0].Command != "jq" {
				// The message names only counts: a failed scrub is exactly the case where the candidate carries the key.
				candidates := -1
				if payload.JudgeSignal != nil {
					candidates = len(payload.JudgeSignal.MissingTools)
				}
				t.Fatalf("judge_signal carries %d missing-tool candidate(s), want only the jq control candidate", candidates)
			}
			if m := payload.JudgeSignal.MissingTools[0]; strings.Contains(m.Command+m.Evidence, f.d.plain[:12]) {
				t.Fatal("an organization key prefix reached the judge signal")
			}
			// The key is delivered once, as the provider credential, and nowhere else in the payload.
			stripped := *payload
			binding := *payload.Secrets.Provider
			binding.Credential = ""
			stripped.Secrets.Provider = &binding
			raw, err := json.Marshal(stripped)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), f.d.plain) || strings.Contains(string(raw), f.d.plain[:12]) {
				t.Fatal("the organization key (or a prefix of it) reached the claim payload outside the provider credential")
			}
		})
	}
}
