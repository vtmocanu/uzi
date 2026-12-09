package workersvc

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_provider_freeze_livedb_test.go is PRD #5028 M2 against a real Postgres: the Codex twins of the
// organization-funded freeze fence tests (operator_provider_freeze_grant_livedb_test.go). The freeze lock reads
// by the selection's identity for both engines, so a revoke that commits first still lets the freeze take the
// definition row and then refuse it as not_granted (M1 refused every Codex organization selection as
// provider_missing), and a revoke in flight is waited for in either order. Covered: the task create and the
// judge freeze, in both orders, and the grant re-read on a fresh READ COMMITTED snapshot under a
// repeatable-read database default. Codex chat is not a provider lane, so there is no chat twin. Skipped unless
// UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// codexOpGrantFix is opGrantFix with a Codex organization-funded definition selected as the Codex source. The
// embedded fixture's grant, revoke and count helpers are engine-blind and are reused as they are.
type codexOpGrantFix struct{ *opGrantFix }

func newCodexOpGrantFix(t *testing.T) *codexOpGrantFix {
	t.Helper()
	fx := newProvFix(t)
	f := &opGrantFix{provFix: fx, op: seedCodexOperatorDefinition(t, fx.env)}
	if err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT id, key_rev FROM model_provider_operator_keys WHERE provider_id = $1`, f.op).Scan(&f.custody, &f.keyRevOp); err != nil {
		t.Fatalf("read the custody row: %v", err)
	}
	selectCodexSource(t, fx.env, fx.userID, f.op)
	vendor := fx.env.seedStaticAPIKey(t, fx.userID, "native-control-"+fx.userID.String(), "inert-native-control")
	fx.env.exec(`UPDATE user_secrets SET is_default=true WHERE id=$1`, vendor)
	return &codexOpGrantFix{f}
}

// holdRevoke is revokeTx whose finish is safe to call twice and also runs at cleanup: a wait that fails the test
// must not leave the revoker's transaction holding the definition row lock, because the fixture's cleanup deletes
// that definition and would block behind it (the test would hang instead of reporting its failure).
func (f *codexOpGrantFix) holdRevoke(t *testing.T) (finish func()) {
	t.Helper()
	inner := f.revokeTx(t)
	var once sync.Once
	finish = func() { once.Do(inner) }
	t.Cleanup(finish)
	return finish
}

// holdAllUsersOff is an admin's all-users switch-off in flight: the definition row is taken FOR NO KEY UPDATE
// (LockSharedModelProviderForEdit) and then UPDATEd (SetOperatorAllUsers false), the transaction held
// uncommitted, so unlike the named-grant revoke of holdRevoke the writer changes the definition row itself.
// finish commits it; it is safe to call twice and also runs at cleanup, for the reason holdRevoke gives.
func (f *codexOpGrantFix) holdAllUsersOff(t *testing.T) (finish func()) {
	t.Helper()
	tx, err := f.env.pool.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := store.New(tx)
	if _, err := q.LockSharedModelProviderForEdit(f.env.ctx, f.op); err != nil {
		_ = tx.Rollback(f.env.ctx)
		t.Fatalf("lock the definition for edit: %v", err)
	}
	if n, err := q.SetOperatorAllUsers(f.env.ctx, store.SetOperatorAllUsersParams{ID: f.op, Enabled: false}); err != nil || n != 1 {
		_ = tx.Rollback(f.env.ctx)
		t.Fatalf("switch all-users off: n=%d err=%v", n, err)
	}
	var once sync.Once
	finish = func() {
		once.Do(func() {
			defer func() { _ = tx.Rollback(f.env.ctx) }()
			if err := tx.Commit(f.env.ctx); err != nil {
				t.Errorf("commit the all-users switch-off: %v", err)
			}
		})
	}
	t.Cleanup(finish)
	return finish
}

func (f *codexOpGrantFix) createTask(label string) (store.Run, error) {
	return f.svc.CreateTaskRun(f.env.ctx, f.userID, f.repoID, label, "main", false, false, false, false, nil)
}

// wantCodexBound asserts the five binding columns of an organization-funded Codex run and no vendor credential.
func (f *codexOpGrantFix) wantCodexBound(run store.Run) {
	f.t.Helper()
	if !run.ModelProviderID.Valid || uuid.UUID(run.ModelProviderID.Bytes) != f.op ||
		!run.ModelProviderRevision.Valid || run.ModelProviderRevision.Int32 != 1 ||
		!run.ModelProviderKeyMode.Valid || run.ModelProviderKeyMode.String != providerKeyModeOperator ||
		!run.ModelProviderKeySecretID.Valid || uuid.UUID(run.ModelProviderKeySecretID.Bytes) != f.custody ||
		!run.ModelProviderKeyRev.Valid || run.ModelProviderKeyRev.Int64 != f.keyRevOp {
		f.t.Fatalf("binding = %+v, want operator_key provider %s rev 1 custody %s key_rev %d", bindingOfRun(run), f.op, f.custody, f.keyRevOp)
	}
	if run.Harness != harnessCodex || run.AnthropicSecretID.Valid || run.CodexSecretID.Valid || run.CredentialOverrideSecretID.Valid {
		f.t.Fatalf("an operator-bound Codex run must be codex with no vendor credential: harness=%q", run.Harness)
	}
}

// judgeSvc is a judge-enqueue service whose statements are traced, optionally on a repeatable-read default.
func (f *codexOpGrantFix) judgeSvc(t *testing.T, repeatableRead bool) (*Service, *queryTrace) {
	t.Helper()
	svc := judgeEnqueueSvc(f.env, f.userID)
	svc.p.ProviderAllowedBaseURLs = f.svc.p.ProviderAllowedBaseURLs
	return svc, traceService(t, f.env, svc, repeatableRead, nil)
}

// wantFreezeTookTheRowThenRefused asserts the traced freeze locked the selected row (SELECT 1) exactly once,
// whatever the grant said, and then re-read the source: the refusal is the re-read's, never a missing row.
func wantFreezeTookTheRowThenRefused(t *testing.T, trace *queryTrace) {
	t.Helper()
	lock := trace.named("-- name: LockSelectedProviderForFreeze :one")
	if len(lock) != 1 || lock[0].tag != "SELECT 1" {
		t.Fatalf("LockSelectedProviderForFreeze trace = %+v, want exactly one statement that ended SELECT 1", lock)
	}
	if reads := trace.named("-- name: GetUserProviderSource :one"); len(reads) < 2 {
		t.Fatalf("GetUserProviderSource ran %d times, want the pre-lock read and the in-lock re-read", len(reads))
	}
}

// TestCodexOperatorFreezeFenceBothOrdersLiveDB: a revoke (FOR NO KEY UPDATE on the definition row) concurrent
// with a Codex freeze either commits first, and the freeze refuses not_granted having taken the row, or waits
// until the run insert commits; the same for the judge freeze. A revoke that committed before the freeze began
// is the same refusal, not a missing definition.
func TestCodexOperatorFreezeFenceBothOrdersLiveDB(t *testing.T) {
	t.Run("task: revoke holds the definition lock, the freeze waits, then refuses", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		// Under a repeatable-read default: the grant re-read after the wait must see the committed revoke.
		trace := traceService(t, fx.env, fx.svc, true, nil)
		before := fx.runCount()
		finish := fx.holdRevoke(t) // the definition row is locked FOR NO KEY UPDATE, the grant still exists
		done := make(chan error, 1)
		go func() {
			_, err := fx.createTask("task behind a revoke")
			done <- err
		}()
		waitOpBlocked(t, fx.env, "LockSelectedProviderForFreeze")
		select {
		case err := <-done:
			t.Fatalf("the freeze finished (%v) while the revoke held the definition lock", err)
		default:
		}
		finish()
		select {
		case err := <-done:
			if !isUnusable(err, SourceUnusableNotGranted) {
				t.Fatalf("the freeze that waited for the revoke err = %v, want not_granted", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the freeze never finished after the revoke committed")
		}
		if fx.runCount() != before {
			t.Fatal("the refused freeze inserted a run")
		}
		wantFreezeTookTheRowThenRefused(t, trace)
	})

	// The revoke here UPDATEs the definition row (the all-users switch), where the named-grant revokes above
	// only lock it and delete a grant row. The owner is admitted through all-users alone, so the switch-off is
	// the whole of the authority, and the freeze's lock (which reads the selection by identity, no grant term)
	// must wait for that row write and still end SELECT 1, never as a missing definition.
	t.Run("task: an all-users switch-off that UPDATEs the definition row holds the lock, the freeze waits, then refuses", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.env.exec(`UPDATE model_providers SET operator_all_users = true WHERE id = $1`, fx.op)
		if fx.grantCount() != 0 {
			t.Fatal("the owner holds a named grant: the authority is not all-users alone")
		}
		control, err := fx.createTask("control task through all-users")
		if err != nil {
			t.Fatalf("control: the freeze of an all-users recipient: %v", err)
		}
		fx.wantCodexBound(mustRun(t, fx.env, control.ID))
		// Under a repeatable-read default: the re-read after the wait must see the committed switch-off. Only
		// the refused freeze is traced.
		trace := traceService(t, fx.env, fx.svc, true, nil)
		before := fx.runCount()
		finish := fx.holdAllUsersOff(t) // the row is updated, the switch-off is not committed yet
		done := make(chan error, 1)
		go func() {
			_, err := fx.createTask("task behind an all-users switch-off")
			done <- err
		}()
		waitOpBlocked(t, fx.env, "LockSelectedProviderForFreeze")
		select {
		case err := <-done:
			t.Fatalf("the freeze finished (%v) while the switch-off held the definition row", err)
		default:
		}
		finish()
		select {
		case err := <-done:
			if !isUnusable(err, SourceUnusableNotGranted) {
				t.Fatalf("the freeze that waited for the switch-off err = %v, want not_granted", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the freeze never finished after the switch-off committed")
		}
		if fx.runCount() != before {
			t.Fatal("the refused freeze inserted a run")
		}
		// The refused freeze took the row (SELECT 1) and the refusal is the in-lock re-read's.
		wantFreezeTookTheRowThenRefused(t, trace)
	})

	t.Run("task: a revoke that committed before the lock still lets the freeze take the row, then refuses", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		trace := traceService(t, fx.env, fx.svc, true, nil)
		// The revoke commits after the freeze's pre-lock read and before its lock statement, so the lock cannot
		// have seen the grant either way: it reads the selection by identity and takes the row.
		revoked := false
		fx.svc.freezeAfterReadHook = func(context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		before := fx.runCount()
		_, err := fx.createTask("task after a revoke")
		if !revoked {
			t.Fatal("the revoke hook never ran: the freeze is not reached")
		}
		if !isUnusable(err, SourceUnusableNotGranted) {
			t.Fatalf("create after the revoke err = %v, want not_granted (and never provider_missing)", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused freeze inserted a run")
		}
		wantFreezeTookTheRowThenRefused(t, trace)
	})

	t.Run("task: a revoke committed before the creation began is not_granted too, never provider_missing", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		fx.revokeNow(t)
		before := fx.runCount()
		_, err := fx.createTask("task after a completed revoke")
		if !isUnusable(err, SourceUnusableNotGranted) {
			t.Fatalf("create after the revoke err = %v, want not_granted (and never provider_missing)", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused creation inserted a run")
		}
	})

	t.Run("task: the freeze commits first, the revoke waits for the run insert", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		var wg sync.WaitGroup
		var revokeErr error
		fx.svc.createBeforeCommitHook = func(store.Run) {
			// The run is inserted and the freeze still holds the definition row FOR SHARE: a revoke must wait.
			wg.Add(1)
			go func() {
				defer wg.Done()
				revokeErr = fx.revokeErr()
			}()
			waitOpBlocked(t, fx.env, "LockSharedModelProviderForEdit")
			if fx.grantCount() != 1 {
				t.Error("the revoke committed while the freeze held the definition lock")
			}
		}
		run, err := fx.createTask("task before a revoke")
		fx.svc.createBeforeCommitHook = nil
		if err != nil {
			t.Fatalf("the freeze that committed before the revoke: %v", err)
		}
		wg.Wait()
		if revokeErr != nil {
			t.Fatalf("the revoke that waited for the freeze: %v", revokeErr)
		}
		fx.wantCodexBound(mustRun(t, fx.env, run.ID))
		if fx.grantCount() != 0 {
			t.Fatal("the revoke did not commit after the freeze")
		}
	})

	t.Run("judge: revoke holds the definition lock, the freeze waits, then skips as unusable", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		judge, trace := fx.judgeSvc(t, true)
		target := seedJudgeTarget(t, fx.env, fx.userID, fx.repoID, harnessCodex, 9811)
		finish := fx.holdRevoke(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			judge.maybeEnqueueJudge(fx.env.ctx, target)
		}()
		waitOpBlocked(t, fx.env, "LockSelectedProviderForFreeze")
		select {
		case <-done:
			t.Fatal("the judge freeze finished while the revoke held the definition lock")
		default:
		}
		finish()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("the judge freeze never finished after the revoke committed")
		}
		noJudgeAnywhere(t, fx.env, target.ID, "the owner was revoked while the judge froze")
		wantSkip(t, fx.env, target.ID, harnessCodex, JudgeSkipProviderSourceUnusable)
		wantFreezeTookTheRowThenRefused(t, trace)
	})

	t.Run("judge: the judge freeze commits first, the revoke waits for the judge insert", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		judge, _ := fx.judgeSvc(t, false)
		target := seedJudgeTarget(t, fx.env, fx.userID, fx.repoID, harnessCodex, 9812)
		var wg sync.WaitGroup
		var revokeErr error
		hooked := false
		judge.createBeforeCommitHook = func(store.Run) {
			hooked = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				revokeErr = fx.revokeErr()
			}()
			waitOpBlocked(t, fx.env, "LockSharedModelProviderForEdit")
			if fx.grantCount() != 1 {
				t.Error("the revoke committed while the judge freeze held the definition lock")
			}
		}
		judge.maybeEnqueueJudge(fx.env.ctx, target)
		judge.createBeforeCommitHook = nil
		wg.Wait()
		if !hooked {
			t.Fatal("the judge was never created: the pre-commit hook did not run")
		}
		if revokeErr != nil {
			t.Fatalf("the revoke that waited for the judge freeze: %v", revokeErr)
		}
		jid, harness, ok := judgeForTarget(t, fx.env, target.ID)
		if !ok || harness != harnessCodex {
			t.Fatalf("judge for the target = (%v, %q, %t), want a Codex judge", jid, harness, ok)
		}
		fx.wantCodexBound(mustRun(t, fx.env, jid))
		if fx.grantCount() != 0 {
			t.Fatal("the revoke did not commit after the judge freeze")
		}
	})
}

// TestCodexOperatorFreezeReadsGrantOnFreshSnapshotUnderRepeatableReadLiveDB: with a repeatable-read database
// default, a named-grant DELETE revoke (it locks the definition row without updating it) committed after the
// transaction's first read and before its grant check is still seen by the Codex freeze: the task creation
// (createRunAtomic through the ungated task handoff) and the judge freeze both refuse not_granted and insert
// no run. A granted control with no revoke freezes the organization binding.
func TestCodexOperatorFreezeReadsGrantOnFreshSnapshotUnderRepeatableReadLiveDB(t *testing.T) {
	t.Run("task create (createRunAtomic through the ungated task handoff)", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		trace := traceService(t, fx.env, fx.svc, true, nil)
		// The initial task handoff continues no issue, so it has no consumer gate repo.
		if origin := taskConsumerGateOrigin(false, fx.repoID); origin.ConsumerGateRepo.Valid {
			t.Fatalf("the task handoff origin carries a gate repo %v: the path is not ungated", origin.ConsumerGateRepo)
		}
		control, err := fx.createTask("control task")
		if err != nil {
			t.Fatalf("granted control create under repeatable read: %v", err)
		}
		fx.wantCodexBound(mustRun(t, fx.env, control.ID))

		revoked := false
		fx.svc.freezeAfterReadHook = func(context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		before := fx.runCount()
		_, err = fx.createTask("task racing a revoke")
		if !revoked {
			t.Fatal("the revoke hook never ran: the freeze is not reached")
		}
		if !isUnusable(err, SourceUnusableNotGranted) {
			t.Fatalf("task create err = %v, want provider_source_unusable (not_granted)", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused task inserted a run")
		}
		// Both freezes took the selected row, the racing one after the revoke committed.
		lock := trace.named("-- name: LockSelectedProviderForFreeze :one")
		if len(lock) != 2 || lock[0].tag != "SELECT 1" || lock[1].tag != "SELECT 1" {
			t.Fatalf("LockSelectedProviderForFreeze trace = %+v, want two statements that each ended SELECT 1", lock)
		}
	})

	t.Run("judge freeze", func(t *testing.T) {
		fx := newCodexOpGrantFix(t)
		fx.grant()
		judge, _ := fx.judgeSvc(t, true)
		granted := seedJudgeTarget(t, fx.env, fx.userID, fx.repoID, harnessCodex, 9821)
		judge.maybeEnqueueJudge(fx.env.ctx, granted)
		jid, harness, ok := judgeForTarget(t, fx.env, granted.ID)
		if !ok || harness != harnessCodex {
			t.Fatalf("a granted owner must get an operator-bound Codex judge: (%v, %q, %t)", jid, harness, ok)
		}
		fx.wantCodexBound(mustRun(t, fx.env, jid))

		revoked := false
		judge.freezeAfterReadHook = func(context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		target := seedJudgeTarget(t, fx.env, fx.userID, fx.repoID, harnessCodex, 9822)
		judge.maybeEnqueueJudge(fx.env.ctx, target)
		if !revoked {
			t.Fatal("the revoke hook never ran: the judge freeze is not reached")
		}
		noJudgeAnywhere(t, fx.env, target.ID, "the owner was revoked while the judge froze")
		wantSkip(t, fx.env, target.ID, harnessCodex, JudgeSkipProviderSourceUnusable)
	})
}

// TestCodexOperatorInheritAndHoldRefusalLiveDB: a successor of a Codex organization-funded run (createRunAtomic
// with the source run as the inheritance origin) copies the binding verbatim after the organization arm
// re-validated it, and refuses in the Claude order: identity (stale), then the grant (not granted), then the
// destination; the promoter's operator arm decides the same three facts for the same run, with no successor
// inserted by a refusal.
func TestCodexOperatorInheritAndHoldRefusalLiveDB(t *testing.T) {
	source := func(t *testing.T) (*codexOpGrantFix, store.Run) {
		t.Helper()
		fx := newCodexOpGrantFix(t)
		fx.grant()
		created, err := fx.createTask("codex organization source")
		if err != nil {
			t.Fatalf("create the source run: %v", err)
		}
		src := mustRun(t, fx.env, created.ID)
		fx.wantCodexBound(src)
		return fx, src
	}
	holdRefusal := func(t *testing.T, fx *codexOpGrantFix, src store.Run) string {
		t.Helper()
		reason, err := fx.svc.providerHoldRefusal(fx.env.ctx, store.New(fx.env.pool), src)
		if err != nil {
			t.Fatalf("providerHoldRefusal: %v", err)
		}
		return reason
	}

	t.Run("an intact binding creates a successor with the same binding", func(t *testing.T) {
		fx, src := source(t)
		if reason := holdRefusal(t, fx, src); reason != "" {
			t.Fatalf("providerHoldRefusal on an intact binding = %q, want the promotion", reason)
		}
		got, err := fx.successor(src, HarnessCodex)
		if err != nil {
			t.Fatalf("successor through createRunAtomic: %v", err)
		}
		successor := mustRun(t, fx.env, got.ID)
		fx.wantCodexBound(successor)
		if bindingOfRun(successor) != bindingOfRun(src) {
			t.Fatalf("successor binding %+v != source %+v", bindingOfRun(successor), bindingOfRun(src))
		}
	})

	rotate := func(fx *codexOpGrantFix) {
		fx.env.exec(`UPDATE model_provider_operator_keys SET key_rev = key_rev + 1 WHERE provider_id = $1`, fx.op)
	}
	blocked := func(fx *codexOpGrantFix) { fx.svc.p.ProviderAllowedBaseURLs = []string{"https://other.example.com/x"} }
	revoke := func(fx *codexOpGrantFix) { fx.revokeNow(fx.t) }
	for _, c := range []struct {
		name string
		do   []func(*codexOpGrantFix)
		err  error
		hold string
	}{
		{"stale plus revoked", []func(*codexOpGrantFix){rotate, revoke}, ErrProviderBindingStale, holdProviderBindingStale},
		{"stale plus blocked destination", []func(*codexOpGrantFix){rotate, blocked}, ErrProviderBindingStale, holdProviderBindingStale},
		{"revoked plus blocked destination", []func(*codexOpGrantFix){revoke, blocked}, ErrProviderNotGranted, holdProviderNotGranted},
		{"revoked alone", []func(*codexOpGrantFix){revoke}, ErrProviderNotGranted, holdProviderNotGranted},
		{"blocked destination alone", []func(*codexOpGrantFix){blocked}, ErrProviderDestinationNotAllowed, holdProviderDestinationNotAllowed},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx, src := source(t)
			for _, do := range c.do {
				do(fx)
			}
			before := fx.runCount()
			if _, err := fx.successor(src, HarnessCodex); !errors.Is(err, c.err) {
				t.Fatalf("successor err = %v, want %v", err, c.err)
			}
			if fx.runCount() != before {
				t.Fatal("the refused successor inserted a run")
			}
			if reason := holdRefusal(t, fx, src); reason != c.hold {
				t.Fatalf("providerHoldRefusal = %q, want %q", reason, c.hold)
			}
		})
	}
}
