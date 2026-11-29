package workersvc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_inherit_livedb_test.go is PRD #4540 M2 m4 against a real Postgres: the inherited creation
// of a successor of an organization-funded run (MR rework and task successors through createRunAtomic, chat
// continuation through continueChatBound). The binding is copied verbatim after the operator arm of
// inheritProviderBinding re-validates it: identity (stale), then the grant (not granted), then the
// destination. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. Every test name ends LiveDB.

// operatorSource creates a granted organization-bound issue run through the freeze.
func (f *opGrantFix) operatorSource(t *testing.T) store.Run {
	t.Helper()
	run, err := f.create(nil, nil)
	if err != nil {
		t.Fatalf("create the source run: %v", err)
	}
	src := mustRun(t, f.env, run.ID)
	f.wantOperatorBound(src)
	return src
}

// endedOperatorChat creates a granted organization-bound chat and ends it, so it can be continued.
func (f *opGrantFix) endedOperatorChat(t *testing.T) store.Run {
	t.Helper()
	chat, err := f.svc.CreateChatRun(f.env.ctx, f.userID, "organization chat")
	if err != nil {
		t.Fatalf("create the chat: %v", err)
	}
	f.env.exec(`UPDATE runs SET status = 'completed', finished_at = now() WHERE id = $1`, chat.ID)
	got := mustRun(t, f.env, chat.ID)
	f.wantOperatorBound(got)
	return got
}

func (f *opGrantFix) wantSuccessorOf(t *testing.T, src, got store.Run) {
	t.Helper()
	got = mustRun(t, f.env, got.ID)
	f.wantOperatorBound(got)
	if bindingOfRun(got) != bindingOfRun(src) {
		t.Fatalf("successor binding %+v != source %+v", bindingOfRun(got), bindingOfRun(src))
	}
}

