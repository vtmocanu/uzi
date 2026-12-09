package workersvc

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_lanes_livedb_test.go is PRD #5028 M2 (m3) against a real Postgres: the lifecycle of an
// organization-funded Codex definition AFTER a run froze it, in the claim, judge and checker lanes. The Codex
// twins of TestOperatorIncidentStopLiveDB (operator_provider_lanes_livedb_test.go): an incident stops every
// recipient at the claim, a key change is final for the run, and a retired definition keeps the runs that
// froze it while refusing every new use. The source-switch controls pin that a run's binding, its claim and
// its successors follow the FROZEN binding, never the owner's current Codex source, while a fresh freeze (a
// ci_fix, a judge, a checker) follows the CURRENT one. Every change is committed BEFORE the claim or the
// create it affects (sequential, never racing). Skipped unless UZI_TEST_DATABASE_URL points at a throwaway
// Postgres; run via ./e2e/run-store-it.sh. Every test name ends LiveDB.

// setCodexSourceAs is the select route's transaction (handler.setMyProviderSource, PUT
// /api/me/providers/codex-source) at the service level, which is where the usability decision lives: under
// the owner's secret-mutation lock it takes the definition row FOR SHARE (LockProviderForSelect), re-reads
// it grant-aware (GetVisibleProviderForUse), writes the selection (SetUserProviderSource) and reads it back
// through the SAME resolver run creation uses (ResolveProviderSource), and a refusal rolls the write back. A
// nil provider clears the source. The handler itself is covered by the handler tests; this seam is the one
// that decides retired, base_url_not_allowed and key_disabled.
func setCodexSourceAs(t *testing.T, env codexTestEnv, svc *Service, userID uuid.UUID, provider *uuid.UUID) error {
	t.Helper()
	tx, err := env.pool.Begin(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(env.ctx) }()
	if err := store.LockSecretMutation(env.ctx, tx, userID); err != nil {
		t.Fatal(err)
	}
	q := store.New(tx)
	set := store.SetUserProviderSourceParams{Engine: harnessCodex, ID: userID}
	if provider != nil {
		set.ProviderID = pgtype.UUID{Bytes: *provider, Valid: true}
		if _, err := q.LockProviderForSelect(env.ctx, store.LockProviderForSelectParams{ID: *provider, UserID: userID}); err != nil {
			t.Fatalf("lock the definition for select: %v", err)
		}
		if _, err := q.GetVisibleProviderForUse(env.ctx, store.GetVisibleProviderForUseParams{ID: *provider, UserID: userID}); err != nil {
			t.Fatalf("read the definition the owner may use: %v", err)
		}
	}
	if _, err := q.SetUserProviderSource(env.ctx, set); err != nil {
		t.Fatalf("write the Codex source: %v", err)
	}
	if provider != nil {
		res, err := ResolveProviderSource(env.ctx, q, userID, harnessCodex, svc.providerAllow)
		if err != nil {
			t.Fatal(err)
		}
		if err := res.Err(); err != nil {
			return err
		}
	}
	if err := tx.Commit(env.ctx); err != nil {
		t.Fatal(err)
	}
	return nil
}

