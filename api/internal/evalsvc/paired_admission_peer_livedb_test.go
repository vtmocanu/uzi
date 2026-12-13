package evalsvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// paired_admission_peer_livedb_test.go is the cancel of a stopped paired eval's running peer: a claim refusal can
// stop a paired eval (failed, or completed by the spend threshold) while the other trial of its round is still
// running. The oracles are the stored run and trial rows, read from a second connection, and the statement trace.

const cancelRunStmt = "-- name: CancelRunServerSide"

// peerFx is a paired 1v1 eval that stopped with its b@1 trial still running.
type peerFx struct {
	*pairedFx
	view       View
	runA, runB uuid.UUID
	b          uuid.UUID
	claimed    bool
}

// stoppedPeer confirms a paired 1v1 eval (both trials running), optionally claims b@1's run for a worker, and stops
// the eval as a claim refusal does: StopEvalAdmission, then a@1 settles. status is the eval's final status.
func (f *pairedFx) stoppedPeer(t *testing.T, claimed bool, status string) *peerFx {
	t.Helper()
	view := f.started(t, f.explicit("a"), f.explicit("b"))
	a := f.trialID(t, view.ID, "a", 1)
	p := &peerFx{pairedFx: f, view: view, runA: f.runOf(t, a), b: f.trialID(t, view.ID, "b", 1), claimed: claimed}
	p.runB = f.runOf(t, p.b)
	t.Cleanup(func() { _, _ = f.env.pool.Exec(context.Background(), `DELETE FROM evals WHERE id = $1`, view.ID) })
	if claimed {
		worker := uuid.New()
		f.env.exec(t, `INSERT INTO workers (id,user_id,name,token_hash,status,protocol_capabilities)
			VALUES ($1,$2,'eval worker',$3,'online',ARRAY['eval_trial_v1'])`, worker, f.owner, worker[:])
		f.env.exec(t, `UPDATE runs SET status='running', worker_id=$2, claim_generation=1, claimed_at=now(), started_at=now(), first_started_at=now()
			WHERE id=$1`, p.runB, worker)
	}
	params := store.StopEvalAdmissionParams{EvalID: view.ID, Status: status}
	switch status {
	case "failed":
		params.EvalReason = pgconv.Text(workersvc.EvalConfigurationInvalidated)
		params.TrialReason = pgconv.Text(workersvc.EvalConfigurationInvalidated)
	default:
		params.TrialReason = pgconv.Text(spendThresholdReason)
	}
	if err := f.env.q.StopEvalAdmission(t.Context(), params); err != nil {
		t.Fatalf("stop the eval: %v", err)
	}
	if status == "failed" {
		f.env.exec(t, `UPDATE runs SET status = 'failed', finished_at = clock_timestamp() WHERE id = $1`, p.runA)
		f.env.exec(t, `UPDATE eval_trials SET status = 'failed', failure_reason = $2, finished_at = clock_timestamp(), usage_finalized_at = clock_timestamp(),
			usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, a, workersvc.EvalConfigurationInvalidated)
	} else {
		f.completeTrial(t, a)
	}
	f.wantEval(t, view.ID, status, map[string]string{"failed": workersvc.EvalConfigurationInvalidated}[status])
	f.wantTrial(t, view.ID, "b", 1, "running", true)
	if n := f.stoppedWithRunning(t); n != 1 {
		t.Fatalf("setup left %d stopped paired evals with a running trial, want 1", n)
	}
	return p
}

// stoppedWithRunning counts the owner's paired failed or completed evals that still hold a running trial.
func (f *pairedFx) stoppedWithRunning(t *testing.T) int {
	t.Helper()
	return f.env.count(t, `SELECT count(*) FROM evals e WHERE e.owner_user_id = $1 AND e.paired AND e.status IN ('failed','completed')
		AND EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id AND t.status = 'running')`, f.owner)
}

// peerSnap is everything a reconcile may change about the peer, as stored.
type peerSnap struct {
	RunStatus     string
	Generation    int64
	Released      bool
	RunUpdated    string
	TrialStatus   string
	Finalized     bool
	TrialFinished string
}

func (p *peerFx) snap(t *testing.T) peerSnap {
	t.Helper()
	return p.snapFrom(t, t.Context(), p.env.pool)
}

func (p *peerFx) snapFrom(t *testing.T, ctx context.Context, db store.DBTX) peerSnap {
	t.Helper()
	var s peerSnap
	if err := db.QueryRow(ctx, `SELECT r.status, r.claim_generation, r.claim_released_at IS NOT NULL, r.updated_at::text,
		t.status, t.usage_finalized_at IS NOT NULL, COALESCE(t.finished_at::text, '')
		FROM eval_trials t JOIN runs r ON r.id = t.run_id WHERE t.id = $1`, p.b).
		Scan(&s.RunStatus, &s.Generation, &s.Released, &s.RunUpdated, &s.TrialStatus, &s.Finalized, &s.TrialFinished); err != nil {
		t.Fatal(err)
	}
	return s
}

// wantUntouched asserts the peer is as the stop left it: a running trial on a live run, usage not finalized.
func (p *peerFx) wantUntouched(t *testing.T) {
	t.Helper()
	s := p.snap(t)
	wantStatus, wantGen := "queued", int64(0)
	if p.claimed {
		wantStatus, wantGen = "running", 1
	}
	if s.RunStatus != wantStatus || s.Generation != wantGen || s.Released || s.TrialStatus != "running" || s.Finalized {
		t.Fatalf("peer is %+v, want run %s at generation %d with the claim open and a running trial with usage open", s, wantStatus, wantGen)
	}
}

// wantCancelled asserts the peer was cancelled the way the owner's cancel does it: a cancelled run (its claim
// released only when a worker held it), a terminal trial and finalized usage.
func (p *peerFx) wantCancelled(t *testing.T) peerSnap {
	t.Helper()
	s := p.snap(t)
	wantGen := int64(0)
	if p.claimed {
		wantGen = 1
	}
	if s.RunStatus != "cancelled" || s.Generation != wantGen || s.Released != p.claimed || s.TrialStatus != "cancelled" || !s.Finalized || s.TrialFinished == "" {
		t.Fatalf("peer is %+v, want a cancelled run at generation %d (claim released=%t) and a cancelled trial with usage finalized", s, wantGen, p.claimed)
	}
	if n := p.stoppedWithRunning(t); n != 0 {
		t.Fatalf("%d stopped paired evals still hold a running trial, want none", n)
	}
	return s
}

// maintain runs one pass of a fresh service. An error from an unrelated item of the shared database is logged, not
// failed on: the oracle is the peer's stored state.
func (p *peerFx) maintain(t *testing.T) (*Service, *opTracer) {
	t.Helper()
	pool, tr := tracedPool(p.env, t)
	svc := New(pool, p.src, p.resolver)
	if err := svc.Maintain(t.Context()); err != nil {
		t.Logf("maintenance returned: %v", err)
	}
	return svc, tr
}

// Maintenance visits the shared test database. Count only cancels of this fixture's peer.
func (p *peerFx) countPeerCancels(tr *opTracer) int {
	var count int
	for _, stmt := range tr.named(cancelRunStmt) {
		for _, arg := range stmt.args {
			if opArgIs(arg, p.runB) {
				count++
				break
			}
		}
	}
	return count
}

func TestEvalPairedPeerCancelLiveDB(t *testing.T) {
	env := newOpEnv(t)

	// Case 25: a claimed peer is cancelled once, and a later pass leaves it alone.
	t.Run("maintenance cancels a claimed peer", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, true, "failed")
		p.wantUntouched(t)
		_, tr := p.maintain(t)
		settled := p.wantCancelled(t)
		if n := p.countPeerCancels(tr); n != 1 {
			t.Fatalf("CancelRunServerSide ran %d times in the first pass, want 1", n)
		}
		_, tr = p.maintain(t)
		if again := p.wantCancelled(t); again != settled {
			t.Fatalf("a second pass changed the peer: %+v then %+v", settled, again)
		}
		if n := p.countPeerCancels(tr); n != 0 {
			t.Fatalf("CancelRunServerSide ran %d times in the second pass, want 0", n)
		}
	})

	// Case 26: a queued peer (generation 0, no worker) is cancelled at generation 0 with no claim to release.
	t.Run("maintenance cancels a queued peer of a completed eval", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, false, "completed")
		p.wantUntouched(t)
		p.maintain(t)
		settled := p.wantCancelled(t)
		_, tr := p.maintain(t)
		if again, n := p.wantCancelled(t), p.countPeerCancels(tr); again != settled || n != 0 {
			t.Fatalf("a second pass changed the peer (%+v then %+v) or cancelled again (%d statements)", settled, again, n)
		}
	})

	// Case 27: an interrupted reconcile rolls back whole; a fresh service settles the peer.
	t.Run("an interrupted reconcile leaves the peer untouched", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, true, "failed")
		before := p.snap(t)
		interrupted := errors.New("interrupted before commit")
		// The hook runs on this goroutine inside reconcileStoppedEval, so it may use t. It checks, before the
		// interruption, that the cancellation writes were already made in the reconcile's own transaction and
		// are invisible to an independent session; an error returned from a hook that fired too early would
		// otherwise leave the peer untouched for the wrong reason. armed keeps the checks to the direct call
		// below, since the hook stays installed for the maintenance pass that follows.
		type peerRow struct {
			RunStatus     string
			Released      bool
			TrialStatus   string
			TrialFinished bool
			Finalized     bool
		}
		type rowQuerier interface {
			QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
		}
		readPeer := func(q rowQuerier) (peerRow, error) {
			var got peerRow
			err := q.QueryRow(t.Context(), `SELECT r.status, r.claim_released_at IS NOT NULL, t.status, t.finished_at IS NOT NULL,
				t.usage_finalized_at IS NOT NULL
				FROM eval_trials t JOIN runs r ON r.id = t.run_id WHERE t.id = $1`, p.b).
				Scan(&got.RunStatus, &got.Released, &got.TrialStatus, &got.TrialFinished, &got.Finalized)
			return got, err
		}
		armed, hookCalls := false, 0
		reconcileBeforeCommitHook = func(_ context.Context, tx pgx.Tx) error {
			if !armed {
				return interrupted
			}
			hookCalls++
			inside, err := readPeer(tx)
			if err != nil {
				t.Errorf("read the peer through the reconcile's transaction: %v", err)
			} else if want := (peerRow{RunStatus: "cancelled", Released: true, TrialStatus: "cancelled", TrialFinished: true, Finalized: true}); inside != want {
				t.Errorf("at the hook the reconcile's own transaction sees the peer as %+v, want %+v: the cancellation was not written before the interruption point", inside, want)
			}
			outside, err := readPeer(env.pool)
			if err != nil {
				t.Errorf("read the peer through an independent session: %v", err)
			} else if want := (peerRow{RunStatus: "running", TrialStatus: "running"}); outside != want {
				t.Errorf("at the hook an independent session sees the peer as %+v, want the original %+v", outside, want)
			}
			return interrupted
		}
		t.Cleanup(func() { reconcileBeforeCommitHook = nil })

		svc := New(env.pool, f.src, f.resolver)
		armed = true
		err := svc.reconcileStoppedEval(t.Context(), f.owner, p.view.ID)
		armed = false
		if !errors.Is(err, interrupted) {
			t.Fatalf("reconcile = %v, want the interruption", err)
		}
		if hookCalls != 1 {
			t.Fatalf("the before-commit hook ran %d times in the direct reconcile, want 1", hookCalls)
		}
		if got := p.snap(t); got != before {
			t.Fatalf("an interrupted reconcile changed the peer: %+v then %+v", before, got)
		}
		p.wantUntouched(t)
		if err := New(env.pool, f.src, f.resolver).Maintain(t.Context()); err == nil || !errors.Is(err, interrupted) {
			t.Fatalf("maintenance = %v, want it to report the interruption", err)
		}
		p.wantUntouched(t)

		reconcileBeforeCommitHook = nil
		p.maintain(t)
		p.wantCancelled(t)
	})

	// Case 28: a stopped paired eval with a running peer cannot be deleted, and the refusal writes nothing.
	t.Run("delete refuses a running peer", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, true, "failed")
		pool, tr := tracedPool(env, t)
		svc := New(pool, f.src, f.resolver)
		if err := svc.Delete(t.Context(), f.owner, p.view.ID); !errors.Is(err, ErrStateConflict) {
			t.Fatalf("delete = %v, want ErrStateConflict", err)
		}
		if f.evalCount(t) != 1 || env.count(t, `SELECT count(*) FROM eval_trials WHERE eval_id = $1`, p.view.ID) != 2 || f.runCount(t) != 2 {
			t.Fatalf("a refused delete removed rows: evals=%d runs=%d", f.evalCount(t), f.runCount(t))
		}
		p.wantUntouched(t)
		if writes := tr.writes(); len(writes) != 0 {
			t.Fatalf("a refused delete issued %d write statements, first %q", len(writes), writes[0])
		}
		p.maintain(t)
		p.wantCancelled(t)
		if err := svc.Delete(t.Context(), f.owner, p.view.ID); err != nil {
			t.Fatalf("delete after the peer was cancelled: %v", err)
		}
		if f.evalCount(t) != 0 {
			t.Fatalf("owner still has %d evals after the delete", f.evalCount(t))
		}
	})

	// Case 29: the owner's cancel stops the peer of a failed paired eval and leaves its unfinished grading alone.
	t.Run("cancel stops the peer and leaves grading alone", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, true, "failed")
		gradeRun := uuid.New()
		env.exec(t, `INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, report_only, auto_approve, wait_on_limit,
			harness, model, effort, budget_wall_seconds)
			SELECT $1, e.owner_user_id, e.repo_id, 'eval_grade', 'grade', 'grade', true, true, true, 'claude', 'opus', 'medium', 3600
			FROM evals e WHERE e.id = $2`, gradeRun, p.view.ID)
		env.exec(t, `INSERT INTO eval_gradings (eval_id, trial_id, reviewer, run_id, deadline_at)
			VALUES ($1, $2, 'lead', $3, now() + interval '1 hour')`, p.view.ID, f.trialID(t, p.view.ID, "a", 1), gradeRun)
		view, err := f.svc.Cancel(t.Context(), f.owner, p.view.ID)
		if err != nil || view.Status != "failed" {
			t.Fatalf("cancel: status=%q err=%v, want a failed eval and no error", view.Status, err)
		}
		p.wantCancelled(t)
		var runStatus string
		var unfinished bool
		if err := env.pool.QueryRow(t.Context(), `SELECT r.status, g.finished_at IS NULL AND g.result IS NULL
			FROM eval_gradings g JOIN runs r ON r.id = g.run_id WHERE g.run_id = $1`, gradeRun).Scan(&runStatus, &unfinished); err != nil {
			t.Fatal(err)
		}
		if runStatus != "queued" || !unfinished {
			t.Fatalf("the grading is %q unfinished=%t after the cancel, want it untouched (queued, unfinished)", runStatus, unfinished)
		}
	})

	// The owner's cancel of a stopped eval always revokes publication authority, even when its peer cannot be
	// cancelled: the refusal is returned only after the revoke committed, and the peer is left as it was.
	t.Run("cancel revokes publication authority even when the peer cannot be cancelled", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, true, "failed")
		env.exec(t, `INSERT INTO eval_publication_settings (eval_id, eval_revision, policy_revision, connection_id,
			forge_origin, forge_project_id, target_ref)
			SELECT e.id, e.revision, 0, gen_random_uuid(), 'https://api.github.com', 481100000051, 'refs/heads/main'
			FROM evals e WHERE e.id = $1`, p.view.ID)
		env.exec(t, `UPDATE runs SET claim_released_at = clock_timestamp() WHERE id = $1`, p.runB)
		before := p.snap(t)
		if _, err := f.svc.Cancel(t.Context(), f.owner, p.view.ID); !errors.Is(err, ErrStateConflict) {
			t.Fatalf("cancel = %v, want ErrStateConflict", err)
		}
		if n := env.count(t, `SELECT count(*) FROM eval_publication_settings WHERE eval_id = $1 AND cancelled_at IS NOT NULL`, p.view.ID); n != 1 {
			t.Fatalf("%d publication settings revoked after the refused cancel, want 1", n)
		}
		if got := p.snap(t); got != before {
			t.Fatalf("a refused peer cancel changed the peer: %+v then %+v", before, got)
		}
	})

	// A refusal after the peer's cancel was written rolls that write back (the savepoint), so the peer is never
	// left as a cancelled run beside a running trial, while the revoke still commits.
	t.Run("a refusal after the peer cancel was written rolls the peer back and still revokes", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, true, "failed")
		env.exec(t, `INSERT INTO eval_publication_settings (eval_id, eval_revision, policy_revision, connection_id,
			forge_origin, forge_project_id, target_ref)
			SELECT e.id, e.revision, 0, gen_random_uuid(), 'https://api.github.com', 481100000052, 'refs/heads/main'
			FROM evals e WHERE e.id = $1`, p.view.ID)
		before := p.snap(t)
		refused := errors.New("refused after the peer cancel was written")
		stoppedTrialCancelledHook = func(ctx context.Context, tx pgx.Tx) error {
			inside := p.snapFrom(t, ctx, tx)
			if inside.RunStatus != "cancelled" || inside.TrialStatus != "cancelled" || !inside.Finalized {
				t.Errorf("the savepoint sees the peer as %+v, want the run and trial cancelled with usage finalized", inside)
			}
			return refused
		}
		t.Cleanup(func() { stoppedTrialCancelledHook = nil })
		if _, err := f.svc.Cancel(t.Context(), f.owner, p.view.ID); !errors.Is(err, refused) {
			t.Fatalf("cancel = %v, want the refusal", err)
		}
		if n := env.count(t, `SELECT count(*) FROM eval_publication_settings WHERE eval_id = $1 AND cancelled_at IS NOT NULL`, p.view.ID); n != 1 {
			t.Fatalf("%d publication settings revoked after the refused cancel, want 1", n)
		}
		if got := p.snap(t); got != before {
			t.Fatalf("a refusal after the peer cancel left a partial write: %+v then %+v", before, got)
		}
		p.wantUntouched(t)
		stoppedTrialCancelledHook = nil
		p.maintain(t)
		p.wantCancelled(t)
	})

	// A stopped paired eval with no running trial has no peer: its cancel must not lock or cancel any run, grade
	// runs included.
	t.Run("cancel of a stopped paired eval with only a grading leaves it alone", func(t *testing.T) {
		f := env.newPaired(t)
		p := f.stoppedPeer(t, false, "failed")
		p.maintain(t)
		p.wantCancelled(t)
		gradeRun := uuid.New()
		env.exec(t, `INSERT INTO runs (id, user_id, repo_id, kind, issue_title, issue_description, report_only, auto_approve, wait_on_limit,
			harness, model, effort, budget_wall_seconds)
			SELECT $1, e.owner_user_id, e.repo_id, 'eval_grade', 'grade', 'grade', true, true, true, 'claude', 'opus', 'medium', 3600
			FROM evals e WHERE e.id = $2`, gradeRun, p.view.ID)
		env.exec(t, `INSERT INTO eval_gradings (eval_id, trial_id, reviewer, run_id, deadline_at)
			VALUES ($1, $2, 'lead', $3, now() + interval '1 hour')`, p.view.ID, f.trialID(t, p.view.ID, "a", 1), gradeRun)
		pool, tr := tracedPool(env, t)
		view, err := New(pool, f.src, f.resolver).Cancel(t.Context(), f.owner, p.view.ID)
		if err != nil || view.Status != "failed" {
			t.Fatalf("cancel: status=%q err=%v, want a failed eval and no error", view.Status, err)
		}
		if n := tr.count("-- name: GetRunByIDForUpdate") + tr.count(cancelRunStmt); n != 0 {
			t.Fatalf("cancel locked or cancelled %d runs of an eval with no running trial, want 0", n)
		}
		var runStatus string
		if err := env.pool.QueryRow(t.Context(), `SELECT status FROM runs WHERE id = $1`, gradeRun).Scan(&runStatus); err != nil || runStatus != "queued" {
			t.Fatalf("the grade run is %q (err=%v) after the cancel, want it untouched (queued)", runStatus, err)
		}
	})

	// Case 30: a sequential failed eval keeps its old behavior: its cancel is a no-op and its delete is allowed.
	t.Run("a sequential failed eval is unchanged", func(t *testing.T) {
		start := func(t *testing.T) (*pairedFx, View) {
			t.Helper()
			f := env.newPaired(t)
			draft := f.createWith(t, f.req(f.explicit("a"), f.explicit("b"), false))
			view, err := f.confirm(t.Context(), f.svc, draft)
			if err != nil || view.Status != "running" {
				t.Fatalf("confirm: status=%q err=%v", view.Status, err)
			}
			f.wantTrial(t, view.ID, "a", 1, "running", true)
			f.wantPending(t, view.ID, "b", 1)
			if err := f.env.q.StopEvalAdmission(t.Context(), store.StopEvalAdmissionParams{
				EvalID: view.ID, Status: "failed", EvalReason: pgconv.Text(workersvc.EvalConfigurationInvalidated), TrialReason: pgconv.Text(workersvc.EvalConfigurationInvalidated),
			}); err != nil {
				t.Fatal(err)
			}
			return f, view
		}
		t.Run("settled", func(t *testing.T) {
			f, view := start(t)
			f.settle(t, view.ID, "a", 1)
			got, err := f.svc.Cancel(t.Context(), f.owner, view.ID)
			if err != nil || got.Status != "failed" {
				t.Fatalf("cancel: status=%q err=%v, want a failed eval and no error", got.Status, err)
			}
			f.wantTrial(t, view.ID, "a", 1, "completed", true)
			if err := f.svc.Delete(t.Context(), f.owner, view.ID); err != nil || f.evalCount(t) != 0 {
				t.Fatalf("delete = %v, evals left = %d, want it allowed", err, f.evalCount(t))
			}
		})
		// The peer rule is a paired rule: a sequential eval keeps neither the cancel of a running trial nor the
		// delete refusal.
		t.Run("with a running trial", func(t *testing.T) {
			f, view := start(t)
			if _, err := f.svc.Cancel(t.Context(), f.owner, view.ID); err != nil {
				t.Fatalf("cancel: %v", err)
			}
			f.wantTrial(t, view.ID, "a", 1, "running", true)
			if run := f.run(t, f.trialID(t, view.ID, "a", 1)); run.Status != "queued" || run.StopKind.Valid {
				t.Fatalf("the running trial's run is %q stop=%v, want it untouched", run.Status, run.StopKind)
			}
			if err := f.svc.Delete(t.Context(), f.owner, view.ID); err != nil || f.evalCount(t) != 0 {
				t.Fatalf("delete = %v, evals left = %d, want it allowed", err, f.evalCount(t))
			}
		})
	})
}

// writes returns the first line of each traced INSERT, UPDATE or DELETE (the statement's name comment skipped), so
// a call that must write nothing shows any holdout, trial or eval write it made.
func (tr *opTracer) writes() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []string
	for _, stmt := range tr.stmts {
		body := strings.TrimSpace(stmt.sql)
		for strings.HasPrefix(body, "--") {
			_, rest, _ := strings.Cut(body, "\n")
			body = strings.TrimSpace(rest)
		}
		verb, _, _ := strings.Cut(strings.ToUpper(body), " ")
		if verb == "INSERT" || verb == "UPDATE" || verb == "DELETE" || verb == "WITH" {
			line, _, _ := strings.Cut(body, "\n")
			out = append(out, line)
		}
	}
	return out
}