func TestOperatorInheritIntactBindingCreatesSuccessorsLiveDB(t *testing.T) {
	fx := newOpGrantFix(t)
	fx.grant()
	src := fx.operatorSource(t)

	// The per-user-key originals miss an organization revision and its custody row: the twins are what find them.
	if _, err := fx.env.q.GetModelProviderRevisionForOwner(fx.env.ctx, store.GetModelProviderRevisionForOwnerParams{ProviderID: fx.op, Revision: 1, OwnerUserID: fx.userID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the per-user-key revision read of an organization revision = %v, want no rows", err)
	}
	if _, err := fx.env.q.GetProviderBindingKeyByID(fx.env.ctx, store.GetProviderBindingKeyByIDParams{ID: fx.custody, UserID: fx.userID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("the per-user key read of a custody id = %v, want no rows", err)
	}

	before := fx.runCount()
	// MR rework and task successors: createRunAtomic with the source run as the inheritance origin.
	rework, err := fx.successor(src, HarnessClaude)
	if err != nil {
		t.Fatalf("successor through createRunAtomic: %v", err)
	}
	fx.wantSuccessorOf(t, src, rework)

	// Chat continuation: continueChatBound.
	chat := fx.endedOperatorChat(t)
	cont, err := fx.svc.ContinueChat(fx.env.ctx, fx.userID, chat.ID)
	if err != nil {
		t.Fatalf("continue the organization chat: %v", err)
	}
	fx.wantSuccessorOf(t, chat, cont)
	if got := fx.runCount(); got != before+3 {
		t.Fatalf("runs = %d, want %d (successor, chat, continuation)", got, before+3)
	}
}

// TestOperatorInheritRefusalPrecedenceLiveDB: identity first (stale), then the grant (not granted), then the
// destination; each refusal inserts no successor.
func TestOperatorInheritRefusalPrecedenceLiveDB(t *testing.T) {
	blocked := func(fx *opGrantFix) { fx.svc.p.ProviderAllowedBaseURLs = []string{"https://other.example.com/x"} }
	rotate := func(fx *opGrantFix) {
		fx.env.exec(`UPDATE model_provider_operator_keys SET key_rev = key_rev + 1 WHERE provider_id = $1`, fx.op)
	}
	revoke := func(fx *opGrantFix) { fx.revokeNow(fx.t) }
	cases := []struct {
		name string
		do   []func(*opGrantFix)
		want error
	}{
		{"stale plus revoked", []func(*opGrantFix){rotate, revoke}, ErrProviderBindingStale},
		{"stale plus blocked destination", []func(*opGrantFix){rotate, blocked}, ErrProviderBindingStale},
		{"revoked plus blocked destination", []func(*opGrantFix){revoke, blocked}, ErrProviderNotGranted},
		{"revoked alone", []func(*opGrantFix){revoke}, ErrProviderNotGranted},
		{"blocked destination alone", []func(*opGrantFix){blocked}, ErrProviderDestinationNotAllowed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newOpGrantFix(t)
			fx.grant()
			src := fx.operatorSource(t)
			chat := fx.endedOperatorChat(t)
			for _, do := range c.do {
				do(fx)
			}
			before := fx.runCount()
			if _, err := fx.successor(src, HarnessClaude); !errors.Is(err, c.want) {
				t.Fatalf("successor err = %v, want %v", err, c.want)
			}
			if _, err := fx.svc.ContinueChat(fx.env.ctx, fx.userID, chat.ID); !errors.Is(err, c.want) {
				t.Fatalf("chat continuation err = %v, want %v", err, c.want)
			}
			if got := fx.runCount(); got != before {
				t.Fatalf("a refused successor left %d run(s)", got-before)
			}
		})
	}
}

// TestOperatorInheritReadsGrantOnFreshSnapshotUnderRepeatableReadLiveDB: PRD #4540 R9 row (c). With a
// repeatable-read database default, a named-grant DELETE revoke committed after the transaction's first
// statement and before the definition-row lock is still seen by the grant check, because both inheriting
// creations begin READ COMMITTED explicitly: chat continuation (continueChatBound) refuses not_granted and
// inserts no run; the createRunAtomic successor (MR rework, task) is checked as an outcome.
func TestOperatorInheritReadsGrantOnFreshSnapshotUnderRepeatableReadLiveDB(t *testing.T) {
	t.Run("chat continuation (continueChatBound)", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		chat := fx.endedOperatorChat(t)
		rrDefaultPool(t, fx, fx.svc)
		revoked := false
		fx.svc.inheritAfterSecretLockHook = func(_ context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		before := fx.runCount()
		_, err := fx.svc.ContinueChat(fx.env.ctx, fx.userID, chat.ID)
		if !revoked {
			t.Fatal("the revoke hook never ran: the inherit is not reached")
		}
		if !errors.Is(err, ErrProviderNotGranted) {
			t.Fatalf("continuation err = %v, want provider_not_granted", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused continuation inserted a run")
		}
	})

	t.Run("successor (createRunAtomic): outcome", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		src := fx.operatorSource(t)
		rrDefaultPool(t, fx, fx.svc)
		revoked := false
		fx.svc.inheritAfterSecretLockHook = func(_ context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		before := fx.runCount()
		_, err := fx.successor(src, HarnessClaude)
		if !revoked {
			t.Fatal("the revoke hook never ran: the inherit is not reached")
		}
		if !errors.Is(err, ErrProviderNotGranted) {
			t.Fatalf("successor err = %v, want provider_not_granted", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused successor inserted a run")
		}
	})
}

// TestOperatorInheritHoldsTheDefinitionRowThroughTheInsertLiveDB: the inherit takes the definition row FOR
// SHARE and holds it through the successor insert, so a named-grant revoke (which locks the row FOR NO KEY
// UPDATE) waits until the successor commits; in the other order the inherit waits for the revoke and then
// refuses.
func TestOperatorInheritHoldsTheDefinitionRowThroughTheInsertLiveDB(t *testing.T) {
	wait := func(t *testing.T, ch <-chan error, what string) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
			return nil
		}
	}

	t.Run("inherit first: the revoke waits for the successor's commit", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		src := fx.operatorSource(t)
		reached, release := make(chan struct{}), make(chan struct{})
		fx.svc.createBeforeCommitHook = func(store.Run) {
			close(reached)
			<-release
		}
		before := fx.runCount()
		done := make(chan error, 1)
		var got store.Run
		go func() {
			var err error
			got, err = fx.successor(src, HarnessClaude)
			done <- err
		}()
		select {
		case <-reached:
		case err := <-done:
			t.Fatalf("the successor finished before its commit: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("the successor never reached its commit")
		}
		revoked := make(chan error, 1)
		go func() { revoked <- fx.revokeErr() }()
		waitOpBlocked(t, fx.env, "LockSharedModelProviderForEdit")
		select {
		case err := <-revoked:
			t.Fatalf("the revoke finished while the successor still held the definition row: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		close(release)
		if err := wait(t, done, "the successor"); err != nil {
			t.Fatalf("the successor err = %v, want it committed before the revoke", err)
		}
		if err := wait(t, revoked, "the revoke"); err != nil {
			t.Fatalf("the revoke err = %v", err)
		}
		fx.wantSuccessorOf(t, src, got)
		if fx.runCount() != before+1 {
			t.Fatalf("runs = %d, want %d", fx.runCount(), before+1)
		}
		var grants int
		if err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT count(*) FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, fx.op, fx.userID).Scan(&grants); err != nil || grants != 0 {
			t.Fatalf("grants after the revoke = %d (err %v), want 0", grants, err)
		}
	})

	t.Run("revoke first: the inherit waits, then refuses", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		src := fx.operatorSource(t)
		finish := fx.revokeTx(t)
		before := fx.runCount()
		done := make(chan error, 1)
		go func() {
			_, err := fx.successor(src, HarnessClaude)
			done <- err
		}()
		waitOpBlocked(t, fx.env, "LockOperatorBindingDefinitionForInherit")
		select {
		case err := <-done:
			t.Fatalf("the successor finished while the revoke held the definition row: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		finish()
		if err := wait(t, done, "the successor"); !errors.Is(err, ErrProviderNotGranted) {
			t.Fatalf("the successor err = %v, want provider_not_granted", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused successor inserted a run")
		}
	})
}

// TestOperatorServerEnqueuedTaskReviewOfARevokedRunLogsAndCreatesNoRunLiveDB: a server-enqueued successor
// (the task review of a completed --review task, created by maybeEnqueueTaskReview through
// CreateTaskReviewRun and createRunAtomic) of an organization-bound run whose owner was revoked logs the
// refusal and creates no run; the granted twin is the positive control. The fire-once hook does not retry.
func TestOperatorServerEnqueuedTaskReviewOfARevokedRunLogsAndCreatesNoRunLiveDB(t *testing.T) {
	fx := newOpGrantFix(t)
	fx.grant()
	bind := func(id uuid.UUID) store.Run {
		fx.env.exec(`UPDATE runs SET model_provider_id = $2, model_provider_revision = 1, model_provider_key_mode = 'operator_key',
		    model_provider_key_secret_id = $3, model_provider_key_rev = $4 WHERE id = $1`, id, fx.op, fx.custody, fx.keyRevOp)
		return mustRun(t, fx.env, id)
	}
	seed := func() store.Run {
		return bind(seedTaskRun(t, fx.env, fx.userID, fx.repoID, "uzi/task/"+uuid.NewString(), string(HarnessClaude), "completed", true, false))
	}

	granted := seed()
	fx.svc.maybeEnqueueTaskReview(fx.env.ctx, granted)
	if n := countTaskRunsForReviewTarget(t, fx.env, granted.ID); n != 1 {
		t.Fatalf("review runs of a granted target = %d, want 1", n)
	}
	reviewID, _ := firstTaskRunForReviewTarget(t, fx.env, granted.ID)
	if r := mustRun(t, fx.env, reviewID); bindingOfRun(r) != bindingOfRun(granted) {
		t.Fatalf("review binding %+v != target %+v", bindingOfRun(r), bindingOfRun(granted))
	}

	fx.revokeNow(t)
	revoked := seed()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	before := fx.runCount()
	fx.svc.maybeEnqueueTaskReview(fx.env.ctx, revoked)
	slog.SetDefault(prev)
	if n := countTaskRunsForReviewTarget(t, fx.env, revoked.ID); n != 0 {
		t.Fatalf("review runs of a revoked target = %d, want 0", n)
	}
	if fx.runCount() != before {
		t.Fatal("the refused review left a run")
	}
	if !strings.Contains(logs.String(), "no longer granted") || !strings.Contains(logs.String(), revoked.ID.String()) {
		t.Fatalf("the refusal was not logged against the target: %q", logs.String())
	}
}
