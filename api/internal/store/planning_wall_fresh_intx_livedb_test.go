package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5207, the visibility evidence for the two gated statements. A claimant without
// planning_wall_fresh_v1 that runs ClaimRun for a marked queued run, and LockFreshClaimTarget for a marked
// run held at recovery_wait with a pending transfer, gets no row from either, changes nothing the refused runs
// own, and holds no row lock on them: a concurrent capable claimant takes both in the same instant.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

// pwfScopeReader is the part of a pool or a transaction the scope reads need.
type pwfScopeReader interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// pwfScope reads, as one jsonb document, what a refused poll must leave untouched: both runs, the transfer,
// every custody hold of either run, their eval gradings and user inputs, and the claimant's cooldown rows.
func (f *freshFx) pwfScope(q pwfScopeReader, runA, runB, transfer, claimant uuid.UUID) string {
	f.t.Helper()
	var scope string
	err := q.QueryRow(f.ctx, `SELECT jsonb_build_object(
	    'run_a', (SELECT to_jsonb(r) FROM runs r WHERE r.id = $1),
	    'run_b', (SELECT to_jsonb(r) FROM runs r WHERE r.id = $2),
	    'transfer', (SELECT to_jsonb(t) FROM run_fresh_resumes t WHERE t.id = $3),
	    'holds', (SELECT COALESCE(jsonb_agg(to_jsonb(h) ORDER BY h.id), '[]'::jsonb) FROM recovery_custody_holds h WHERE h.run_id IN ($1, $2)),
	    'gradings', (SELECT COALESCE(jsonb_agg(to_jsonb(g) ORDER BY g.run_id), '[]'::jsonb) FROM eval_gradings g WHERE g.run_id IN ($1, $2)),
	    'inputs', (SELECT COALESCE(jsonb_agg(to_jsonb(i) ORDER BY i.id), '[]'::jsonb) FROM run_user_inputs i WHERE i.run_id IN ($1, $2)),
	    'reservations', (SELECT COALESCE(jsonb_agg(to_jsonb(c) ORDER BY c.origin), '[]'::jsonb) FROM forge_origin_cooldowns c WHERE c.worker_id = $4))::text`,
		runA, runB, transfer, claimant).Scan(&scope)
	if err != nil {
		f.t.Fatalf("read the refused-poll scope: %v", err)
	}
	return scope
}

// pwfMismatch names the first differing key (one level into objects) of two scope documents, with bounded
// values, or returns "" when they are equal. A scope holds whole runs rows, so a full diff would be huge.
func pwfMismatch(before, after string) string {
	if before == after {
		return ""
	}
	var a, b map[string]any
	if err := json.Unmarshal([]byte(before), &a); err != nil {
		return "before is not JSON: " + err.Error()
	}
	if err := json.Unmarshal([]byte(after), &b); err != nil {
		return "after is not JSON: " + err.Error()
	}
	bounded := func(v any) string {
		raw, _ := json.Marshal(v)
		if len(raw) > 160 {
			return string(raw[:160]) + "..."
		}
		return string(raw)
	}
	keys := make([]string, 0, len(a))
	for k := range a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if reflect.DeepEqual(a[k], b[k]) {
			continue
		}
		am, aok := a[k].(map[string]any)
		bm, bok := b[k].(map[string]any)
		if aok && bok {
			cols := make([]string, 0, len(am))
			for c := range am {
				cols = append(cols, c)
			}
			sort.Strings(cols)
			for _, c := range cols {
				if !reflect.DeepEqual(am[c], bm[c]) {
					return fmt.Sprintf("%s.%s: before %s, after %s", k, c, bounded(am[c]), bounded(bm[c]))
				}
			}
		}
		return fmt.Sprintf("%s: before %s, after %s", k, bounded(a[k]), bounded(b[k]))
	}
	return "documents differ in a key set"
}

