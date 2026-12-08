package workersvc

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5068 live-DB controls for the plan-approval expiry terminal: an unanswered ordinary plan
// gate whose timer expired ends 'cancelled' (stop_reason 'plan approval timed out'), decided by one
// typed server transaction that a racing owner verdict cannot lose to or be overwritten by.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.

// peExpire sends the worker's plan_approval_expired report through the real SetState path.
func (f *gateFix) peExpire(id uuid.UUID, gen, rev int64) (store.Run, bool, error) {
	f.t.Helper()
	return f.svc.SetState(f.ctx, f.wkr, id, f.peReq(gen, rev))
}

func (f *gateFix) peReq(gen, rev int64) StateRequest {
	return StateRequest{
		State: statePlanApprovalExpired, ClaimGeneration: i64(gen), MessagesThroughSeq: i64(0),
		PlanApprovalExpiry: &PlanApprovalExpiry{GateRevision: rev},
	}
}

type peRunRow struct {
	status        string
	stopKind      string
	stopReason    string
	failOrigin    string
	failureReason string
	planExpired   bool
	reviseCount   int32
	gateRevision  int64
	claimGen      int64
	updatedAt     time.Time
}

func (f *gateFix) peRow(id uuid.UUID) peRunRow {
	f.t.Helper()
	var r peRunRow
	if err := f.pool.QueryRow(f.ctx, `SELECT status, COALESCE(stop_kind, ''), COALESCE(stop_reason, ''), COALESCE(fail_origin, ''),
	        COALESCE(failure_reason, ''), plan_expired_at IS NOT NULL, revise_count, gate_revision, claim_generation, updated_at
	      FROM runs WHERE id = $1`, id).Scan(&r.status, &r.stopKind, &r.stopReason, &r.failOrigin, &r.failureReason, &r.planExpired,
		&r.reviseCount, &r.gateRevision, &r.claimGen, &r.updatedAt); err != nil {
		f.t.Fatalf("read run: %v", err)
	}
	return r
}