// codexSourceOf reads the owner's selected Codex definition (the zero UUID when none).
func codexSourceOf(t *testing.T, env codexTestEnv, userID uuid.UUID) uuid.UUID {
	t.Helper()
	var id *uuid.UUID
	if err := env.pool.QueryRow(env.ctx, `SELECT codex_provider_id FROM users WHERE id = $1`, userID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// TestCodexOperatorIncidentStopLiveDB is the Codex twin of TestOperatorIncidentStopLiveDB: R11 end to end
// through real claims. With overlapping all-users and a named grant, removing either alone keeps the claim
// authorized through the other; POST revoke-recipients (all-users off and every named grant deleted, one
// transaction) stops both. Key disable and key delete stop every recipient (the custody identity no longer
// matches), and still do after the definition is retired; retire alone keeps a frozen run's authority.
func TestCodexOperatorIncidentStopLiveDB(t *testing.T) {
	t.Run("removing the named grant alone keeps the all-users path", func(t *testing.T) {
		f1, _, r1, _ := opIncidentFor(t, harnessCodex)
		f1.d.revoke()
		f1.wantDelivers(t, "u1", r1, f1.d)
	})
	t.Run("switching all-users off alone keeps the named grant", func(t *testing.T) {
		f1, f2, r1, r2 := opIncidentFor(t, harnessCodex)
		f1.d.setAllUsers(false)
		f1.wantDelivers(t, "u1 (named)", r1, f1.d)
		// u2 had only the all-users path: it is the control that the switch really took effect.
		f2.wantRefuses(t, "u2 (all-users only)", r2, "provider_not_granted")
	})
	t.Run("revoke-recipients stops the named and the all-users recipient", func(t *testing.T) {
		f1, f2, r1, r2 := opIncidentFor(t, harnessCodex)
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
			f1, f2, r1, r2 := opIncidentFor(t, harnessCodex)
			if afterRetire {
				f1.d.retire()
			}
			f1.d.disableKey()
			f1.wantRefuses(t, "u1", r1, "provider_binding_stale")
			f2.wantRefuses(t, "u2", r2, "provider_binding_stale")
		})
		t.Run("key delete stops everyone"+suffix, func(t *testing.T) {
			f1, f2, r1, r2 := opIncidentFor(t, harnessCodex)
			if afterRetire {
				f1.d.retire()
			}
			f1.d.deleteKey()
			f1.wantRefuses(t, "u1", r1, "provider_binding_stale")
			f2.wantRefuses(t, "u2", r2, "provider_binding_stale")
		})
	}
	t.Run("retire alone keeps a frozen run's authority", func(t *testing.T) {
		f1, f2, r1, r2 := opIncidentFor(t, harnessCodex)
		f1.d.retire()
		f1.wantDelivers(t, "u1", r1, f1.d)
		f2.wantDelivers(t, "u2", r2, f1.d)
	})
}

// TestCodexOperatorKeyChangeAfterCreationLiveDB: the key of a definition changes AFTER a run froze it through
// the production create path and BEFORE its first claim. A rotation (replace), a disable and a delete each
// leave the frozen (custody id, key_rev) pair unmatched, so the claim parks provider_binding_stale with zero
// opens and nothing delivered, with or without the definition retired. The refusal is final for the run:
// the owner's Resume is refused (a stale hold has no resume), the promoter never lists it, and repairing the
// key (a re-enable, a restore, a second replace) does not bring it back, because the repaired key is a
// different identity from the frozen one.
func TestCodexOperatorKeyChangeAfterCreationLiveDB(t *testing.T) {
	changes := []struct {
		name   string
		change func(d *opDef)
		repair func(d *opDef) // what an admin does afterwards to give the definition a usable key again
	}{
		{"key rotation", func(d *opDef) { d.replaceKey() }, func(d *opDef) { d.replaceKey() }},
		{"key disable", func(d *opDef) { d.disableKey() }, func(d *opDef) { d.enableKey() }},
		{"key delete", func(d *opDef) { d.deleteKey() }, func(d *opDef) { d.restoreKey() }},
	}
	for _, afterRetire := range []bool{false, true} {
		for _, c := range changes {
			name := c.name
			if afterRetire {
				name += " after the definition is retired"
			}
			t.Run(name, func(t *testing.T) {
				f := newCodexKindFix(t, codexAdmitNamed)
				run := f.codexTask(t)
				frozenID, frozenRev := f.d.custody, f.d.custRev
				if afterRetire {
					f.d.retire()
				}
				c.change(f.d)
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("claim = (delivered %t, %v), want zero deliveries", p != nil, err)
				}
				f.wantParked(t, run.ID, "provider_binding_stale")
				if n := sinkReads(f.trace); n != 0 {
					t.Fatalf("sealed-key reads = %d, want zero opens", n)
				}
				wantNoFallback(t, f.trace)
				f.d.wantBound(run.ID, frozenID, frozenRev)

				// Final for the run: a repaired key does not bring it back.
				c.repair(f.d)
				if err := f.ownerResume(t, run.ID); !errors.Is(err, pgx.ErrNoRows) {
					t.Fatalf("ResumePausedRun of a provider_binding_stale hold = %v, want it refused (no rows)", err)
				}
				if n := f.promote(t); n != 0 {
					t.Fatalf("the promoter re-queued %d runs, want none for a stale hold", n)
				}
				if p, err := f.claim(t); err != nil || p != nil {
					t.Fatalf("claim after the repair = (delivered %t, %v), want nothing to claim", p != nil, err)
				}
				f.wantParked(t, run.ID, "provider_binding_stale")
				if n := sinkReads(f.trace); n != 0 {
					t.Fatalf("sealed-key reads after the repair = %d, want zero opens", n)
				}
				f.d.wantBound(run.ID, frozenID, frozenRev)
			})
		}
	}
}

