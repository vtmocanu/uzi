package workersvc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4158 m1 live-DB coverage of the retained same-gate handoff's server half: the
// resume_gate_retainable claim field (S1), the require_no_switch_pending running fence (S2), the
// require_claimed_source retain-only fence (S3) and the readoption controls, all through the real
// service entry points against the migrated schema.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.

var handoffCaps = []string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.RetainedGateHandoffV1,
	capability.CrossCheckV1, capability.CrossCheckGatedV1, capability.CompletionSemanticPublicationV1}

// setCaps replaces the fixture worker's protocol capabilities in the row (Claim re-reads it) and
// in the in-memory worker the reports are sent as.
func (f *gateFix) setCaps(caps ...string) {
	f.t.Helper()
	f.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, f.wkr.ID, caps)
	f.wkr.ProtocolCapabilities = caps
}

// laneRun is an issue run on a cross-checked lane: "gated" (plan_cross_check_gated) or "required"
// (plan_cross_check_required with auto_approve already cleared by the gate park).
func (f *gateFix) laneRun(lane string) uuid.UUID {
	f.t.Helper()
	run := f.newRun("issue")
	switch lane {
	case "gated":
		f.exec(`UPDATE runs SET plan_cross_check_gated = true WHERE id = $1`, run)
	case "required":
		f.exec(`UPDATE runs SET plan_cross_check_required = true WHERE id = $1`, run)
	default:
		f.t.Fatalf("unknown lane %q", lane)
	}
	return run
}

// publishGate publishes the lane's gate at revision 1 with the given milestone form while the
// run is running, then returns the presentation id.
func (f *gateFix) publishGate(run uuid.UUID, ms *[]Milestone, tweak ...func(*StateRequest)) *uuid.UUID {
	f.t.Helper()
	a := uid()
	req := gateReq(i64(1), a)
	req.Milestones = ms
	for _, fn := range tweak {
		fn(&req)
	}
	f.mustPublish(run, req, 1)
	return a
}

// claimRetained requeues the run (the worker died) and claims it through the real Claim.
func (f *gateFix) claimRetained(run uuid.UUID) *ClaimPayload {
	f.t.Helper()
	f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
	c, err := f.svc.Claim(f.ctx, f.wkr, nil)
	if err != nil || c == nil || c.RunID != run.String() {
		f.t.Fatalf("Claim = %+v, %v, want run %s", c, err, run)
	}
	return c
}

func (f *gateFix) rowLine(run uuid.UUID) (status string, gen int64, requeues int32, released bool, refusals int32) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.ctx, `SELECT status, claim_generation, requeue_count, claim_released_at IS NOT NULL, gate_refusal_count FROM runs WHERE id = $1`, run).
		Scan(&status, &gen, &requeues, &released, &refusals); err != nil {
		f.t.Fatal(err)
	}
	return
}

func (f *gateFix) handoff(claim *ClaimPayload) StateRequest {
	f.t.Helper()
	w, ok := handoffWireReport(claim)
	if !ok {
		f.t.Fatalf("no handoff report for claim %+v", claim)
	}
	return w.request()
}

func (f *gateFix) sendReport(run uuid.UUID, req StateRequest) (StateReportResult, error) {
	f.t.Helper()
	return f.svc.SetStateReportWithReconciliation(f.ctx, f.wkr, run, req)
}

// approveBound applies a bound approve at revision rev through the production insert.
func (f *gateFix) approveBound(run uuid.UUID, rev int64) {
	f.t.Helper()
	f.exec(`INSERT INTO run_user_inputs (run_id, kind, body, consumed_at, applied_at, disposition, gate_binding, gate_revision)
	      VALUES ($1, 'approve_plan', '{}', now(), now(), 'applied', 'bound', $2)`, run, rev)
}

func (f *gateFix) stamp(run uuid.UUID, gen int64) {
	f.t.Helper()
	n, err := f.q.StampHeldCredentialSwitch(f.ctx, store.StampHeldCredentialSwitchParams{
		Generation: pgtype.Int8{Int64: gen, Valid: true}, ID: run, UserID: f.userID, WorkerID: pgconv.UUID(f.wkr.ID)})
	if err != nil || n != 1 {
		f.t.Fatalf("StampHeldCredentialSwitch rows=%d err=%v, want one", n, err)
	}
}

var (
	noMilestones    *[]Milestone
	emptyMilestones = &[]Milestone{}
	someMilestones  = &[]Milestone{{ID: "m1", Title: "First milestone"}, {ID: "m2", Title: "Second milestone"}}
)

func milestoneForms() map[string]*[]Milestone {
	return map[string]*[]Milestone{"absent": noMilestones, "empty": emptyMilestones, "list": someMilestones}
}

