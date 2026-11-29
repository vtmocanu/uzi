package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
			var pid int32
			if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			q := h.q.WithTx(tx)
			if _, err := q.GetRunByIDForUpdate(ctx, leadID); err != nil {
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

			// Observe the real DELETE waiting on this specific lead holder
			// before asking for the repo lock, so the two paths truly overlap.
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var blocked bool
				if err := pool.QueryRow(ctx, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity
					WHERE query LIKE $1 AND $2::int = ANY(pg_blocking_pids(pid))
				)`, "-- name: "+tc.query+" %", pid).Scan(&blocked); err != nil {
					t.Fatalf("observe %s waiting for lead: %v", tc.query, err)
				}
				if blocked {
					break
				}
				select {
				case <-done:
					t.Fatalf("DELETE returned before waiting for lead: %d %s", rec.Code, rec.Body.String())
				case <-ctx.Done():
					t.Fatalf("DELETE never waited for lead: %v", ctx.Err())
				case <-tick.C:
				}
			}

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