// TestCodexOperatorRetiredFrozenRunStillClaimsLiveDB is the positive control of the retirement cases: a run
// that froze the definition BEFORE it was retired still claims and receives the organization key through one
// sealed-key read, because retiring a definition keeps the runs bound to it (ADR-4324 D8) while its grant, key
// and destination are intact. It is the case that reddens a retirement refusal added to the claim's
// definition-row fence.
func TestCodexOperatorRetiredFrozenRunStillClaimsLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		t.Run(admission, func(t *testing.T) {
			f := newCodexKindFix(t, admission)
			run := f.codexTask(t)
			f.d.retire()
			f.wantCodexClaimDelivers(t, run.ID)
		})
	}
}

// enqueueCodexJudge enqueues the owner's Codex judge for a fresh completed Codex target through the
// automatic path (maybeEnqueueJudge on a judge-enabled service), and returns the target.
func (f *opClaim) enqueueCodexJudge(t *testing.T) store.Run {
	t.Helper()
	svc := judgeEnqueueSvc(f.env, f.userID)
	svc.p.ProviderAllowedBaseURLs = f.svc.p.ProviderAllowedBaseURLs
	target := seedJudgeTarget(t, f.env, f.userID, f.repoID, harnessCodex, freshIID())
	svc.maybeEnqueueJudge(f.env.ctx, target)
	return target
}

// wantJudgeBoundTo asserts the target's judge is a Codex judge bound to d's current custody identity with no
// vendor credential.
func (f *opClaim) wantJudgeBoundTo(t *testing.T, target store.Run, d *opDef) {
	t.Helper()
	jid, harness, ok := judgeForTarget(t, f.env, target.ID)
	if !ok || harness != harnessCodex {
		t.Fatalf("judge for the target = (%v, %q, %t), want a Codex judge", jid, harness, ok)
	}
	d.wantBound(jid, d.custody, d.custRev)
	if j := mustRun(t, f.env, jid); j.CodexSecretID.Valid || j.AnthropicSecretID.Valid || j.CredentialOverrideSecretID.Valid {
		t.Fatal("an organization-funded Codex judge carries a vendor credential")
	}
}

// wantJudgeVendor asserts the target's judge is a vendor Codex judge: the Codex harness, a frozen vendor
// credential and no provider binding.
func (f *opClaim) wantJudgeVendor(t *testing.T, target store.Run) {
	t.Helper()
	jid, harness, ok := judgeForTarget(t, f.env, target.ID)
	if !ok || harness != harnessCodex {
		t.Fatalf("judge for the target = (%v, %q, %t), want a Codex judge", jid, harness, ok)
	}
	j := mustRun(t, f.env, jid)
	if b := bindingOfRun(j); b != (bindingParams{}) || !j.CodexSecretID.Valid {
		t.Fatalf("judge binding %+v codex credential %t, want a vendor Codex judge (no binding, a frozen vendor credential)", b, j.CodexSecretID.Valid)
	}
}

// newCodexOperatorCLFix is the checker-lane fixture of an organization-funded Codex source: a vendor-complete
// owner (an Anthropic token and a usable vendor Codex subscription, so an unintended vendor fallback would
// succeed and fail the test) who selects an organization-funded Codex definition and is admitted to it.
func newCodexOperatorCLFix(t *testing.T, admission string) (*clFix, *opDef) {
	t.Helper()
	fx := newCLFix(t)
	d := newOpDefFor(t, fx.env, fx.userID, harnessCodex)
	d.admit(admission)
	selectCodexSource(t, fx.env, fx.userID, d.op)
	return fx, d
}