// peInputRows counts the run's plan verdict and deliberate-stop input rows (the kinds the guard covers).
func (f *gateFix) peInputRows(id uuid.UUID) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM run_user_inputs WHERE run_id = $1
	      AND kind IN ('approve_plan', 'revise_plan', 'reject_plan', 'cancel', 'stop')`, id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// peGated is a gated run at revision 1, generation 1, with a live worker (so a reject or cancel is
// enqueued for the poller rather than applied server-side).
func (f *gateFix) peGated() uuid.UUID {
	f.t.Helper()
	f.liveWorker()
	return f.gatedRun()
}

// peExpiredRun is a run the expiry terminal already ended.
func (f *gateFix) peExpiredRun() uuid.UUID {
	f.t.Helper()
	id := f.peGated()
	if _, applied, err := f.peExpire(id, 1, 1); err != nil || !applied {
		f.t.Fatalf("expire = (applied %v, err %v)", applied, err)
	}
	return id
}

// peRefused requires the report to be refused with want and the run row to be untouched.
func (f *gateFix) peRefused(id uuid.UUID, req StateRequest, want error) {
	f.t.Helper()
	before := f.peRow(id)
	_, applied, err := f.svc.SetState(f.ctx, f.wkr, id, req)
	if applied || !errors.Is(err, want) {
		f.t.Fatalf("expire = (applied %v, err %v), want refusal %v", applied, err, want)
	}
	if after := f.peRow(id); after != before {
		f.t.Fatalf("a refusal wrote: before %+v after %+v", before, after)
	}
}

func TestPlanApprovalExpiryCancelsUnansweredGateLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	id := f.peGated()
	run, applied, err := f.peExpire(id, 1, 1)
	if err != nil || !applied {
		t.Fatalf("expire = (applied %v, err %v)", applied, err)
	}
	got := f.peRow(id)
	if got.status != "cancelled" || got.stopKind != "cancelled" || got.stopReason != "plan approval timed out" ||
		got.failOrigin != "" || got.failureReason != "" || !got.planExpired {
		t.Fatalf("expired run = %+v, want cancelled / stop_kind cancelled / stop_reason 'plan approval timed out' / fail_origin NULL / plan_expired_at set", got)
	}
	if run.Status != "cancelled" || !run.PlanExpiredAt.Valid || TerminalOutcomeFor(run) != TerminalOutcomePlanExpiry {
		t.Fatalf("returned run = status %s, plan_expired_at valid %v, outcome %q", run.Status, run.PlanExpiredAt.Valid, TerminalOutcomeFor(run))
	}
	// The /inputs terminal_cancelled signal carries the provenance.
	res, err := f.svc.ConsumeInputs(f.ctx, f.wkr, id, i64(1))
	if err != nil || res.TerminalCancelled == nil || res.TerminalOutcome != TerminalOutcomePlanExpiry {
		t.Fatalf("ConsumeInputs = (%+v, %v), want terminal_cancelled with outcome plan_expiry", res, err)
	}
	own, err := f.svc.RunOwnership(f.ctx, f.wkr, id)
	if err != nil || !own.PlanExpired || own.Status != "cancelled" {
		t.Fatalf("ownership = (%+v, %v), want cancelled with plan_expired", own, err)
	}
}

func TestPlanApprovalExpiryReplayIsIdempotentLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	id := f.peExpiredRun()
	first := f.peRow(id)
	run, applied, err := f.peExpire(id, 1, 1)
	if err != nil || !applied || run.Status != "cancelled" {
		t.Fatalf("replay = (status %s, applied %v, err %v), want applied", run.Status, applied, err)
	}
	if again := f.peRow(id); again != first {
		t.Fatalf("a replay wrote: before %+v after %+v", first, again)
	}
	// A replay for another generation is stale, not applied.
	if _, applied, err := f.peExpire(id, 2, 1); applied || !errors.Is(err, ErrStaleClaim) {
		t.Fatalf("replay at another generation = (applied %v, err %v), want ErrStaleClaim", applied, err)
	}
}

func TestPlanApprovalExpiryPendingVerdictWinsLiveDB(t *testing.T) {
	for _, kind := range []string{"approve_plan", "revise_plan"} {
		t.Run(kind+" committed before the expiry", func(t *testing.T) {
			f := newGateFix(t, 3)
			id := f.peGated()
			res, err := f.submit(id, kind, nil, SubmitInputOptions{})
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryVerdictPending)
			if row := f.peRow(id); row.status != "awaiting_approval" || row.stopKind != "" || row.planExpired {
				t.Fatalf("run after a refused expiry = %+v, want unchanged awaiting_approval", row)
			}
			// The verdict is still deliverable: the worker's next poll receives it.
			in, err := f.svc.ConsumeInputs(f.ctx, f.wkr, id, i64(1))
			if err != nil {
				t.Fatalf("ConsumeInputs: %v", err)
			}
			found := false
			for _, got := range in.Inputs {
				found = found || (got.ID == res.ID && got.Kind == kind)
			}
			if !found {
				t.Fatalf("the committed %s (id %d) is not deliverable after the refused expiry: %+v", kind, res.ID, in.Inputs)
			}
		})
	}

	t.Run("a superseded or other-gate verdict does not block the expiry", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		if _, err := f.submit(id, "approve_plan", nil, SubmitInputOptions{}); err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE run_user_inputs SET disposition = 'superseded' WHERE run_id = $1`, id)
		if _, applied, err := f.peExpire(id, 1, 1); err != nil || !applied {
			t.Fatalf("expire with only a superseded approve = (applied %v, err %v), want applied", applied, err)
		}
	})
}

func TestPlanApprovalExpiryOwnerVerdictWinsLiveDB(t *testing.T) {
	t.Run("an owner reject stamped first", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		if _, err := f.submit(id, "reject_plan", nil, SubmitInputOptions{}); err != nil {
			t.Fatal(err)
		}
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryOwnerVerdict)
	})
	t.Run("an owner cancel stamped first", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		if _, err := f.submit(id, "cancel", nil, SubmitInputOptions{}); err != nil {
			t.Fatal(err)
		}
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryOwnerVerdict)
	})
	t.Run("a server-side owner cancel has no plan_expired_at and reads owner_cancel", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.gatedRun()
		f.staleWorker()
		if res, err := f.submit(id, "cancel", nil, SubmitInputOptions{}); err != nil || !res.ServerSide {
			t.Fatalf("server-side cancel = (%+v, %v)", res, err)
		}
		row := f.peRow(id)
		if row.status != "cancelled" || row.planExpired {
			t.Fatalf("owner-cancelled run = %+v, want cancelled with plan_expired_at NULL", row)
		}
		run, err := f.svc.runOwnedByWorker(f.ctx, id, f.wkr)
		if err != nil || TerminalOutcomeFor(run) != TerminalOutcomeOwnerCancel {
			t.Fatalf("terminal outcome = %q, err %v, want owner_cancel", TerminalOutcomeFor(run), err)
		}
		// A late expiry report finds the gate gone and never rewrites the owner's cancel.
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryGateChanged)
	})
}

