package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_checker_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the cross-check
// lane of an organization-funded Codex source, at the plan and the code stage, for a named grant and for
// all-users alone. The Codex twins of TestOperatorBoundClaudeCheckerClaimLiveDB and
// TestOperatorClaudeLeadCodexCheckerSameModelGuardLiveDB (operator_provider_lanes_livedb_test.go) and of
// TestSameModelGuardCodexProviderLeadLiveDB (cross_check_same_model_claude_livedb_test.go). The child freezes the
// owner's Codex organization source when the checker is created (part 1 asserts that binding through
// wantOperatorChild); these tests pin its claim, the worker floor (codex_provider_operator_v1 is required on top
// of the rc.29 to rc.33 Codex set), the revoked-grant refusals and the same-model guard. A refused checker is
// decided unavailable lead-first and never parked, and never falls back to a vendor Codex checker. Skipped
// unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name
// ends LiveDB.

// codexOperatorFloorCheckerCaps is the lead worker of v0.87.0-rc.29 to rc.33: every Codex provider and checker
// capability the cross-check needs and codex_provider_judge_v1, without codex_provider_operator_v1.
func codexOperatorFloorCheckerCaps() []string {
	return clCaps(append(append([]string{}, clProviderCaps...), clCheckerCap, capability.CodexProviderJudgeV1)...)
}

// codexOperatorCheckerCaps are the capabilities newCodexOperatorChecker adds to the lead's worker: the Codex
// provider, checker and operator capabilities.
var codexOperatorCheckerCaps = []string{capability.CodexProviderV1, capability.CodexProviderCheckerV1, capability.CodexProviderOperatorV1}

// newCodexOperatorChecker builds the organization-funded Codex checker of a Claude lead at one stage through the
// real SubmitPlanCrossCheck / SubmitCodeCrossCheck path: the owner is admitted to the Codex organization
// definition (a named grant or all-users alone) and selects it as the Codex source, and the lead's worker
// carries the Codex provider, checker and operator capabilities. The service's statements are traced after
// creation so the sealed-key reads of the claim can be counted.
func newCodexOperatorChecker(t *testing.T, stage, admission string) (*smLive, *opDef, *queryTrace) {
	t.Helper()
	return newCodexOperatorCheckerOn(t, stage, admission, codexOperatorCheckerCaps)
}

// newCodexOperatorCheckerOn is newCodexOperatorChecker with the capabilities added to the lead's worker as a
// parameter, so the plan stage (which has no creation fast-fail) can create the child on a worker without
// codex_provider_operator_v1.
func newCodexOperatorCheckerOn(t *testing.T, stage, admission string, workerCaps []string) (*smLive, *opDef, *queryTrace) {
	t.Helper()
	var f crossCheckContentionFixture
	if stage == "code" {
		f = codeFixture(t)
	} else {
		f = laneFixture(t)
		f.env.exec("DELETE FROM cross_checks WHERE lead_run_id=$1", f.lead)
		f.env.exec("DELETE FROM runs WHERE id=$1", f.runID)
		f.env.exec("UPDATE user_secrets SET is_default=true WHERE id=$1", f.aliasID)
		f.env.exec("UPDATE runs SET worker_id=$2 WHERE id=$1", f.lead, f.workerID)
	}
	f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	f.env.exec(`UPDATE workers SET protocol_capabilities = array_cat(protocol_capabilities, $2) WHERE id = $1`, f.workerID, workerCaps)
	s := &smLive{crossCheckContentionFixture: f, t: t, stage: stage}
	d := newOpDefFor(t, s.env, s.userID, harnessCodex)
	d.admit(admission)
	selectCodexSource(t, s.env, s.userID, d.op)

	w := wkrRow(t, s.env, s.workerID)
	var cc store.CrossCheck
	var err error
	if stage == "code" {
		cc, err = s.svc.SubmitCodeCrossCheck(s.env.ctx, w, s.lead, 1, strings.Repeat("a", 40), strings.Repeat("b", 40))
	} else {
		cc, err = s.svc.SubmitPlanCrossCheck(s.env.ctx, w, s.lead, 1, s.candidate)
	}
	if err != nil || !cc.CheckerRunID.Valid || cc.CheckerHarness.String != harnessCodex {
		t.Fatalf("submit %s checker: checker=%v harness=%q err=%v, want a Codex child", stage, cc.CheckerRunID.Valid, cc.CheckerHarness.String, err)
	}
	s.child = uuid.UUID(cc.CheckerRunID.Bytes)
	s.runID = s.child
	child := mustRun(t, s.env, s.child)
	if child.Kind != "cross_check" || child.CodexSecretID.Valid || child.CodexAuthMode.Valid || child.AnthropicSecretID.Valid || child.CredentialOverrideSecretID.Valid {
		t.Fatalf("child = kind %s with a vendor credential, want an organization-funded Codex checker with none", child.Kind)
	}
	d.wantBound(s.child, d.custody, d.custRev)
	return s, d, traceService(t, s.env, s.svc, false, nil)
}