// runRetainableControls is the S1 matrix. It is invoked from TestGateRevisionSameGateReclaimLiveDB
// (the shared fixture) and runs every control through the real svc.Claim.
func runRetainableControls(t *testing.T, f *gateFix) {
	// The fixture is shared with later subtests: restore the worker's capabilities (DB row and
	// in-memory worker) once this matrix ends.
	saved := append([]string(nil), f.wkr.ProtocolCapabilities...)
	t.Cleanup(func() { f.setCaps(saved...) })
	f.setCaps(handoffCaps...)

	for _, lane := range []string{"gated", "required"} {
		for name, ms := range milestoneForms() {
			t.Run("retainable "+lane+" milestones "+name, func(t *testing.T) {
				run := f.laneRun(lane)
				a := f.publishGate(run, ms)
				before := f.row(run)
				claim := f.claimRetained(run)
				if !claim.ResumeGateRetainable || claim.ResumeGatePresentationID == nil || *claim.ResumeGatePresentationID != *a {
					t.Fatalf("claim retainable=%v id=%v, want true/%s", claim.ResumeGateRetainable, claim.ResumeGatePresentationID, a)
				}
				wire, _ := json.Marshal(claim)
				if !bytes.Contains(wire, []byte(`"resume_gate_retainable":true`)) {
					t.Fatalf("claim wire lacks the field: %s", wire)
				}
				_, gen, requeues, _, refusals := f.rowLine(run)
				// The report the worker would send round-trips through the real report path and
				// is retained at the same revision with no refusal counted.
				res, err := f.sendReport(run, f.handoff(claim))
				if err != nil || !res.Applied || res.GateRevision != 1 {
					t.Fatalf("handoff report = applied %v rev %d err %v, want retained at 1", res.Applied, res.GateRevision, err)
				}
				after := f.row(run)
				if after.status != "awaiting_approval" || after.revision != 1 || string(after.digest) != string(before.digest) ||
					after.presentation == nil || *after.presentation != *a || after.refusals != refusals {
					t.Fatalf("handoff moved the gate: before %+v after %+v", before, after)
				}
				if _, g2, r2, rel, _ := f.rowLine(run); g2 != gen || r2 != requeues || rel {
					t.Fatalf("generation/requeue/release moved: %d/%d/%v", g2, r2, rel)
				}
				if got := f.presentations(run); len(got) != 1 {
					t.Fatalf("a presentation was minted: %v", got)
				}
			})
		}
	}

	type mut struct {
		name   string
		lane   string
		ms     *[]Milestone
		tweak  []func(*StateRequest)
		prep   func(run uuid.UUID)
		hook   func(run uuid.UUID, p *ClaimPayload)
		caps   []string
		repair func(run uuid.UUID)
	}
	witness := func(r *StateRequest) {
		r.GateCheckpointWitness = &apitypes.GateCheckpointWitness{SourceHead: strings.Repeat("a", 40), PublishedCheckpoint: strings.Repeat("b", 40)}
	}
	cases := []mut{
		{name: "candidate the sanitizer alters", ms: someMilestones, prep: func(r uuid.UUID) {
			f.exec(`UPDATE runs SET milestones_candidate = '[{"id":"m1","title":"  First milestone "},{"id":"m2","title":"Second milestone"}]' WHERE id = $1`, r)
		}},
		{name: "locked candidate drifts with a matching payload", ms: someMilestones, hook: func(r uuid.UUID, p *ClaimPayload) {
			f.exec(`UPDATE runs SET milestones_candidate = '[{"id":"m9","title":"Other"}]' WHERE id = $1`, r)
		}},
		{name: "delivered milestones drift from a matching locked candidate", ms: someMilestones, hook: func(r uuid.UUID, p *ClaimPayload) {
			p.Milestones = []Milestone{{ID: "m9", Title: "Other"}}
		}},
		{name: "delivered milestones absent but candidate present", ms: someMilestones, hook: func(r uuid.UUID, p *ClaimPayload) { p.Milestones = nil }},
		{name: "session moved between assembly and lock", hook: func(r uuid.UUID, p *ClaimPayload) {
			f.exec(`UPDATE runs SET session_id = 'sess-other' WHERE id = $1`, r)
		}},
		{name: "blank session", prep: func(r uuid.UUID) { f.exec(`UPDATE runs SET session_id = '  ' WHERE id = $1`, r) }},
		{name: "open question set", prep: func(r uuid.UUID) { f.exec(`UPDATE runs SET open_question_id = 'q1' WHERE id = $1`, r) }},
		{name: "snapshot missing", prep: func(r uuid.UUID) { f.exec(`UPDATE runs SET gate_presented_payload = NULL WHERE id = $1`, r) }},
		{name: "snapshot plan empty", prep: func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = jsonb_set(gate_presented_payload, '{plan_md}', '""') WHERE id = $1`, r)
		}},
		{name: "digest drift", prep: func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_payload_digest = decode('00', 'hex') WHERE id = $1`, r)
		}},
		{name: "row plan drift", prep: func(r uuid.UUID) { f.exec(`UPDATE runs SET plan_md = 'a different plan' WHERE id = $1`, r) }},
		{name: "row drift from a concurrent writer before the lock", hook: func(r uuid.UUID, p *ClaimPayload) {
			f.exec(`UPDATE runs SET plan_md = 'concurrent plan' WHERE id = $1`, r)
		}},
		{name: "unpublished id", prep: func(r uuid.UUID) { f.exec(`DELETE FROM run_gate_presentations WHERE run_id = $1`, r) }},
		{name: "history revision mismatch", prep: func(r uuid.UUID) {
			f.exec(`UPDATE run_gate_presentations SET revision = 2 WHERE run_id = $1`, r)
		}},
		{name: "checkpoint witness and revise count", tweak: []func(*StateRequest){witness}},
		{name: "semantic enrollment", prep: func(r uuid.UUID) {
			f.exec(`INSERT INTO semantic_planning(run_id, enrollment) VALUES ($1, '{"profile":"semantic","policy":{"version":1,"model":"sonnet","max_reviews":3,"max_invocations":2,"max_tokens":120000,"max_seconds":900}}')`, r)
		}},
		{name: "seeded plan", prep: func(r uuid.UUID) { f.exec(`UPDATE runs SET plan_source = 'seeded' WHERE id = $1`, r) }},
		{name: "approved plan", prep: func(r uuid.UUID) { f.approveBound(r, 1) }},
		{name: "claim context vanishes", hook: func(r uuid.UUID, p *ClaimPayload) {
			// The connection stops belonging to the run's owner: GetRunClaimContext's owner-scoped join finds no row.
			other := uuid.New()
			f.exec(`INSERT INTO users (id, email, password_hash, vault_mode) VALUES ($1, $2, 'x', 'unprotected')`, other, "ctx-"+other.String()+"@e2e")
			trackLiveDBUser(t, f.pool, other)
			f.exec(`UPDATE forge_connections SET user_id = $1 WHERE user_id = $2`, other, f.userID)
		}, repair: func(uuid.UUID) {
			f.exec(`UPDATE forge_connections SET user_id = $1 WHERE id IN (SELECT connection_id FROM repos WHERE id = $2)`, f.userID, f.repoID)
		}},
		{name: "worker without the capability", caps: []string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.CrossCheckV1, capability.CrossCheckGatedV1, capability.CompletionSemanticPublicationV1}},
		{name: "autopilot lane", lane: "required", prep: func(r uuid.UUID) { f.exec(`UPDATE runs SET auto_approve = true WHERE id = $1`, r) }},
		{name: "revise count", prep: func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = gate_presented_payload || '{"revise_count":1}'::jsonb WHERE id = $1`, r)
		}},
	}
	for _, c := range cases {
		t.Run("not retainable: "+c.name, func(t *testing.T) {
			lane := c.lane
			if lane == "" {
				lane = "gated"
			}
			if c.caps != nil {
				defer f.setCaps(handoffCaps...)
				f.setCaps(c.caps...)
			}
			run := f.laneRun(lane)
			f.publishGate(run, c.ms, c.tweak...)
			if c.prep != nil {
				c.prep(run)
			}
			if c.hook != nil {
				f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, r store.Run, p *ClaimPayload, err error) {
					if err == nil && r.ID == run {
						c.hook(run, p)
					}
				}}
				defer func() { f.svc.claimHooks = nil }()
			}
			f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
			claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
			if c.repair != nil {
				c.repair(run)
			}
			if err != nil {
				t.Fatalf("Claim: %v", err)
			}
			if claim == nil || claim.RunID != run.String() {
				t.Fatalf("Claim = %+v, want run %s delivered (a refused claim would prove nothing)", claim, run)
			}
			if claim.ResumeGateRetainable {
				t.Fatalf("claim offered a retainable gate: %+v", claim)
			}
			wire, _ := json.Marshal(claim)
			if bytes.Contains(wire, []byte("resume_gate_retainable")) {
				t.Fatalf("claim wire carries the field: %s", wire)
			}
			// A failing probe never fails or rewrites the claim: the run is claimed as usual.
			if st, _, _, _, refusals := f.rowLine(run); st != "claimed" || refusals != 0 {
				t.Fatalf("status %q refusals %d after a non-retainable claim", st, refusals)
			}
		})
	}

	t.Run("latest reconciliation predecessor equal to the session", func(t *testing.T) {
		run := f.laneRun("gated")
		f.publishGate(run, someMilestones)
		// Assembly withholds such a session itself; the predecessor appears after assembly so the
		// probe's own latest-only read is what refuses.
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, r store.Run, _ *ClaimPayload, err error) {
			if err == nil && r.ID == run {
				f.insertReconciliation(run, `{"session_id":"sess-gate1795"}`)
			}
		}}
		defer func() { f.svc.claimHooks = nil }()
		claim := f.claimRetained(run)
		if claim.ResumeGateRetainable {
			t.Fatal("retainable with the predecessor transcript as the session")
		}
	})
	t.Run("a JSON-null reconciliation predecessor does not block", func(t *testing.T) {
		run := f.laneRun("gated")
		f.publishGate(run, someMilestones)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, r store.Run, _ *ClaimPayload, err error) {
			if err == nil && r.ID == run {
				f.insertReconciliation(run, `{"session_id":null}`)
			}
		}}
		defer func() { f.svc.claimHooks = nil }()
		if claim := f.claimRetained(run); !claim.ResumeGateRetainable {
			t.Fatal("a JSON-null predecessor blocked the handoff")
		}
	})
	t.Run("a malformed predecessor that lands between assembly and lock", func(t *testing.T) {
		run := f.laneRun("gated")
		f.publishGate(run, someMilestones)
		// Assembly refuses a malformed history itself, so the row appears after it: the probe's own
		// read must fail closed.
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, r store.Run, _ *ClaimPayload, err error) {
			if err == nil && r.ID == run {
				f.insertReconciliation(run, `{}`)
			}
		}}
		defer func() { f.svc.claimHooks = nil }()
		f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
		claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
		if err != nil || claim == nil || claim.RunID != run.String() {
			t.Fatalf("Claim = %+v, %v, want the run delivered", claim, err)
		}
		if claim.ResumeGateRetainable {
			t.Fatal("retainable with a malformed reconciliation predecessor")
		}
	})
}

// insertReconciliation writes one reconciliation row for the run whose before_state carries the
// given before_state JSON.
func (f *gateFix) insertReconciliation(run uuid.UUID, beforeState string) {
	f.t.Helper()
	var inputID int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'follow_up', 'x') RETURNING id`, run).Scan(&inputID); err != nil {
		f.t.Fatalf("seed input: %v", err)
	}
	f.exec(`INSERT INTO run_milestone_reconciliations (id, run_id, owner_id, gate_revision, presentation_id, gate_digest, reset_state_digest,
	        worker_id, claim_generation, reason, consent, before_state, after_state, applied_input_id, stop_cutoff)
	      VALUES ($1, $2, $3, 1, $4, '\x00', 'x', $5, 1, 'r', '{}', $6::jsonb, '{}', $7, 0)`,
		uuid.New(), run, f.userID, uuid.New(), f.wkr.ID, beforeState, inputID)
}

