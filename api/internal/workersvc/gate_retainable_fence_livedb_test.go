package workersvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4158 live-DB coverage of the two opt-in state-report fences, against the real migrated
// schema: require_no_switch_pending on `running` (two connections, the real stamp statement) and
// require_claimed_source on a same-gate awaiting_approval re-present (status check, then the
// retain-only extension). Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres.

// rowImage is the whole-row image of the run and every gate-related row, for before/after equality.
func (f *gateFix) rowImage(run uuid.UUID) string {
	f.t.Helper()
	return f.rowImageOn(f.pool, run)
}

// rowImageOn takes the same image through any querier, so a test can read it inside an open
// transaction (which sees that transaction's own uncommitted writes).
func (f *gateFix) rowImageOn(q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, run uuid.UUID) string {
	f.t.Helper()
	var img string
	err := q.QueryRow(f.ctx, `SELECT
	      (SELECT to_jsonb(r)::text FROM runs r WHERE r.id = $1) ||
	      COALESCE((SELECT jsonb_agg(to_jsonb(p) ORDER BY p.presentation_id)::text FROM run_gate_presentations p WHERE p.run_id = $1), '[]') ||
	      COALESCE((SELECT jsonb_agg(to_jsonb(i) ORDER BY i.id)::text FROM run_user_inputs i WHERE i.run_id = $1), '[]')`, run).Scan(&img)
	if err != nil {
		f.t.Fatal(err)
	}
	return img
}

func (f *gateFix) stampSwitch(q *store.Queries, run uuid.UUID, gen int64) int64 {
	f.t.Helper()
	n, err := q.StampHeldCredentialSwitch(f.ctx, store.StampHeldCredentialSwitchParams{
		Generation: pgtype.Int8{Int64: gen, Valid: true}, ID: run, UserID: f.userID, WorkerID: pgconv.UUID(f.wkr.ID)})
	if err != nil {
		f.t.Fatalf("StampHeldCredentialSwitch: %v", err)
	}
	return n
}

func runningReq(gen int64, fenced bool) StateRequest {
	sess := "sess-gate1795"
	return StateRequest{State: "running", ClaimGeneration: &gen, SessionID: &sess, RequireNoSwitchPending: fenced}
}

func TestRunningSwitchFenceLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.registerRetainable(retainableProto()...)
	newHeld := func() uuid.UUID {
		run := f.newRun("issue")
		f.exec(`UPDATE runs SET auto_approve = true WHERE id = $1`, run)
		return run
	}

	t.Run("stamp first: the fenced running report is refused and nothing is written", func(t *testing.T) {
		run := newHeld()
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
		if n := f.stampSwitch(store.New(tx), run, 1); n != 1 {
			t.Fatalf("stamp rows = %d, want 1", n)
		}
		var stampPID int
		if err := tx.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&stampPID); err != nil {
			t.Fatal(err)
		}
		type result struct {
			run     store.Run
			applied bool
			err     error
		}
		done := make(chan result, 1)
		go func() {
			r, applied, _, err := f.svc.SetStateReport(f.ctx, f.wkr, run, runningReq(1, true))
			done <- result{r, applied, err}
		}()
		// Deterministic ordering: the SetState backend is parked on the row lock the uncommitted
		// stamp holds, so the stamp is certain to win and commit before the fence reads the row.
		deadline := time.Now().Add(20 * time.Second)
		for {
			var waiting int
			if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM pg_stat_activity
			      WHERE datname = current_database() AND pid <> $1 AND pg_blocking_pids(pid) @> ARRAY[$1::int]`, stampPID).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the SetState backend never waited on the stamp's row lock")
			}
			time.Sleep(20 * time.Millisecond)
		}
		// The before-image is taken inside the stamp transaction, so it is fixed before the
		// blocked report can run and the no-write comparison below is not vacuous.
		before := f.rowImageOn(tx, run)
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		res := <-done
		if !errors.Is(res.err, ErrRunningSwitchPending) || res.applied {
			t.Fatalf("fenced running after the stamp = (applied %v, err %v), want ErrRunningSwitchPending", res.applied, res.err)
		}
		if reason, ok := RepresentRefusalReason(res.err); !ok || reason != "running_switch_pending" {
			t.Fatalf("reason = %q %v", reason, ok)
		}
		if after := f.rowImage(run); after != before {
			t.Fatalf("a refused fenced running changed the row:\nbefore %s\nafter  %s", before, after)
		}
		var requested bool
		if err := f.pool.QueryRow(f.ctx, `SELECT credential_switch_requested_at IS NOT NULL FROM runs WHERE id = $1`, run).Scan(&requested); err != nil || !requested {
			t.Fatalf("the stamp must survive the refusal: %v %v", requested, err)
		}
	})

	t.Run("running first: the fenced report applies and the later stamp is kept", func(t *testing.T) {
		run := newHeld()
		_, applied, _, err := f.svc.SetStateReport(f.ctx, f.wkr, run, runningReq(1, true))
		if err != nil || !applied {
			t.Fatalf("fenced running with no stamp = (applied %v, err %v), want applied", applied, err)
		}
		if n := f.stampSwitch(f.q, run, 1); n != 1 {
			t.Fatalf("stamp after running rows = %d, want 1", n)
		}
		var status string
		var requested bool
		if err := f.pool.QueryRow(f.ctx, `SELECT status, credential_switch_requested_at IS NOT NULL FROM runs WHERE id = $1`, run).Scan(&status, &requested); err != nil {
			t.Fatal(err)
		}
		if status != "running" || !requested {
			t.Fatalf("status %q stamp kept %v, want running and a kept stamp", status, requested)
		}
	})

	t.Run("without the flag a pending stamp does not refuse running", func(t *testing.T) {
		run := newHeld()
		if n := f.stampSwitch(f.q, run, 1); n != 1 {
			t.Fatalf("stamp rows = %d", n)
		}
		_, applied, _, err := f.svc.SetStateReport(f.ctx, f.wkr, run, runningReq(1, false))
		if err != nil || !applied {
			t.Fatalf("unfenced running with a stamp = (applied %v, err %v), want the existing applied behaviour", applied, err)
		}
	})

	t.Run("an older-generation stamp is accepted", func(t *testing.T) {
		run := newHeld()
		if n := f.stampSwitch(f.q, run, 1); n != 1 {
			t.Fatalf("stamp rows = %d", n)
		}
		f.exec(`UPDATE runs SET claim_generation = 2 WHERE id = $1`, run)
		_, applied, _, err := f.svc.SetStateReport(f.ctx, f.wkr, run, runningReq(2, true))
		if err != nil || !applied {
			t.Fatalf("fenced running over a generation-1 stamp at generation 2 = (applied %v, err %v), want applied", applied, err)
		}
	})

	t.Run("shape: the flag needs running and a positive generation", func(t *testing.T) {
		run := newHeld()
		for name, req := range map[string]StateRequest{
			"no generation":   {State: "running", RequireNoSwitchPending: true},
			"zero generation": {State: "running", ClaimGeneration: i64(0), RequireNoSwitchPending: true},
			"wrong state":     {State: "awaiting_input", ClaimGeneration: i64(1), RequireNoSwitchPending: true},
		} {
			if _, _, _, err := f.svc.SetStateReport(f.ctx, f.wkr, run, req); !errors.Is(err, ErrInvalidState) {
				t.Fatalf("%s: err = %v, want ErrInvalidState", name, err)
			}
		}
	})
}

func TestRepresentSourceFenceLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.registerRetainable(retainableProto()...)

	// gated seeds a published gate and returns it in the claimed source state a handoff re-presents from.
	gated := func(withID bool) (uuid.UUID, *uuid.UUID) {
		run := f.newRun("issue")
		var pid *uuid.UUID
		if withID {
			pid = uid()
		}
		f.mustPublish(run, gateReq(i64(1), pid), 1)
		f.exec(`UPDATE runs SET status = 'claimed' WHERE id = $1`, run)
		return run, pid
	}
	fenced := func(pid *uuid.UUID) StateRequest {
		req := gateReq(i64(1), pid)
		req.RequireClaimedSource = true
		return req
	}
	refuse := func(t *testing.T, run uuid.UUID, req StateRequest, want error, reason string) {
		t.Helper()
		before := f.rowImage(run)
		_, applied, rev, err := f.report(run, req)
		if !errors.Is(err, want) || applied || rev != 0 {
			t.Fatalf("report = (applied %v, rev %d, err %v), want %v", applied, rev, err, want)
		}
		if got, ok := RepresentRefusalReason(err); !ok || got != reason {
			t.Fatalf("reason = %q %v, want %q", got, ok, reason)
		}
		if _, isGate := GatePresentationRefusalReason(err); isGate {
			t.Fatalf("%v must not map as a gate presentation refusal", err)
		}
		if after := f.rowImage(run); after != before {
			t.Fatalf("a refused re-present wrote:\nbefore %s\nafter  %s", before, after)
		}
	}

	for _, status := range []string{"queued", "running", "paused"} {
		t.Run("source status "+status+" is refused with nothing written", func(t *testing.T) {
			run, a := gated(true)
			f.exec(`UPDATE runs SET status = $2 WHERE id = $1`, run, status)
			refuse(t, run, fenced(a), ErrRepresentSourceNotClaimed, "represent_source_not_claimed")
		})
	}

	t.Run("a claimed or awaiting_approval source retains idempotently", func(t *testing.T) {
		run, a := gated(true)
		before := f.row(run)
		f.mustPublish(run, fenced(a), 1)
		if r := f.row(run); r.status != "awaiting_approval" || r.revision != before.revision || string(r.digest) != string(before.digest) ||
			r.presentation == nil || *r.presentation != *a {
			t.Fatalf("retain moved the gate: before %+v after %+v", before, r)
		}
		// A lost-ACK retry: identical body, row already awaiting_approval.
		f.mustPublish(run, fenced(a), 1)
		if got := f.presentations(run); len(got) != 1 {
			t.Fatalf("retain minted a presentation row: %v", got)
		}
		if r := f.row(run); r.refusals != 0 || r.revision != 1 {
			t.Fatalf("retry changed counters: %+v", r)
		}
	})

	t.Run("an unseen id is refused and not published", func(t *testing.T) {
		run, _ := gated(true)
		refuse(t, run, fenced(uid()), ErrRepresentNotRetainable, "represent_not_retainable")
	})

	t.Run("an id-less stored gate is refused", func(t *testing.T) {
		run, _ := gated(false)
		refuse(t, run, fenced(uid()), ErrRepresentNotRetainable, "represent_not_retainable")
	})

	t.Run("a historical id is refused with no refusal accounting", func(t *testing.T) {
		run := f.newRun("issue")
		a, b := uid(), uid()
		f.mustPublish(run, gateReq(i64(1), a), 1)
		f.mustPublish(run, gateReq(i64(1), b), 2)
		f.exec(`UPDATE runs SET status = 'claimed', gate_refusal_count = 2, gate_refusal_generation = 99 WHERE id = $1`, run)
		refuse(t, run, fenced(a), ErrRepresentNotRetainable, "represent_not_retainable")
	})

	t.Run("the same id with a changed payload is refused with no refusal accounting", func(t *testing.T) {
		for name, mutate := range map[string]func(*StateRequest){
			"milestone": func(r *StateRequest) { r.Milestones = &[]Milestone{{ID: "M1", Title: "Changed"}} },
			"plan":      func(r *StateRequest) { p := gatePlanA + " changed"; r.PlanMd = &p },
			"tool added": func(r *StateRequest) {
				r.RequiredCapabilities = nil
				r.RequiredTools = &[]string{"go"}
			},
		} {
			run, a := gated(true)
			// A different refusal generation with a positive count: an accounting write would change it.
			f.exec(`UPDATE runs SET gate_refusal_count = 2, gate_refusal_generation = 99 WHERE id = $1`, run)
			req := fenced(a)
			mutate(&req)
			t.Run(name, func(t *testing.T) { refuse(t, run, req, ErrRepresentNotRetainable, "represent_not_retainable") })
		}
	})

	t.Run("base contrast: without the flag an unseen id publishes and a mismatch is counted", func(t *testing.T) {
		run, _ := gated(true)
		f.mustPublish(run, gateReq(i64(1), uid()), 2)
		a := uid()
		f.mustPublish(run, gateReq(i64(1), a), 3)
		req := gateReq(i64(1), a)
		p := gatePlanA + " changed"
		req.PlanMd = &p
		if _, _, _, err := f.report(run, req); !errors.Is(err, ErrGatePresentationConflict) {
			t.Fatalf("unflagged mismatch err = %v, want ErrGatePresentationConflict", err)
		}
		if r := f.row(run); r.refusals != 1 {
			t.Fatalf("unflagged mismatch refusal_count = %d, want 1", r.refusals)
		}
	})

	t.Run("shape", func(t *testing.T) {
		run, a := gated(true)
		cases := map[string]func(*StateRequest){
			"no generation":     func(r *StateRequest) { r.ClaimGeneration = nil },
			"zero generation":   func(r *StateRequest) { r.ClaimGeneration = i64(0) },
			"no presentation":   func(r *StateRequest) { r.PresentationID = nil },
			"adopt":             func(r *StateRequest) { r.AdoptGateRevision = i64(1) },
			"expected revision": func(r *StateRequest) { r.ExpectedGateRevision = i64(1) },
			"revision input":    func(r *StateRequest) { r.RevisionInputID = i64(1) },
			"wrong state":       func(r *StateRequest) { r.State = "running" },
		}
		for name, mutate := range cases {
			req := fenced(a)
			mutate(&req)
			_, _, _, err := f.report(run, req)
			if err == nil || (!errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrClaimGenerationRequired)) {
				t.Fatalf("%s: err = %v, want a shape refusal", name, err)
			}
			if strings.Contains(fmt.Sprint(err), "represent_") {
				t.Fatalf("%s: shape error leaked a represent reason: %v", name, err)
			}
		}
	})
}
