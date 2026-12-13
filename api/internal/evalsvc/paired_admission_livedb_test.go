package evalsvc

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// paired_admission_livedb_test.go is issue #5136's opt-in paired eval admission against a real Postgres, through
// Create, Confirm, Advance and the flag. Its siblings cover the running-gate trigger on raw SQL
// (paired_admission_gate_livedb_test.go) and the cancel of a stopped paired eval's running peer
// (paired_admission_peer_livedb_test.go). The oracles are the stored trial and run rows, the statement trace, a
// second connection's view of uncommitted work, and pg_locks / pg_stat_activity for a call that waits on a lock.
// Run it via ./e2e/run-store-it.sh.

const (
	sequentialNotice = "Each trial uses an ordinary run slot at normal priority."
	pairedNotice     = " A paired round can hold two run slots at once."

	spendStmt = "-- name: EvalSpendThresholdReached"
)

// pairedFx is an eval owner with an organization-funded definition and a service with paired admission on.
type pairedFx struct {
	*opScenario
}

func (e *opEnv) newPaired(t *testing.T) *pairedFx {
	t.Helper()
	s := e.newScenario(t, "")
	s.svc.SetPairedAdmission(true)
	return &pairedFx{s}
}

// pairedOn is the scenario's service over another pool (a traced one), with paired admission on.
func (f *pairedFx) pairedOn(pool *pgxpool.Pool) *Service {
	svc := f.serviceOn(pool)
	svc.SetPairedAdmission(true)
	return svc
}

func withTrials(c Candidate, n int32) Candidate {
	c.Trials = n
	return c
}

func (f *pairedFx) req(a, b Candidate, paired bool) CreateRequest {
	r := f.request(a, b)
	r.Paired = paired
	return r
}

// create is a paired draft on the scenario's service.
func (f *pairedFx) create(t *testing.T, a, b Candidate) View {
	t.Helper()
	return f.createWith(t, f.req(a, b, true))
}

func (f *pairedFx) createWith(t *testing.T, r CreateRequest) View {
	t.Helper()
	view, err := f.svc.Create(t.Context(), f.owner, r)
	if err != nil || view.Status != "draft" || view.AdmissionSummary.Paired != r.Paired {
		t.Fatalf("create the draft: status=%q paired=%t err=%v, want a draft with paired=%t", view.Status, view.AdmissionSummary.Paired, err, r.Paired)
	}
	return view
}

// started is a confirmed paired eval whose first round is running.
func (f *pairedFx) started(t *testing.T, a, b Candidate) View {
	t.Helper()
	draft := f.create(t, a, b)
	view, err := f.confirm(t.Context(), f.svc, draft)
	if err != nil || view.Status != "running" {
		t.Fatalf("confirm the draft: status=%q err=%v", view.Status, err)
	}
	f.wantTrial(t, view.ID, "a", 1, "running", true)
	f.wantTrial(t, view.ID, "b", 1, "running", true)
	return view
}

// confirmBare confirms a draft without admitting anything, as an older writer that crashed before its first
// admission would have left it.
func (f *pairedFx) confirmBare(t *testing.T, draft View) {
	t.Helper()
	f.env.exec(t, `UPDATE evals SET grade_config = grade_config || '{"pairwise_confirmed":true}'::jsonb WHERE id = $1`, draft.ID)
	if _, err := f.env.q.ConfirmEval(t.Context(), store.ConfirmEvalParams{ID: draft.ID, OwnerUserID: f.owner, Revision: draft.Revision}); err != nil {
		t.Fatalf("confirm without admission: %v", err)
	}
}

func (f *pairedFx) trialID(t *testing.T, evalID uuid.UUID, label string, ordinal int32) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.env.pool.QueryRow(t.Context(), `SELECT t.id FROM eval_trials t JOIN eval_candidates c ON c.id = t.candidate_id
		WHERE t.eval_id = $1 AND c.label = $2 AND t.ordinal = $3`, evalID, label, ordinal).Scan(&id); err != nil {
		t.Fatalf("trial %s@%d: %v", label, ordinal, err)
	}
	return id
}

func (f *pairedFx) runOf(t *testing.T, trialID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.env.pool.QueryRow(t.Context(), `SELECT run_id FROM eval_trials WHERE id = $1`, trialID).Scan(&id); err != nil {
		t.Fatalf("trial %s has no run: %v", trialID, err)
	}
	return id
}

// wantTrial asserts a trial's stored status and whether it is linked to a run.
func (f *pairedFx) wantTrial(t *testing.T, evalID uuid.UUID, label string, ordinal int32, status string, linked bool) {
	t.Helper()
	id := f.trialID(t, evalID, label, ordinal)
	var gotStatus string
	var gotLinked bool
	if err := f.env.pool.QueryRow(t.Context(), `SELECT status, run_id IS NOT NULL FROM eval_trials WHERE id = $1`, id).Scan(&gotStatus, &gotLinked); err != nil {
		t.Fatal(err)
	}
	if gotStatus != status || gotLinked != linked {
		t.Fatalf("trial %s@%d is %q linked=%t, want %q linked=%t", label, ordinal, gotStatus, gotLinked, status, linked)
	}
}