// TestRunningSwitchFenceLiveDB pins S2: a flagged running report is refused, in the locked path and
// with nothing written, exactly while a credential-switch stamp is pending at the claim's generation.
func TestRunningSwitchFenceLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.setCaps(handoffCaps...)
	flagged := func(gen int64) StateRequest {
		g := gen
		return StateRequest{State: "running", ClaimGeneration: &g, RequireNoSwitchPending: true}
	}
	unflagged := func(gen int64) StateRequest {
		g := gen
		return StateRequest{State: "running", ClaimGeneration: &g}
	}
	// runningAutoApproved is an autopilot-style run that is already running at generation 1.
	autoRun := func() uuid.UUID {
		run := f.newRun("issue")
		f.exec(`UPDATE runs SET auto_approve = true, plan_md = 'p' WHERE id = $1`, run)
		return run
	}
	snapshotRow := func(run uuid.UUID) string {
		var s string
		if err := f.pool.QueryRow(f.ctx, `SELECT row_to_json(r)::text FROM (SELECT status, claim_generation, claim_released_at, requeue_count, updated_at, status_since FROM runs WHERE id = $1) r`, run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("a: stamp first, then a flagged running is refused and writes nothing", func(t *testing.T) {
		run := autoRun()
		f.stamp(run, 1)
		before := snapshotRow(run)
		res, err := f.sendReport(run, flagged(1))
		if !errors.Is(err, ErrRunningSwitchPending) {
			t.Fatalf("flagged running = %+v, %v, want ErrRunningSwitchPending", res, err)
		}
		if reason, ok := RetainedHandoffRefusalReason(err); !ok || reason != "switch_pending" {
			t.Fatalf("reason = %q %v", reason, ok)
		}
		if res.Run.ID != run {
			t.Fatalf("refusal carries run %v, want the locked row", res.Run.ID)
		}
		if after := snapshotRow(run); after != before {
			t.Fatalf("a refused report wrote: %s -> %s", before, after)
		}
	})
	t.Run("a: stamp first, an unflagged running applies", func(t *testing.T) {
		run := autoRun()
		f.stamp(run, 1)
		res, err := f.sendReport(run, unflagged(1))
		if err != nil || !res.Applied {
			t.Fatalf("unflagged running = applied %v err %v, want applied (legacy callers unchanged)", res.Applied, err)
		}
	})
	t.Run("a: running first, then the stamp, applies", func(t *testing.T) {
		run := autoRun()
		res, err := f.sendReport(run, flagged(1))
		if err != nil || !res.Applied {
			t.Fatalf("flagged running with no stamp = applied %v err %v", res.Applied, err)
		}
		f.stamp(run, 1)
		if got := snapshotRow(run); !strings.Contains(got, `"status":"running"`) {
			t.Fatalf("after the stamp the run is %s, want it still running", got)
		}
		var stamped bool
		if err := f.pool.QueryRow(f.ctx, `SELECT credential_switch_requested_at IS NOT NULL AND credential_switch_generation = 1 FROM runs WHERE id = $1`, run).Scan(&stamped); err != nil || !stamped {
			t.Fatalf("stamp landed = %v err %v, want the switch stamped at generation 1 on the running row", stamped, err)
		}
	})

	t.Run("a: the fence serializes with a concurrent stamp on the row lock", func(t *testing.T) {
		run := autoRun()
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(f.ctx) }()
		if _, err := tx.Exec(f.ctx, `SELECT id FROM runs WHERE id = $1 FOR UPDATE`, run); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var res StateReportResult
		var rerr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, rerr = f.sendReport(run, flagged(1))
		}()
		waitForLockWaiter(t, f)
		// The stamp lands first (inside the holder), the flagged report then sees it.
		if _, err := tx.Exec(f.ctx, `UPDATE runs SET credential_switch_requested_at = now(), credential_switch_generation = 1 WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if !errors.Is(rerr, ErrRunningSwitchPending) {
			t.Fatalf("flagged running behind a committing stamp = %+v, %v, want ErrRunningSwitchPending", res, rerr)
		}
	})

	t.Run("b: the gated trace", func(t *testing.T) {
		run := f.laneRun("gated")
		f.publishGate(run, someMilestones)
		claim := f.claimRetained(run)
		gen := claim.ClaimGeneration
		res, err := f.sendReport(run, f.handoff(claim))
		if err != nil || !res.Applied || res.GateRevision != 1 {
			t.Fatalf("fenced same-id report = %+v, %v", res, err)
		}
		f.approveBound(run, 1)
		f.stamp(run, gen)
		before := snapshotRow(run)
		if _, err := f.sendReport(run, flagged(gen)); !errors.Is(err, ErrRunningSwitchPending) {
			t.Fatalf("flagged running after the stamp = %v, want ErrRunningSwitchPending", err)
		}
		if after := snapshotRow(run); after != before {
			t.Fatalf("refusal wrote: %s -> %s", before, after)
		}
		st, _, _, _, _ := f.rowLine(run)
		var applied int
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM run_user_inputs WHERE run_id = $1 AND kind = 'approve_plan' AND applied_at IS NOT NULL AND disposition = 'applied'`, run).Scan(&applied); err != nil {
			t.Fatal(err)
		}
		if st != "awaiting_approval" || applied != 1 {
			t.Fatalf("status %q applied approves %d, want awaiting_approval with the approve still applied", st, applied)
		}
	})

	t.Run("c: a lost running reply, then a stamp, then the exact retry", func(t *testing.T) {
		run := f.laneRun("gated")
		f.publishGate(run, someMilestones)
		claim := f.claimRetained(run)
		gen := claim.ClaimGeneration
		if res, err := f.sendReport(run, f.handoff(claim)); err != nil || !res.Applied {
			t.Fatalf("present: %+v %v", res, err)
		}
		f.approveBound(run, 1)
		// The flagged running applies; its reply is lost.
		if res, err := f.sendReport(run, flagged(gen)); err != nil || !res.Applied {
			t.Fatalf("running = %+v, %v", res, err)
		}
		f.stamp(run, gen)
		if _, err := f.sendReport(run, flagged(gen)); !errors.Is(err, ErrRunningSwitchPending) {
			t.Fatalf("exact retry after the stamp = %v, want ErrRunningSwitchPending", err)
		}
	})
}

