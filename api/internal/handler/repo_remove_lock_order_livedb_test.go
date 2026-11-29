package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestRemovalWaitsForCrossCheckLeadBeforeRepoLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, path, query string
	}{
		{"repo", "/api/repos/", "DeleteRepoForUser"},
		{"connection", "/api/forge/connections/", "DeleteForgeConnectionForUser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, router, pool := cliLiveDB(t)
			owner := cliSeedUser(t, pool, false)
			jwt := cliMintJWT(t, pool, owner)
			connID := rmSeedConn(t, pool, owner)
			repoID := rmSeedRepo(t, pool, connID, 4811001, false)
			// The repo route only reaches its delete when all runs are terminal.
			// Hold the row a cross-check transaction would lock first.
			leadID := rmSeedRun(t, pool, owner, repoID, "completed")
			target := repoID
			if tc.name == "connection" {
				target = connID
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(t.Context()) }()
			pid := removalBackendPID(t, ctx, tx)
			q := h.q.WithTx(tx)
			if _, err := q.GetRunByIDForUpdate(ctx, leadID); err != nil {
				t.Fatal(err)
			}

			ownerTx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ownerTx.Rollback(t.Context()) }()
			ownerPID := removalBackendPID(t, ctx, ownerTx)
			if err := h.q.WithTx(ownerTx).LockEvalOwner(ctx, owner); err != nil {
				t.Fatal(err)
			}

			routerWithDeadline := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				router.ServeHTTP(w, r.WithContext(ctx))
			})
			remove := cookieReqPrepared(t, routerWithDeadline, http.MethodDelete, tc.path+target.String(), jwt, "")
			done := make(chan struct{})
			var rec *httptest.ResponseRecorder
			go func() {
				defer close(done)
				rec = remove()
			}()
			defer func() {
				cancel()
				_ = tx.Rollback(t.Context())
				<-done
			}()

			// With both locks held, the owner lock must block removal first.
			waitForRemovalLock(t, ctx, pool, "LockEvalOwner", ownerPID, done)
			if err := ownerTx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			// Observe the lead wait before asking for the repo lock.
			waitForRemovalLock(t, ctx, pool, tc.query, pid, done)

			if _, err := q.GetCodeCrossCheckRepoInputsForUpdate(ctx, store.GetCodeCrossCheckRepoInputsForUpdateParams{
				RepoID: repoID, UserID: owner,
			}); err != nil {
				t.Fatalf("cross-check repo gate while DELETE waits on lead: %v", err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatalf("DELETE did not finish after releasing lead and repo: %v", ctx.Err())
			}
			if rec.Code != http.StatusNoContent {
				t.Fatalf("DELETE = %d, want 204: %s", rec.Code, rec.Body.String())
			}
			if rmRepoExists(t, pool, repoID) || rmRunCount(t, pool, repoID) != 0 {
				t.Fatal("DELETE left the repo or lead run behind")
			}
			var connectionExists bool
			if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM forge_connections WHERE id=$1)", connID).
				Scan(&connectionExists); err != nil {
				t.Fatal(err)
			}
			if connectionExists != (tc.name == "repo") {
				t.Fatalf("connection exists after %s removal: %t", tc.name, connectionExists)
			}
		})
	}
}

func TestDeleteRepoRechecksActiveEvalRunAfterOwnerLockLiveDB(t *testing.T) {
	h, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	jwt := cliMintJWT(t, pool, owner)
	connID := rmSeedConn(t, pool, owner)
	repoID := rmSeedRepo(t, pool, connID, 4811002, false)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	pid := removalBackendPID(t, ctx, tx)
	if err := h.q.WithTx(tx).LockEvalOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}

	routerWithDeadline := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r.WithContext(ctx))
	})
	remove := cookieReqPrepared(t, routerWithDeadline, http.MethodDelete, "/api/repos/"+repoID.String(), jwt, "")
	done := make(chan struct{})
	var rec *httptest.ResponseRecorder
	go func() {
		defer close(done)
		rec = remove()
	}()
	defer func() {
		cancel()
		_ = tx.Rollback(t.Context())
		<-done
	}()

	// The blocked DELETE has passed its first active-run count. Model eval
	// admission by committing the queued trial run under the same owner lock.
	waitForRemovalLock(t, ctx, pool, "LockEvalOwner", pid, done)
	runID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO runs (id, user_id, repo_id, issue_title, issue_description, status, kind, report_only)
		VALUES ($1, $2, $3, 'Eval trial', '', 'queued', 'eval_trial', true)`, runID, owner, repoID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("DELETE did not finish after admission committed: %v", ctx.Err())
	}
	var body map[string]string
	if rec.Code != http.StatusConflict || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
		len(body) != 1 || body["error"] != "this repo has a run in progress; wait for it to finish before removing" {
		t.Fatalf("DELETE = %d %s, want active-run conflict", rec.Code, rec.Body.String())
	}
	var status string
	if err := pool.QueryRow(ctx, "SELECT status FROM runs WHERE id = $1", runID).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("trial run status = %q, err = %v", status, err)
	}
	if !rmRepoExists(t, pool, repoID) {
		t.Fatal("DELETE removed the repo despite the active trial run")
	}
}

func removalBackendPID(t *testing.T, ctx context.Context, tx pgx.Tx) int32 {
	t.Helper()
	var pid int32
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

func waitForRemovalLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, holderPID int32, done <-chan struct{}) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE query LIKE $1 AND $2::int = ANY(pg_blocking_pids(pid))
		)`, "-- name: "+query+" %", holderPID).Scan(&blocked); err != nil {
			t.Fatalf("observe %s waiting on backend %d: %v", query, holderPID, err)
		}
		if blocked {
			return
		}
		select {
		case <-done:
			t.Fatalf("DELETE returned before waiting in %s", query)
		case <-ctx.Done():
			t.Fatalf("DELETE never waited in %s: %v", query, ctx.Err())
		case <-tick.C:
		}
	}
}
