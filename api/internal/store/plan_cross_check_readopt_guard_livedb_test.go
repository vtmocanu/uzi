package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4951: ReadoptRunsFromSnapshot and FrozenReadoptRunsFromSnapshot restore a queued run to the
// phase a worker snapshot lists. A restore INTO running must carry the cross-check clause
// SetRunRunning applies (#4158): a human-gated lead with a stored plan is promoted only with the
// current presented payload and an applied approval bound to the current gate revision; otherwise
// the row is declined (not written, stays queued). The lane/approval/payload axes come from the
// same fixture TestCrossCheckRunningGuardLiveDB uses (every case whose status is "claimed", since a
// readopted row was claimed at that generation), so a running report and a heartbeat readoption
// must agree for the same row. The fixture's setup is duplicated locally, not shared, so the
// existing test stays untouched.

// readoptGuardGatedPlanA builds a gated lead parked and presented on "plan A" and returns the gate
// revision of that presentation.
func readoptGuardGatedPlanA(ctx context.Context, t *testing.T) (*awaitingInputFixture, int64) {
	t.Helper()
	f := setupGatedRun(ctx, t)
	gatedPark(ctx, t, f, "plan A", 1, nil)
	return f, publishPlanCrossCheckGate(ctx, t, f, "plan A")
}

// readoptGuardFromCase sets a run up exactly as TestCrossCheckRunningGuardLiveDB does for a case,
// minus the final status step (the caller queues the row).
func readoptGuardFromCase(ctx context.Context, t *testing.T, c runningGuardCase) *awaitingInputFixture {
	t.Helper()
	f := setupGatedRun(ctx, t)
	autoStart := c.Lane == "required_auto" || c.Lane == "required_auto_parked"
	if autoStart {
		mustExec(ctx, t, f.pool, `UPDATE runs SET plan_cross_check_gated = false, plan_cross_check_required = true,
			auto_approve = true, plan_source = 'agent' WHERE id = $1`, f.runID)
	}
	var rev1 int64
	if c.Lane == "required_auto" {
		runningGuardAutopilotPlan(ctx, t, f, "plan A")
	} else {
		gatedPark(ctx, t, f, "plan A", 1, nil)
		rev1 = publishPlanCrossCheckGate(ctx, t, f, "plan A")
	}
	switch c.Approval {
	case "applied_bound_current":
		gatedApprove(ctx, t, f, rev1)
	case "unapplied":
		runningGuardApproveInput(ctx, t, f, rev1)
	case "stale_revision":
		gatedApprove(ctx, t, f, rev1)
		gatedPark(ctx, t, f, "plan B", 1, nil)
		if rev2 := publishPlanCrossCheckGate(ctx, t, f, "plan B"); rev2 <= rev1 {
			t.Fatalf("revision did not advance: %d -> %d", rev1, rev2)
		}
	case "unbound":
		mustExec(ctx, t, f.pool, `INSERT INTO run_user_inputs (run_id, kind, body, consumed_at, applied_at, disposition)
			VALUES ($1, 'approve_plan', '{}', now(), now(), 'applied')`, f.runID)
	case "superseded":
		gatedApprove(ctx, t, f, rev1)
		mustExec(ctx, t, f.pool, `UPDATE run_user_inputs SET disposition = 'superseded'
			WHERE run_id = $1 AND kind = 'approve_plan'`, f.runID)
	case "none":
	}
	if c.PayloadMismatch {
		mustExec(ctx, t, f.pool, `UPDATE runs SET gate_presented_payload = jsonb_set(gate_presented_payload, '{plan_md}', '"other"') WHERE id = $1`, f.runID)
	}
	switch c.Lane {
	case "required_forced_human":
		mustExec(ctx, t, f.pool, `UPDATE runs SET plan_cross_check_gated = false, plan_cross_check_required = true WHERE id = $1`, f.runID)
	case "ordinary":
		mustExec(ctx, t, f.pool, `UPDATE runs SET plan_cross_check_gated = false WHERE id = $1`, f.runID)
	}
	return f
}

// readoptQueue moves the run to queued at its current claim_generation on the fixture worker with
// the claim not released, and lists it on that worker's snapshot as a live entry at `phase`.
func readoptQueue(ctx context.Context, t *testing.T, f *awaitingInputFixture, phase string) {
	t.Helper()
	mustExec(ctx, t, f.pool, `UPDATE runs SET status = 'claimed' WHERE id = $1`, f.runID)
	mustExec(ctx, t, f.pool, `UPDATE runs SET status = 'queued', worker_id = $2, claim_released_at = NULL WHERE id = $1`,
		f.runID, f.workerID)
	mustExec(ctx, t, f.pool, `INSERT INTO worker_active_runs (worker_id, run_id, claim_generation, phase, terminal_pending, snapshot_epoch, reported_at)
		SELECT $1, id, claim_generation, $3, false, 1, now() FROM runs WHERE id = $2`, f.workerID, f.runID, phase)
}

