package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_lanes_livedb_test.go is PRD #4540 M2 m5 (R12 lanes) against a real Postgres: the
// judge and job settlement cells operator_provider_claim_livedb_test.go does not already cover, the #4574
// same-model guard under an organization-funded Claude lead, and the blanket refusals that already keep an
// organization-funded source out of the Claude-checker and isolated lanes. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh. Every test name
// ends LiveDB.

// TestOperatorJudgeAndJobSettleTerminallyAtBothDecisionsLiveDB completes the R12 matrix of an operator-bound
// judge and job: {provider_not_granted, provider_binding_stale} at {the preliminary decision, the final
// decision}. TestOperatorUngrantedClaimDeniedAtPreliminaryDecisionLiveDB already holds the preliminary
// not-granted cells and TestOperatorChangeBetweenAssemblyAndFinalCheckLiveDB the final judge/revoke and
// job/rotate cells; these are the other four. Every cell is a terminal failure (never a park), delivers
// nothing, and records no vendor credential. The sealed-key read count is the open count: zero at the
// preliminary decision, one (assembly's) at the final one.
func TestOperatorJudgeAndJobSettleTerminallyAtBothDecisionsLiveDB(t *testing.T) {
	t.Run("judge/preliminary/key rotated: stale", func(t *testing.T) {
		p := newPJFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		judge := p.createdJudge()
		d.bindRun(judge.ID)
		d.replaceKey()
		trace := traceService(t, p.env, p.svc, false, nil)
		if payload, err := p.svc.Claim(p.env.ctx, p.worker(), nil); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", payload != nil, err)
		}
		p.wantFailedTerminally(judge.ID, "provider_binding_stale")
		if n := sinkReads(trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens", n)
		}
	})
	t.Run("job/preliminary/key rotated: stale", func(t *testing.T) {
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		job := p.mustCreate()
		d.bindRun(job.ID)
		d.replaceKey()
		trace := traceService(t, p.env, p.svc, false, nil)
		if payload, err := p.claim(p.jobWorker(pjobWorkerCaps...)); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", payload != nil, err)
		}
		p.wantFailedTerminally(job.ID, "provider_binding_stale")
		if n := sinkReads(trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens", n)
		}
	})
	t.Run("judge/final/key rotated: stale", func(t *testing.T) {
		p := newPJFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		judge := p.createdJudge()
		d.bindRun(judge.ID)
		trace := traceService(t, p.env, p.svc, false, nil)
		ran := 0
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { ran++; d.replaceKey() }}
		if payload, err := p.svc.Claim(p.env.ctx, p.worker(), nil); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the rotation hook ran %d times, want once (between assembly and the finisher)", ran)
		}
		p.wantFailedTerminally(judge.ID, "provider_binding_stale")
		if n := sinkReads(trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
		}
	})
	t.Run("job/final/revoked: not granted", func(t *testing.T) {
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		job := p.mustCreate()
		d.bindRun(job.ID)
		trace := traceService(t, p.env, p.svc, false, nil)
		ran := 0
		p.svc.claimHooks = &claimTestHooks{afterAssembly: func(context.Context, store.Run, *ClaimPayload, error) { ran++; d.revoke() }}
		if payload, err := p.claim(p.jobWorker(pjobWorkerCaps...)); err != nil || payload != nil {
			t.Fatalf("Claim = (%v, %v), want zero deliveries", payload != nil, err)
		}
		if ran != 1 {
			t.Fatalf("the revoke hook ran %d times, want once (between assembly and the finisher)", ran)
		}
		p.wantFailedTerminally(job.ID, "provider_not_granted")
		if n := sinkReads(trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want the one open assembly made", n)
		}
	})
}

// stampOperatorLead makes the Claude lead of an smLive fixture organization-funded on d's definition (a
// granted owner, the definition's frozen revision 1) with no vendor credential.
func (s *smLive) stampOperatorLead(d *opDef) {
	s.t.Helper()
	d.grant()
	s.env.exec(`UPDATE runs SET anthropic_secret_id=NULL, codex_secret_id=NULL, codex_auth_mode=NULL, credential_override_secret_id=NULL WHERE id = $1`, s.lead)
	d.bindRun(s.lead)
}

