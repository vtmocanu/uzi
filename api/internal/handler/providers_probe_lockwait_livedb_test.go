package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Lock-wait coverage for the per-user provider Test's result transaction (issue #4927), the
// counterpart of TestOperatorKeyTestEvidenceLockWaitLiveDB: through the real router against a loopback
// fake gateway, a lock held past providerProbeEvidenceLockWait makes the Test answer 409 with nothing
// stored and its admission slot freed, and a holder that ends within the bound is waited for and the
// tuple re-checked. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres. Every subtest
// runs serially with its own fixture: the bound is a package variable.

// setProviderEvidenceLockWait lowers (or raises) the result step's lock bound for one test and restores it.
// The restore runs after the background-request drain (cleanups run last-in first), so no request
// goroutine reads the variable while it is written.
func setProviderEvidenceLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := providerProbeEvidenceLockWait
	providerProbeEvidenceLockWait = d
	t.Cleanup(func() {
		providerProbeEvidenceLockWait = old
		t.Logf("restore: providerProbeEvidenceLockWait reset")
	})
}

// openProviderHolder opens a transaction on the fixture's pool that the test uses to hold locks the Test's
// result step needs. Its rollback is registered with t.Cleanup right away; a rollback after a commit is a
// harmless error.
func openProviderHolder(t *testing.T, f providerFixture) *evidenceHolder {
	t.Helper()
	tx, err := f.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	h := &evidenceHolder{tx: tx}
	if err := tx.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&h.pid); err != nil {
		t.Fatal(err)
	}
	return h
}

// bgTest is one Test request served on its own goroutine. finished is closed after ServeHTTP returned and
// rec was set; every observer (the watchdog, the waiter poll, the drain) reads only that channel.
type bgTest struct {
	t        *testing.T
	rec      *httptest.ResponseRecorder
	finished chan struct{}
	cancel   context.CancelFunc
	holder   *evidenceHolder
}

// startTest sends the Test of provider p without blocking. The request is built here, on the test
// goroutine; the goroutine only serves it. holder, when non-nil, is rolled back by the drain if the
// request is still in flight at cleanup. The drain is registered here, after the fixture, the bound
// restore and the holder, so it runs before all of them.
func startTest(t *testing.T, f providerFixture, p apitypes.ProviderDTO, holder *evidenceHolder) *bgTest {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/api/me/providers/"+p.ID+"/test", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+f.uzc)
	bt := &bgTest{t: t, finished: make(chan struct{}), cancel: cancel, holder: holder}
	t.Cleanup(bt.drain)
	go func() {
		rec := httptest.NewRecorder()
		f.router.ServeHTTP(rec, req)
		bt.rec = rec
		close(bt.finished)
	}()
	return bt
}

// wait returns the response, or fails the test when the request has not finished within the bound. The
// drain then ends the request.
func (bt *bgTest) wait(within time.Duration, what string) *httptest.ResponseRecorder {
	bt.t.Helper()
	select {
	case <-bt.finished:
		return bt.rec
	case <-time.After(within):
		bt.t.Errorf("%s: no answer within %s", what, within)
		bt.t.FailNow()
		return nil
	}
}

// waitFinished reports whether the request finished within d.
func (bt *bgTest) waitFinished(d time.Duration) bool {
	select {
	case <-bt.finished:
		return true
	case <-time.After(d):
		return false
	}
}

// drain never returns while the request goroutine is running: that goroutine reads the package-level lock
// bound and the fixture's pool, which the cleanups after this one restore and close. A request that is
// still waiting on a lock is released by rolling the holder back, then by cancelling its context.
func (bt *bgTest) drain() {
	defer bt.cancel()
	select {
	case <-bt.finished:
		bt.t.Logf("drain: request already completed")
		return
	default:
	}
	if bt.holder != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := bt.holder.tx.Rollback(ctx); err != nil {
			bt.t.Logf("drain: roll the holder back: %v", err)
		}
		cancel()
	}
	if bt.waitFinished(15 * time.Second) {
		bt.t.Logf("drain: request completed via rollback")
		return
	}
	bt.cancel()
	if bt.waitFinished(15 * time.Second) {
		bt.t.Logf("drain: request completed via cancel")
		return
	}
	bt.t.Errorf("request still in flight after cancel; waiting for it")
	<-bt.finished
	bt.t.Logf("drain: request completed via cancel")
}

