package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 store seam of the Slack run card's write transaction, against a REAL Postgres (skipped
// unless UZI_TEST_DATABASE_URL is set; ./e2e/run-store-it.sh provides one): LockOwnedRunForCard
// locks only the caller's own non-cross_check run, and a row it refuses is never locked, a
// cross_check's lead run included; GetRunWorkerRef is the owner-scoped unlocked read; and
// LockSlackActorForShare takes the owner's users row FOR SHARE only for a live Slack link.

// lockProbeCode is the SQLSTATE a NOWAIT lock attempt (or a lock_timeout wait) fails with.
const lockProbeCode = "55P03"

// nowaitLock tries SELECT ... FOR UPDATE NOWAIT on the row selected by sql, from its own
// connection. It returns nil when the row was locked (and releases it), a *pgconn.PgError with
// lockProbeCode when another session holds a conflicting lock, and fails the test on anything else,
// a missing row included.
func (fx *wpFixture) nowaitLock(sql string, args ...any) error {
	fx.t.Helper()
	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(fx.ctx) }()
	var one int
	err = tx.QueryRow(fx.ctx, sql, args...).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		fx.t.Fatalf("probe %q matched no row", sql)
	}
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == lockProbeCode {
			return err
		}
		fx.t.Fatalf("probe %q: %v", sql, err)
	}
	return nil
}

func (fx *wpFixture) requireLockable(label, sql string, args ...any) {
	fx.t.Helper()
	if err := fx.nowaitLock(sql, args...); err != nil {
		fx.t.Fatalf("%s is locked, want it untouched: %v", label, err)
	}
}

func (fx *wpFixture) requireLocked(label, sql string, args ...any) {
	fx.t.Helper()
	if err := fx.nowaitLock(sql, args...); err == nil {
		fx.t.Fatalf("%s is not locked, want it held by the open transaction", label)
	}
}

const (
	runRowNowait   = `SELECT 1 FROM runs WHERE id = $1 FOR UPDATE NOWAIT`
	checkRowNowait = `SELECT 1 FROM cross_checks WHERE checker_run_id = $1 FOR UPDATE NOWAIT`
)

// lcUser inserts a user with no Slack link.
func (fx *wpFixture) lcUser() uuid.UUID {
	fx.t.Helper()
	id := uuid.New()
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'x')`,
		id, "lc-"+id.String()+"@e2e")
	fx.t.Cleanup(func() { dropFixtureUser(fx.ctx, fx.pool, id) })
	return id
}

// lcRun inserts a running issue run of owner in the fixture repo.
func (fx *wpFixture) lcRun(owner uuid.UUID) uuid.UUID {
	fx.t.Helper()
	fx.iid++
	id := uuid.New()
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO runs (id, user_id, repo_id, kind, issue_iid, issue_title, issue_description, status)
		VALUES ($1, $2, $3, 'issue', $4, 't', 'd', 'running')`, id, owner, fx.repoID, 4846000+fx.iid)
	return id
}