// TestOperatorClaudeLeadCodexCheckerSameModelGuardLiveDB: an organization-funded Claude lead with a Codex
// provider checker, at the plan and the code stage (R12; #4574 M2's same-model guard reads the lead's
// revision by identity, never by mode or grant). A pair whose models differ is delivered with the
// checker's provider binding only; a pair that resolves to the same model is decided
// failed/checker_unavailable lead-first at the actual claim.
func TestOperatorClaudeLeadCodexCheckerSameModelGuardLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		t.Run(stage+"/independent models: delivered", func(t *testing.T) {
			s := newSMLive(t, stage)
			s.stampChecker(t, smLiveCodexMap)
			s.stampOperatorLead(newOpDef(t, s.env, s.userID))
			s.leadRow(1, s.phase(), smStr("opus"), nil) // corp-opus against the checker's gateway model
			p := s.claim(t)
			s.wantDelivered(t, p, true)
			if !s.rec.saw(smLiveLeadReads) || !s.rec.saw(smLiveRevReads) {
				t.Fatalf("the guard did not read the lead config=%v and the lead's revision=%v", s.rec.saw(smLiveLeadReads), s.rec.saw(smLiveRevReads))
			}
		})
		t.Run(stage+"/same model: decided unavailable", func(t *testing.T) {
			s := newSMLive(t, stage)
			s.stampChecker(t, `{"default":{"model":"corp-sonnet"}}`)
			s.stampOperatorLead(newOpDef(t, s.env, s.userID))
			s.leadRow(1, s.phase(), smStr("sonnet"), nil) // corp-sonnet on both sides
			s.wantDecidedUnavailable(t, s.claim(t))
		})
		t.Run(stage+"/lead revision gone: decided unavailable", func(t *testing.T) {
			s := newSMLive(t, stage)
			s.stampChecker(t, smLiveCodexMap)
			s.stampOperatorLead(newOpDef(t, s.env, s.userID))
			s.env.exec(`UPDATE runs SET model_provider_revision = 99 WHERE id = $1`, s.lead)
			s.leadRow(1, s.phase(), smStr("opus"), nil)
			s.wantDecidedUnavailable(t, s.claim(t))
		})
	}
}