// TestRetainedHandoffS3LiveDB pins the retain-only source fence.
func TestRetainedHandoffS3LiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.setCaps(handoffCaps...)
	fresh := func(lane string) (uuid.UUID, *ClaimPayload) {
		run := f.laneRun(lane)
		f.publishGate(run, someMilestones)
		return run, f.claimRetained(run)
	}
	refusedClean := func(t *testing.T, run uuid.UUID, req StateRequest, wantStatus string) {
		t.Helper()
		before := f.row(run)
		res, err := f.sendReport(run, req)
		if !errors.Is(err, ErrRetainedHandoffRefused) {
			t.Fatalf("report = %+v, %v, want ErrRetainedHandoffRefused", res, err)
		}
		if reason, _ := RetainedHandoffRefusalReason(err); reason != "retained_handoff_refused" {
			t.Fatalf("reason %q", reason)
		}
		after := f.row(run)
		if after.status != wantStatus || after.refusals != 0 || after.refusalGen != nil || string(after.digest) != string(before.digest) || after.revision != before.revision {
			t.Fatalf("a refused handoff changed the row: before %+v after %+v", before, after)
		}
	}

	t.Run("no write from queued or running", func(t *testing.T) {
		for _, src := range []string{"queued", "running"} {
			run, claim := fresh("gated")
			f.exec(`UPDATE runs SET status = $2 WHERE id = $1`, run, src)
			refusedClean(t, run, f.handoff(claim), src)
			f.exec(`UPDATE runs SET status = 'paused' WHERE id = $1`, run)
		}
	})
	t.Run("a lost ACK retry is idempotent and resets the refusal count", func(t *testing.T) {
		run, claim := fresh("gated")
		f.exec(`UPDATE runs SET gate_refusal_count = 2, gate_refusal_generation = 1 WHERE id = $1`, run)
		req := f.handoff(claim)
		first, err := f.sendReport(run, req)
		if err != nil || !first.Applied || first.GateRevision != 1 {
			t.Fatalf("first = %+v, %v", first, err)
		}
		if r := f.row(run); r.refusals != 0 || r.status != "awaiting_approval" {
			t.Fatalf("after first: %+v", r)
		}
		f.exec(`UPDATE runs SET gate_refusal_count = 1, gate_refusal_generation = 1 WHERE id = $1`, run)
		second, err := f.sendReport(run, req)
		if err != nil || !second.Applied || second.GateRevision != 1 {
			t.Fatalf("retry = %+v, %v", second, err)
		}
		if r := f.row(run); r.refusals != 0 || r.status != "awaiting_approval" || r.revision != 1 {
			t.Fatalf("after retry: %+v", r)
		}
	})
	t.Run("an unseen id is refused with no write and no count", func(t *testing.T) {
		run, claim := fresh("gated")
		req := f.handoff(claim)
		other := uuid.New()
		req.PresentationID = &other
		refusedClean(t, run, req, "claimed")
		if got := f.presentations(run); len(got) != 1 {
			t.Fatalf("an id was recorded: %v", got)
		}
	})
	t.Run("a same-id payload mismatch is refused with no write and no count", func(t *testing.T) {
		run, claim := fresh("gated")
		req := f.handoff(claim)
		changed := *req.PlanMd + "\nchanged"
		req.PlanMd = &changed
		refusedClean(t, run, req, "claimed")
		// The unflagged equivalent is the counted refusal the fence deliberately skips.
		plain := req
		plain.RequireClaimedSource = false
		if _, _, _, err := f.svc.SetStateReport(f.ctx, f.wkr, run, plain); !errors.Is(err, ErrGatePresentationConflict) {
			t.Fatalf("control: unflagged mismatch = %v, want the counted conflict", err)
		}
		if r := f.row(run); r.refusals != 1 {
			t.Fatalf("control refusals = %d, want 1", r.refusals)
		}
	})
	t.Run("a stale generation is the stale claim, not a handoff refusal", func(t *testing.T) {
		run, claim := fresh("gated")
		req := f.handoff(claim)
		old := claim.ClaimGeneration - 1
		req.ClaimGeneration = &old
		if _, err := f.sendReport(run, req); !errors.Is(err, ErrStaleClaim) {
			t.Fatalf("stale generation = %v, want ErrStaleClaim", err)
		}
	})
	t.Run("reset-first interleave: a sweep reset refuses the handoff, the next claim retains", func(t *testing.T) {
		run, claim := fresh("gated")
		f.exec(`UPDATE runs SET status = 'paused' WHERE user_id = $1 AND id <> $2 AND status IN ('claimed', 'queued')`, f.userID, run)
		f.exec(`UPDATE runs SET claimed_at = now() - interval '2 hours' WHERE id = $1`, run)
		res, err := f.svc.q.SweepClaimedNeverStartedCohort(f.ctx, store.SweepClaimedNeverStartedCohortParams{
			Cutoff: pgconv.Time(time.Now().Add(-time.Hour)), WitnessCutoff: pgconv.Time(time.Now().Add(-time.Hour)), WitnessWindowSeconds: 3600, MaxRequeues: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Reset)+len(res.Charged)+len(res.Unwitnessed) == 0 {
			t.Fatal("the sweep touched nothing")
		}
		st, _, _, _, _ := f.rowLine(run)
		if st != "queued" {
			t.Fatalf("status after the sweep = %q, want queued", st)
		}
		_, gen1, rq1, _, _ := f.rowLine(run)
		refusedClean(t, run, f.handoff(claim), "queued")
		next := f.claimRetained(run)
		if next.ClaimGeneration != gen1+1 || !next.ResumeGateRetainable {
			t.Fatalf("next claim gen %d retainable %v, want %d/true", next.ClaimGeneration, next.ResumeGateRetainable, gen1+1)
		}
		if res, err := f.sendReport(run, f.handoff(next)); err != nil || !res.Applied || res.GateRevision != 1 {
			t.Fatalf("next claim handoff = %+v, %v", res, err)
		}
		if _, _, rq2, _, _ := f.rowLine(run); rq2 != rq1 {
			t.Fatalf("requeue_count moved %d -> %d", rq1, rq2)
		}
	})
	t.Run("a paused run is refused with no write and no count", func(t *testing.T) {
		run, claim := fresh("gated")
		f.exec(`UPDATE runs SET status = 'paused' WHERE id = $1`, run)
		refusedClean(t, run, f.handoff(claim), "paused")
	})
}