// clOperatorCaps is a lead worker able to carry an organization-funded Codex checker: the Codex provider and
// checker capabilities and codex_provider_operator_v1.
func clOperatorCaps() []string {
	return clCaps(append(append([]string{}, clProviderCaps...), clCheckerCap, capability.CodexProviderOperatorV1)...)
}

// wantOperatorChild asserts a checker child bound to d's organization-funded identity with no vendor credential.
func (fx *clFix) wantOperatorChild(cc store.CrossCheck, err error, d *opDef) store.Run {
	fx.t.Helper()
	if err != nil || !cc.CheckerRunID.Valid {
		fx.t.Fatalf("expected an organization-funded checker child: checker=%v err=%v", cc.CheckerRunID.Valid, err)
	}
	child := mustRun(fx.t, fx.env, uuid.UUID(cc.CheckerRunID.Bytes))
	if child.Kind != "cross_check" || child.Harness != harnessCodex || child.CodexSecretID.Valid || child.CodexAuthMode.Valid ||
		child.AnthropicSecretID.Valid || child.CredentialOverrideSecretID.Valid {
		fx.t.Fatalf("child = kind %s harness %s, want a Codex checker with no vendor credential", child.Kind, child.Harness)
	}
	d.wantBound(child.ID, d.custody, d.custRev)
	return child
}

// TestCodexOperatorRetiredDefinitionRefusesNewUseLiveDB: with the grant, the key and the destination intact,
// a definition that is RETIRED refuses every NEW use of the owner's Codex source and falls back to nothing:
// a new select (the select route's transaction), a run created with the explicit Codex harness (a usable
// Claude default would otherwise win), a ci_fix (a fresh freeze), the run's Codex judge (skipped with the
// recorded reason, no vendor judge), and the Codex checker at both stages (the plan stage takes the human
// gate, the code stage decides checker_unavailable). The control before the retirement is the same call
// succeeding on the same fixture.
func TestCodexOperatorRetiredDefinitionRefusesNewUseLiveDB(t *testing.T) {
	t.Run("a new select is refused provider_source_unusable (retired) and writes nothing", func(t *testing.T) {
		f := newCodexKindFix(t, codexAdmitNamed)
		if err := setCodexSourceAs(t, f.env, f.svc, f.userID, nil); err != nil {
			t.Fatal(err)
		}
		if err := setCodexSourceAs(t, f.env, f.svc, f.userID, &f.d.op); err != nil {
			t.Fatalf("control: select of the usable definition = %v, want the selection", err)
		}
		if got := codexSourceOf(t, f.env, f.userID); got != f.d.op {
			t.Fatalf("control: selected = %s, want %s", got, f.d.op)
		}
		if err := setCodexSourceAs(t, f.env, f.svc, f.userID, nil); err != nil {
			t.Fatal(err)
		}
		f.d.retire()
		err := setCodexSourceAs(t, f.env, f.svc, f.userID, &f.d.op)
		if !isUnusable(err, SourceUnusableRetired) {
			t.Fatalf("select of a retired definition = %v, want provider_source_unusable (retired)", err)
		}
		if got := codexSourceOf(t, f.env, f.userID); got != uuid.Nil {
			t.Fatalf("a refused select left the source %s, want none", got)
		}
	})

	t.Run("a run created with the explicit Codex harness is refused retired, where the Claude default wins implicitly", func(t *testing.T) {
		f := newCodexKindFix(t, codexAdmitNamed)
		// The fixture owner already holds a default Anthropic token: the stored default alone moves to Claude.
		f.env.exec(`UPDATE users SET default_harness = 'claude' WHERE id = $1`, f.userID)
		f.d.retire()
		create := func(explicit *Harness) (store.Run, error) {
			iid := freshIID()
			seedEligibleIssue(t, f.env, f.repoID, iid)
			return f.svc.CreateRun(f.env.ctx, f.userID, f.repoID, iid, "after the retirement", nil, nil, false, nil, nil, explicit, nil, nil, nil)
		}
		// The control: with no pin the usable Claude default wins and the run is a vendor Claude run.
		implicit, err := create(nil)
		if err != nil {
			t.Fatalf("implicit create with a usable Claude default: %v", err)
		}
		if r := mustRun(t, f.env, implicit.ID); r.Harness != harnessClaude || bindingOfRun(r) != (bindingParams{}) {
			t.Fatalf("implicit run = harness %s binding %+v, want a vendor Claude run", r.Harness, bindingOfRun(r))
		}
		before := f.env.countRunsForUser(t, f.userID)
		codex := HarnessCodex
		if _, err := create(&codex); !isUnusable(err, SourceUnusableRetired) {
			t.Fatalf("explicit Codex create on a retired source = %v, want provider_source_unusable (retired)", err)
		}
		if f.env.countRunsForUser(t, f.userID) != before {
			t.Fatal("a refused creation inserted a run")
		}
	})

	t.Run("a ci_fix created after the retirement is refused retired", func(t *testing.T) {
		f := newCodexKindFix(t, codexAdmitNamed)
		f.d.retire()
		before := f.env.countRunsForUser(t, f.userID)
		_, err := codexFreshKind(t, runkind.CIFix).create(t, f)
		if !isUnusable(err, SourceUnusableRetired) {
			t.Fatalf("ci_fix create on a retired source = %v, want provider_source_unusable (retired)", err)
		}
		if f.env.countRunsForUser(t, f.userID) != before {
			t.Fatal("a refused creation inserted a run")
		}
	})

	t.Run("the run's Codex judge is skipped with the recorded reason and no vendor judge is made", func(t *testing.T) {
		f := newCodexKindFix(t, codexAdmitNamed)
		control := f.enqueueCodexJudge(t)
		f.wantJudgeBoundTo(t, control, f.d)
		f.d.retire()
		target := f.enqueueCodexJudge(t)
		noJudgeAnywhere(t, f.env, target.ID, "the owner's Codex source is retired")
		wantSkip(t, f.env, target.ID, harnessCodex, JudgeSkipProviderSourceUnusable)
	})

	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission+"/the Codex checker is unavailable, never a vendor child", func(t *testing.T) {
				fx, d := newCodexOperatorCLFix(t, admission)
				lead := fx.lead(stage, false)
				w := fx.worker(clOperatorCaps())
				freezes := fx.countFreeze()
				// The control: the same lead's checker, created before the retirement, is bound to the definition.
				control := fx.lead(stage, false)
				cc, err := fx.submit(w, control.ID, stage)
				fx.wantOperatorChild(cc, err, d)

				// The plan stage's gate declaration the worker makes when no checker can be created is attested by
				// the server from the owner's Codex source: refused while the source has a checker lane, attested
				// (so the lead lands on the human gate) once the source is unusable.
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

				d.retire()
				before := fx.runCount()
				cc, err = fx.submit(w, lead.ID, stage)
				fx.wantUnavailable(stage, cc, err, before)
				if *freezes != 0 {
					t.Fatalf("a refused checker reached the vendor Codex freeze %d times", *freezes)
				}
				if stage == "plan" {
					if err := attest(); err != nil {
						t.Fatalf("checker_unavailable attestation over a retired source = %v, want it attested (the human gate)", err)
					}
				}
			})
		}
	}
}

