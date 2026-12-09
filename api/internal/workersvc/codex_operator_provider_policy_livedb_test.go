package workersvc

import (
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// codex_operator_provider_policy_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the #3068 policy hold
// of an organization-funded Codex run and its owner resume. A policy hold applies only to a Codex run, so this is
// the one successor path of the Codex organization source that no Claude test twins. The hold and the resume go
// through the same service entry points the policy-hold fixtures use (ReportPolicyHold, ResumePolicyHold); the run
// is created and claimed through the real operator paths, since the policy fixtures seed runs that never reach claim
// assembly and so never read a sealed key. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres;
// run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

// TestCodexOperatorPolicyHoldResumeLiveDB: an organization-funded Codex issue run is claimed (the key delivered
// through one sealed-key read), held by a provider policy refusal (the hold writes nothing of its binding), and
// resumed by its owner in each of the three modes (preserve, fresh_one_claim, fresh_from_saved_work), while the
// owner has switched the Codex source to another admitted organization definition d2.
//
//   - Intact grant: the resumed claim re-delivers the FROZEN definition's key through exactly one more read, bound to
//     the same provider, revision, mode, custody id and key_rev, and never d2's key or a per-user or vendor key.
//   - Revoked while held: the resume itself is the owner's act and succeeds, the CLAIM re-checks the grant and parks
//     the run provider_not_granted with no open, binding untouched, and no other key is substituted.
func TestCodexOperatorPolicyHoldResumeLiveDB(t *testing.T) {
	modes := []struct{ resume, continuation string }{
		{PolicyResumePreserve, "same_conversation"},
		{PolicyResumeFreshOneClaim, "same_conversation"},
		{PolicyResumeFreshFromSavedWork, "fresh_from_saved_work"},
	}
	for _, admission := range codexAdmissions {
		for _, m := range modes {
			for _, revoked := range []bool{false, true} {
				name := admission + "/" + m.resume + "/intact grant re-delivers the frozen key"
				if revoked {
					name = admission + "/" + m.resume + "/revoked while held parks not granted"
				}
				t.Run(name, func(t *testing.T) {
					f := newCodexKindFix(t, admission)
					f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2::text[] WHERE id = $1`, f.workerID,
						[]string{capability.ProviderPolicyHoldV1})
					created, err := codexFreshKind(t, runkind.Issue).create(t, f)
					if err != nil {
						t.Fatal(err)
					}
					run := mustRun(t, f.env, created.ID)
					f.wantCodexClaimDelivers(t, run.ID)
					f.env.exec(`UPDATE runs SET status = 'running', started_at = now() WHERE id = $1`, run.ID)

					// The hold: a Codex policy refusal at the claim generation the delivery made.
					req := policyHoldFixture()
					req.ContinuationMode = m.continuation
					reply, err := f.svc.ReportPolicyHold(f.env.ctx, f.worker(t), run.ID, req)
					if err != nil || reply.Disposition != "applied" || reply.ObservedStatus != "paused" || reply.HoldReason != "codex_policy_hold" {
						t.Fatalf("ReportPolicyHold = %+v, %v, want the hold applied", reply, err)
					}
					held := mustRun(t, f.env, run.ID)
					if !held.PolicyPreserveRequired || !held.PolicyOutcomeID.Valid {
						t.Fatalf("hold lost its policy facts: preserve=%t outcome=%t", held.PolicyPreserveRequired, held.PolicyOutcomeID.Valid)
					}
					f.wantCodexOperatorBound(t, held)

					// While held, the owner selects another admitted organization definition, so a substituted key would show.
					d2 := newOpDefFor(t, f.env, f.userID, harnessCodex)
					d2.admit(admission)
					if err := setCodexSourceAs(t, f.env, f.svc, f.userID, &d2.op); err != nil {
						t.Fatalf("switch the Codex source to the second definition: %v", err)
					}
					if revoked {
						f.d.unadmit(admission)
					}

					if _, err := f.svc.ResumePolicyHold(f.env.ctx, f.userID, run.ID, PolicyResumeRequest{Mode: m.resume, ExpectedEpisodeID: uuid.MustParse(req.OutcomeID)}); err != nil {
						t.Fatalf("ResumePolicyHold(%s): %v", m.resume, err)
					}
					if r := mustRun(t, f.env, run.ID); r.Status != "queued" || r.HoldReason.Valid || !r.PolicyResolvedAt.Valid {
						t.Fatalf("run after the resume: status=%s hold=%v resolved=%t, want queued with the episode resolved", r.Status, r.HoldReason, r.PolicyResolvedAt.Valid)
					}
					f.wantCodexOperatorBound(t, mustRun(t, f.env, run.ID))

					base := sinkReads(f.trace)
					p, err := f.claim(t)
					if revoked {
						if err != nil || p != nil {
							t.Fatalf("resumed claim after the revoke = (delivered %t, %v), want an idle claim", p != nil, err)
						}
						f.wantParked(t, run.ID, "provider_not_granted")
						if n := sinkReads(f.trace) - base; n != 0 {
							t.Fatalf("sealed-key reads of the refused resumed claim = %d, want zero opens", n)
						}
						wantNoFallback(t, f.trace)
						f.wantCodexOperatorBound(t, mustRun(t, f.env, run.ID))
						return
					}
					if err != nil || p == nil || p.RunID != run.ID.String() {
						t.Fatalf("resumed claim = (delivered %t, %v), want the organization-funded Codex run", p != nil, err)
					}
					wantCodexOrgBinding(t, p, f.d)
					if p.Secrets.Provider.Credential == d2.plain || p.Secrets.Provider.ProviderID == d2.op.String() {
						t.Fatal("the resumed claim delivered the key of the owner's CURRENT source, not the frozen definition's")
					}
					if n := sinkReads(f.trace) - base; n != 1 {
						t.Fatalf("sealed-key reads of the resumed claim = %d, want exactly one open", n)
					}
					wantNoFallback(t, f.trace)
					claimed := mustRun(t, f.env, run.ID)
					if claimed.Status != "claimed" {
						t.Fatalf("status after the resumed claim = %s, want claimed", claimed.Status)
					}
					f.wantNoVendorWrites(t, claimed)
					f.wantCodexOperatorBound(t, claimed)
				})
			}
		}
	}
}