// TestRetainedHandoffC1ServerHalfLiveDB: a heartbeat readoption writes `running` for a claimed
// gated row, and the worker's unflagged first running report is then refused (the exact-approval
// clause is status independent), leaving no approval applied. A later applied bound approve at the
// current gate revision makes the next running report accepted, in both the unflagged form C1
// describes and the flagged S2 form.
func TestRetainedHandoffC1ServerHalfLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.setCaps(handoffCaps...)
	for name, flagged := range map[string]bool{"unflagged": false, "flagged s2": true} {
		t.Run(name, func(t *testing.T) {
			run := f.laneRun("gated")
			f.publishGate(run, someMilestones)
			claim := f.claimRetained(run)
			// The flight is listed as running by a snapshot; a stale-worker requeue followed by a
			// heartbeat that lists it readopts the row to running.
			f.exec(`UPDATE runs SET status = 'running' WHERE id = $1`, run)
			g := claim.ClaimGeneration
			res, err := f.sendReport(run, StateRequest{State: "running", ClaimGeneration: &g})
			if err != nil || res.Applied {
				t.Fatalf("unflagged running on an unapproved gate = applied %v err %v, want refused (applied=false)", res.Applied, err)
			}
			if res.Run.Status != "running" {
				t.Fatalf("echoed status %q, want running (the refused ack echoes the readopted row)", res.Run.Status)
			}
			var approved bool
			if err := f.pool.QueryRow(f.ctx, `SELECT EXISTS (SELECT 1 FROM run_user_inputs WHERE run_id = $1 AND kind = 'approve_plan' AND applied_at IS NOT NULL)`, run).Scan(&approved); err != nil || approved {
				t.Fatalf("approval applied=%v err=%v, want none", approved, err)
			}
			rc, err := f.q.GetRunClaimContext(f.ctx, run)
			if err != nil || rc.HumanPlanApproved {
				t.Fatalf("human_plan_approved = %v err %v, want false", rc.HumanPlanApproved, err)
			}
			// A readopted running row is not retainable on the S3 fence.
			if _, err := f.sendReport(run, f.handoff(claim)); !errors.Is(err, ErrRetainedHandoffRefused) {
				t.Fatalf("S3 from the readopted running row = %v, want refused", err)
			}
			_, gen0, rq0, _, _ := f.rowLine(run)

			// The last leg: a later applied bound approve, then the running report is accepted.
			f.approveBound(run, 1)
			req := StateRequest{State: "running", ClaimGeneration: &g, RequireNoSwitchPending: flagged}
			res, err = f.sendReport(run, req)
			if err != nil || !res.Applied || res.Run.Status != "running" {
				t.Fatalf("running after the bound approve = applied %v status %q err %v, want accepted", res.Applied, res.Run.Status, err)
			}
			st, gen1, rq1, released, _ := f.rowLine(run)
			if st != "running" || gen1 != gen0 || rq1 != rq0 || released {
				t.Fatalf("after the accepted running: status %q gen %d->%d requeue %d->%d released %v, want running, generation and requeue unchanged, claim kept", st, gen0, gen1, rq0, rq1, released)
			}
			if rc, err := f.q.GetRunClaimContext(f.ctx, run); err != nil || !rc.HumanPlanApproved {
				t.Fatalf("human_plan_approved = %v err %v, want true after the applied approve", rc.HumanPlanApproved, err)
			}
		})
	}
}

