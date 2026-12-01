package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/auth"
)

func TestRemovalOwnerLockTimeoutAndRetryLiveDB(t *testing.T) {
	for _, route := range []string{"repo", "connection"} {
		t.Run(route, func(t *testing.T) {
			h, router, pool := cliLiveDB(t)
			owner := cliSeedUser(t, pool, false)
			jwt := cliMintJWT(t, pool, owner)
			connID := rmSeedConn(t, pool, owner)
			repoID := rmSeedRepo(t, pool, connID, 4811003, false)
			path := "/api/repos/" + repoID.String()
			if route == "connection" {
				path = "/api/forge/connections/" + connID.String()
			}

			// Leave room for the owner-lock timeout to send its response, while
			// expiring the socket before the full removal budget can elapse.
			server := httptest.NewUnstartedServer(router)
			server.Config.WriteTimeout = 5 * time.Second
			server.Start()
			defer server.Close()
			client := server.Client()
			client.Timeout = 8 * time.Second
			csrf := cliCSRFHeader(t, jwt)
			remove := func(ctx context.Context) (int, string, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodDelete, server.URL+path, nil)
				if err != nil {
					return 0, "", err
				}
				req.AddCookie(&http.Cookie{Name: auth.AuthCookieName, Value: jwt}) //nolint:gosec // Test client sends a cookie over the local httptest listener.
				req.Header.Set(auth.CSRFHeaderName, csrf)
				res, err := client.Do(req)
				if err != nil {
					return 0, "", err
				}
				defer func() { _ = res.Body.Close() }()
				body, err := io.ReadAll(res.Body)
				return res.StatusCode, string(body), err
			}

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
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

			done := make(chan struct{})
			var status int
			var body string
			var requestErr error
			go func() {
				defer close(done)
				status, body, requestErr = remove(ctx)
			}()
			defer func() {
				cancel()
				<-done
			}()
			waitForRemovalLock(t, ctx, pool, "LockEvalOwner", pid, done)
			<-done
			if requestErr != nil {
				t.Fatalf("DELETE over HTTP while owner lock is held: %v", requestErr)
			}
			assertRemovalTimeout(t, status, body)
			assertRemovalRows(t, ctx, pool, connID, repoID, true, true)

			if err := tx.Rollback(ctx); err != nil {
				t.Fatalf("release owner lock: %v", err)
			}
			status, body, err = remove(ctx)
			if err != nil || status != http.StatusNoContent {
				t.Fatalf("retry DELETE = %d %s, err = %v, want 204", status, body, err)
			}
			assertRemovalRows(t, ctx, pool, connID, repoID, route == "repo", false)
		})
	}
}

func TestDeleteRepoPrecheckTimeoutLiveDB(t *testing.T) {
	_, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	jwt := cliMintJWT(t, pool, owner)
	connID := rmSeedConn(t, pool, owner)
	repoID := rmSeedRepo(t, pool, connID, 4811004, false)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	// GetRepoForUser reads the removal marker before the owner lock is taken.
	if _, err := tx.Exec(ctx, "LOCK TABLE repo_removal_markers IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	rec := removeWithRequestDeadline(t, router, "/api/repos/"+repoID.String(), jwt)
	assertRemovalTimeout(t, rec.Code, rec.Body.String())
	assertRemovalRows(t, ctx, pool, connID, repoID, true, true)
}

func TestDeleteConnectionPrecheckTimeoutLiveDB(t *testing.T) {
	h, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	jwt := cliMintJWT(t, pool, owner)
	connID := rmSeedConn(t, pool, owner)
	repoID := rmSeedRepo(t, pool, connID, 4811005, false)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	// CountLiveSalvageForConnection is the first database precheck for connection removal.
	if _, err := tx.Exec(ctx, "LOCK TABLE run_salvage IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	h.evalRemovalBeginTx = func(context.Context, pgx.TxOptions) (pgx.Tx, error) {
		t.Fatal("connection removal reached begin with the precheck blocked")
		return nil, nil
	}

	rec := removeWithRequestDeadline(t, router, "/api/forge/connections/"+connID.String(), jwt)
	assertRemovalTimeout(t, rec.Code, rec.Body.String())
	assertRemovalRows(t, ctx, pool, connID, repoID, true, true)
}

func TestRemovalBeginPoolTimeoutLiveDB(t *testing.T) {
	h, router, pool := cliLiveDB(t)
	// Keep authentication and prechecks on the fixture pool. Route only BeginTx
	// through a separate pool whose single slot stays occupied for both requests.
	cfg := pool.Config()
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 1, 0, 0
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	beginPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer beginPool.Close()
	held, err := beginPool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	owner := cliSeedUser(t, pool, false)
	jwt := cliMintJWT(t, pool, owner)
	connID := rmSeedConn(t, pool, owner)
	repoID := rmSeedRepo(t, pool, connID, 4811006, false)
	for _, tc := range []struct{ name, path string }{
		{name: "repo", path: "/api/repos/" + repoID.String()},
		{name: "connection", path: "/api/forge/connections/" + connID.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var beginErr error
			h.evalRemovalBeginTx = func(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
				tx, err := beginPool.BeginTx(ctx, opts)
				beginErr = err
				return tx, err
			}
			t.Cleanup(func() { h.evalRemovalBeginTx = nil })

			rec := removeWithRequestDeadline(t, router, tc.path, jwt)
			if !errors.Is(beginErr, context.DeadlineExceeded) {
				t.Fatalf("BeginTx error = %v, want deadline exceeded while acquiring a connection", beginErr)
			}
			assertRemovalTimeout(t, rec.Code, rec.Body.String())
			assertRemovalRows(t, ctx, pool, connID, repoID, true, true)
		})
	}
}

func removeWithRequestDeadline(t *testing.T, router http.Handler, path, jwt string) *httptest.ResponseRecorder {
	t.Helper()
	routerWithDeadline := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		router.ServeHTTP(w, r.WithContext(requestCtx))
	})
	return cookieReq(t, routerWithDeadline, http.MethodDelete, path, jwt, "")
}

func assertRemovalTimeout(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "removal is busy; retry shortly") {
		t.Fatalf("DELETE = %d %s, want 503 with a retry message", status, body)
	}
}

func assertRemovalRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, connID, repoID uuid.UUID, wantConn, wantRepo bool) {
	t.Helper()
	var connExists, repoExists bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM forge_connections WHERE id = $1),
		EXISTS (SELECT 1 FROM repos WHERE id = $2)`, connID, repoID).Scan(&connExists, &repoExists)
	if err != nil {
		t.Fatalf("check removal rows: %v", err)
	}
	if connExists != wantConn || repoExists != wantRepo {
		t.Fatalf("connection/repo exist = %t/%t, want %t/%t", connExists, repoExists, wantConn, wantRepo)
	}
}