func TestPlanApprovalExpiryFencesLiveDB(t *testing.T) {
	t.Run("a changed status is gate_changed", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		f.exec(`UPDATE runs SET status = 'running' WHERE id = $1`, id)
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryGateChanged)
	})
	t.Run("a changed revision is gate_changed", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		f.peRefused(id, f.peReq(1, 2), ErrPlanExpiryGateChanged)
		f.mustPublish(id, gateReq(i64(1), uid()), 2)
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryGateChanged)
		if _, applied, err := f.peExpire(id, 1, 2); err != nil || !applied {
			t.Fatalf("expire at the current revision = (applied %v, err %v)", applied, err)
		}
	})
	t.Run("a changed generation is stale_claim", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		f.reclaim(id)
		f.peRefused(id, f.peReq(1, 1), ErrStaleClaim)
	})
	t.Run("a released claim is stale_claim", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		f.exec(`UPDATE runs SET claim_released_at = now() WHERE id = $1`, id)
		f.peRefused(id, f.peReq(1, 1), ErrStaleClaim)
	})
	t.Run("a worker without input receipts is expiry_refused", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		f.wkr.ProtocolCapabilities = nil
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryRefused)
	})
	t.Run("a service with no transaction seam refuses", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		f.svc.txBeginner = nil
		f.peRefused(id, f.peReq(1, 1), ErrPlanExpiryRefused)
	})
	t.Run("the message fence answers messages_pending", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		req := f.peReq(1, 1)
		req.MessagesThroughSeq = i64(5)
		f.peRefused(id, req, ErrMessagesPending)
	})
}

func TestPlanApprovalExpiryShapeLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	id := f.peGated()
	for name, mutate := range map[string]func(*StateRequest){
		"no claim_generation":  func(r *StateRequest) { r.ClaimGeneration = nil },
		"zero claim_generatio": func(r *StateRequest) { r.ClaimGeneration = i64(0) },
		"no expiry field":      func(r *StateRequest) { r.PlanApprovalExpiry = nil },
		"zero gate revision":   func(r *StateRequest) { r.PlanApprovalExpiry = &PlanApprovalExpiry{} },
		"no messages seq":      func(r *StateRequest) { r.MessagesThroughSeq = nil },
		"field on another status": func(r *StateRequest) {
			r.State = "running"
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := f.peReq(1, 1)
			mutate(&req)
			f.peRefused(id, req, ErrInvalidState)
		})
	}
	t.Run("the field alone on awaiting_approval is invalid", func(t *testing.T) {
		req := gateReq(i64(1), uid())
		req.PlanApprovalExpiry = &PlanApprovalExpiry{GateRevision: 1}
		f.peRefused(id, req, ErrInvalidState)
	})
}

func TestPlanApprovalExpiryExplicitRejectUnchangedLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	id := f.peGated()
	if _, err := f.submit(id, "reject_plan", nil, SubmitInputOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, applied, err := f.svc.SetState(f.ctx, f.wkr, id, StateRequest{State: "failed", ClaimGeneration: i64(1), MessagesThroughSeq: i64(0)}); err != nil || !applied {
		t.Fatalf("failed report = (applied %v, err %v)", applied, err)
	}
	row := f.peRow(id)
	if row.status != "failed" || row.failOrigin != "plan_rejected" || row.planExpired {
		t.Fatalf("rejected run = %+v, want failed / plan_rejected / plan_expired_at NULL", row)
	}
}

// peBlockedExpiry holds a transaction that took the run lock and ran the expiry statement without
// committing, so every verdict writer started meanwhile waits behind it.
type peBlockedExpiry struct {
	f   *gateFix
	tx  pgx.Tx
	pid uint32
}