// TestRetainedHandoffComposedLiveDB: the ordered sequence of the handoff against the real service,
// per lane: claim, refused running, fenced re-presentation, approve, accepted flagged running.
func TestRetainedHandoffComposedLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.setCaps(handoffCaps...)
	for _, lane := range []string{"gated", "required"} {
		t.Run(lane, func(t *testing.T) {
			run := f.laneRun(lane)
			req := gateReq(i64(1), uid())
			size, tools := "s", []string{}
			req.SizeClass, req.RequiredTools, req.Milestones = &size, &tools, someMilestones
			// The checker finishes before the initial park. The database stamps
			// interrupted_at when the lead first leaves running for that gate.
			req.CandidateDigest = f.seedCrossCheck(run, req)
			ccBefore, intBefore := f.crossCheckRow(run), f.crossCheckInterruptedAt(run)
			if ccBefore == "" {
				t.Fatal("the seeded cross_checks plan row is missing")
			}
			if intBefore != "" {
				t.Fatalf("seeded interrupted_at = %q, want NULL", intBefore)
			}
			f.mustPublish(run, req, 1)
			intPark := f.crossCheckInterruptedAt(run)
			if intPark == "" {
				t.Fatal("initial gate park did not stamp cross_checks.interrupted_at")
			}
			claim := f.claimRetained(run)
			if !claim.ResumeGateRetainable {
				t.Fatal("claim not retainable")
			}
			if got := f.crossCheckInterruptedAt(run); got != intPark {
				t.Fatalf("recovering claim changed cross_checks.interrupted_at: %q -> %q", intPark, got)
			}
			g := claim.ClaimGeneration
			_, gen0, rq0, rel0, _ := f.rowLine(run)
			// 1. The first running report is refused (no approval).
			if res, err := f.sendReport(run, StateRequest{State: "running", ClaimGeneration: &g}); err != nil || res.Applied || res.Run.Status != "claimed" {
				t.Fatalf("first running = applied %v status %q err %v, want refused while claimed", res.Applied, res.Run.Status, err)
			}
			// 2. The fenced same-id report is retained at N.
			res, err := f.sendReport(run, f.handoff(claim))
			if err != nil || !res.Applied || res.GateRevision != 1 || res.Run.Status != "awaiting_approval" {
				t.Fatalf("fenced report = %+v, %v", res, err)
			}
			var gateReason *string
			if err := f.pool.QueryRow(f.ctx, `SELECT plan_cross_check_gate_reason FROM runs WHERE id = $1`, run).Scan(&gateReason); err != nil {
				t.Fatal(err)
			}
			switch lane {
			case "gated":
				if gateReason != nil {
					t.Fatalf("gated lane gate reason = %q, want it kept NULL", *gateReason)
				}
			case "required":
				if gateReason == nil || *gateReason != "interrupted" {
					t.Fatalf("required lane gate reason = %v, want interrupted (a recovered claim)", gateReason)
				}
			}
			// 3. Approve, then the flagged running applies.
			f.approveBound(run, 1)
			if res, err := f.sendReport(run, StateRequest{State: "running", ClaimGeneration: &g, RequireNoSwitchPending: true}); err != nil || !res.Applied || res.Run.Status != "running" {
				t.Fatalf("flagged running = applied %v status %q err %v", res.Applied, res.Run.Status, err)
			}
			if _, gen1, rq1, rel1, ref := f.rowLine(run); gen1 != gen0 || rq1 != rq0 || rel1 != rel0 || ref != 0 {
				t.Fatalf("generation/requeue/release/refusals moved: %d/%d/%v/%d", gen1, rq1, rel1, ref)
			}
			// 4. The checker verdict and its original interruption stamp survive the handoff.
			if ccAfter := f.crossCheckRow(run); ccAfter != ccBefore {
				t.Fatalf("cross_checks row changed beyond interrupted_at:\n before %s\n after  %s", ccBefore, ccAfter)
			}
			if got := f.crossCheckInterruptedAt(run); got != intPark {
				t.Fatalf("cross_checks.interrupted_at %q -> %q, want unchanged from the initial gate park", intPark, got)
			}
		})
	}
}