func TestPlanningWallFreshInTxNoWriteLiveDB(t *testing.T) {
	f := newFreshFx(t)
	older := []string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.WallParkV1, capability.RecoveryArchiveV1}
	capable := append(append([]string{}, older...), capability.PlanningWallFreshV1)

	// The fixture's own queued run would be claimable by either claimant: take it out of the way.
	f.exec(`UPDATE runs SET status = 'cancelled' WHERE id = $1`, f.queued)
	w1, w2, w3 := f.newWorker(), f.newWorker(), f.newWorker()
	for _, w := range []struct {
		id   uuid.UUID
		caps []string
	}{{w2, older}, {w3, capable}} {
		f.exec(`UPDATE workers SET status = 'online', last_heartbeat_at = now(), protocol_capabilities = $2 WHERE id = $1`, w.id, w.caps)
		// One uncooled, unreserved cooldown row per claimant for the repo's authorized origin: a claim that is
		// not refused would reserve it.
		f.exec(`INSERT INTO forge_origin_cooldowns (user_id, worker_id, origin, cooled_until, last_reason, observed_at)
		        VALUES ($1, $2, 'https://forge.e2e', now() - interval '1 hour', 'transient_clone_fetch_exhausted', now())`, f.owner, w.id)
	}

	// Run A: queued and marked, with no transfer (a transfer would raise UZ416 on the claim write).
	// Run B: held at recovery_wait on W1, marked, with a pending transfer (LockFreshClaimTarget's filter).
	runA := f.run("queued", uuid.Nil, 1)
	runB := f.run("recovery_wait", w1, 2)
	f.exec(`UPDATE runs SET planning_wall_generation = 1 WHERE id = ANY($1)`, []uuid.UUID{runA, runB})
	transfer := f.transfer(runB, "pending", uuid.Nil, 0)

	claimA := func(worker uuid.UUID, caps []string) store.ClaimRunParams {
		p := claimParamsFor(worker, f.owner)
		p.WorkerProtocolCaps = caps
		p.RecoveryCapable = true // the hold CTE may open a hold, so a leaked claim is visible
		p.OnlyRunID = pgtype.UUID{Bytes: runA, Valid: true}
		return p
	}
	lockB := func(worker uuid.UUID, caps []string) store.LockFreshClaimTargetParams {
		return store.LockFreshClaimTargetParams{
			ID: transfer, UserID: f.owner, WorkerID: worker,
			SnapshotFreshCutoff: claimParamsFor(worker, f.owner).SnapshotFreshCutoff, WorkerProtocolCaps: caps,
		}
	}
	refuseBoth := func(step string, q *store.Queries) {
		t.Helper()
		if run, err := q.ClaimRun(f.ctx, claimA(w2, older)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("%s: ClaimRun by the older claimant = (run %v, err %v), want pgx.ErrNoRows", step, run.ID, err)
		}
		if row, err := q.LockFreshClaimTarget(f.ctx, lockB(w2, older)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("%s: LockFreshClaimTarget by the older claimant = (transfer %v, err %v), want pgx.ErrNoRows", step, row.ID, err)
		}
	}

	s0 := f.pwfScope(f.pool, runA, runB, transfer, w2)

	// T1: the older claimant's poll. Both statements are refused, and what T1 itself reads is unchanged.
	t1, q1 := f.claimPreamble(w2)
	refuseBoth("T1", q1)
	if got := f.pwfScope(t1, runA, runB, transfer, w2); got != s0 {
		t.Fatalf("T1 sees a change to the refused scope before it ends: %s", pwfMismatch(s0, got))
	}

	// While T1 is open, a capable claimant on a second connection takes both rows in the same instant. This is
	// the positive control (it shows the fixture's runs are claimable and a claim's writes are visible to the
	// scope read) and the proof that T1 holds no lock on A, B or B's transfer: a locked row would be skipped.
	t2, q2 := f.claimPreamble(w3)
	claimed, err := q2.ClaimRun(f.ctx, claimA(w3, capable))
	if err != nil || claimed.ID != runA || claimed.ClaimGeneration != 2 {
		t.Fatalf("T2: ClaimRun by the capable claimant = (run %v generation %d, err %v), want run A at generation 2", claimed.ID, claimed.ClaimGeneration, err)
	}
	var holds int
	if err := t2.QueryRow(f.ctx, `SELECT count(*) FROM recovery_custody_holds WHERE run_id = $1 AND state = 'open' AND original_worker_id = $2`, runA, w3).Scan(&holds); err != nil || holds != 1 {
		t.Fatalf("T2: open custody holds of A for W3 = %d (err %v), want 1", holds, err)
	}
	locked, err := q2.LockFreshClaimTarget(f.ctx, lockB(w3, capable))
	if err != nil || locked.ID != transfer || locked.RunID != runB {
		t.Fatalf("T2: LockFreshClaimTarget by the capable claimant = (transfer %v run %v, err %v), want B's transfer", locked.ID, locked.RunID, err)
	}
	if err := t2.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}

	// T1 ends, then a second older poll (T1') repeats both statements and rolls back.
	if err := t1.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.pwfScope(f.pool, runA, runB, transfer, w2); got != s0 {
		t.Fatalf("after T1 commits the refused scope changed: %s", pwfMismatch(s0, got))
	}
	t1b, q1b := f.claimPreamble(w2)
	refuseBoth("T1'", q1b)
	if err := t1b.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.pwfScope(f.pool, runA, runB, transfer, w2); got != s0 {
		t.Fatalf("after T1' rolls back the refused scope changed: %s", pwfMismatch(s0, got))
	}
}