// independentLeadRow reports a Claude lead whose observed model is independent of the organization definition's
// gateway model.
func (s *smLive) independentLeadRow() {
	s.t.Helper()
	s.leadRow(1, s.phase(), smStr("opus"), smStr("claude-opus-5-5"))
}

// TestCodexOperatorCheckerClaimDeliversTheOrganizationKeyLiveDB is the claim half of the organization-funded
// Codex checker: at both stages and for both admissions, the claim on the lead's worker (which carries
// codex_provider_operator_v1) delivers the organization key as the only credential, through exactly one
// sealed-key read, with no vendor Codex account, no Anthropic token and no per-user-key fallback, and the child
// keeps its frozen identity and records no vendor credential.
func TestCodexOperatorCheckerClaimDeliversTheOrganizationKeyLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission, func(t *testing.T) {
				s, d, trace := newCodexOperatorChecker(t, stage, admission)
				s.independentLeadRow()
				p := s.claim(t)
				s.wantDelivered(t, p, true)
				wantCodexOrgBinding(t, p, d)
				if p.Secrets.Provider.Credential != d.plain {
					t.Fatal("the checker claim's provider credential is not the organization key")
				}
				if n := sinkReads(trace); n != 1 {
					t.Fatalf("sealed-key reads = %d, want exactly one open", n)
				}
				wantNoFallback(t, trace)
				got := mustRun(t, s.env, s.child)
				if got.CodexSecretID.Valid || got.AnthropicSecretID.Valid || got.CredentialOverrideSecretID.Valid {
					t.Fatalf("the claim recorded a vendor credential on an organization-funded checker: codex=%v anthropic=%v", got.CodexSecretID, got.AnthropicSecretID)
				}
				d.wantBound(s.child, d.custody, d.custRev)
			})
		}
	}
}

// TestCodexOperatorCheckerRevokedBeforeClaimIsUnavailableLiveDB: the Codex twin of the revoke cells of
// TestOperatorBoundClaudeCheckerClaimLiveDB. A revoke (the named grant deleted, or all-users switched off)
// or a key disable between creation and the claim delivers nothing with ZERO sealed-key opens, and a revoke
// between assembly and the finisher's final re-check delivers nothing after exactly the one open assembly made.
// Both settle the check failed/checker_unavailable lead-first and fail the child guardrail_blocked, never
// parked, and neither reaches a vendor Codex credential.
func TestCodexOperatorCheckerRevokedBeforeClaimIsUnavailableLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission+"/early revoke at assembly: zero opens", func(t *testing.T) {
				s, d, trace := newCodexOperatorChecker(t, stage, admission)
				s.independentLeadRow()
				d.unadmit(admission)
				s.wantDecidedUnavailable(t, s.claim(t))
				if n := sinkReads(trace); n != 0 {
					t.Fatalf("sealed-key reads = %d, want zero opens", n)
				}
				wantNoFallback(t, trace)
				d.wantBound(s.child, d.custody, d.custRev)
			})
			t.Run(stage+"/"+admission+"/late revoke between assembly and the final recheck: one open", func(t *testing.T) {
				s, d, trace := newCodexOperatorChecker(t, stage, admission)
				s.independentLeadRow()
				ran := 0
				s.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
					if run.ID != s.child {
						return
					}
					if err != nil || p == nil || p.Secrets.Provider == nil {
						t.Errorf("assembly must succeed with a provider payload: payload=%v err=%v", p != nil, err)
					}
					ran++
					d.unadmit(admission)
				}}
				t.Cleanup(func() { s.svc.claimHooks = nil })
				p := s.claim(t)
				if ran != 1 {
					t.Fatalf("the revoke hook ran %d times, want once (between assembly and the finisher)", ran)
				}
				s.wantDecidedUnavailable(t, p)
				if n := sinkReads(trace); n != 1 {
					t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
				}
			})
		}
		t.Run(stage+"/key disabled: zero opens, decided unavailable", func(t *testing.T) {
			s, d, trace := newCodexOperatorChecker(t, stage, codexAdmitNamed)
			s.independentLeadRow()
			d.disableKey()
			s.wantDecidedUnavailable(t, s.claim(t))
			if n := sinkReads(trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens", n)
			}
			wantNoFallback(t, trace)
		})
	}
}