// seedCrossCheck inserts a decided plan checker for the exact candidate the lead will present.
func (f *gateFix) seedCrossCheck(run uuid.UUID, req StateRequest) string {
	f.t.Helper()
	ms, err := json.Marshal(*req.Milestones)
	if err != nil {
		f.t.Fatal(err)
	}
	candidate, err := NormalizePlanCrossCheckCandidate(PlanCrossCheckCandidate{
		PlanMd: *req.PlanMd, Milestones: ms, RequiredCapabilities: *req.RequiredCapabilities,
		RequiredTools: *req.RequiredTools, SizeClass: *req.SizeClass, BaseCommit: strings.Repeat("a", 40),
	})
	if err != nil {
		f.t.Fatal(err)
	}
	digest, err := candidate.Digest()
	if err != nil {
		f.t.Fatal(err)
	}
	child := uuid.New()
	f.exec(`INSERT INTO runs (id,user_id,repo_id,kind,target_run_id,harness,report_only,budget_wall_seconds,issue_title,issue_description)
		VALUES ($1,$2,$3,'cross_check',$4,'codex',true,1800,'check','check')`, child, f.userID, f.repoID, run)
	f.exec(`INSERT INTO cross_checks (lead_run_id,stage,round,lead_claim_generation,plan_md,milestones,
		required_capabilities,required_tools,size_class,base_commit,planning_diff,candidate_digest,
		checker_run_id,checker_harness,verdict,reason_class,findings,deadline_at,decided_at)
		VALUES ($1,'plan',1,1,$2,$3,$4,$5,$6,$7,'',$8,$9,'codex','approve','approve',
			'{"summary":"ok","items":[]}',now()+interval '30 minutes',now())`,
		run, candidate.PlanMd, candidate.Milestones, candidate.RequiredCapabilities, candidate.RequiredTools,
		candidate.SizeClass, candidate.BaseCommit, digest, child)
	return hex.EncodeToString(digest)
}