func (f *gateFix) peBeginExpiry(id uuid.UUID, gen, rev int64) *peBlockedExpiry {
	f.t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
	q := store.New(tx)
	if _, err := q.GetRunOwnedByWorkerForUpdate(f.ctx, store.GetRunOwnedByWorkerForUpdateParams{ID: id, WorkerID: pgconv.UUID(f.wkr.ID)}); err != nil {
		f.t.Fatalf("lock run: %v", err)
	}
	rows, err := q.CancelRunByWorkerPlanExpiry(f.ctx, store.CancelRunByWorkerPlanExpiryParams{ID: id, WorkerID: pgconv.UUID(f.wkr.ID), ClaimGeneration: gen, GateRevision: rev})
	if err != nil || rows != 1 {
		f.t.Fatalf("expiry statement = (%d rows, %v), want 1", rows, err)
	}
	return &peBlockedExpiry{f: f, tx: tx, pid: tx.Conn().PgConn().PID()}
}

// run starts writer in its own goroutine, waits until a backend is blocked behind the open expiry,
// commits it and returns the writer's result.
func (b *peBlockedExpiry) run(writer func() error) error {
	b.f.t.Helper()
	done := make(chan error, 1)
	go func() { done <- writer() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var blocked int
		if err := b.f.pool.QueryRow(b.f.ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))`, b.pid).Scan(&blocked); err != nil {
			b.f.t.Fatal(err)
		}
		if blocked > 0 {
			break
		}
		select {
		case err := <-done:
			b.f.t.Fatalf("the writer completed before blocking behind the expiry: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			b.f.t.Fatal("no backend ever blocked behind the open expiry transaction")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := b.tx.Commit(b.f.ctx); err != nil {
		b.f.t.Fatal(err)
	}
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		b.f.t.Fatal("the writer never returned after the expiry committed")
		return nil
	}
}

// peAssertNothingWritten requires the run to still read as the expiry left it and no verdict row.
func (f *gateFix) peAssertNothingWritten(id uuid.UUID, wantRevise int32) {
	f.t.Helper()
	row := f.peRow(id)
	if row.status != "cancelled" || row.stopKind != "cancelled" || row.stopReason != "plan approval timed out" || !row.planExpired || row.reviseCount != wantRevise {
		f.t.Fatalf("run after the blocked writer = %+v, want the expiry's cancelled row with revise_count %d", row, wantRevise)
	}
	if n := f.peInputRows(id); n != 0 {
		f.t.Fatalf("%d verdict input rows were written behind the expiry", n)
	}
}

// Every service-level verdict writer blocked behind an uncommitted expiry is answered plan_expired
// (a cancel finds the run terminal), and writes no input, no revise count and no stop stamp.
func TestPlanApprovalExpiryBlocksLateVerdictWritersLiveDB(t *testing.T) {
	own := &AgentSelection{Source: AgentSourceOwn}
	rev1 := SubmitInputOptions{ExpectedGateRevision: i64(1)}
	for _, tc := range []struct {
		name string
		kind string
		sel  *AgentSelection
		opts SubmitInputOptions
		want error
	}{
		{"approve without an expected revision", "approve_plan", nil, SubmitInputOptions{}, ErrPlanExpired},
		{"approve with the expected revision", "approve_plan", nil, rev1, ErrPlanExpired},
		{"selection approve", "approve_plan", own, SubmitInputOptions{}, ErrPlanExpired},
		{"revise", "revise_plan", nil, SubmitInputOptions{}, ErrPlanExpired},
		{"revise with the expected revision", "revise_plan", nil, rev1, ErrPlanExpired},
		{"reject", "reject_plan", nil, SubmitInputOptions{}, ErrPlanExpired},
		{"reject with the expected revision", "reject_plan", nil, rev1, ErrPlanExpired},
		{"cancel", "cancel", nil, SubmitInputOptions{}, ErrRunTerminal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFix(t, 3)
			id := f.peGated()
			blocked := f.peBeginExpiry(id, 1, 1)
			err := blocked.run(func() error {
				_, err := f.submit(id, tc.kind, tc.sel, tc.opts)
				return err
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s behind the expiry = %v, want %v", tc.kind, err, tc.want)
			}
			f.peAssertNothingWritten(id, 0)
		})
	}

	t.Run("an auto-stop stop verdict is a no-op", func(t *testing.T) {
		f := newGateFix(t, 3)
		id := f.peGated()
		blocked := f.peBeginExpiry(id, 1, 1)
		err := blocked.run(func() error {
			_, err := f.q.CreateStopVerdictInput(f.ctx, store.CreateStopVerdictInputParams{
				RunID: id, Kind: "cancel", StopKind: pgconv.TextOrNull(stopKindAutoStopped),
			})
			return err
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("auto-stop statement behind the expiry = %v, want no row", err)
		}
		f.peAssertNothingWritten(id, 0)
	})
}

// The statement-level writers (what an api pod runs) refuse after the expiry commits, by the
// row-local guard or the insert trigger; none leaves a row.
func TestPlanApprovalExpiryBlocksVerdictStatementsLiveDB(t *testing.T) {
	type writer struct {
		name string
		do   func(f *gateFix, id uuid.UUID) error
	}
	statementRefused := func(err error) bool { return errors.Is(err, pgx.ErrNoRows) || store.IsPlanExpired(err) }
	writers := []writer{
		{"CreateGateVerdictInput, no expected revision", func(f *gateFix, id uuid.UUID) error {
			_, err := f.q.CreateGateVerdictInput(f.ctx, store.CreateGateVerdictInputParams{RunID: id})
			return err
		}},
		{"CreateGateVerdictInput, expected revision", func(f *gateFix, id uuid.UUID) error {
			_, err := f.q.CreateGateVerdictInput(f.ctx, store.CreateGateVerdictInputParams{RunID: id, ExpectedGateRevision: pgtype.Int8{Int64: 1, Valid: true}})
			return err
		}},
		{"CreateApprovePlanInput", func(f *gateFix, id uuid.UUID) error {
			_, err := f.q.CreateApprovePlanInput(f.ctx, store.CreateApprovePlanInputParams{RunID: id, AgentSource: pgconv.TextOrNull(AgentSourceOwn), AgentExclusions: []byte("[]")})
			return err
		}},
		{"CreateRunReviseInputIfUnderCap", func(f *gateFix, id uuid.UUID) error {
			_, err := f.q.CreateRunReviseInputIfUnderCap(f.ctx, store.CreateRunReviseInputIfUnderCapParams{RunID: id, MaxRevisions: 3})
			return err
		}},
		{"CreateStopVerdictInput reject", func(f *gateFix, id uuid.UUID) error {
			_, err := f.q.CreateStopVerdictInput(f.ctx, store.CreateStopVerdictInputParams{RunID: id, Kind: "reject_plan", StopKind: pgconv.TextOrNull("plan_rejected")})
			return err
		}},
		{"CreateStopVerdictInput cancel", func(f *gateFix, id uuid.UUID) error {
			_, err := f.q.CreateStopVerdictInput(f.ctx, store.CreateStopVerdictInputParams{RunID: id, Kind: "cancel", StopKind: pgconv.TextOrNull("cancelled"), StopReason: pgconv.TextOrNull("owner")})
			return err
		}},
		{"raw old-pod plan verdict insert", func(f *gateFix, id uuid.UUID) error {
			_, err := f.pool.Exec(f.ctx, `INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'approve_plan', 'old pod')`, id)
			return err
		}},
	}
	for _, w := range writers {
		t.Run(w.name+" behind the expiry", func(t *testing.T) {
			f := newGateFix(t, 3)
			// Control: the same writer succeeds on a live gate, so the refusal below is the expiry's.
			if live := f.peGated(); w.do(f, live) != nil {
				t.Fatalf("control: %s refused on a live gate", w.name)
			}
			id := f.peGated()
			blocked := f.peBeginExpiry(id, 1, 1)
			if err := blocked.run(func() error { return w.do(f, id) }); !statementRefused(err) {
				t.Fatalf("%s behind the expiry = %v, want no row or UZ417", w.name, err)
			}
			f.peAssertNothingWritten(id, 0)
		})
	}
}

// Operator follow-up for the rollout window: an OLD api pod runs the pre-change
// CreateStopVerdictInput text (no plan_expired_at guard, no expected revision). Blocked behind the
// expiry, it must abort on the insert trigger instead of overwriting the cancelled row's stop_kind
// and stop_reason and inserting a stop input.
func TestPlanApprovalExpiryOldStopStatementAbortsLiveDB(t *testing.T) {
	const oldCreateStopVerdictInput = `WITH stamped AS (
    UPDATE runs SET stop_kind = $4, stop_reason = $5, updated_at = now()
    WHERE runs.id = $6
      AND ($7::bigint IS NULL
           OR (runs.status = 'awaiting_approval' AND runs.gate_revision = $7::bigint))
    RETURNING runs.id AS run_id, runs.status AS run_status, runs.gate_revision AS run_gate_revision, runs.kind AS run_kind
)
INSERT INTO run_user_inputs (run_id, kind, body, gate_binding, gate_revision, client_ref)
SELECT stamped.run_id, $1, $2,
       CASE WHEN $1::text <> 'reject_plan' OR stamped.run_kind IN ('chat', 'judge') THEN NULL
            WHEN stamped.run_status = 'awaiting_approval' AND stamped.run_gate_revision > 0 THEN 'bound'
            WHEN stamped.run_status = 'awaiting_approval' THEN NULL
            ELSE 'unbound' END,
       CASE WHEN $1::text = 'reject_plan' AND stamped.run_kind NOT IN ('chat', 'judge')
                 AND stamped.run_status = 'awaiting_approval' AND stamped.run_gate_revision > 0
            THEN stamped.run_gate_revision END,
       $3::uuid