// lcCheckerOf inserts a running cross_check child of lead, owned by owner, and the cross_checks row
// that names it as the lead's checker.
func (fx *wpFixture) lcCheckerOf(lead, owner uuid.UUID) uuid.UUID {
	fx.t.Helper()
	id := uuid.New()
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO runs (id, user_id, repo_id, status, kind, harness, target_run_id, report_only, budget_wall_seconds, issue_title, issue_description)
		VALUES ($1, $2, $3, 'running', 'cross_check', 'codex', $4, true, 600, 't', 'd')`, id, owner, fx.repoID, lead)
	mustExec(fx.ctx, fx.t, fx.pool, `INSERT INTO cross_checks (lead_run_id, stage, round, lead_claim_generation, plan_md, milestones, size_class,
		base_commit, planning_diff, candidate_digest, checker_run_id, checker_harness, deadline_at)
		VALUES ($1, 'plan', 1, 1, 'p', '[]'::jsonb, 's', repeat('a', 40), '', '\x01'::bytea, $2, 'codex', now() + interval '30 minutes')`, lead, id)
	return id
}

// beginTx opens a transaction rolled back when t (the calling subtest) ends. Scoping the rollback to
// the parent test instead would keep every subtest's transaction, and its pooled connection, open
// until the whole test ends: on a small pool (the default is the CPU count, floor 4) a later probe's
// Begin then waits forever.
func (fx *wpFixture) beginTx(t *testing.T) pgx.Tx {
	t.Helper()
	tx, err := fx.pool.Begin(fx.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

func TestLockOwnedRunForCardLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	owner := fx.userID
	stranger := fx.lcUser()

	t.Run("the owner's own run is returned and stays locked", func(t *testing.T) {
		run := fx.lcRun(owner)
		tx := fx.beginTx(t)
		got, err := fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: run, UserID: owner})
		if err != nil || got.ID != run || got.UserID != owner {
			t.Fatalf("LockOwnedRunForCard = %+v, %v; want the owner's run", got.ID, err)
		}
		fx.requireLocked("the owner's run", runRowNowait, run)
		if err := tx.Rollback(fx.ctx); err != nil {
			t.Fatal(err)
		}
		fx.requireLockable("the owner's run after rollback", runRowNowait, run)
	})

	t.Run("a foreign user's run is no row and is never locked", func(t *testing.T) {
		foreign := fx.lcRun(stranger)
		tx := fx.beginTx(t)
		_, err := fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: foreign, UserID: owner})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("foreign run = %v, want pgx.ErrNoRows", err)
		}
		fx.requireLockable("the foreign run", runRowNowait, foreign)
	})
	// That subtest left its transaction to cleanup: the rollback must run when the subtest ends, not
	// when this test does, or each subtest holds a pooled connection and a small pool runs dry.
	if n := fx.pool.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("%d pooled connections still acquired after the subtest ended, want 0", n)
	}

	t.Run("an absent run is no row", func(t *testing.T) {
		tx := fx.beginTx(t)
		_, err := fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: uuid.New(), UserID: owner})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("absent run = %v, want pgx.ErrNoRows", err)
		}
	})

	t.Run("the owner's own cross_check run is no row and touches neither it, its check row nor its lead", func(t *testing.T) {
		lead := fx.lcRun(owner)
		checker := fx.lcCheckerOf(lead, owner)

		// Control: the existing GetRunByIDForUpdate locks the lead of a cross_check run, so the
		// probes below can tell a lock from an absent one.
		ctl := fx.beginTx(t)
		if _, err := fx.q.WithTx(ctl).GetRunByIDForUpdate(fx.ctx, checker); err != nil {
			t.Fatalf("control GetRunByIDForUpdate: %v", err)
		}
		fx.requireLocked("the lead under GetRunByIDForUpdate (control)", runRowNowait, lead)
		fx.requireLocked("the checker under GetRunByIDForUpdate (control)", runRowNowait, checker)
		if err := ctl.Rollback(fx.ctx); err != nil {
			t.Fatal(err)
		}

		tx := fx.beginTx(t)
		_, err := fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: checker, UserID: owner})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("cross_check run = %v, want pgx.ErrNoRows", err)
		}
		// The transaction is still open: nothing it read is locked.
		fx.requireLockable("the cross_check run", runRowNowait, checker)
		fx.requireLockable("the cross_check's check row", checkRowNowait, checker)
		fx.requireLockable("the cross_check's lead run", runRowNowait, lead)
	})

	t.Run("another user's cross_check run is no row and leaves its lead alone", func(t *testing.T) {
		lead := fx.lcRun(stranger)
		checker := fx.lcCheckerOf(lead, stranger)
		tx := fx.beginTx(t)
		_, err := fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: checker, UserID: owner})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("foreign cross_check run = %v, want pgx.ErrNoRows", err)
		}
		fx.requireLockable("the foreign cross_check run", runRowNowait, checker)
		fx.requireLockable("the foreign lead run", runRowNowait, lead)
	})

	t.Run("a foreign run held by another session does not make the call wait", func(t *testing.T) {
		foreign := fx.lcRun(stranger)
		holder := fx.beginTx(t)
		var one int
		if err := holder.QueryRow(fx.ctx, runRowNowait, foreign).Scan(&one); err != nil {
			t.Fatalf("holder lock: %v", err)
		}

		// Control: the unfiltered lock query waits on that row, so the bound below is not vacuous.
		waiter := fx.beginTx(t)
		if _, err := waiter.Exec(fx.ctx, "SET LOCAL lock_timeout = '300ms'"); err != nil {
			t.Fatal(err)
		}
		_, err := fx.q.WithTx(waiter).GetRunByIDForUpdate(fx.ctx, foreign)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != lockProbeCode {
			t.Fatalf("control GetRunByIDForUpdate on a held foreign run = %v, want a %s lock wait", err, lockProbeCode)
		}

		tx := fx.beginTx(t)
		if _, err := tx.Exec(fx.ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: foreign, UserID: owner})
		if elapsed := time.Since(start); !errors.Is(err, pgx.ErrNoRows) || elapsed > time.Second {
			t.Fatalf("held foreign run: err = %v after %v, want pgx.ErrNoRows at once", err, elapsed)
		}
	})

	t.Run("the owner's run held by another session waits and then returns the committed row", func(t *testing.T) {
		run := fx.lcRun(owner)
		holder := fx.beginTx(t)
		var one int
		if err := holder.QueryRow(fx.ctx, runRowNowait, run).Scan(&one); err != nil {
			t.Fatalf("holder lock: %v", err)
		}
		tx := fx.beginTx(t)
		type result struct {
			run store.Run
			err error
		}
		done := make(chan result, 1)
		go func() {
			r, err := fx.q.WithTx(tx).LockOwnedRunForCard(fx.ctx, store.LockOwnedRunForCardParams{ID: run, UserID: owner})
			done <- result{r, err}
		}()
		select {
		case r := <-done:
			t.Fatalf("returned while another session held the row: err = %v", r.err)
		case <-time.After(300 * time.Millisecond):
		}
		if _, err := holder.Exec(fx.ctx, `UPDATE runs SET issue_title = 'changed' WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
		if err := holder.Commit(fx.ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-done:
			if r.err != nil || r.run.ID != run || r.run.IssueTitle != "changed" {
				t.Fatalf("after the holder committed: title %q, err %v; want the newest committed row", r.run.IssueTitle, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("LockOwnedRunForCard did not return after the holder committed")
		}
	})
}

func TestGetRunWorkerRefLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	stranger := fx.lcUser()
	worker := fx.worker("w-4846ref", wpWorker{})

	withWorker := fx.run(wpRun{worker: &worker})
	got, err := fx.q.GetRunWorkerRef(fx.ctx, store.GetRunWorkerRefParams{ID: withWorker, UserID: fx.userID})
	if err != nil || !got.Valid || got.Bytes != worker {
		t.Fatalf("run with a worker = %+v, %v; want the worker", got, err)
	}
	none := fx.run(wpRun{})
	got, err = fx.q.GetRunWorkerRef(fx.ctx, store.GetRunWorkerRefParams{ID: none, UserID: fx.userID})
	if err != nil || got != (pgtype.UUID{}) {
		t.Fatalf("run without a worker = %+v, %v; want NULL", got, err)
	}
	if _, err := fx.q.GetRunWorkerRef(fx.ctx, store.GetRunWorkerRefParams{ID: withWorker, UserID: stranger}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("another owner's run = %v, want pgx.ErrNoRows", err)
	}
	if _, err := fx.q.GetRunWorkerRef(fx.ctx, store.GetRunWorkerRefParams{ID: uuid.New(), UserID: fx.userID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("absent run = %v, want pgx.ErrNoRows", err)
	}
	// The owner's own cross_check checker child reads no row either: the kind filter is
	// LockOwnedRunForCard's, so the card transaction never locks that run's worker before the run lock
	// refuses it. The lead it checks still reads its worker.
	checker := fx.lcCheckerOf(withWorker, fx.userID)
	mustExec(fx.ctx, t, fx.pool, `UPDATE runs SET worker_id = $2 WHERE id = $1`, checker, worker)
	if _, err := fx.q.GetRunWorkerRef(fx.ctx, store.GetRunWorkerRefParams{ID: checker, UserID: fx.userID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the owner's own cross_check run = %v, want pgx.ErrNoRows", err)
	}
	if got, err := fx.q.GetRunWorkerRef(fx.ctx, store.GetRunWorkerRefParams{ID: withWorker, UserID: fx.userID}); err != nil || got.Bytes != worker {
		t.Fatalf("the lead of a cross_check run = %+v, %v; want its worker", got, err)
	}

	// The read takes no lock: it succeeds while another session holds the run FOR UPDATE.
	holder := fx.beginTx(t)
	var one int
	if err := holder.QueryRow(fx.ctx, runRowNowait, withWorker).Scan(&one); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(fx.ctx, 2*time.Second)
	defer cancel()
	if got, err := fx.q.GetRunWorkerRef(ctx, store.GetRunWorkerRefParams{ID: withWorker, UserID: fx.userID}); err != nil || got.Bytes != worker {
		t.Fatalf("read of a run locked by another session = %+v, %v", got, err)
	}
}

func TestLockSlackActorForShareLiveDB(t *testing.T) {
	fx := newWPFixture(t)
	// linked returns a user with a live Slack link (confirmed, active, notify on) and the Slack id it
	// resolves to; set, when given, then breaks one part of that link.
	linked := func(t *testing.T, set string) (uuid.UUID, string) {
		t.Helper()
		id := fx.lcUser()
		slackID := "U4846" + id.String()[:8]
		mustExec(fx.ctx, t, fx.pool, `UPDATE users SET slack_notify = true, slack_resolved_id = $2, slack_link_confirmed_at = now(), is_active = true WHERE id = $1`, id, slackID)
		if set != "" {
			mustExec(fx.ctx, t, fx.pool, `UPDATE users SET `+set+` WHERE id = $1`, id)
		}
		return id, slackID
	}
	lock := func(q *store.Queries, owner uuid.UUID, presser string) (uuid.UUID, error) {
		return q.LockSlackActorForShare(fx.ctx, store.LockSlackActorForShareParams{OwnerID: owner, PresserSlackID: pgtype.Text{String: presser, Valid: presser != ""}})
	}

	t.Run("a live link is returned", func(t *testing.T) {
		owner, slackID := linked(t, "")
		id, err := lock(fx.q, owner, slackID)
		if err != nil || id != owner {
			t.Fatalf("live link = %v, %v; want the owner", id, err)
		}
	})
	for name, set := range map[string]string{
		"link revoked":        "slack_resolved_id = NULL",
		"link unconfirmed":    "slack_link_confirmed_at = NULL",
		"owner deactivated":   "is_active = false",
		"notifications off":   "slack_notify = false",
		"resolved id swapped": "slack_resolved_id = 'U4846SWAPPED' || substr(id::text, 1, 8)",
	} {
		t.Run("no row for "+name, func(t *testing.T) {
			owner, slackID := linked(t, set)
			if _, err := lock(fx.q, owner, slackID); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("err = %v, want pgx.ErrNoRows", err)
			}
		})
	}
	t.Run("no row for another presser or none", func(t *testing.T) {
		owner, _ := linked(t, "")
		for _, presser := range []string{"U4846OTHER", ""} {
			if _, err := lock(fx.q, owner, presser); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("presser %q: err = %v, want pgx.ErrNoRows", presser, err)
			}
		}
	})
	t.Run("no row for another owner id", func(t *testing.T) {
		_, slackID := linked(t, "")
		if _, err := lock(fx.q, uuid.New(), slackID); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("err = %v, want pgx.ErrNoRows", err)
		}
	})

	t.Run("the row is held FOR SHARE until the transaction ends", func(t *testing.T) {
		owner, slackID := linked(t, "")
		tx := fx.beginTx(t)
		if _, err := lock(fx.q.WithTx(tx), owner, slackID); err != nil {
			t.Fatal(err)
		}
		// A second sharer is not blocked.
		other := fx.beginTx(t)
		var id uuid.UUID
		if err := other.QueryRow(fx.ctx, `SELECT id FROM users WHERE id = $1 FOR SHARE NOWAIT`, owner).Scan(&id); err != nil {
			t.Fatalf("second FOR SHARE: %v", err)
		}
		_ = other.Rollback(fx.ctx)
		// A revocation waits for the holder.
		writer := fx.beginTx(t)
		if _, err := writer.Exec(fx.ctx, "SET LOCAL lock_timeout = '300ms'"); err != nil {
			t.Fatal(err)
		}
		_, err := writer.Exec(fx.ctx, `UPDATE users SET slack_notify = false WHERE id = $1`, owner)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != lockProbeCode {
			t.Fatalf("revocation while the share lock is held = %v, want a %s lock wait", err, lockProbeCode)
		}
		_ = writer.Rollback(fx.ctx)
		if err := tx.Rollback(fx.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.pool.Exec(fx.ctx, `UPDATE users SET slack_notify = false WHERE id = $1`, owner); err != nil {
			t.Fatalf("revocation after the holder ended: %v", err)
		}
	})
}
