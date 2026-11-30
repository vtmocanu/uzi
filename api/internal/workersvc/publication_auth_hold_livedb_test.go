package workersvc

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/privcheck"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4838: the typed publication_forge_auth_rejected hold against a real Postgres. Skipped
// unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (./e2e/run-store-it.sh).

const authRejected = "publication_forge_auth_rejected"

func (f *fenceFixture) authReport() StateRequest { return pubHoldReport(1, authRejected) }

func (f *fenceFixture) cooldownCount(t *testing.T) (n, versions int64) {
	t.Helper()
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*), COALESCE(sum(observation_version),0)
	  FROM forge_origin_cooldowns WHERE worker_id=$1`, f.workerID).Scan(&n, &versions); err != nil {
		t.Fatal(err)
	}
	return n, versions
}

func TestPublicationAuthHoldAcceptedLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	f.env.exec(`UPDATE runs SET forge_park_count=4, health='stalled', health_reason='no output', health_since=now()-interval '7 minutes' WHERE id=$1`, f.runID)
	before := f.run(t)
	cdN, cdV := f.cooldownCount(t)

	res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport())
	if err != nil || !res.Applied {
		t.Fatalf("hold applied=%v err=%v", res.Applied, err)
	}
	if res.PublicationHoldReceipt == nil || *res.PublicationHoldReceipt != (PublicationHoldReceipt{Reason: authRejected, ClaimGeneration: 1}) {
		t.Fatalf("receipt = %+v, want {%s 1}", res.PublicationHoldReceipt, authRejected)
	}
	r := f.run(t)
	if r.Status != "recovery_wait" || r.RecoveryWaitCause.String != "forge_unreachable" || r.RecoveryWaitPhase.String != "publication" ||
		r.RecoveryRetryNotBefore.Valid || r.ClaimGeneration != 1 || r.ClaimReleasedAt.Valid {
		t.Fatalf("stored run: %+v", r)
	}
	if !r.PublicationAuthHoldGeneration.Valid || r.PublicationAuthHoldGeneration.Int64 != 1 {
		t.Fatalf("fence column = %+v, want 1", r.PublicationAuthHoldGeneration)
	}
	if r.Health != "stalled" || r.HealthReason != before.HealthReason || r.HealthSince != before.HealthSince {
		t.Fatalf("health not preserved: %q/%v/%v -> %q/%v/%v", before.Health, before.HealthReason, before.HealthSince, r.Health, r.HealthReason, r.HealthSince)
	}
	if r.ForgeParkCount != 4 {
		t.Fatalf("forge_park_count = %d, want 4 unchanged", r.ForgeParkCount)
	}
	s := f.side(t)
	if s.State != "active" || !s.HoldReason.Valid || s.HoldReason.String != authRejected || s.ParkTotal != 1 {
		t.Fatalf("side: %+v", s)
	}
	if st, ev := f.hold(t); st != "open" || ev.Valid {
		t.Fatalf("custody changed: %s/%v", st, ev)
	}
	if n, v := f.cooldownCount(t); n != cdN || v != cdV {
		t.Fatalf("a worker hold observed a forge origin: %d/%d -> %d/%d", cdN, cdV, n, v)
	}

	// A duplicate replay is a no-op with no receipt.
	f.clock = f.clock.Add(time.Minute)
	dup, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport())
	if err != nil || dup.Applied || dup.Run.Status != "recovery_wait" || dup.PublicationHoldReceipt != nil {
		t.Fatalf("duplicate = applied=%v status=%q receipt=%+v err=%v, want a receipt-less no-op", dup.Applied, dup.Run.Status, dup.PublicationHoldReceipt, err)
	}
	if after := f.side(t); after.ParkTotal != 1 || f.run(t).RecoveryWaitCount != 1 {
		t.Fatalf("duplicate moved state: %+v", after)
	}
}

func TestPublicationAuthHoldReceiptOnlyForTheAuthReasonLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	f.env.exec(`UPDATE runs SET health='stalled', health_reason='no output', health_since=now() WHERE id=$1`, f.runID)
	res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, pubHoldReport(1, "publication_model_required"))
	if err != nil || !res.Applied || res.PublicationHoldReceipt != nil {
		t.Fatalf("other hold = applied=%v receipt=%+v err=%v, want applied with no receipt", res.Applied, res.PublicationHoldReceipt, err)
	}
	r := f.run(t)
	if r.PublicationAuthHoldGeneration.Valid {
		t.Fatalf("another hold stamped the fence: %+v", r.PublicationAuthHoldGeneration)
	}
	if r.Health != "ok" || r.HealthReason.Valid {
		t.Fatalf("another hold keeps today's health reset: %q/%v", r.Health, r.HealthReason)
	}
}

func TestPublicationAuthHoldRefusalsCarryNoReceiptLiveDB(t *testing.T) {
	t.Run("stale generation", func(t *testing.T) {
		f := newFenceFixture(t)
		res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, pubHoldReport(2, authRejected))
		if !errors.Is(err, ErrForgeParkStaleClaim) || res.Applied || res.PublicationHoldReceipt != nil {
			t.Fatalf("stale = applied=%v receipt=%+v err=%v", res.Applied, res.PublicationHoldReceipt, err)
		}
		if f.fenceColumn(t).Valid || f.run(t).Status != "running" {
			t.Fatal("a stale report stamped the fence or moved the run")
		}
	})
	t.Run("no active intent", func(t *testing.T) {
		f := newFenceFixture(t)
		plain := f.seedRun("running", 1)
		f.env.exec(`UPDATE runs SET worker_id=$2, started_at=now() WHERE id=$1`, plain, f.workerID)
		f.openHold(t, plain, 1)
		res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, plain, pubHoldReport(1, authRejected))
		if !errors.Is(err, ErrPublicationNotEnrolled) || res.Applied || res.PublicationHoldReceipt != nil {
			t.Fatalf("not enrolled = applied=%v receipt=%+v err=%v", res.Applied, res.PublicationHoldReceipt, err)
		}
	})
	t.Run("worker without the capability", func(t *testing.T) {
		f := newFenceFixture(t)
		legacy := f.wkr
		legacy.ProtocolCapabilities = []string{capability.RecoveryArchiveV1}
		res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, legacy, f.runID, f.authReport())
		if !errors.Is(err, ErrInvalidState) || res.Applied || res.PublicationHoldReceipt != nil {
			t.Fatalf("legacy worker = applied=%v receipt=%+v err=%v", res.Applied, res.PublicationHoldReceipt, err)
		}
	})
}

// The parked hold is inert to every promoter and to the set-token path, and a forge connection
// token update does not touch it.
func TestPublicationAuthHoldInertToPromotersLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	if res, err := f.svc.SetStateReportWithReconciliation(ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
		t.Fatalf("hold = %v, %v", res.Applied, err)
	}
	before := f.rowImage(t)
	if n, err := f.env.q.PromoteRecoveryWaitRunNow(ctx, store.PromoteRecoveryWaitRunNowParams{ID: f.runID, UserID: f.userID}); err != nil || n != 0 {
		t.Fatalf("PromoteRecoveryWaitRunNow = %d, %v, want 0", n, err)
	}
	rows, err := f.env.q.PromoteRecoveryWaitRuns(ctx, pgtype.Timestamptz{Time: time.Now().Add(1000 * time.Hour), Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == f.runID {
			t.Fatal("PromoteRecoveryWaitRuns moved the hold")
		}
	}
	vrows, err := f.env.q.PromoteVaultLockedRecoveryWaitRuns(ctx, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range vrows {
		if r.ID == f.runID {
			t.Fatal("PromoteVaultLockedRecoveryWaitRuns moved the hold")
		}
	}
	f.wantUnchanged(t, "the promoters", before)

	// The set-token path refuses the NULL-stamp forge hold.
	locked := lockedRowOf(f.run(t))
	if err := lockedParkRefusal(locked, f.run(t)); !errors.Is(err, ErrForgeUnreachableHeld) {
		t.Fatalf("lockedParkRefusal = %v, want ErrForgeUnreachableHeld", err)
	}

	// Updating the forge connection's token leaves the hold alone.
	f.env.exec(`UPDATE forge_connections SET token_ciphertext = $2 WHERE id = (SELECT connection_id FROM repos WHERE id = $1)`, f.repoID, []byte("rotated"))
	f.wantUnchanged(t, "a forge connection token update", before)
	if got := f.fenceColumn(t); !got.Valid || got.Int64 != 1 {
		t.Fatalf("fence column = %+v, want 1", got)
	}
}

// SetRunFailed with the refusal armed matches no row under the fence, on the parked row and the
// queued row after Resume; a NULL argument (the limit-wait opt-out and the other internal
// callers) and a stamped stop still end the run.
func TestPublicationAuthFenceSetRunFailedLiveDB(t *testing.T) {
	fail := func(f *fenceFixture, refuse pgtype.Bool) int64 {
		t.Helper()
		n, err := f.env.q.SetRunFailed(f.env.ctx, store.SetRunFailedParams{
			FailureReason: pgconv.TextOrNull("boom"), FailOrigin: pgconv.TextOrNull("agent_failure"),
			ID: f.runID, WorkerID: pgconv.UUID(f.workerID), RefusePublicationAuthHold: refuse,
		})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	armed := pgtype.Bool{Bool: true, Valid: true}

	t.Run("parked row, armed", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		before := f.rowImage(t)
		if n := fail(f, armed); n != 0 {
			t.Fatalf("armed SetRunFailed = %d rows, want 0", n)
		}
		f.wantUnchanged(t, "the armed fail", before)
	})
	t.Run("queued row after Resume, armed", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.resume(t)
		before := f.rowImage(t)
		if n := fail(f, armed); n != 0 {
			t.Fatalf("armed SetRunFailed = %d rows, want 0", n)
		}
		f.wantUnchanged(t, "the armed fail", before)
	})
	t.Run("a NULL argument still fails the run (limit-wait opt-out and internal callers)", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		if n := fail(f, pgtype.Bool{}); n != 1 {
			t.Fatalf("unarmed SetRunFailed = %d rows, want 1", n)
		}
		if r := f.run(t); r.Status != "failed" {
			t.Fatalf("status = %q, want failed", r.Status)
		}
	})
	t.Run("an explicit false argument still fails the run", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		if n := fail(f, pgtype.Bool{Bool: false, Valid: true}); n != 1 {
			t.Fatalf("SetRunFailed(false) = %d rows, want 1", n)
		}
	})
	t.Run("a stamped stop ends the run even armed", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.env.exec(`UPDATE runs SET stop_kind='plan_rejected', stop_reason='rejected' WHERE id=$1`, f.runID)
		if n := fail(f, armed); n != 1 {
			t.Fatalf("armed SetRunFailed with a stamped stop = %d rows, want 1", n)
		}
	})
	t.Run("a fence from an older generation does not refuse", func(t *testing.T) {
		f := newFenceFixture(t)
		f.seedHold(t)
		f.reclaim(t, 2)
		if n := fail(f, armed); n != 1 {
			t.Fatalf("armed SetRunFailed with a lifted fence = %d rows, want 1", n)
		}
	})
}

// Two connections: A parks (holding the run row lock), B starts the armed failure and blocks; once A
// commits, B re-evaluates the fence against the committed row and matches nothing.
func TestPublicationAuthFenceParkVersusArmedFailedRaceLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	tx, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qa := store.New(tx)
	if _, err := qa.ParkRunPublicationForgeUnreachable(ctx, store.ParkRunPublicationForgeUnreachableParams{
		ID: f.runID, WorkerID: pgconv.UUID(f.workerID), ClaimGeneration: 1,
		AuthHold: pgtype.Bool{Bool: true, Valid: true}, KeepHealth: pgtype.Bool{Bool: true, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	var n int64
	var berr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		n, berr = f.env.q.SetRunFailed(ctx, store.SetRunFailedParams{
			FailureReason: pgconv.TextOrNull("late"), FailOrigin: pgconv.TextOrNull("agent_failure"),
			ID: f.runID, WorkerID: pgconv.UUID(f.workerID), RefusePublicationAuthHold: pgtype.Bool{Bool: true, Valid: true},
		})
	}()
	waitForPublicationParkWriter(t, f, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if berr != nil || n != 0 {
		t.Fatalf("raced armed SetRunFailed = %d rows, %v, want 0", n, berr)
	}
	if r := f.run(t); r.Status != "recovery_wait" || !r.PublicationAuthHoldGeneration.Valid {
		t.Fatalf("after the race: %q fence=%+v", r.Status, r.PublicationAuthHoldGeneration)
	}
}

// The typed hold also covers a late failed report through the real SetState path after the
// typed park (not only seeded rows), and the retried typed park answers a receipt-less no-op.
func TestPublicationAuthHoldTypedParkThenLateReportsLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	if res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
		t.Fatalf("hold = %v, %v", res.Applied, err)
	}
	before := f.rowImage(t)
	for _, gen := range []*int64{i64Ptr(1), nil} {
		run, applied, err := f.lateReport(t, "failed", gen)
		if err != nil || applied || run.Status != "recovery_wait" {
			t.Fatalf("late failed = %q applied=%v err=%v", run.Status, applied, err)
		}
	}
	f.wantUnchanged(t, "the late failed reports", before)
	f.resume(t)
	queued := f.rowImage(t)
	res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport())
	if err != nil || res.Applied || res.Run.Status != "queued" || res.PublicationHoldReceipt != nil {
		t.Fatalf("retried typed park = applied=%v status=%q receipt=%+v err=%v", res.Applied, res.Run.Status, res.PublicationHoldReceipt, err)
	}
	f.wantUnchanged(t, "the retried typed park", queued)
	if s := f.side(t); s.HoldReason.Valid || s.ParkTotal != 1 {
		t.Fatalf("the retried typed park re-wrote the side row: %+v", s)
	}
	// Full Resume interval with the typed hold: the heartbeat listing the run live does not readopt it.
	f.heartbeat(t, 1, entry(f.runID, 1, "running", false))
	f.wantUnchanged(t, "the heartbeat snapshot", queued)
}

func TestPublicationAuthHoldRefusesLateAwaitingWritesLiveDB(t *testing.T) {
	for _, state := range []string{"awaiting_input", "awaiting_followup"} {
		t.Run(state, func(t *testing.T) {
			f := newFenceFixture(t)
			if res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
				t.Fatalf("hold = %v, %v", res.Applied, err)
			}
			before := f.rowImage(t)
			tx, err := f.env.pool.Begin(f.env.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(f.env.ctx) }()
			q := store.New(tx)
			// Use the enrollment authority so an unrelated trigger refusal cannot mask
			// a missing predicate in the actual status writer.
			if err := q.OptInPublicationResume(f.env.ctx); err != nil {
				t.Fatal(err)
			}
			var rows int64
			if state == "awaiting_input" {
				rows, err = q.SetRunAwaitingInput(f.env.ctx, store.SetRunAwaitingInputParams{
					ID: f.runID, WorkerID: pgconv.UUID(f.workerID), OpenQuestionID: pgconv.Text("late-question"),
				})
			} else {
				rows, err = q.SetRunAwaitingFollowup(f.env.ctx, store.SetRunAwaitingFollowupParams{ID: f.runID, WorkerID: pgconv.UUID(f.workerID)})
			}
			if err != nil || rows != 0 {
				t.Fatalf("%s matched %d rows: %v, want zero", state, rows, err)
			}
			if err := tx.Commit(f.env.ctx); err != nil {
				t.Fatal(err)
			}
			f.wantUnchanged(t, state, before)
			f.wantIntentAndCustody(t)
		})
	}
}

func TestPublicationAuthHoldRefusesLateLimitOptOutLiveDB(t *testing.T) {
	for _, state := range []string{"recovery_wait", "queued"} {
		t.Run(state, func(t *testing.T) {
			f := newFenceFixture(t)
			f.env.exec(`UPDATE runs SET wait_on_limit=false WHERE id=$1`, f.runID)
			if res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
				t.Fatalf("hold = %v, %v", res.Applied, err)
			}
			if state == "queued" {
				f.resume(t)
			}
			before := f.rowImage(t)
			run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, StateRequest{State: "limit_wait", ClaimGeneration: i64Ptr(1)})
			if err != nil || applied || run.Status != state {
				t.Fatalf("limit opt-out = %q applied=%v err=%v, want unchanged %s", run.Status, applied, err, state)
			}
			f.wantUnchanged(t, "limit_wait", before)
			f.wantIntentAndCustody(t)
		})
	}
}

// Replay the terminal journal's stamped completion and the legacy unstamped report
// while the original claim still owns a confirmed auth hold.
func TestPublicationAuthHoldRefusesCompletedReplayLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		generation *int64
	}{
		{"stamped", i64Ptr(1)},
		{"legacy unstamped", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFenceFixture(t)
			f.env.exec(`UPDATE runs SET completion_contract_version=NULL WHERE id=$1`, f.runID)
			if res, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
				t.Fatalf("hold = %v, %v", res.Applied, err)
			}
			before := f.rowImage(t)
			req := StateRequest{State: "completed", ClaimGeneration: tc.generation}
			if tc.generation != nil {
				req.MessagesThroughSeq = i64Ptr(0)
			}
			run, applied, err := f.svc.SetState(f.env.ctx, f.wkr, f.runID, req)
			if err != nil || applied || run.Status != "recovery_wait" {
				t.Fatalf("late completed = %q applied=%v err=%v, want unchanged hold", run.Status, applied, err)
			}
			f.wantUnchanged(t, "terminal replay", before)
			f.wantIntentAndCustody(t)
			if rows, err := f.env.q.SetRunCompleted(f.env.ctx, store.SetRunCompletedParams{
				ID: f.runID, WorkerID: pgconv.UUID(f.workerID),
			}); err != nil || rows != 0 {
				t.Fatalf("direct SetRunCompleted = %d, %v, want no change", rows, err)
			}
			f.wantUnchanged(t, "direct completion", before)
			f.wantIntentAndCustody(t)
		})
	}
}

// Resume, then a claim whose forge token is rejected by the guardrail's REST check: the run ends
// guardrail_blocked, and only the fresh claim's own custody hold is released.
func TestPublicationAuthHoldResumeThenRejectedTokenClaimLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	caps := []string{capability.RecoveryArchiveV2, capability.PublicationResumeV1}
	f.wkr.ProtocolCapabilities = caps
	f.env.exec(`UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, f.workerID, caps)
	if res, err := f.svc.SetStateReportWithReconciliation(ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
		t.Fatalf("hold = %v, %v", res.Applied, err)
	}
	f.resume(t)
	f.svc.SetRepoGuard(&fakeGuard{res: privcheck.GuardResult{
		Blocked: true,
		Findings: []privcheck.Finding{{
			Code: privcheck.CodeProtectionUnreadable, Severity: privcheck.SeverityBlock,
			Message: "the forge rejected the bot token",
		}},
		ForgeRetryClass: forge.ErrorClassAuth,
	}})
	payload, err := f.svc.Claim(ctx, f.wkr, nil)
	if err != nil || payload != nil {
		t.Fatalf("Claim = payload %v, err %v, want an idle claim after the guardrail ended the run", payload != nil, err)
	}
	r := f.run(t)
	if r.Status != "failed" || r.FailOrigin.String != "guardrail_blocked" {
		t.Fatalf("run after the claim: status=%q origin=%q, want failed/guardrail_blocked", r.Status, r.FailOrigin.String)
	}
	var originalState, claimState string
	var evidence pgtype.Text
	if err := f.env.pool.QueryRow(ctx, `SELECT state FROM recovery_custody_holds WHERE run_id=$1 AND generation=1`, f.runID).Scan(&originalState); err != nil || originalState != "open" {
		t.Fatalf("original custody hold = %q %v, want open", originalState, err)
	}
	if err := f.env.pool.QueryRow(ctx, `SELECT state, release_evidence FROM recovery_custody_holds WHERE run_id=$1 AND generation=$2`, f.runID, r.ClaimGeneration).Scan(&claimState, &evidence); err != nil || claimState != "released" || evidence.String != "no_adopted_source" {
		t.Fatalf("fresh claim hold = %q/%v %v, want released/no_adopted_source", claimState, evidence, err)
	}
	if r.ClaimGeneration != 2 {
		t.Fatalf("claim generation = %d, want 2", r.ClaimGeneration)
	}
}