FROM stamped
RETURNING id`
	// Each kind stamps its own stop_kind, so an overwrite would show in stop_kind as well as stop_reason.
	for _, tc := range []struct{ kind, stopKind string }{{"cancel", "cancelled"}, {"reject_plan", "plan_rejected"}, {"stop", "stopped"}} {
		kind := tc.kind
		t.Run(kind, func(t *testing.T) {
			f := newGateFix(t, 3)
			id := f.peGated()
			var expiredAt time.Time
			blocked := f.peBeginExpiry(id, 1, 1)
			err := blocked.run(func() error {
				var inserted int64
				return f.pool.QueryRow(f.ctx, oldCreateStopVerdictInput, kind, "old pod", nil, tc.stopKind, "owner said so", id, nil).Scan(&inserted)
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "UZ417" || !store.IsPlanExpired(err) {
				t.Fatalf("old %s statement behind the expiry = %v, want SQLSTATE UZ417", kind, err)
			}
			f.peAssertNothingWritten(id, 0)
			// The expiry stamps plan_expired_at and finished_at from the same statement's now(), so
			// equality proves the blocked old statement left the expiry's stamp unchanged.
			var finishedAt time.Time
			if err := f.pool.QueryRow(f.ctx, `SELECT plan_expired_at, finished_at FROM runs WHERE id = $1`, id).Scan(&expiredAt, &finishedAt); err != nil || expiredAt.IsZero() || !expiredAt.Equal(finishedAt) {
				t.Fatalf("plan_expired_at = %v, finished_at = %v (%v), want the expiry's own stamp, unchanged", expiredAt, finishedAt, err)
			}
		})
	}
}

// A raw old-pod-shaped INSERT of a plan verdict after the expiry committed hits the trigger.
func TestPlanApprovalExpiryInsertTriggerLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	id := f.peExpiredRun()
	for _, kind := range []string{"approve_plan", "revise_plan", "reject_plan", "cancel", "stop"} {
		_, err := f.pool.Exec(f.ctx, `INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, $2, 'late')`, id, kind)
		if !store.IsPlanExpired(err) {
			t.Fatalf("raw %s insert after the expiry = %v, want SQLSTATE UZ417", kind, err)
		}
	}
	// Other kinds are untouched, and so is every kind on a run that did not expire.
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'follow_up', 'x')`, id); err != nil {
		t.Fatalf("a follow_up must still be accepted: %v", err)
	}
	live := f.peGated()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO run_user_inputs (run_id, kind, body) VALUES ($1, 'approve_plan', 'x')`, live); err != nil {
		t.Fatalf("approve_plan on a live gate: %v", err)
	}
}

// A verdict that arrives after the expiry committed (not racing) is answered the same way.
func TestPlanApprovalExpiryLateVerdictAfterCommitLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	id := f.peExpiredRun()
	for _, c := range []struct {
		kind string
		opts SubmitInputOptions
		want error
	}{
		{"approve_plan", SubmitInputOptions{}, ErrPlanExpired},
		{"approve_plan", SubmitInputOptions{ExpectedGateRevision: i64(1)}, ErrPlanExpired},
		{"revise_plan", SubmitInputOptions{ExpectedGateRevision: i64(1)}, ErrPlanExpired},
		{"reject_plan", SubmitInputOptions{}, ErrPlanExpired},
		{"cancel", SubmitInputOptions{}, ErrRunTerminal},
	} {
		if _, err := f.submit(id, c.kind, nil, c.opts); !errors.Is(err, c.want) {
			t.Fatalf("late %s (opts %+v) = %v, want %v", c.kind, c.opts, err, c.want)
		}
	}
	f.peAssertNothingWritten(id, 0)
}