// operatorSelectedClaude makes the fixture owner a granted recipient that has the organization definition
// selected as the Claude source.
func operatorSelectedClaude(fx *clFix) *opDef {
	fx.t.Helper()
	d := newOpDef(fx.t, fx.env, fx.userID)
	d.grant()
	fx.env.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = $3 WHERE id = $1`, fx.userID, d.op, sharedScopeID)
	return d
}

// TestOperatorSourceSelectsTheClaudeCheckerLaneLiveDB pins that the lane read reports an organization-funded
// selection exactly as it reports a personal one (R12: no new mode column on GetUserProviderLaneSources,
// PRD D27), so checkerLaneDecision decides a Claude checker Provider for it (PRD #4322 M2, D26: it was
// Refused before) and a Codex checker under an organization-funded Claude lead (no Codex source) takes the
// vendor Codex lane and gets a vendor child, as for a personal Claude provider since #4822. A Claude
// checker created under the selection freezes the OPERATOR binding of the definition (key mode
// operator_key, the custody row and its key_rev) with no vendor credential, at both stages.
func TestOperatorSourceSelectsTheClaudeCheckerLaneLiveDB(t *testing.T) {
	t.Run("the lane read decides a Claude checker Provider", func(t *testing.T) {
		fx := newCLFix(t)
		operatorSelectedClaude(fx)
		sources, err := fx.env.q.GetUserProviderLaneSources(fx.env.ctx, fx.userID)
		if err != nil {
			t.Fatal(err)
		}
		if !sources.ClaudeProviderID.Valid || sources.CodexProviderID.Valid {
			t.Fatalf("lane sources = claude %v codex %v, want only the organization Claude selection", sources.ClaudeProviderID.Valid, sources.CodexProviderID.Valid)
		}
		if got := checkerLaneDecision(HarnessClaude, sources); got != checkerLaneProvider {
			t.Errorf("Claude checker decision = %d, want Provider", got)
		}
		if got := checkerLaneDecision(HarnessCodex, sources); got != checkerLaneVendor {
			t.Errorf("Codex checker under the organization-funded selection = %d, want Vendor", got)
		}
	})
	for _, stage := range []string{"plan", "code"} {
		t.Run(stage+"/creation under an organization-funded lead gets a vendor Codex child", func(t *testing.T) {
			fx := newCLFix(t)
			operatorSelectedClaude(fx)
			lead := fx.lead(stage, true)
			if lead.ModelProviderKeyMode.String != "operator_key" {
				t.Fatalf("lead key mode = %q, want operator_key", lead.ModelProviderKeyMode.String)
			}
			w := fx.worker(clCaps(append(clProviderCaps, clCheckerCap)...))
			cc, err := fx.submit(w, lead.ID, stage)
			fx.wantVendorChild(cc, err)
		})
		t.Run(stage+"/creation of a Claude checker freezes the operator binding", func(t *testing.T) {
			s, d, _ := newOperatorClaudeChecker(t, stage, "named")
			d.wantBound(s.child, d.custody, d.custRev)
			child := mustRun(t, s.env, s.child)
			if child.Harness != "claude" || child.Kind != "cross_check" || child.ModelProviderKeyMode.String != "operator_key" ||
				child.AnthropicSecretID.Valid || child.CodexSecretID.Valid || child.CredentialOverrideSecretID.Valid {
				t.Fatalf("child = harness %s kind %s mode %q anthropic=%v codex=%v, want an operator-bound Claude checker with no vendor credential",
					child.Harness, child.Kind, child.ModelProviderKeyMode.String, child.AnthropicSecretID, child.CodexSecretID)
			}
		})
	}
}

// newOperatorClaudeChecker builds the organization-funded Claude checker of a Codex lead at one stage: the
// owner is admitted to the definition by name ("named") or through all-users alone ("all-users"), selects
// it as the Claude source, and the checker is created through the real submit path, then the service's
// statements are traced so the sealed-key reads of a claim can be counted.
func newOperatorClaudeChecker(t *testing.T, stage, admission string) (*smLive, *opDef, *queryTrace) {
	t.Helper()
	s := newCPCBase(t, stage)
	d := newOpDef(t, s.env, s.userID)
	switch admission {
	case "named":
		d.grant()
	case "all-users":
		d.setAllUsers(true)
	default:
		t.Fatalf("unknown admission %q", admission)
	}
	s.env.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = $3 WHERE id = $1`, s.userID, d.op, sharedScopeID)
	s.cpcLeadRow(cpcLeadModel)
	s.cpcCaps(cpcProviderCaps)
	cc, err := s.cpcSubmit()
	s.cpcWantChild(cc, err)
	return s, d, traceService(t, s.env, s.svc, false, nil)
}