// TestCodexOperatorSourceSwitchAfterCreationLiveDB: the owner changes the Codex source after a run froze the
// organization-funded definition d1, by switching it to another usable definition d2 and, separately, by
// clearing it (d1 is never deleted). The run is NOT rebound (provider, revision, mode, custody id and key_rev
// are unchanged) and its claim still delivers d1's frozen key through one sealed-key read, and an inheriting
// successor (an mr_rework) inherits the frozen binding, not the new source. A fresh freeze follows the CURRENT
// source: a ci_fix and a Codex judge created after the switch bind d2, and after the clear they are vendor
// Codex runs. These are the cases that redden a claim that reads the owner's current source instead of the
// frozen binding, and an inherit that freezes from it.
func TestCodexOperatorSourceSwitchAfterCreationLiveDB(t *testing.T) {
	for _, admission := range codexAdmissions {
		for _, change := range []string{"switched to another definition", "cleared"} {
			t.Run(admission+"/"+change, func(t *testing.T) {
				f := newCodexKindFix(t, admission)
				d1 := f.d
				src := f.inheritSource(t)
				run := f.codexTask(t)
				frozen := mustRun(t, f.env, run.ID)

				var d2 *opDef
				if change == "cleared" {
					if err := setCodexSourceAs(t, f.env, f.svc, f.userID, nil); err != nil {
						t.Fatal(err)
					}
				} else {
					d2 = newOpDefFor(t, f.env, f.userID, harnessCodex)
					d2.admit(admission)
					if err := setCodexSourceAs(t, f.env, f.svc, f.userID, &d2.op); err != nil {
						t.Fatalf("switch the source to the second definition: %v", err)
					}
				}
				if got := codexSourceOf(t, f.env, f.userID); (d2 == nil && got != uuid.Nil) || (d2 != nil && got != d2.op) {
					t.Fatalf("the owner's source = %s after the %s", got, change)
				}

				// The existing run is not rebound, and its claim delivers the frozen key.
				if after := mustRun(t, f.env, run.ID); bindingOfRun(after) != bindingOfRun(frozen) {
					t.Fatalf("the run was rebound: %+v -> %+v", bindingOfRun(frozen), bindingOfRun(after))
				}
				d1.wantBound(run.ID, d1.custody, d1.custRev)
				f.wantCodexClaimDelivers(t, run.ID)

				// An inheriting successor copies the frozen binding.
				succ, err := codexInheritKind(t, runkind.MRRework).create(t, f, src)
				if err != nil {
					t.Fatalf("mr_rework successor after the %s: %v", change, err)
				}
				got := mustRun(t, f.env, succ.ID)
				if bindingOfRun(got) != bindingOfRun(src) || uuid.UUID(got.ModelProviderID.Bytes) != d1.op {
					t.Fatalf("successor binding %+v, want the frozen %+v of %s", bindingOfRun(got), bindingOfRun(src), d1.op)
				}

				// A fresh freeze follows the current source.
				ci, err := codexFreshKind(t, runkind.CIFix).create(t, f)
				if err != nil {
					t.Fatalf("ci_fix after the %s: %v", change, err)
				}
				target := f.enqueueCodexJudge(t)
				if d2 != nil {
					d2.wantBound(ci.ID, d2.custody, d2.custRev)
					f.wantJudgeBoundTo(t, target, d2)
					return
				}
				if r := mustRun(t, f.env, ci.ID); bindingOfRun(r) != (bindingParams{}) || r.Harness != harnessCodex || !r.CodexSecretID.Valid {
					t.Fatalf("ci_fix after the clear = harness %s binding %+v codex credential %t, want a vendor Codex run", r.Harness, bindingOfRun(r), r.CodexSecretID.Valid)
				}
				f.wantJudgeVendor(t, target)
			})
		}
	}
}