// Resume with a fixed forge token: the heartbeat omitting the run and the claimant's own request
// omitting it let exactly one fresh claim through, and that claim is publication-only and carries
// the PAT current at claim time (not the rejected one).
func TestPublicationAuthHoldResumeWithFixedTokenOneEpisodeLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	caps := []string{capability.RecoveryArchiveV2, capability.PublicationResumeV1}
	f.wkr.ProtocolCapabilities = caps
	f.env.exec(`UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, f.workerID, caps)
	if res, err := f.svc.SetStateReportWithReconciliation(ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
		t.Fatalf("hold = %v, %v", res.Applied, err)
	}
	// The owner fixes the token, then Resumes.
	fixed := codexToken("fixed-pat")
	sealed, err := f.env.box.Seal([]byte(fixed))
	if err != nil {
		t.Fatal(err)
	}
	f.env.exec(`UPDATE forge_connections SET token_ciphertext = $1 WHERE user_id = $2`, sealed, f.userID)
	f.resume(t)
	// The worker's snapshot omits the run: it is not readopted and stays claimable.
	f.heartbeat(t, 1)
	if r := f.run(t); r.Status != "queued" || r.ClaimGeneration != 1 {
		t.Fatalf("after the omitting heartbeat: %q gen %d, want queued gen 1", r.Status, r.ClaimGeneration)
	}
	f.svc.SetRepoGuard(&fakeGuard{res: privcheck.GuardResult{}})
	payload, err := f.svc.Claim(ctx, f.wkr, nil)
	if err != nil || payload == nil {
		t.Fatalf("Claim = %v, %v, want one claim", payload, err)
	}
	if payload.RunID != f.runID.String() || payload.ClaimGeneration != 2 {
		t.Fatalf("claim = run %s gen %d, want %s at generation 2", payload.RunID, payload.ClaimGeneration, f.runID)
	}
	if payload.PublicationResume == nil {
		t.Fatal("the claim carries no publication_resume input: it is not publication-only")
	}
	if payload.Secrets.ForgePAT != fixed {
		t.Fatalf("the claim carries a forge PAT that is not the fixed one (len %d)", len(payload.Secrets.ForgePAT))
	}
	if again, err := f.svc.Claim(ctx, f.wkr, nil); err != nil || again != nil {
		t.Fatalf("second Claim = %v, %v, want none (exactly one G+1 claim)", again, err)
	}
	var claims int
	if err := f.env.pool.QueryRow(ctx, `SELECT count(*) FROM recovery_custody_holds WHERE run_id=$1 AND generation=2`, f.runID).Scan(&claims); err != nil || claims != 1 {
		t.Fatalf("generation 2 custody holds = %d, %v, want 1", claims, err)
	}
	if r := f.run(t); r.ClaimGeneration != 2 || r.Status == "failed" {
		t.Fatalf("run after the claim: gen %d status %q", r.ClaimGeneration, r.Status)
	}
}

// The real set-token service path refuses the NULL-stamp publication hold with
// ErrForgeUnreachableHeld and leaves the hold row exactly as it was.
func TestPublicationAuthHoldSetTokenRefusedLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	if res, err := f.svc.SetStateReportWithReconciliation(ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
		t.Fatalf("hold = %v, %v", res.Applied, err)
	}
	before := f.rowImage(t)
	side := f.side(t)
	_, err := f.svc.SetRunCredential(ctx, f.userID, f.runID, CredentialOverrideModeAuto, nil)
	if !errors.Is(err, ErrForgeUnreachableHeld) {
		t.Fatalf("SetRunCredential = %v, want ErrForgeUnreachableHeld", err)
	}
	f.wantUnchanged(t, "the refused set-token", before)
	if got := f.side(t); got.HoldReason != side.HoldReason || got.ParkTotal != side.ParkTotal || got.State != side.State {
		t.Fatalf("side row changed: %+v -> %+v", side, got)
	}
	if got := f.fenceColumn(t); !got.Valid || got.Int64 != 1 {
		t.Fatalf("fence column = %+v, want 1", got)
	}
	var audits int
	if err := f.env.pool.QueryRow(ctx, `SELECT count(*) FROM run_user_inputs WHERE run_id=$1 AND kind='resume'`, f.runID).Scan(&audits); err != nil || audits != 0 {
		t.Fatalf("resume audits = %d, %v, want 0", audits, err)
	}
}

// The owner's Cancel of a Resumed, fenced queued row ends the run through the server-side cancel
// (a queued run has no live poller), so it does not depend on a worker failed report, which the
// fence refuses even when stamped.
func TestPublicationAuthHoldOwnerCancelOfResumedRowLiveDB(t *testing.T) {
	f := newFenceFixture(t)
	ctx := f.env.ctx
	if res, err := f.svc.SetStateReportWithReconciliation(ctx, f.wkr, f.runID, f.authReport()); err != nil || !res.Applied {
		t.Fatalf("hold = %v, %v", res.Applied, err)
	}
	f.resume(t)
	if r := f.run(t); r.Status != "queued" || !publicationAuthFenced(r) {
		t.Fatalf("resumed row: %q fenced=%v, want a fenced queued row", r.Status, publicationAuthFenced(r))
	}
	res, err := f.svc.SubmitInput(ctx, f.userID, f.runID, "cancel", "owner gave up", nil)
	if err != nil || !res.ServerSide {
		t.Fatalf("SubmitInput cancel = %+v, %v, want a server-side cancel", res, err)
	}
	if r := f.run(t); r.Status != "cancelled" {
		t.Fatalf("status after the owner cancel = %q, want cancelled", r.Status)
	}
}

// An exhausted queued run whose requeue budget and custody holds are spent still parks through the
// existing frozen exhaustion path after Resume: the fence blocks readoption only, and the intent
// stays active.
func TestPublicationAuthFenceExhaustionStillParksLiveDB(t *testing.T) {
	const limit = 3
	env := setupCodexLiveDB(t)
	c := newClaimantExhaustion(t, env, true, 3)
	queuedCustodyCache(t, env, c.svc, limit)
	run := c.seedRun("queued", 3)
	env.exec(`UPDATE runs SET worker_id=$2, claimed_at=now(), started_at=now(), requeue_count=3, publication_auth_hold_generation=3 WHERE id=$1`, run, c.workerID)
	u := &unitsFixture{custodyContinuationFixture: c.custodyContinuationFixture, base: time.Now().Add(-time.Hour)}
	for g := int64(1); g <= 3; g++ {
		u.groupHold(run, g, c.workerID)
	}
	tx, err := env.pool.Begin(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(env.ctx, `SELECT set_config('uzi.publication_resume_api','v1',true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(env.ctx, `INSERT INTO run_publication_resume (run_id, enrollment_seq, claim_generation, worker_id, intent, state)
	  SELECT $1::uuid, 1, 3, $2::uuid, json_build_object('run_id', $1::uuid::text), 'active'`, run, c.workerID); err != nil {
		_ = tx.Rollback(env.ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(env.ctx); err != nil {
		t.Fatal(err)
	}
	if got := runQueuedCustodyFrozen(t, c); got != 1 {
		t.Fatalf("parked %d, want 1", got)
	}
	var status, cause, intentState string
	if err := env.pool.QueryRow(env.ctx, `SELECT status, recovery_wait_cause FROM runs WHERE id=$1`, run).Scan(&status, &cause); err != nil ||
		status != "recovery_wait" || cause != "worker_requeue_exhausted" {
		t.Fatalf("run = %q/%q %v, want recovery_wait/worker_requeue_exhausted", status, cause, err)
	}
	if err := env.pool.QueryRow(env.ctx, `SELECT state FROM run_publication_resume WHERE run_id=$1`, run).Scan(&intentState); err != nil || intentState != "active" {
		t.Fatalf("intent = %q %v, want active", intentState, err)
	}
}