// wantPending asserts a trial was neither admitted nor failed: not_started, no run, no failure reason.
func (f *pairedFx) wantPending(t *testing.T, evalID uuid.UUID, label string, ordinal int32) {
	t.Helper()
	id := f.trialID(t, evalID, label, ordinal)
	status, reason := f.trialState(t, id)
	if status != "not_started" || reason != nil || f.env.count(t, `SELECT count(*) FROM eval_trials WHERE id = $1 AND run_id IS NOT NULL`, id) != 0 {
		t.Fatalf("trial %s@%d is %q reason=%v, want pending (not_started, no run, no failure reason)", label, ordinal, status, reason)
	}
}

func (f *pairedFx) wantEval(t *testing.T, evalID uuid.UUID, status, reason string) {
	t.Helper()
	if got, why := f.evalState(t, evalID); got != status || why != reason {
		t.Fatalf("eval is %q/%q, want %q/%q", got, why, status, reason)
	}
}

func (f *pairedFx) wantRuns(t *testing.T, want int) {
	t.Helper()
	if got := f.runCount(t); got != want {
		t.Fatalf("owner has %d runs, want %d", got, want)
	}
}

// settle completes a trial and its run, as the worker's settlement would.
func (f *pairedFx) settle(t *testing.T, evalID uuid.UUID, label string, ordinal int32) {
	t.Helper()
	f.completeTrial(t, f.trialID(t, evalID, label, ordinal))
}

func (f *pairedFx) settleRound(t *testing.T, evalID uuid.UUID, ordinal int32) {
	t.Helper()
	f.settle(t, evalID, "a", ordinal)
	f.settle(t, evalID, "b", ordinal)
}

// holdTrial locks a trial row FOR UPDATE in a second session and returns the release.
func (f *pairedFx) holdTrial(t *testing.T, trialID uuid.UUID) (release func()) {
	t.Helper()
	tx, err := f.env.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM eval_trials WHERE id = $1 FOR UPDATE`, trialID); err != nil {
		_ = tx.Rollback(t.Context())
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	t.Cleanup(release)
	return release
}

// wantRowWritten asserts a trial row is write-locked by an uncommitted transaction: a third session cannot take it
// FOR UPDATE NOWAIT (SQLSTATE 55P03). It is how a test knows the paused call already wrote that trial.
func (f *pairedFx) wantRowWritten(t *testing.T, trialID uuid.UUID) {
	t.Helper()
	tx, err := f.env.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), `SELECT 1 FROM eval_trials WHERE id = $1 FOR UPDATE NOWAIT`, trialID)
	if e := pgErrOf(err); e == nil || e.Code != "55P03" {
		t.Fatalf("NOWAIT lock of trial %s = %v, want 55P03: the paused call has not written it yet", trialID, err)
	}
}

// holdOwnerLock takes the owner advisory lock LockEvalOwner takes, in a held transaction.
func (f *pairedFx) holdOwnerLock(t *testing.T) (release func()) {
	t.Helper()
	tx, err := f.env.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(1970955638, hashtext($1::uuid::text))`, f.owner); err != nil {
		_ = tx.Rollback(t.Context())
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = tx.Rollback(context.Background()) }) }
	t.Cleanup(release)
	return release
}

// breakVendorKey makes the owner's vendor alias refuse a bind: disabled with a new enablement revision, the
// established seam (credential_test.go's TestVendorDraftBindingLiveDB).
func (f *pairedFx) breakVendorKey(t *testing.T) {
	t.Helper()
	f.env.exec(t, `UPDATE user_secrets SET disabled_at = now(), enablement_rev = enablement_rev + 1
		WHERE user_id = $1 AND kind = 'anthropic_token'`, f.owner)
}

// finalizeCost settles a trial and its run with metered spend, as the worker's settlement does.
func (f *pairedFx) finalizeCost(t *testing.T, trialID uuid.UUID, usd string) {
	t.Helper()
	f.env.exec(t, `UPDATE runs SET status = 'completed', finished_at = clock_timestamp()
		WHERE id = (SELECT run_id FROM eval_trials WHERE id = $1)`, trialID)
	f.env.exec(t, `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp(), usage_finalized_at = clock_timestamp(),
		usage_snapshot = '{}', cost_status = 'metered', cost_usd = $2::numeric WHERE id = $1`, trialID, usd)
}

func pgErrOf(err error) *pgconn.PgError {
	var e *pgconn.PgError
	if errors.As(err, &e) {
		return e
	}
	return nil
}

func tracedPool(env *opEnv, t *testing.T) (*pgxpool.Pool, *opTracer) {
	t.Helper()
	tr := &opTracer{}
	return env.newPool(t, store.WithQueryTracer(tr)), tr
}

func (tr *opTracer) count(prefix string) int { return len(tr.named(prefix)) }