// crossCheckInterruptedAt is interrupted_at of the lead's plan cross_checks row ("" when NULL).
func (f *gateFix) crossCheckInterruptedAt(run uuid.UUID) string {
	f.t.Helper()
	var s *string
	if err := f.pool.QueryRow(f.ctx, `SELECT interrupted_at::text FROM cross_checks WHERE lead_run_id = $1 AND stage = 'plan' ORDER BY round DESC LIMIT 1`, run).Scan(&s); err != nil {
		f.t.Fatalf("interrupted_at: %v", err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// crossCheckRow is the lead's plan cross_checks row with interrupted_at excluded ("" when none).
func (f *gateFix) crossCheckRow(run uuid.UUID) string {
	f.t.Helper()
	var s *string
	err := f.pool.QueryRow(f.ctx, `SELECT (to_jsonb(cc) - 'interrupted_at')::text FROM cross_checks cc WHERE lead_run_id = $1 AND stage = 'plan' ORDER BY round DESC LIMIT 1`, run).Scan(&s)
	if err != nil || s == nil {
		return ""
	}
	return *s
}

// TestEvalTrialFlaggedReportRefusedBeforeTrialStateLiveDB: a flagged report for an eval-trial run
// never reaches setEvalTrialState. A malformed or un-negotiated one is refused by the shape fence
// (ErrRetainedHandoffShape); a well-formed one from a capable worker is refused the same way
// (typed 400, the plan's eval-trial shape rule), because setEvalTrialState would otherwise ignore the fence
// flags: an unflagged awaiting_approval report fails the trial (evalApprovalBlocked) and a running
// report would skip the switch fence. Either way the run and the trial row are unchanged.
func TestEvalTrialFlaggedReportRefusedBeforeTrialStateLiveDB(t *testing.T) {
	for name, tc := range map[string]struct {
		capable bool
		want    error
		req     func(g *int64) StateRequest
	}{
		"s3 flag on a running report": {true, ErrRetainedHandoffShape, func(g *int64) StateRequest {
			return StateRequest{State: "running", ClaimGeneration: g, RequireClaimedSource: true}
		}},
		"s2 flag on an awaiting_approval report": {true, ErrRetainedHandoffShape, func(g *int64) StateRequest {
			return StateRequest{State: "awaiting_approval", ClaimGeneration: g, RequireNoSwitchPending: true}
		}},
		"well-formed s2 from a worker without the capability": {false, ErrRetainedHandoffShape, func(g *int64) StateRequest {
			return StateRequest{State: "running", ClaimGeneration: g, RequireNoSwitchPending: true}
		}},
		"well-formed s3 from a capable worker": {true, ErrRetainedHandoffShape, func(g *int64) StateRequest {
			sid, pid, plan := "sess-1", uuid.New(), "plan"
			caps, tools := []string{}, []string{}
			return StateRequest{State: "awaiting_approval", ClaimGeneration: g, SessionID: &sid, PresentationID: &pid,
				PlanMd: &plan, RequiredCapabilities: &caps, RequiredTools: &tools, RequireClaimedSource: true}
		}},
		"well-formed s2 from a capable worker": {true, ErrRetainedHandoffShape, func(g *int64) StateRequest {
			return StateRequest{State: "running", ClaimGeneration: g, RequireNoSwitchPending: true}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			pf, id := claimedEvalTrial(t, false)
			worker := pf.worker(t)
			if tc.capable {
				worker.ProtocolCapabilities = append(append([]string{}, worker.ProtocolCapabilities...), capability.RetainedGateHandoffV1)
			}
			trialRow := func() string {
				var s string
				if err := pf.env.pool.QueryRow(pf.env.ctx, `SELECT to_jsonb(t)::text FROM eval_trials t WHERE run_id = $1`, id).Scan(&s); err != nil {
					t.Fatalf("eval_trials row: %v", err)
				}
				return s
			}
			before, trialBefore := mustRun(t, pf.env, id), trialRow()
			g := before.ClaimGeneration
			for _, send := range []func() error{
				func() error { _, _, err := pf.svc.SetState(pf.env.ctx, worker, id, tc.req(&g)); return err },
				func() error {
					_, err := pf.svc.SetStateReportWithReconciliation(pf.env.ctx, worker, id, tc.req(&g))
					return err
				},
			} {
				if err := send(); !errors.Is(err, tc.want) {
					t.Fatalf("flagged eval-trial report = %v, want %v", err, tc.want)
				}
			}
			after := mustRun(t, pf.env, id)
			if after.Status != before.Status || after.FailureReason != before.FailureReason || after.ClaimReleasedAt.Valid {
				t.Fatalf("a refused flagged report moved the trial run: %s -> %s", before.Status, after.Status)
			}
			if got := trialRow(); got != trialBefore {
				t.Fatalf("a refused flagged report changed the trial row:\n before %s\n after  %s", trialBefore, got)
			}
		})
	}
}