// TestOperatorBoundClaudeCheckerClaimLiveDB is the claim half of the organization-funded Claude checker
// (PRD #4322 M2, D26), at both stages and for both admissions (a named grant, and all-users alone). A
// granted recipient's claim delivers the organization key as a provider object with no vendor token,
// through exactly one sealed-key read and open. A revoke before the claim (assembly) delivers nothing with
// ZERO sealed-key opens, and a revoke between assembly and the finisher's final locked re-check delivers
// nothing after exactly the one open assembly made; both settle the check failed/checker_unavailable
// lead-first and fail the child guardrail_blocked, never parked.
func TestOperatorBoundClaudeCheckerClaimLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range []string{"named", "all-users"} {
			t.Run(stage+"/"+admission+"/delivered with the organization key", func(t *testing.T) {
				s, d, trace := newOperatorClaudeChecker(t, stage, admission)
				p := s.claim(t)
				s.cpcWantDelivered(p, true)
				wantOrgBinding(t, p.Secrets.Provider, p.Secrets.AnthropicOAuthToken, d)
				if n := sinkReads(trace); n != 1 {
					t.Fatalf("sealed-key reads = %d, want exactly one open", n)
				}
				wantNoFallback(t, trace)
				got := mustRun(t, s.env, s.child)
				if got.AnthropicSecretID.Valid || got.CodexSecretID.Valid {
					t.Fatalf("the claim recorded a vendor credential on an organization-funded checker: anthropic=%v codex=%v", got.AnthropicSecretID, got.CodexSecretID)
				}
				d.wantBound(s.child, d.custody, d.custRev)
			})
		}
		t.Run(stage+"/early revoke at assembly: zero opens, decided unavailable lead-first", func(t *testing.T) {
			s, d, trace := newOperatorClaudeChecker(t, stage, "named")
			d.revoke()
			s.wantDecidedUnavailable(t, s.claim(t))
			if n := sinkReads(trace); n != 0 {
				t.Fatalf("sealed-key reads = %d, want zero opens", n)
			}
		})
		t.Run(stage+"/late revoke between assembly and the final recheck: zero deliveries", func(t *testing.T) {
			s, d, trace := newOperatorClaudeChecker(t, stage, "named")
			ran := 0
			s.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, run store.Run, p *ClaimPayload, err error) {
				if run.ID != s.child {
					return
				}
				if err != nil || p == nil || p.Secrets.Provider == nil {
					t.Errorf("assembly must succeed with a provider payload: payload=%v err=%v", p != nil, err)
				}
				ran++
				d.revoke()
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
}

// TestOperatorSourceIsolatedLaneAdmissionLiveDB pins the isolated-lane rules for an organization-funded
// source (R12; PRD #4322 M3 admits it): a site-list job under a granted, usable organization selection is
// refused at creation with no row unless its host is an operator-listed isolated provider host (judged after
// the grant, which the source rung holds), and is then frozen as an operator_key job on its egress profile;
// an organization-bound run that carries an egress profile and is NOT a job is still refused at claim
// assembly before any credential read. (Renamed from TestOperatorSourceIsRefusedByTheIsolatedLaneLiveDB.)
func TestOperatorSourceIsolatedLaneAdmissionLiveDB(t *testing.T) {
	t.Run("a site-list job: refused for an unlisted host, admitted for a listed one", func(t *testing.T) {
		p := newPJobFix(t)
		d := newOpDef(t, p.env, p.userID)
		d.grant()
		p.env.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = $3 WHERE id = $1`, p.userID, d.op, sharedScopeID)
		if r := p.mustCreate(); r.ModelProviderKeyMode.String != "operator_key" {
			t.Fatalf("control: the plain job key mode = %q, want operator_key (the selection is usable)", r.ModelProviderKeyMode.String)
		}
		_, name := p.je.seedProfile(t, "docs.example.com")
		before := p.jobCount()
		if _, err := p.svc.CreateJobRun(p.env.ctx, profileReq(cliCaller(p.userID), name)); !errors.Is(err, ErrProviderHostNotAdmittedIsolated) {
			t.Fatalf("site-list job with no listed host: err = %v, want provider_host_not_admitted_isolated", err)
		}
		p.wantNoNewJob(before)

		p.svc.p.IsolatedProviderHosts = []string{pisoLaneHost}
		v, err := p.svc.CreateJobRun(p.env.ctx, profileReq(cliCaller(p.userID), name))
		if err != nil {
			t.Fatalf("site-list job with the host listed: %v", err)
		}
		r := mustRun(t, p.env, v.ID)
		if r.ModelProviderKeyMode.String != "operator_key" || uuid.UUID(r.ModelProviderID.Bytes) != d.op || uuid.UUID(r.ModelProviderKeySecretID.Bytes) != d.custody ||
			r.ModelProviderKeyRev.Int64 != d.custRev || !r.EgressProfileID.Valid || r.AnthropicSecretID.Valid {
			t.Fatalf("admitted job = %+v profile %v, want operator_key on %s custody %s key_rev %d with its egress profile and no vendor credential",
				bindingOfRun(r), r.EgressProfileID, d.op, d.custody, d.custRev)
		}

		// Revoking the grant leaves the next create at the source rung: provider_source_unusable, never the host.
		d.revoke()
		if _, err := p.svc.CreateJobRun(p.env.ctx, profileReq(cliCaller(p.userID), name)); !isUnusable(err, SourceUnusableNotGranted) {
			t.Fatalf("site-list job after the grant is revoked: err = %v, want provider_source_unusable (not_granted)", err)
		}
	})
	t.Run("a profile-bound organization ISSUE run is refused at claim assembly", func(t *testing.T) {
		f := newOpClaim(t)
		f.d.grant()
		profile := uuid.New()
		f.env.exec(`INSERT INTO egress_profiles (id, name, hosts) VALUES ($1, $2, string_to_array('docs.example.com', ','))`, profile, "op-iso-"+profile.String()[:8])
		runID := uuid.New()
		t.Cleanup(func() {
			_, _ = f.env.pool.Exec(context.Background(), `DELETE FROM runs WHERE id = $1`, runID)
			_, _ = f.env.pool.Exec(context.Background(), `DELETE FROM egress_profiles WHERE id = $1`, profile)
		})
		f.env.exec(`INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description,
		    status, status_since, worker_id, started_at, budget_wall_seconds, session_id, harness, egress_profile_id,
		    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
		    VALUES ($1, $2, $3, 'issue', 4540, 't', 'd', 'claimed', now(), $4, now(), 3600, 'sess-op-iso', 'claude', $5,
		            $6, 1, 'operator_key', $7, $8)`,
			runID, f.userID, f.repoID, f.workerID, profile, f.d.op, f.d.custody, f.d.custRev)
		run := mustRun(t, f.env, runID)
		// The lane worker advertises claude_provider_v1, so the isolated non-job term (not the capability check) refuses.
		lane := store.Worker{IsolatedLane: true, ProtocolCapabilities: []string{capability.ClaudeProviderV1}}
		_, err := f.svc.assembleClaim(f.env.ctx, lane, run)
		if !errors.Is(err, ErrProviderLaneUnsupported) {
			t.Fatalf("assembleClaim err = %v, want provider_lane_unsupported", err)
		}
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want the refusal before any open", n)
		}
	})
}

// revokeRecipients is the admin POST revoke-recipients transaction (AdminRevokeProviderRecipients): the
// definition row FOR NO KEY UPDATE, all-users off, every named grant deleted, one commit.
func (d *opDef) revokeRecipients() {
	d.t.Helper()
	tx, err := d.env.pool.Begin(d.env.ctx)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(d.env.ctx) }()
	q := store.New(tx)
	if _, err := q.LockSharedModelProviderForEdit(d.env.ctx, d.op); err != nil {
		d.t.Fatalf("lock the definition: %v", err)
	}
	if n, err := q.SetOperatorAllUsers(d.env.ctx, store.SetOperatorAllUsersParams{ID: d.op, Enabled: false}); err != nil || n != 1 {
		d.t.Fatalf("all-users off: n=%d err=%v", n, err)
	}
	if _, err := q.DeleteAllModelProviderGrants(d.env.ctx, d.op); err != nil {
		d.t.Fatalf("delete every named grant: %v", err)
	}
	if err := tx.Commit(d.env.ctx); err != nil {
		d.t.Fatalf("commit: %v", err)
	}
}

func (d *opDef) retire() {
	d.t.Helper()
	d.env.exec(`UPDATE model_providers SET retired_at = now() WHERE id = $1`, d.op)
}

// opIncident is two recipients of ONE organization-funded definition, each with a queued run frozen at its
// current custody row: u1 is granted by name only, u2 through all-users only (no named grant).
func opIncident(t *testing.T) (f1, f2 *opClaim, r1, r2 uuid.UUID) {
	t.Helper()
	return opIncidentFor(t, harnessClaude)
}

// opIncidentFor is opIncident for either engine's definition: f1's, bound by name and through all-users.
func opIncidentFor(t *testing.T, engine string) (f1, f2 *opClaim, r1, r2 uuid.UUID) {
	t.Helper()
	f1, f2 = newOpClaimFor(t, engine), newOpClaimFor(t, engine)
	d2 := *f1.d
	d2.userID = f2.userID
	f1.d.grant()
	f1.d.setAllUsers(true)
	r1 = f1.issue(t)
	r2 = f2.issue(t)
	d2.bindRun(r2)
	return f1, f2, r1, r2
}

func (f *opClaim) wantDelivers(t *testing.T, who string, runID uuid.UUID, d *opDef) {
	t.Helper()
	p, err := f.claim(t)
	if err != nil || p == nil || p.RunID != runID.String() {
		t.Fatalf("%s: Claim = (delivered=%t, %v), want the run", who, p != nil, err)
	}
	wantOrgBinding(t, p.Secrets.Provider, p.Secrets.AnthropicOAuthToken, d)
}

func (f *opClaim) wantRefuses(t *testing.T, who string, runID uuid.UUID, reason string) {
	t.Helper()
	if p, err := f.claim(t); err != nil || p != nil {
		t.Fatalf("%s: Claim = (delivered=%t, %v), want zero deliveries", who, p != nil, err)
	}
	f.wantParked(t, runID, reason)
	if n := sinkReads(f.trace); n != 0 {
		t.Fatalf("%s: sealed-key reads = %d, want zero opens on a refusal", who, n)
	}
}

// TestOperatorIncidentStopLiveDB is R11 end to end through real claims. With overlapping all-users and a
// named grant, removing either alone keeps the claim authorized through the other; POST revoke-recipients
// (all-users off and every named grant deleted, one transaction) stops both. Key disable and key delete stop
// every recipient (the custody identity no longer matches), and still do after the definition is retired;
// retire alone keeps a frozen run's authority (ADR-4324 D8).
func TestOperatorIncidentStopLiveDB(t *testing.T) {
	t.Run("removing the named grant alone keeps the all-users path", func(t *testing.T) {
		f1, _, r1, _ := opIncident(t)
		f1.d.revoke()
		f1.wantDelivers(t, "u1", r1, f1.d)
	})
	t.Run("switching all-users off alone keeps the named grant", func(t *testing.T) {
		f1, f2, r1, r2 := opIncident(t)
		f1.d.setAllUsers(false)
		f1.wantDelivers(t, "u1 (named)", r1, f1.d)
		// u2 had only the all-users path: it is the control that the switch really took effect.
		f2.wantRefuses(t, "u2 (all-users only)", r2, "provider_not_granted")
	})
	t.Run("revoke-recipients stops the named and the all-users recipient", func(t *testing.T) {
		f1, f2, r1, r2 := opIncident(t)
		f1.d.revokeRecipients()
		f1.wantRefuses(t, "u1 (named)", r1, "provider_not_granted")
		f2.wantRefuses(t, "u2 (all-users)", r2, "provider_not_granted")
	})
	for _, afterRetire := range []bool{false, true} {
		suffix := ""
		if afterRetire {
			suffix = " after the definition is retired"
		}
		t.Run("key disable stops everyone"+suffix, func(t *testing.T) {
			f1, f2, r1, r2 := opIncident(t)
			if afterRetire {
				f1.d.retire()
			}
			f1.d.disableKey()
			f1.wantRefuses(t, "u1", r1, "provider_binding_stale")
			f2.wantRefuses(t, "u2", r2, "provider_binding_stale")
		})
		t.Run("key delete stops everyone"+suffix, func(t *testing.T) {
			f1, f2, r1, r2 := opIncident(t)
			if afterRetire {
				f1.d.retire()
			}
			f1.d.deleteKey()
			f1.wantRefuses(t, "u1", r1, "provider_binding_stale")
			f2.wantRefuses(t, "u2", r2, "provider_binding_stale")
		})
	}
	t.Run("retire alone keeps a frozen run's authority", func(t *testing.T) {
		f1, f2, r1, r2 := opIncident(t)
		f1.d.retire()
		f1.wantDelivers(t, "u1", r1, f1.d)
		f2.wantDelivers(t, "u2", r2, f1.d)
	})
}