// TestCodexOperatorCheckerRevokedGrantIsUnavailableLiveDB: the Codex twin of the retired cells of
// TestCodexOperatorRetiredDefinitionRefusesNewUseLiveDB for a REVOKED grant. A checker created after the
// named grant is deleted (or all-users is switched off) is not a vendor Codex checker: the plan stage lands on
// the human gate (the checker_unavailable attestation is accepted once the source is unusable, and refused
// while it is usable), and the code stage decides failed/checker_unavailable. No child is created, the vendor
// Codex freeze is never reached although the owner holds a usable vendor Codex credential, and the control
// created before the revoke is bound to the definition.
func TestCodexOperatorCheckerRevokedGrantIsUnavailableLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission, func(t *testing.T) {
				fx, d := newCodexOperatorCLFix(t, admission)
				lead := fx.lead(stage, false)
				w := fx.worker(clOperatorCaps())
				freezes := fx.countFreeze()
				control := fx.lead(stage, false)
				cc, err := fx.submit(w, control.ID, stage)
				fx.wantOperatorChild(cc, err, d)

				attest := func() error {
					reason := "checker_unavailable"
					return fx.svc.validatePlanCrossCheckGateReason(fx.env.ctx, fx.svc.q, store.Worker{}, mustRun(t, fx.env, lead.ID),
						StateRequest{PlanCrossCheckGateReason: &reason}, false)
				}
				if stage == "plan" {
					if err := attest(); !errors.Is(err, ErrInvalidState) {
						t.Fatalf("control: checker_unavailable attestation over a usable source = %v, want it refused", err)
					}
				}

				d.unadmit(admission)
				before := fx.runCount()
				cc, err = fx.submit(w, lead.ID, stage)
				fx.wantUnavailable(stage, cc, err, before)
				if *freezes != 0 {
					t.Fatalf("a refused checker reached the vendor Codex freeze %d times", *freezes)
				}
				if stage == "plan" {
					if err := attest(); err != nil {
						t.Fatalf("checker_unavailable attestation over a revoked source = %v, want it attested (the human gate)", err)
					}
				}
			})
		}
	}
}