// readoptRunSnapshot is the declined-row invariant: every column readoption would have written.
func readoptRunSnapshot(ctx context.Context, t *testing.T, f *awaitingInputFixture) string {
	t.Helper()
	var s string
	if err := f.pool.QueryRow(ctx, `SELECT (status, status_since, health, health_reason, health_since, budget_paused_seconds,
		requeue_count, stale_requeue_generation, updated_at, claim_generation)::text FROM runs WHERE id = $1`, f.runID).Scan(&s); err != nil {
		t.Fatalf("snapshot run: %v", err)
	}
	return s
}

func readoptRunStatus(ctx context.Context, t *testing.T, f *awaitingInputFixture) string {
	t.Helper()
	var s string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1`, f.runID).Scan(&s); err != nil {
		t.Fatalf("read status: %v", err)
	}
	return s
}

// readoptVariant runs one readoption path and returns the ids it restored. "frozen" is the
// production shape: one transaction that locks the worker, freezes the targets and parents with
// LockWorkerRecoveryParents (freezeWorkerSnapshot), then runs FrozenReadoptRunsFromSnapshot.
func readoptVariant(ctx context.Context, t *testing.T, f *awaitingInputFixture, variant string) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	switch variant {
	case "ordinary":
		rows, err := f.q.ReadoptRunsFromSnapshot(ctx, f.workerID)
		if err != nil {
			t.Fatalf("ReadoptRunsFromSnapshot: %v", err)
		}
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
	case "frozen":
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer rollbackWorkerRecoveryTx(t, tx)
		frozen, parents := freezeWorkerSnapshot(ctx, t, tx, f.workerID, []uuid.UUID{f.runID})
		rows, err := store.New(tx).FrozenReadoptRunsFromSnapshot(ctx, store.FrozenReadoptRunsFromSnapshotParams{
			WorkerID: f.workerID, FrozenTargets: frozen, LockedParentIds: parents,
		})
		if err != nil {
			t.Fatalf("FrozenReadoptRunsFromSnapshot: %v", err)
		}
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown variant %q", variant)
	}
	return ids
}

// requireReadopt asserts the readoption outcome. wantStatus == "" means declined: the row is not
// returned and every column readoption writes is unchanged from `before`.
func requireReadopt(ctx context.Context, t *testing.T, f *awaitingInputFixture, variant, before, wantStatus string) {
	t.Helper()
	ids := readoptVariant(ctx, t, f, variant)
	got := readoptRunStatus(ctx, t, f)
	if wantStatus == "" {
		// Status first: a regression that restores the row fails here, at the readoption status
		// assertion; the returned-row check below stays as a second witness.
		if got != "queued" {
			t.Fatalf("%s readopt left status %q, want queued (declined)", variant, got)
		}
		if len(ids) != 0 {
			t.Fatalf("%s readopt returned %v, want a declined row", variant, ids)
		}
		if after := readoptRunSnapshot(ctx, t, f); after != before {
			t.Fatalf("%s readopt wrote a declined row:\n before %s\n after  %s", variant, before, after)
		}
		return
	}
	if got != wantStatus {
		t.Fatalf("%s readopt status = %q, want %q", variant, got, wantStatus)
	}
	if len(ids) != 1 || ids[0] != f.runID {
		t.Fatalf("%s readopt returned %v, want [%s]", variant, ids, f.runID)
	}
}

func TestCrossCheckReadoptGuardLiveDB(t *testing.T) {
	all := loadRunningGuardCases(t)
	// Same vocabulary check as TestCrossCheckRunningGuardLiveDB, run before the DB skip so a bad
	// fixture fails everywhere.
	lanes := map[string]bool{"gated": true, "required_forced_human": true, "required_auto": true,
		"required_auto_parked": true, "ordinary": true}
	approvals := map[string]bool{"applied_bound_current": true, "unapplied": true, "stale_revision": true,
		"unbound": true, "superseded": true, "none": true}
	statuses := map[string]bool{"claimed": true, "awaiting_approval": true, "running": true}
	var cases []runningGuardCase
	for _, c := range all {
		if !lanes[c.Lane] {
			t.Fatalf("case %q: unknown lane %q", c.Name, c.Lane)
		}
		if !approvals[c.Approval] {
			t.Fatalf("case %q: unknown approval %q", c.Name, c.Approval)
		}
		if !statuses[c.Status] {
			t.Fatalf("case %q: unknown status %q", c.Name, c.Status)
		}
		if c.Status == "claimed" {
			cases = append(cases, c)
		}
	}
	if len(cases) == 0 {
		t.Fatal("fixture has no claimed cases")
	}
	if os.Getenv("UZI_TEST_DATABASE_URL") == "" {
		t.Skip("UZI_TEST_DATABASE_URL not set; run via e2e/run-store-it.sh for live-DB coverage")
	}

	ctx := context.Background()
	variants := []string{"ordinary", "frozen"}
	ran := 0
	for _, c := range cases {
		for _, variant := range variants {
			t.Run(c.Name+"/"+variant, func(t *testing.T) {
				f := readoptGuardFromCase(ctx, t, c)
				readoptQueue(ctx, t, f, "running")
				before := readoptRunSnapshot(ctx, t, f)
				want := ""
				if c.ExpectApplied {
					want = "running"
				}
				requireReadopt(ctx, t, f, variant, before, want)
				ran++
			})
		}
	}
	if want := len(cases) * len(variants); ran != want {
		t.Fatalf("ran %d of %d fixture cases", ran, want)
	}

	// Test-local rows the shared fixture does not carry.
	extras := []struct {
		name       string
		phase      string
		wantStatus string // "" = declined
		prepare    func(ctx context.Context, t *testing.T, f *awaitingInputFixture, rev int64)
	}{
		{"gated/applied_bound_current/milestones_mismatch", "running", "", func(ctx context.Context, t *testing.T, f *awaitingInputFixture, rev int64) {
			gatedApprove(ctx, t, f, rev)
			mustExec(ctx, t, f.pool, `UPDATE runs SET gate_presented_payload = jsonb_set(gate_presented_payload, '{milestones}', '[{"id":"zz"}]') WHERE id = $1`, f.runID)
		}},
		{"gated/applied_bound_current/required_tools_mismatch", "running", "", func(ctx context.Context, t *testing.T, f *awaitingInputFixture, rev int64) {
			gatedApprove(ctx, t, f, rev)
			mustExec(ctx, t, f.pool, `UPDATE runs SET gate_presented_payload = jsonb_set(gate_presented_payload, '{required_tools}', '["zz"]') WHERE id = $1`, f.runID)
		}},
		{"gated/applied_bound_current/size_class_mismatch", "running", "", func(ctx context.Context, t *testing.T, f *awaitingInputFixture, rev int64) {
			gatedApprove(ctx, t, f, rev)
			mustExec(ctx, t, f.pool, `UPDATE runs SET gate_presented_payload = jsonb_set(gate_presented_payload, '{size_class}', '"zz"') WHERE id = $1`, f.runID)
		}},
		{"gated/applied_bound_current/finalize_arm", "awaiting_followup", "running", func(ctx context.Context, t *testing.T, f *awaitingInputFixture, rev int64) {
			gatedApprove(ctx, t, f, rev)
			mustExec(ctx, t, f.pool, `UPDATE runs SET followup_finalize_generation = claim_generation WHERE id = $1`, f.runID)
		}},
		{"gated/stale_revision/finalize_arm", "awaiting_followup", "", func(ctx context.Context, t *testing.T, f *awaitingInputFixture, rev int64) {
			gatedApprove(ctx, t, f, rev)
			gatedPark(ctx, t, f, "plan B", 1, nil)
			if rev2 := publishPlanCrossCheckGate(ctx, t, f, "plan B"); rev2 <= rev {
				t.Fatalf("revision did not advance: %d -> %d", rev, rev2)
			}
			mustExec(ctx, t, f.pool, `UPDATE runs SET followup_finalize_generation = claim_generation WHERE id = $1`, f.runID)
		}},
		{"gated/none/plan_md_null", "running", "running", func(ctx context.Context, t *testing.T, f *awaitingInputFixture, _ int64) {
			mustExec(ctx, t, f.pool, `UPDATE runs SET status = 'claimed', plan_md = NULL WHERE id = $1`, f.runID)
		}},
		{"gated/none/awaiting_approval", "awaiting_approval", "awaiting_approval", func(context.Context, *testing.T, *awaitingInputFixture, int64) {}},
		{"gated/none/awaiting_input", "awaiting_input", "awaiting_input", func(context.Context, *testing.T, *awaitingInputFixture, int64) {}},
		{"gated/none/awaiting_followup", "awaiting_followup", "awaiting_followup", func(context.Context, *testing.T, *awaitingInputFixture, int64) {}},
	}
	extraRan := 0
	for _, e := range extras {
		for _, variant := range variants {
			t.Run("extra/"+e.name+"/"+variant, func(t *testing.T) {
				f, rev := readoptGuardGatedPlanA(ctx, t)
				e.prepare(ctx, t, f, rev)
				readoptQueue(ctx, t, f, e.phase)
				before := readoptRunSnapshot(ctx, t, f)
				requireReadopt(ctx, t, f, variant, before, e.wantStatus)
				extraRan++
			})
		}
	}
	if want := len(extras) * len(variants); extraRan != want {
		t.Fatalf("ran %d of %d extra cases", extraRan, want)
	}
}