// awaitWaiter polls pg_stat_activity (autocommit, never through the holder) until a backend is waiting
// on the named store query's lock behind the holder. A Test that answers first never waited.
func awaitWaiter(t *testing.T, f providerFixture, holder *evidenceHolder, bt *bgTest, queryName string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-bt.finished:
			t.Fatalf("the Test never waited on %s: it answered %d %s while the holder was open", queryName, bt.rec.Code, bt.rec.Body.String())
		default:
		}
		var waiting int
		if err := f.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM pg_stat_activity
			 WHERE pid <> pg_backend_pid() AND wait_event_type = 'Lock'
			   AND query LIKE '%name: ' || $2::text || '%' AND $1 = ANY(pg_blocking_pids(pid))`,
			holder.pid, queryName).Scan(&waiting); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Test never waited on %s within 10s", queryName)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// providerEvidenceSnapshot reads the caller's result row for a provider by value: every column as one
// row_to_json text, and probed_at on its own for the newer-than comparison.
func providerEvidenceSnapshot(t *testing.T, f providerFixture, providerID string) (row string, probedAt time.Time) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(),
		`SELECT row_to_json(e)::text, e.probed_at FROM model_provider_key_test_results e WHERE e.provider_id = $1 AND e.user_id = $2`,
		providerID, f.user).Scan(&row, &probedAt); err != nil {
		t.Fatalf("read the result row: %v", err)
	}
	return row, probedAt
}

// requireLockRefused runs a NOWAIT lock statement on the pool and fails unless it is refused with exactly
// SQLSTATE 55P03: the lock it names is still held by someone else.
func requireLockRefused(t *testing.T, f providerFixture, sql, id, what string) {
	t.Helper()
	var one int
	err := f.pool.QueryRow(context.Background(), sql, id).Scan(&one)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Errorf("%s: %q = %v, want SQLSTATE 55P03 (the holder still holds the lock)", what, sql, err)
	}
}

// TestProviderTestEvidenceLockWaitLiveDB: the result step waits for a change that is still in flight, but
// only up to providerProbeEvidenceLockWait per lock. A lock held past the bound makes the Test answer 409
// with nothing stored and free its admission slot; a holder that ends within the bound is waited for and
// the tuple is re-checked.
func TestProviderTestEvidenceLockWaitLiveDB(t *testing.T) {
	ctx := context.Background()

	// (a), (b): a lock held past the bound.
	for _, c := range []struct {
		name, lockSQL, shareNoWaitSQL string
		definitionFree                bool // the timed-out Test must have released the definition lock it took first
	}{
		{
			"definition held past the bound",
			`SELECT 1 FROM model_providers WHERE id = $1 FOR NO KEY UPDATE`,
			`SELECT 1 FROM model_providers WHERE id = $1 FOR SHARE NOWAIT`,
			false,
		},
		{
			"key row held past the bound",
			`SELECT 1 FROM user_secrets WHERE provider_id = $1 FOR UPDATE`,
			`SELECT 1 FROM user_secrets WHERE provider_id = $1 FOR SHARE NOWAIT`,
			true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, gw, body := probeFixture(t)
			p := f.create(t, body)
			if rec := cookieReq(t, f.router, http.MethodPut, "/api/me/providers/"+p.ID+"/key", f.jwt, `{"key":"`+testProviderKey+`"}`); rec.Code != http.StatusOK {
				t.Fatalf("set key = %d %s", rec.Code, rec.Body.String())
			}
			setProviderEvidenceLockWait(t, 300*time.Millisecond)

			// One successful Test first, so a result row E0 exists to compare against.
			if rec := startTest(t, f, p, nil).wait(5*time.Second, "the first Test"); rec.Code != http.StatusOK {
				t.Fatalf("first test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			e0, e0At := providerEvidenceSnapshot(t, f, p.ID)
			gatewayBefore := len(gw.seenAuth())

			holder := openProviderHolder(t, f)
			holder.lock(t, c.lockSQL, p.ID)

			// The second request, on the same router, is admitted only if the first one freed its slot.
			for i, label := range []string{"the Test", "a second Test on the same router"} {
				rec := startTest(t, f, p, holder).wait(5*time.Second, label+" waited past the bound")
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), errBusyProviderProbeMessage) {
					t.Fatalf("%s = %d %s, want 409 %q (a 429 would mean the admission slot was never freed)", label, rec.Code, rec.Body.String(), errBusyProviderProbeMessage)
				}
				// A body-less Test sends the auth, tool and (issue #5112) built-in effort request.
				if n := len(gw.seenAuth()) - gatewayBefore; n != 3*(i+1) {
					t.Errorf("%s: %d new gateway requests in all, want %d", label, n, 3*(i+1))
				}
				if got, _ := providerEvidenceSnapshot(t, f, p.ID); got != e0 {
					t.Errorf("%s changed the result row:\n got %s\nwant %s", label, got, e0)
				}
				requireLockRefused(t, f, c.shareNoWaitSQL, p.ID, label+": after the 409")
				assertNoLingeringLockTimeout(t, f.pool, label+" answered 409")
				if i == 0 && c.definitionFree {
					var one int
					if err := f.pool.QueryRow(ctx, `SELECT 1 FROM model_providers WHERE id = $1 FOR UPDATE NOWAIT`, p.ID).Scan(&one); err != nil {
						t.Errorf("the timed-out Test still holds the definition lock: %v", err)
					}
				}
			}

			// Once the holder is gone the same Test records.
			if err := holder.tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			rec := startTest(t, f, p, nil).wait(15*time.Second, "the Test after the holder ended")
			if rec.Code != http.StatusOK {
				t.Fatalf("test after the holder ended = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if _, at := providerEvidenceSnapshot(t, f, p.ID); !at.After(e0At) {
				t.Errorf("probed_at %s is not newer than the first Test's %s", at, e0At)
			}
			// This is the call site that sees a session-level lock_timeout: it survives a commit. The 409
			// call sites above end in a rollback, and the setting does not show there when it was session-level.
			assertNoLingeringLockTimeout(t, f.pool, "the Test that recorded and committed")
		})
	}

	// (c): a holder that ends within the bound is waited for, then the tuple is re-checked. The holder
	// writes through the product store queries, under the per-user secret-mutation lock, as the edit and
	// key-enablement routes do. No prune: it would cascade-delete the result row the Test compares against.
	modelMapEdit := func(t *testing.T, f providerFixture, tx pgx.Tx, id uuid.UUID) {
		t.Helper()
		q := store.New(tx)
		if err := q.LockSecretMutation(ctx, f.user); err != nil {
			t.Fatalf("holder: lock secret mutation: %v", err)
		}
		next, err := q.BumpModelProviderRevision(ctx, store.BumpModelProviderRevisionParams{ID: id, OwnerUserID: f.user})
		if err != nil {
			t.Fatalf("holder: bump the revision: %v", err)
		}
		prev, err := q.GetModelProviderRevision(ctx, store.GetModelProviderRevisionParams{ProviderID: id, Revision: next - 1})
		if err != nil {
			t.Fatalf("holder: read the previous revision: %v", err)
		}
		if err := q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
			ProviderID: id, Revision: next, Protocol: prev.Protocol, BaseUrl: prev.BaseUrl, AuthStyle: prev.AuthStyle,
			ModelMap: []byte(`{"opus":{"model":"corp-opus"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"h-lockwait"}}`),
		}); err != nil {
			t.Fatalf("holder: insert the revision: %v", err)
		}
	}
	keyDisable := func(t *testing.T, f providerFixture, tx pgx.Tx, id uuid.UUID) {
		t.Helper()
		q := store.New(tx)
		if err := q.LockSecretMutation(ctx, f.user); err != nil {
			t.Fatalf("holder: lock secret mutation: %v", err)
		}
		if _, err := q.LockVisibleProviderForKeyMutation(ctx, store.LockVisibleProviderForKeyMutationParams{ID: id, UserID: f.user}); err != nil {
			t.Fatalf("holder: lock the definition: %v", err)
		}
		cur, err := q.GetProviderKeyForUpdate(ctx, store.GetProviderKeyForUpdateParams{UserID: f.user, ProviderID: pgtype.UUID{Bytes: id, Valid: true}})
		if err != nil {
			t.Fatalf("holder: lock the key: %v", err)
		}
		if _, err := q.SetSecretEnablement(ctx, store.SetSecretEnablementParams{ID: cur.ID, UserID: f.user, Enabled: false}); err != nil {
			t.Fatalf("holder: disable the key: %v", err)
		}
	}
	for _, c := range []struct {
		name      string
		write     func(t *testing.T, f providerFixture, tx pgx.Tx, id uuid.UUID)
		waitQuery string // the store query the Test waits in behind the holder
		commit    bool
	}{
		{"model-map edit, committed", modelMapEdit, "LockVisibleProviderForEvidence", true},
		{"model-map edit, rolled back", modelMapEdit, "LockVisibleProviderForEvidence", false},
		{"key disable, committed", keyDisable, "LockProviderKeyForEvidence", true},
		{"key disable, rolled back", keyDisable, "LockProviderKeyForEvidence", false},
	} {
		t.Run("holder ends within the bound: "+c.name, func(t *testing.T) {
			f, gw, body := probeFixture(t)
			p := f.create(t, body)
			if rec := cookieReq(t, f.router, http.MethodPut, "/api/me/providers/"+p.ID+"/key", f.jwt, `{"key":"`+testProviderKey+`"}`); rec.Code != http.StatusOK {
				t.Fatalf("set key = %d %s", rec.Code, rec.Body.String())
			}
			setProviderEvidenceLockWait(t, 10*time.Second)

			if rec := startTest(t, f, p, nil).wait(5*time.Second, "the first Test"); rec.Code != http.StatusOK {
				t.Fatalf("first test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			e0, e0At := providerEvidenceSnapshot(t, f, p.ID)
			gatewayBefore := len(gw.seenAuth())

			holder := openProviderHolder(t, f)
			c.write(t, f, holder.tx, uuid.MustParse(p.ID))

			bt := startTest(t, f, p, holder)
			awaitWaiter(t, f, holder, bt, c.waitQuery)
			if got, _ := providerEvidenceSnapshot(t, f, p.ID); got != e0 {
				t.Errorf("the waiting Test changed the result row:\n got %s\nwant %s", got, e0)
			}

			var endErr error
			if c.commit {
				endErr = holder.tx.Commit(ctx)
			} else {
				endErr = holder.tx.Rollback(ctx)
			}
			if endErr != nil {
				t.Fatal(endErr)
			}
			rec := bt.wait(15*time.Second, "the Test did not finish after the holder ended")

			wantCode := http.StatusOK
			if c.commit {
				wantCode = http.StatusConflict
			}
			if rec.Code != wantCode || (c.commit && !strings.Contains(rec.Body.String(), "edited or removed while it was being tested")) {
				t.Errorf("test = %d %s, want %d", rec.Code, rec.Body.String(), wantCode)
			}
			if n := len(gw.seenAuth()) - gatewayBefore; n != 3 {
				t.Errorf("new gateway requests = %d, want the probe's three (auth, tool, built-in effort)", n)
			}
			got, at := providerEvidenceSnapshot(t, f, p.ID)
			switch {
			case c.commit && got != e0:
				t.Errorf("a stale Test changed the result row:\n got %s\nwant %s", got, e0)
			case !c.commit && !at.After(e0At):
				t.Errorf("probed_at %s is not newer than the first Test's %s: nothing was stored", at, e0At)
			}
			assertNoLingeringLockTimeout(t, f.pool, "the Test that ended after "+c.name)
		})
	}
}