// TestCodexOperatorCheckerWorkerFloorLiveDB pins the D4 floor on the cross-check lane. On a lead worker with the
// rc.29 to rc.33 Codex set (the provider, judge and checker capabilities, no codex_provider_operator_v1):
//
//   - the code stage is unavailable at creation: no child, the check decided failed/checker_unavailable, no
//     vendor Codex child although a usable vendor Codex credential exists. (The SQL guard of
//     CreateCodeCrossCheckChild is pinned directly in TestCodexOperatorCodeCheckerGuardedWriteLiveDB; this is its
//     service-level twin through the organization source, now that the recipient path is open.)
//   - the plan stage has no creation fast-fail (any of the owner's workers may claim), so the child is created
//     bound to the organization definition, but a worker without the capability is never delivered it: an idle
//     claim, the child still queued and unclaimed, zero sealed-key reads. A worker WITH the capability is delivered
//     the organization key through one read (the control), and a child nobody can claim expires to the failed
//     timed_out verdict, never to a vendor Codex checker.
func TestCodexOperatorCheckerWorkerFloorLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run("code/"+admission, func(t *testing.T) {
			fx, d := newCodexOperatorCLFix(t, admission)
			lead := fx.lead("code", false)
			control := fx.lead("code", false)
			freezes := fx.countFreeze()
			floor := fx.worker(codexOperatorFloorCheckerCaps())
			before := fx.runCount()
			cc, err := fx.submit(floor, lead.ID, "code")
			fx.wantUnavailable("code", cc, err, before)
			if *freezes != 0 {
				t.Fatalf("a refused checker reached the vendor Codex freeze %d times", *freezes)
			}
			// The control: the same owner and source on a worker that carries the capability.
			w := fx.worker(clOperatorCaps())
			cc, err = fx.submit(w, control.ID, "code")
			fx.wantOperatorChild(cc, err, d)
		})
		t.Run("plan/"+admission+"/the child is created but never delivered to a worker without the capability", func(t *testing.T) {
			// The lead's worker carries the rc.29 to rc.33 Codex set: the plan stage creates the child anyway.
			s, d, trace := newCodexOperatorCheckerOn(t, "plan", admission, []string{capability.CodexProviderV1, capability.CodexProviderJudgeV1, capability.CodexProviderCheckerV1})
			s.independentLeadRow()
			if p := s.claim(t); p != nil {
				t.Fatal("a worker without codex_provider_operator_v1 was delivered an organization-funded checker")
			}
			if r := mustRun(t, s.env, s.child); r.Status != "queued" || r.HoldReason.Valid || r.ClaimGeneration != 0 {
				t.Fatalf("child after the refused claim: status=%s hold=%v claim_generation=%d, want queued, no hold, generation 0", r.Status, r.HoldReason, r.ClaimGeneration)
			}
			if n := sinkReads(trace); n != 0 {
				t.Fatalf("a worker without codex_provider_operator_v1 caused %d sealed-key reads, want zero", n)
			}
			wantNoFallback(t, trace)

			// The control: with the capability the same child is delivered the organization key through one open.
			s.cpcCaps([]string{capability.CodexProviderOperatorV1})
			p := s.claim(t)
			s.wantDelivered(t, p, true)
			wantCodexOrgBinding(t, p, d)
			if n := sinkReads(trace); n != 1 {
				t.Fatalf("sealed-key reads = %d, want exactly one open", n)
			}
		})
		t.Run("plan/"+admission+"/an unclaimable child expires to the failed verdict, never a vendor checker", func(t *testing.T) {
			s, _, trace := newCodexOperatorCheckerOn(t, "plan", admission, []string{capability.CodexProviderV1, capability.CodexProviderJudgeV1, capability.CodexProviderCheckerV1})
			s.independentLeadRow()
			if p := s.claim(t); p != nil {
				t.Fatal("a worker without codex_provider_operator_v1 was delivered an organization-funded checker")
			}
			s.env.exec(`UPDATE cross_checks SET created_at = now() - interval '120 seconds', deadline_at = now() - interval '1 second' WHERE lead_run_id = $1`, s.lead)
			got, _, err := s.svc.PlanCrossCheckStatus(s.env.ctx, wkrRow(t, s.env, s.workerID), s.lead, 1, 1)
			if err != nil || got.Verdict != "failed" || got.ReasonClass.String != "timed_out" {
				t.Fatalf("expired plan check: verdict=%q reason=%q err=%v, want failed/timed_out (the human gate)", got.Verdict, got.ReasonClass.String, err)
			}
			if r := mustRun(t, s.env, s.child); r.Status != "cancelled" || r.CodexSecretID.Valid {
				t.Fatalf("expired child: status=%s vendor codex credential=%v, want cancelled with none", r.Status, r.CodexSecretID.Valid)
			}
			if n := sinkReads(trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero", n)
			}
		})
	}
}

// TestCodexOperatorClaudeLeadCodexCheckerSameModelGuardLiveDB is the Codex twin of
// TestOperatorClaudeLeadCodexCheckerSameModelGuardLiveDB: a vendor Claude lead with an organization-funded Codex
// checker, at the plan and the code stage, for both admissions. The guard reads the checker's frozen revision
// by identity (never its mode or its grant): a pair whose models differ is delivered with the checker's
// provider binding only, a pair that resolves to the same model, or whose lead reported nothing, is decided
// failed/checker_unavailable lead-first at the actual claim.
func TestCodexOperatorClaudeLeadCodexCheckerSameModelGuardLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission+"/independent models: delivered", func(t *testing.T) {
				s, d, trace := newCodexOperatorChecker(t, stage, admission)
				s.independentLeadRow()
				p := s.claim(t)
				s.wantDelivered(t, p, true)
				wantCodexOrgBinding(t, p, d)
				// A vendor lead is identified by its reported model alone (no revision read); the organization-funded
				// checker's side comes from the frozen map of its own claim payload.
				if !trace.anyMentions(smLiveLeadReads) {
					t.Fatal("the guard did not read the lead's reported config for an organization-funded checker")
				}
			})
			t.Run(stage+"/"+admission+"/same model: decided unavailable", func(t *testing.T) {
				s, _, _ := newCodexOperatorChecker(t, stage, admission)
				// The organization definition's default slot sends gateway-default upstream.
				s.leadRow(1, s.phase(), smStr("opus"), smStr("gateway-default"))
				s.wantDecidedUnavailable(t, s.claim(t))
				s.wantFailureDetail(t, "same_model")
			})
			t.Run(stage+"/"+admission+"/lead reported nothing: decided unavailable", func(t *testing.T) {
				s, _, _ := newCodexOperatorChecker(t, stage, admission)
				s.wantDecidedUnavailable(t, s.claim(t))
				s.wantFailureDetail(t, "model_unresolved")
			})
		}
	}
}