func TestEvalPairedAtomicAdmissionLiveDB(t *testing.T) {
	env := newOpEnv(t)

	// Case 1: Confirm writes A's run, pauses on B's row and a reader sees nothing until the commit.
	t.Run("confirm admits both trials in one transaction", func(t *testing.T) {
		f := env.newPaired(t)
		draft := f.create(t, f.explicit("a"), f.explicit("b"))
		a, b := f.trialID(t, draft.ID, "a", 1), f.trialID(t, draft.ID, "b", 1)
		release := f.holdTrial(t, b)
		done := f.confirmAsync(t.Context(), f.svc, draft)
		env.waitLockWait(t, opAdmitStmt)
		f.wantRowWritten(t, a)
		f.wantSeen(t, draft.ID, 0, 0, "draft")
		opWantPending(t, done, "while trial b's row was held")
		release()
		got := opWait(t, done)
		if got.err != nil || got.view.Status != "running" {
			t.Fatalf("confirm: status=%q err=%v", got.view.Status, got.err)
		}
		f.wantTrial(t, draft.ID, "a", 1, "running", true)
		f.wantTrial(t, draft.ID, "b", 1, "running", true)
		f.wantSeen(t, draft.ID, 2, 2, "running")
	})

	// Case 2: the same visibility check for round 2 of a 2v2, which Advance opens.
	t.Run("advance admits round 2 in one transaction", func(t *testing.T) {
		f := env.newPaired(t)
		view := f.started(t, withTrials(f.explicit("a"), 2), withTrials(f.explicit("b"), 2))
		f.settleRound(t, view.ID, 1)
		a2, b2 := f.trialID(t, view.ID, "a", 2), f.trialID(t, view.ID, "b", 2)
		release := f.holdTrial(t, b2)
		done := f.advanceAsync(t.Context(), f.svc, view.ID)
		env.waitLockWait(t, opAdmitStmt)
		f.wantRowWritten(t, a2)
		f.wantSeen(t, view.ID, 2, 2, "running")
		opWantPending(t, done, "while trial b@2's row was held")
		release()
		if err := opWait(t, done); err != nil {
			t.Fatalf("advance: %v", err)
		}
		f.wantTrial(t, view.ID, "a", 2, "running", true)
		f.wantTrial(t, view.ID, "b", 2, "running", true)
		f.wantSeen(t, view.ID, 4, 4, "running")
	})

	// Case 3: A is written by AdmitEvalTrial, then B's vendor bind refuses. Nothing of the round survives.
	t.Run("a bind refusal after A was written rolls the round back", func(t *testing.T) {
		t.Run("confirm", func(t *testing.T) {
			f := env.newPaired(t)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			// The lead reviewer is organization-funded too, so breaking the vendor alias refuses only trial b.
			r := f.req(f.explicit("a"), f.vendor("b"), true)
			id := f.def.id
			r.LeadReviewer = &ReviewerRequest{Harness: "claude", Model: "opus", ProviderID: &id}
			draft := f.createWith(t, r)
			f.breakVendorKey(t)
			if _, err := f.confirm(t.Context(), svc, draft); !errors.Is(err, ErrAdmissionChanged) {
				t.Fatalf("confirm = %v, want ErrAdmissionChanged", err)
			}
			if n := tr.count(opAdmitStmt); n != 2 {
				t.Fatalf("AdmitEvalTrial ran %d times, want 2: the refusal must come after both trials were written", n)
			}
			f.wantDraftUntouched(t, draft)
		})
		t.Run("advance", func(t *testing.T) {
			f := env.newPaired(t)
			view := f.started(t, withTrials(f.explicit("a"), 2), withTrials(f.vendor("b"), 2))
			f.settleRound(t, view.ID, 1)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			f.breakVendorKey(t)
			if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatalf("advance: %v, want the admission stopped without an error", err)
			}
			if n := tr.count(opAdmitStmt); n != 2 {
				t.Fatalf("AdmitEvalTrial ran %d times, want 2: the refusal must come after both trials were written", n)
			}
			f.wantEval(t, view.ID, "failed", workersvc.EvalConfigurationInvalidated)
			f.wantRuns(t, 2)
			for _, label := range []string{"a", "b"} {
				id := f.trialID(t, view.ID, label, 2)
				status, reason := f.trialState(t, id)
				if status != "not_started" || reason == nil || *reason != workersvc.EvalConfigurationInvalidated ||
					f.env.count(t, `SELECT count(*) FROM eval_trials WHERE id = $1 AND run_id IS NOT NULL`, id) != 0 {
					t.Fatalf("trial %s@2 is %q reason=%v, want an unlinked not_started trial carrying %s", label, status, reason, workersvc.EvalConfigurationInvalidated)
				}
			}
			if n := tr.count(opStopStmt); n != 1 {
				t.Fatalf("StopEvalAdmission ran %d times, want once", n)
			}
		})
	})

	// Case 4: B's provider configuration is invalid, so the round is refused before any trial is written.
	t.Run("a prevalidation refusal leaves no run", func(t *testing.T) {
		t.Run("confirm", func(t *testing.T) {
			f := env.newPaired(t)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			draft := f.create(t, f.vendor("a"), f.explicit("b"))
			f.def.retire()
			if _, err := f.confirm(t.Context(), svc, draft); !errors.Is(err, ErrAdmissionChanged) && !errors.Is(err, ErrCredentialUnavailable) {
				t.Fatalf("confirm = %v, want a refusal of the retired definition", err)
			}
			if n := tr.count(opAdmitStmt); n != 0 {
				t.Fatalf("AdmitEvalTrial ran %d times, want 0", n)
			}
			f.wantDraftUntouched(t, draft)
		})
		t.Run("advance", func(t *testing.T) {
			f := env.newPaired(t)
			view := f.started(t, withTrials(f.vendor("a"), 2), withTrials(f.explicit("b"), 2))
			f.settleRound(t, view.ID, 1)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			f.def.retire()
			if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatalf("advance: %v, want the admission stopped without an error", err)
			}
			if n := tr.count(opAdmitStmt); n != 0 {
				t.Fatalf("AdmitEvalTrial ran %d times, want 0: every provider-backed candidate is validated before any is admitted", n)
			}
			f.wantEval(t, view.ID, "failed", workersvc.EvalConfigurationInvalidated)
			f.wantRuns(t, 2)
			f.wantTrial(t, view.ID, "a", 2, "not_started", false)
			f.wantTrial(t, view.ID, "b", 2, "not_started", false)
		})
	})
}