// TestCodexOperatorCheckerFollowsTheCurrentSourceLiveDB: the Codex checker is a fresh freeze at both stages. A
// checker created while the owner's source is the organization-funded definition d1 binds d1; after the
// owner switches to d2 the next checker binds d2; after the owner clears the source the next checker is a
// vendor Codex child (one vendor freeze). No definition is deleted.
func TestCodexOperatorCheckerFollowsTheCurrentSourceLiveDB(t *testing.T) {
	for _, stage := range []string{"plan", "code"} {
		for _, admission := range codexAdmissions {
			t.Run(stage+"/"+admission, func(t *testing.T) {
				fx, d1 := newCodexOperatorCLFix(t, admission)
				w := fx.worker(clOperatorCaps())
				freezes := fx.countFreeze()

				cc, err := fx.submit(w, fx.lead(stage, false).ID, stage)
				fx.wantOperatorChild(cc, err, d1)

				d2 := newOpDefFor(t, fx.env, fx.userID, harnessCodex)
				d2.admit(admission)
				if err := setCodexSourceAs(t, fx.env, fx.svc, fx.userID, &d2.op); err != nil {
					t.Fatalf("switch the source to the second definition: %v", err)
				}
				cc, err = fx.submit(w, fx.lead(stage, false).ID, stage)
				fx.wantOperatorChild(cc, err, d2)

				if err := setCodexSourceAs(t, fx.env, fx.svc, fx.userID, nil); err != nil {
					t.Fatal(err)
				}
				cc, err = fx.submit(w, fx.lead(stage, false).ID, stage)
				fx.wantVendorChild(cc, err)
				if *freezes != 1 {
					t.Fatalf("vendor freeze count = %d, want 1 (the checker after the clear)", *freezes)
				}
			})
		}
	}
}