// codexOperatorLeadCheckerMap is the Claude provider map of the checker beside an organization-funded Codex
// lead: its opus alias sends the model the organization definition's default slot sends (gateway-default),
// sonnet another.
const codexOperatorLeadCheckerMap = `{"opus":{"model":"gateway-default"},"sonnet":{"model":"m-small"},"haiku":{"model":"m-tiny"}}`

// newCodexOperatorLeadCheck builds an organization-funded Codex lead and its personal-provider Claude checker
// for one stage through the real submit path (the Codex-lead twin of newSMCCheck): the lead froze the Codex
// organization definition at leadRevision (0 = 1), admitted by `admission`, and reported `report` for the
// stage's phase at generation 1.
func newCodexOperatorLeadCheck(t *testing.T, stage, admission string, leadRevision int32, pin, report string) (*smLive, *opDef) {
	t.Helper()
	s := newCPCBase(t, stage)
	d := newOpDefFor(t, s.env, s.userID, harnessCodex)
	d.admit(admission)
	s.env.exec(`UPDATE runs SET anthropic_secret_id=NULL, codex_secret_id=NULL, codex_auth_mode=NULL, credential_override_secret_id=NULL WHERE id = $1`, s.lead)
	d.bindRun(s.lead)
	if leadRevision != 0 {
		s.env.exec(`UPDATE runs SET model_provider_revision = $2 WHERE id = $1`, s.lead, leadRevision)
	}
	provider, key := s.cpcSelectClaudeMap(codexOperatorLeadCheckerMap)
	s.cpcCaps(cpcProviderCaps)
	s.cpcPin(pin)
	if report != "" {
		s.cpcLeadRowAt(1, s.phase(), report)
	}
	cc, err := s.cpcSubmit()
	child := s.cpcWantChild(cc, err)
	s.cpcWantProviderBinding(child, provider, key)
	s.freshRecorder()
	return s, d
}

// TestCodexOperatorLeadClaudeCheckerSameModelGuardLiveDB is the Codex twin of
// TestSameModelGuardCodexProviderLeadLiveDB for an organization-funded Codex lead beside a personal Claude
// provider checker: the lead's identity is the target it reported, accepted only when it equals an entry's target
// in its FROZEN revision, read by identity whatever the lead's mode and whether its grant still stands. The
// settlement is lead-first (the check decided checker_unavailable, the child failed, never parked).
func TestCodexOperatorLeadClaudeCheckerSameModelGuardLiveDB(t *testing.T) {
	const gateway = "gateway-default"
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission+"/the lead's reported target equals the checker's: same model", func(t *testing.T) {
				s, _ := newCodexOperatorLeadCheck(t, stage, admission, 0, "opus", gateway)
				s.smcWant(t, s.claim(t), smcSameModel, true)
				s.smcWantStageSink(t)
			})
			t.Run(stage+"/"+admission+"/control: an unequal target is independent", func(t *testing.T) {
				s, _ := newCodexOperatorLeadCheck(t, stage, admission, 0, "sonnet", gateway)
				p := s.claim(t)
				s.smcWant(t, p, smcDelivered, true)
				if p.Config.DefaultModel == nil || *p.Config.DefaultModel != "sonnet" {
					t.Fatalf("delivered checker model = %v, want the pinned sonnet", p.Config.DefaultModel)
				}
				if !s.rec.saw(smLiveRevReads) {
					t.Fatal("an organization-funded Codex lead must be identified through its frozen revision")
				}
			})
			t.Run(stage+"/"+admission+"/a report that is no target of the frozen revision is unresolved", func(t *testing.T) {
				s, _ := newCodexOperatorLeadCheck(t, stage, admission, 0, "opus", "default")
				s.smcWant(t, s.claim(t), smcUnresolved, true)
			})
			t.Run(stage+"/"+admission+"/a missing frozen lead revision is unresolved", func(t *testing.T) {
				s, _ := newCodexOperatorLeadCheck(t, stage, admission, 99, "opus", gateway)
				s.smcWant(t, s.claim(t), smcUnresolved, true)
			})
			t.Run(stage+"/"+admission+"/the lead's grant is never consulted: a revoked lead is still compared", func(t *testing.T) {
				same, d := newCodexOperatorLeadCheck(t, stage, admission, 0, "opus", gateway)
				d.unadmit(admission)
				same.smcWant(t, same.claim(t), smcSameModel, true)

				independent, d2 := newCodexOperatorLeadCheck(t, stage, admission, 0, "sonnet", gateway)
				d2.unadmit(admission)
				independent.smcWant(t, independent.claim(t), smcDelivered, true)
			})
		}
	}
}