func TestEvalPairedRoundGateLiveDB(t *testing.T) {
	env := newOpEnv(t)

	// Cases 5 to 8: each unsettled condition of a round-1 trial holds round 2 back, whatever its peer's state; once
	// the condition clears both round-2 trials are admitted together.
	gateCases := []struct {
		name string
		// hold puts a@1 in the unsettled condition and returns what clears it.
		hold func(t *testing.T, f *pairedFx, evalID uuid.UUID) (free func())
	}{
		{
			// 00562's CHECKs allow a running trial with no run (its usage is necessarily unfinalized).
			name: "a running trial with no run",
			hold: func(t *testing.T, f *pairedFx, evalID uuid.UUID) func() {
				a := f.trialID(t, evalID, "a", 1)
				run := f.runOf(t, a)
				f.env.exec(t, `UPDATE eval_trials SET run_id = NULL WHERE id = $1`, a)
				return func() {
					f.env.exec(t, `UPDATE eval_trials SET run_id = $2 WHERE id = $1`, a, run)
					f.settle(t, evalID, "a", 1)
				}
			},
		},
		{
			name: "a settled trial whose run has not finished",
			hold: func(t *testing.T, f *pairedFx, evalID uuid.UUID) func() {
				a := f.trialID(t, evalID, "a", 1)
				f.env.exec(t, `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp(), usage_finalized_at = clock_timestamp(),
					usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, a)
				return func() {
					f.env.exec(t, `UPDATE runs SET status = 'completed', finished_at = clock_timestamp() WHERE id = $1`, f.runOf(t, a))
				}
			},
		},
		{
			name: "a finished trial and run with usage not finalized",
			hold: func(t *testing.T, f *pairedFx, evalID uuid.UUID) func() {
				a := f.trialID(t, evalID, "a", 1)
				f.env.exec(t, `UPDATE runs SET status = 'completed', finished_at = clock_timestamp() WHERE id = $1`, f.runOf(t, a))
				f.env.exec(t, `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp() WHERE id = $1`, a)
				return func() {
					f.env.exec(t, `UPDATE eval_trials SET usage_finalized_at = clock_timestamp(), usage_snapshot = '{}', cost_status = 'unreported'
						WHERE id = $1`, a)
				}
			},
		},
	}
	for _, tc := range gateCases {
		t.Run("gate "+tc.name, func(t *testing.T) {
			f := env.newPaired(t)
			view := f.started(t, withTrials(f.explicit("a"), 2), withTrials(f.explicit("b"), 2))
			// The peer is fully settled: only a@1's condition may hold the round back.
			f.settle(t, view.ID, "b", 1)
			free := tc.hold(t, f, view.ID)
			if err := f.svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatalf("advance with the condition held: %v", err)
			}
			f.wantEval(t, view.ID, "running", "")
			f.wantPending(t, view.ID, "a", 2)
			f.wantPending(t, view.ID, "b", 2)
			f.wantRuns(t, 2)

			free()
			if err := f.svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatalf("advance after the condition cleared: %v", err)
			}
			f.wantTrial(t, view.ID, "a", 2, "running", true)
			f.wantTrial(t, view.ID, "b", 2, "running", true)
			f.wantRuns(t, 4)
		})
	}

	// Case 9: a 2v1 eval's last round holds one trial, which is admitted alone.
	t.Run("the last round of a 2v1 admits its single trial", func(t *testing.T) {
		f := env.newPaired(t)
		view := f.started(t, withTrials(f.explicit("a"), 2), f.explicit("b"))
		f.settleRound(t, view.ID, 1)
		if err := f.svc.Advance(t.Context(), f.owner, view.ID); err != nil {
			t.Fatal(err)
		}
		f.wantTrial(t, view.ID, "a", 2, "running", true)
		f.wantRuns(t, 3)
		f.wantEval(t, view.ID, "running", "")
	})

	// Case 10: callers racing for one open round admit it once.
	t.Run("concurrent advance callers admit the round once", func(t *testing.T) {
		f := env.newPaired(t)
		view := f.started(t, withTrials(f.explicit("a"), 3), withTrials(f.explicit("b"), 3))
		f.settleRound(t, view.ID, 1)
		const callers = 8
		errs := make(chan error, callers)
		start := make(chan struct{})
		for range callers {
			go func() {
				<-start
				errs <- f.svc.Advance(t.Context(), f.owner, view.ID)
			}()
		}
		close(start)
		for range callers {
			if err := opWait(t, errs); err != nil {
				t.Fatalf("an advance caller failed: %v", err)
			}
		}
		f.wantTrial(t, view.ID, "a", 2, "running", true)
		f.wantTrial(t, view.ID, "b", 2, "running", true)
		f.wantPending(t, view.ID, "a", 3)
		f.wantPending(t, view.ID, "b", 3)
		f.wantRuns(t, 4)
		if links := f.trialLinks(t, view.ID); links != 4 {
			t.Fatalf("linked trials = %d, want 4", links)
		}
	})

	// Case 11: an older writer admitted only A. The round waits for A and then admits B alone.
	t.Run("a partly admitted round admits its missing trial after the first settles", func(t *testing.T) {
		f := env.newPaired(t)
		draft := f.create(t, f.explicit("a"), f.explicit("b"))
		f.confirmBare(t, draft)
		a := f.trialID(t, draft.ID, "a", 1)
		tx, err := env.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		q := store.New(tx)
		if _, err := q.LockEvalForOwner(t.Context(), store.LockEvalForOwnerParams{ID: draft.ID, OwnerUserID: f.owner}); err != nil {
			_ = tx.Rollback(t.Context())
			t.Fatal(err)
		}
		if _, err := q.AdmitEvalTrial(t.Context(), store.AdmitEvalTrialParams{TrialID: a, OwnerUserID: f.owner, BudgetMaxIterations: pgtype.Int4{}}); err != nil {
			_ = tx.Rollback(t.Context())
			t.Fatalf("admit a alone: %v", err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.wantTrial(t, draft.ID, "a", 1, "running", true)
		f.wantPending(t, draft.ID, "b", 1)

		if err := f.svc.Advance(t.Context(), f.owner, draft.ID); err != nil {
			t.Fatal(err)
		}
		f.wantPending(t, draft.ID, "b", 1)
		f.wantRuns(t, 1)

		f.settle(t, draft.ID, "a", 1)
		if err := f.svc.Advance(t.Context(), f.owner, draft.ID); err != nil {
			t.Fatal(err)
		}
		f.wantTrial(t, draft.ID, "b", 1, "running", true)
		f.wantRuns(t, 2)
	})

	// Case 12: the round is chosen first. With the repo unusable, a running round is left alone; the same call
	// fails the eval only once the round settles.
	t.Run("selection runs before the repo and settings checks", func(t *testing.T) {
		f := env.newPaired(t)
		pool, tr := tracedPool(env, t)
		svc := f.pairedOn(pool)
		view := f.started(t, withTrials(f.explicit("a"), 2), withTrials(f.explicit("b"), 2))
		// A removal marker for the repo's project makes its issue source locked: a permanent refusal of the next round.
		f.env.exec(t, `INSERT INTO repo_removal_markers (user_id, forge_type, base_url, forge_project_id, was_linked)
			VALUES ($1, 'gitlab', 'https://forge.test', 42, true)`, f.owner)
		t.Cleanup(func() {
			_, _ = f.env.pool.Exec(context.Background(), `DELETE FROM repo_removal_markers WHERE user_id = $1`, f.owner)
		})
		if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
			t.Fatal(err)
		}
		f.wantEval(t, view.ID, "running", "")
		if n := tr.count(opStopStmt); n != 0 {
			t.Fatalf("StopEvalAdmission ran %d times while a round was running, want 0", n)
		}
		f.wantTrial(t, view.ID, "a", 1, "running", true)
		f.wantTrial(t, view.ID, "b", 1, "running", true)

		f.settleRound(t, view.ID, 1)
		if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
			t.Fatal(err)
		}
		f.wantEval(t, view.ID, "failed", workersvc.EvalConfigurationInvalidated)
	})

	// Case 13: only a pending trial (not_started, no failure reason, no run) names the next round.
	t.Run("pending selection skips terminal and failed trials at a lower ordinal", func(t *testing.T) {
		seed := func(t *testing.T, f *pairedFx, evalID uuid.UUID, label string, ordinal int32, sql string) {
			t.Helper()
			f.env.exec(t, sql, f.trialID(t, evalID, label, ordinal))
		}
		const terminalUnlinked = `UPDATE eval_trials SET status = 'completed', finished_at = clock_timestamp() WHERE id = $1`
		const failedNotStarted = `UPDATE eval_trials SET failure_reason = 'spend_threshold' WHERE id = $1`
		for _, tc := range []struct {
			name     string
			a1, b1   string
			wantA2   bool
			wantB1   bool
			wantB2   bool
			wantRuns int
		}{
			{"terminal unlinked trials", terminalUnlinked, terminalUnlinked, true, false, true, 2},
			{"not_started trials carrying a failure reason", failedNotStarted, failedNotStarted, true, false, true, 2},
			{"one terminal trial beside a pending peer", terminalUnlinked, "", false, true, false, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := env.newPaired(t)
				draft := f.create(t, withTrials(f.explicit("a"), 2), withTrials(f.explicit("b"), 2))
				f.confirmBare(t, draft)
				seed(t, f, draft.ID, "a", 1, tc.a1)
				if tc.b1 != "" {
					seed(t, f, draft.ID, "b", 1, tc.b1)
				}
				if err := f.svc.Advance(t.Context(), f.owner, draft.ID); err != nil {
					t.Fatal(err)
				}
				want := func(label string, ordinal int32, admitted bool) {
					t.Helper()
					if admitted {
						f.wantTrial(t, draft.ID, label, ordinal, "running", true)
					} else if id := f.trialID(t, draft.ID, label, ordinal); f.env.count(t, `SELECT count(*) FROM eval_trials WHERE id = $1 AND run_id IS NOT NULL`, id) != 0 {
						t.Fatalf("trial %s@%d was admitted, want it left alone", label, ordinal)
					}
				}
				want("a", 2, tc.wantA2)
				want("b", 1, tc.wantB1)
				want("b", 2, tc.wantB2)
				f.wantRuns(t, tc.wantRuns)
			})
		}
	})
}

func TestEvalPairedSpendLiveDB(t *testing.T) {
	env := newOpEnv(t)
	threshold := func(r CreateRequest) CreateRequest {
		v := 1.0
		r.SpendThresholdUSD = &v
		return r
	}
	startedWithThreshold := func(t *testing.T, f *pairedFx, trials int32, paired bool) View {
		t.Helper()
		draft := f.createWith(t, threshold(f.req(withTrials(f.explicit("a"), trials), withTrials(f.explicit("b"), trials), paired)))
		view, err := f.confirm(t.Context(), f.svc, draft)
		if err != nil || view.Status != "running" {
			t.Fatalf("confirm: status=%q err=%v", view.Status, err)
		}
		return view
	}

	// Case 14: a threshold crossed by A while B still runs cancels nothing; the rest of the eval is marked.
	t.Run("a threshold crossing mid-round leaves the peer running", func(t *testing.T) {
		t.Run("graded", func(t *testing.T) {
			f := env.newPaired(t)
			view := startedWithThreshold(t, f, 2, true)
			f.finalizeCost(t, f.trialID(t, view.ID, "a", 1), "5")
			if err := f.svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			f.wantTrial(t, view.ID, "b", 1, "running", true)
			run := f.run(t, f.trialID(t, view.ID, "b", 1))
			if run.Status != "queued" || run.ClaimReleasedAt.Valid || run.StopKind.Valid {
				t.Fatalf("b@1's run is %q released=%t stop=%v, want it left alone", run.Status, run.ClaimReleasedAt.Valid, run.StopKind)
			}
			for _, label := range []string{"a", "b"} {
				status, reason := f.trialState(t, f.trialID(t, view.ID, label, 2))
				if status != "not_started" || reason == nil || *reason != spendThresholdReason {
					t.Fatalf("trial %s@2 is %q reason=%v, want not_started carrying %s", label, status, reason, spendThresholdReason)
				}
			}
			f.wantRuns(t, 2)
			f.wantEval(t, view.ID, "running", "")
		})
		// Without grading the stop is decided where a round would open, so it waits for the round to settle; B is
		// never cancelled on the way.
		t.Run("not graded", func(t *testing.T) {
			f := env.newPaired(t)
			view := startedWithThreshold(t, f, 2, true)
			f.env.exec(t, `UPDATE evals SET grade_config = NULL WHERE id = $1`, view.ID)
			f.finalizeCost(t, f.trialID(t, view.ID, "a", 1), "5")
			if err := f.svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			f.wantTrial(t, view.ID, "b", 1, "running", true)
			if run := f.run(t, f.trialID(t, view.ID, "b", 1)); run.Status != "queued" || run.StopKind.Valid {
				t.Fatalf("b@1's run is %q stop=%v, want it left alone", run.Status, run.StopKind)
			}
			f.wantPending(t, view.ID, "a", 2)
			f.wantPending(t, view.ID, "b", 2)
			f.wantEval(t, view.ID, "running", "")

			f.settle(t, view.ID, "b", 1)
			if err := f.svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			f.wantEval(t, view.ID, "completed", "")
			for _, label := range []string{"a", "b"} {
				status, reason := f.trialState(t, f.trialID(t, view.ID, label, 2))
				if status != "not_started" || reason == nil || *reason != spendThresholdReason {
					t.Fatalf("trial %s@2 is %q reason=%v, want not_started carrying %s", label, status, reason, spendThresholdReason)
				}
			}
			f.wantRuns(t, 2)
		})
	})

	// Case 15: one spend query per round-opening call for a paired eval; the sequential graded eval keeps its two.
	t.Run("statement count per round-opening advance", func(t *testing.T) {
		t.Run("paired graded", func(t *testing.T) {
			f := env.newPaired(t)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			view := startedWithThreshold(t, f, 2, true)
			f.settleRound(t, view.ID, 1)
			if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			f.wantTrial(t, view.ID, "a", 2, "running", true)
			if n := tr.count(spendStmt); n != 1 {
				t.Fatalf("EvalSpendThresholdReached ran %d times, want 1", n)
			}
		})
		t.Run("paired not graded", func(t *testing.T) {
			f := env.newPaired(t)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			view := startedWithThreshold(t, f, 2, true)
			f.env.exec(t, `UPDATE evals SET grade_config = NULL WHERE id = $1`, view.ID)
			f.settleRound(t, view.ID, 1)
			if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			f.wantTrial(t, view.ID, "a", 2, "running", true)
			if n := tr.count(spendStmt); n != 1 {
				t.Fatalf("EvalSpendThresholdReached ran %d times, want 1", n)
			}
		})
		t.Run("sequential graded", func(t *testing.T) {
			f := env.newPaired(t)
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			draft := f.createWith(t, threshold(f.req(f.explicit("a"), f.explicit("b"), false)))
			view, err := f.confirm(t.Context(), f.svc, draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			f.settle(t, view.ID, "a", 1)
			if err := svc.Advance(t.Context(), f.owner, view.ID); err != nil {
				t.Fatal(err)
			}
			f.wantTrial(t, view.ID, "b", 1, "running", true)
			if n := tr.count(spendStmt); n != 2 {
				t.Fatalf("EvalSpendThresholdReached ran %d times, want the sequential path's 2", n)
			}
		})

		// Confirm opens round 1 itself: the same one-query rule holds there, counted on the traced pool.
		confirmOn := func(t *testing.T, f *pairedFx, paired, graded bool) *opTracer {
			t.Helper()
			pool, tr := tracedPool(env, t)
			svc := f.pairedOn(pool)
			draft := f.createWith(t, threshold(f.req(withTrials(f.explicit("a"), 2), withTrials(f.explicit("b"), 2), paired)))
			if !graded {
				// Synthetic: every real paired draft is graded; clearing grading here pins Confirm's ungraded branch, whose stop check keys on the stored admission.
				f.env.exec(t, `UPDATE evals SET grade_config = NULL, admission_summary = admission_summary - 'grading' WHERE id = $1`, draft.ID)
			}
			view, err := f.confirm(t.Context(), svc, draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			f.wantTrial(t, view.ID, "a", 1, "running", true)
			if paired {
				f.wantTrial(t, view.ID, "b", 1, "running", true)
			}
			return tr
		}
		t.Run("paired graded confirm", func(t *testing.T) {
			if n := confirmOn(t, env.newPaired(t), true, true).count(spendStmt); n != 1 {
				t.Fatalf("EvalSpendThresholdReached ran %d times in a paired graded Confirm, want 1", n)
			}
		})
		t.Run("paired not graded confirm", func(t *testing.T) {
			if n := confirmOn(t, env.newPaired(t), true, false).count(spendStmt); n != 1 {
				t.Fatalf("EvalSpendThresholdReached ran %d times in a paired not-graded Confirm, want 1", n)
			}
		})
		t.Run("sequential graded confirm", func(t *testing.T) {
			if n := confirmOn(t, env.newPaired(t), false, true).count(spendStmt); n != 2 {
				t.Fatalf("EvalSpendThresholdReached ran %d times in a sequential graded Confirm, want the sequential path's 2", n)
			}
		})
	})
}

// countingForges counts the forge sides a service asks for.
type countingForges struct {
	*sourceFixture
	calls atomic.Int64
}

func (c *countingForges) IssueTrackerForRepo(ctx context.Context, a, b uuid.UUID) (forge.IssueTracker, error) {
	c.calls.Add(1)
	return c.sourceFixture.IssueTrackerForRepo(ctx, a, b)
}

func (c *countingForges) CodeHostForRepo(ctx context.Context, a, b uuid.UUID) (forge.CodeHost, error) {
	c.calls.Add(1)
	return c.sourceFixture.CodeHostForRepo(ctx, a, b)
}

func TestEvalPairedFlagLiveDB(t *testing.T) {
	env := newOpEnv(t)

	// Case 16: the view reports the frozen mode and the paired sentence; the stored notice stays sequential.
	t.Run("flag on", func(t *testing.T) {
		f := env.newPaired(t)
		view := f.create(t, f.explicit("a"), f.explicit("b"))
		if !view.AdmissionSummary.Paired || view.AdmissionSummary.CapacityNotice != sequentialNotice+pairedNotice {
			t.Fatalf("view paired=%t notice=%q, want paired with %q", view.AdmissionSummary.Paired, view.AdmissionSummary.CapacityNotice, sequentialNotice+pairedNotice)
		}
		var stored string
		var column bool
		if err := env.pool.QueryRow(t.Context(), `SELECT admission_summary->>'capacity_notice', paired FROM evals WHERE id = $1`, view.ID).Scan(&stored, &column); err != nil {
			t.Fatal(err)
		}
		if stored != sequentialNotice || !column {
			t.Fatalf("stored notice=%q paired column=%t, want %q and true", stored, column, sequentialNotice)
		}
		// The column, not the stored copy, decides.
		env.exec(t, `UPDATE evals SET admission_summary = jsonb_set(admission_summary, '{paired}', 'false') WHERE id = $1`, view.ID)
		got, err := f.svc.Get(t.Context(), f.owner, view.ID)
		if err != nil || !got.AdmissionSummary.Paired || got.AdmissionSummary.CapacityNotice != sequentialNotice+pairedNotice {
			t.Fatalf("get after the stored copy was edited: paired=%t notice=%q err=%v", got.AdmissionSummary.Paired, got.AdmissionSummary.CapacityNotice, err)
		}
		seq := f.createWith(t, f.req(f.explicit("a"), f.explicit("b"), false))
		if seq.AdmissionSummary.Paired || seq.AdmissionSummary.CapacityNotice != sequentialNotice {
			t.Fatalf("sequential view paired=%t notice=%q, want sequential with %q", seq.AdmissionSummary.Paired, seq.AdmissionSummary.CapacityNotice, sequentialNotice)
		}
	})

	// Case 17: a paired create is refused before the forge; a sequential one is not.
	t.Run("flag off", func(t *testing.T) {
		f := env.newPaired(t)
		forges := &countingForges{sourceFixture: f.src}
		off := New(env.pool, forges, f.resolver)
		if _, err := off.Create(t.Context(), f.owner, f.req(f.explicit("a"), f.explicit("b"), true)); !errors.Is(err, ErrPairedAdmissionDisabled) {
			t.Fatalf("paired create = %v, want ErrPairedAdmissionDisabled", err)
		}
		if n := forges.calls.Load(); n != 0 || f.evalCount(t) != 0 {
			t.Fatalf("the refused create made %d forge calls and %d evals, want none", n, f.evalCount(t))
		}
		view, err := off.Create(t.Context(), f.owner, f.req(f.explicit("a"), f.explicit("b"), false))
		if err != nil || view.AdmissionSummary.Paired {
			t.Fatalf("sequential create: paired=%t err=%v", view.AdmissionSummary.Paired, err)
		}
		if forges.calls.Load() == 0 {
			t.Fatal("the sequential create made no forge call: the counter is not observing the forge")
		}
	})

	// Case 18: a flag-off service misses its optimistic replay, a flag-on peer commits the eval, and the locked
	// replay finds it. The optimistic lookup is paused so the commit lands between it and the locked replay; the
	// owner lock is held across the resume so the service is seen waiting inside the locked replay.
	t.Run("locked replay finds an eval committed after the optimistic miss", func(t *testing.T) {
		f := env.newPaired(t)
		pool, tr := tracedPool(env, t)
		off := f.serviceOn(pool)
		req := f.req(f.explicit("a"), f.explicit("b"), true)
		pause := tr.pauseAfter(t, "", "-- name: GetEvalByIdempotencyKey")
		done := make(chan opResult, 1)
		go func() {
			view, err := off.Create(t.Context(), f.owner, req)
			done <- opResult{view, err}
		}()
		pause.waitReached(t)
		winner, err := f.svc.Create(t.Context(), f.owner, req)
		if err != nil {
			t.Fatalf("the flag-on peer's create: %v", err)
		}
		release := f.holdOwnerLock(t)
		pause.resume()
		env.waitLockWait(t, "-- name: LockEvalOwner")
		opWantPending(t, done, "while the owner lock was held")
		release()
		got := opWait(t, done)
		if got.err != nil || got.view.ID != winner.ID || !got.view.AdmissionSummary.Paired {
			t.Fatalf("flag-off create = %v (eval %s), want the committed eval %s", got.err, got.view.ID, winner.ID)
		}
		if f.evalCount(t) != 1 {
			t.Fatalf("owner has %d evals, want 1", f.evalCount(t))
		}
	})

	// Case 19: replay is keyed on the value, paired included.
	t.Run("idempotency", func(t *testing.T) {
		t.Run("same key and value replay", func(t *testing.T) {
			f := env.newPaired(t)
			r := f.req(f.explicit("a"), f.explicit("b"), true)
			first := f.createWith(t, r)
			second := f.createWith(t, r)
			if first.ID != second.ID || f.evalCount(t) != 1 {
				t.Fatalf("replay returned eval %s (first %s), owner has %d evals, want one eval", second.ID, first.ID, f.evalCount(t))
			}
		})
		t.Run("same key and a different paired value conflict", func(t *testing.T) {
			f := env.newPaired(t)
			paired := f.req(f.explicit("a"), f.explicit("b"), true)
			f.createWith(t, paired)
			sequential := paired
			sequential.Paired = false
			if _, err := f.svc.Create(t.Context(), f.owner, sequential); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("sequential create on a paired key = %v, want ErrIdempotencyConflict", err)
			}
		})
		t.Run("a paired request on a sequential key conflicts, flag on or off", func(t *testing.T) {
			f := env.newPaired(t)
			sequential := f.req(f.explicit("a"), f.explicit("b"), false)
			f.createWith(t, sequential)
			paired := sequential
			paired.Paired = true
			off := New(env.pool, f.src, f.resolver)
			for name, svc := range map[string]*Service{"on": f.svc, "off": off} {
				if _, err := svc.Create(t.Context(), f.owner, paired); !errors.Is(err, ErrIdempotencyConflict) {
					t.Fatalf("paired create on a sequential key with the flag %s = %v, want ErrIdempotencyConflict", name, err)
				}
			}
		})
		t.Run("a stale revision is refused and paired persists through confirm", func(t *testing.T) {
			f := env.newPaired(t)
			draft := f.create(t, f.explicit("a"), f.explicit("b"))
			stale := draft
			stale.Revision++
			if _, err := f.confirm(t.Context(), f.svc, stale); !errors.Is(err, ErrRevisionConflict) {
				t.Fatalf("confirm at a stale revision = %v, want ErrRevisionConflict", err)
			}
			f.wantDraftUntouched(t, draft)
			view, err := f.confirm(t.Context(), f.svc, draft)
			if err != nil || !view.AdmissionSummary.Paired {
				t.Fatalf("confirm: paired=%t err=%v", view.AdmissionSummary.Paired, err)
			}
			var column bool
			if err := env.pool.QueryRow(t.Context(), `SELECT paired FROM evals WHERE id = $1`, view.ID).Scan(&column); err != nil || !column {
				t.Fatalf("paired column after confirm = %t (%v), want true", column, err)
			}
			if got, err := f.svc.Get(t.Context(), f.owner, view.ID); err != nil || !got.AdmissionSummary.Paired {
				t.Fatalf("get after confirm: paired=%t err=%v", got.AdmissionSummary.Paired, err)
			}
		})
	})
}
