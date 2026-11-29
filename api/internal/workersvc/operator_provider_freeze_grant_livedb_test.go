package workersvc

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_provider_freeze_grant_livedb_test.go is PRD #4540 M2 m3a against a real Postgres: a granted
// recipient's run and chat freeze the organization binding (mode operator_key, the custody row id and its
// key_rev), an ungranted or revoked selection is refused as not_granted with no run row, the freeze lock
// fences a concurrent revoke in both orders, and the freeze reads the grant on a READ COMMITTED snapshot
// even under a repeatable-read database default. Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres; run via ./e2e/run-store-it.sh.

// opGrantFix is a provider fixture whose selected source is an organization-funded definition.
type opGrantFix struct {
	*provFix
	op       uuid.UUID
	custody  uuid.UUID
	keyRevOp int64
}

func newOpGrantFix(t *testing.T) *opGrantFix {
	t.Helper()
	fx := newProvFix(t)
	op := seedOperatorDefinition(t, fx.env)
	f := &opGrantFix{provFix: fx, op: op}
	if err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT id, key_rev FROM model_provider_operator_keys WHERE provider_id = $1`, op).Scan(&f.custody, &f.keyRevOp); err != nil {
		t.Fatalf("read the custody row: %v", err)
	}
	// Selected by direct SQL: the select route is exercised elsewhere (handler tests); this unit is the freeze.
	fx.env.exec(`UPDATE users SET claude_provider_id = $2, claude_provider_scope_id = '`+sharedScopeID+`' WHERE id = $1`, fx.userID, op)
	return f
}

func (f *opGrantFix) grant() {
	f.t.Helper()
	f.env.exec(`INSERT INTO model_provider_grants (provider_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, f.op, f.userID)
}

// revokeTx is the admin revoke's lock order: the definition row FOR NO KEY UPDATE first, then the grant
// delete. begin returns once the lock is held; finish deletes the grant and commits.
func (f *opGrantFix) revokeTx(t *testing.T) (finish func()) {
	t.Helper()
	tx, err := f.env.pool.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(tx).LockSharedModelProviderForEdit(f.env.ctx, f.op); err != nil {
		_ = tx.Rollback(f.env.ctx)
		t.Fatalf("lock the definition for edit: %v", err)
	}
	return func() {
		defer func() { _ = tx.Rollback(f.env.ctx) }()
		if _, err := store.New(tx).DeleteModelProviderGrant(f.env.ctx, store.DeleteModelProviderGrantParams{ProviderID: f.op, UserID: f.userID}); err != nil {
			t.Errorf("delete the grant: %v", err)
			return
		}
		if err := tx.Commit(f.env.ctx); err != nil {
			t.Errorf("commit the revoke: %v", err)
		}
	}
}

// revokeNow commits a complete named-grant revoke (definition lock, grant delete) on its own connection.
func (f *opGrantFix) revokeNow(t *testing.T) { t.Helper(); f.revokeTx(t)() }

// revokeErr is revokeNow for a non-test goroutine: it reports failure as an error instead of calling
// t.Fatal, which must only run on the test goroutine.
func (f *opGrantFix) revokeErr() error {
	ctx := f.env.ctx
	tx, err := f.env.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := store.New(tx).LockSharedModelProviderForEdit(ctx, f.op); err != nil {
		return fmt.Errorf("lock the definition for edit: %w", err)
	}
	if _, err := store.New(tx).DeleteModelProviderGrant(ctx, store.DeleteModelProviderGrantParams{ProviderID: f.op, UserID: f.userID}); err != nil {
		return fmt.Errorf("delete the grant: %w", err)
	}
	return tx.Commit(ctx)
}

func (f *opGrantFix) grantCount() int {
	f.t.Helper()
	var n int
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM model_provider_grants WHERE provider_id = $1 AND user_id = $2`, f.op, f.userID).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// wantOperatorBound asserts the five binding columns of an organization-funded run: the mode, the
// definition and revision, the custody row id (a tagged identity) and its key_rev, and no vendor credential.
func (f *opGrantFix) wantOperatorBound(run store.Run) {
	f.t.Helper()
	if !run.ModelProviderID.Valid || uuid.UUID(run.ModelProviderID.Bytes) != f.op ||
		!run.ModelProviderRevision.Valid || run.ModelProviderRevision.Int32 != 1 ||
		!run.ModelProviderKeyMode.Valid || run.ModelProviderKeyMode.String != "operator_key" ||
		!run.ModelProviderKeySecretID.Valid || uuid.UUID(run.ModelProviderKeySecretID.Bytes) != f.custody ||
		!run.ModelProviderKeyRev.Valid || run.ModelProviderKeyRev.Int64 != f.keyRevOp {
		f.t.Fatalf("binding = %+v, want operator_key provider %s rev 1 custody %s key_rev %d", bindingOfRun(run), f.op, f.custody, f.keyRevOp)
	}
	if run.Harness != "claude" || run.AnthropicSecretID.Valid || run.CodexSecretID.Valid || run.CredentialOverrideSecretID.Valid {
		f.t.Fatalf("an operator-bound run must be claude with no vendor credential: harness=%q", run.Harness)
	}
}

// waitBlocked waits until a backend other than the caller is blocked on a heavyweight lock inside a
// statement whose text contains needle.
func waitOpBlocked(t *testing.T, env codexTestEnv, needle string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var n int
		if err := env.pool.QueryRow(env.ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'
			AND query LIKE '%' || $1::text || '%'`, needle).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backend blocked on %q", needle)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestOperatorGrantedRecipientFreezesOperatorBindingLiveDB: a granted recipient's issue run and chat freeze
// mode operator_key with the custody identity; an ungranted selection is refused as not_granted (wrapping
// ErrProviderSourceUnusable) and inserts no run; a re-grant makes it usable again.
func TestOperatorGrantedRecipientFreezesOperatorBindingLiveDB(t *testing.T) {
	fx := newOpGrantFix(t)

	before := fx.runCount()
	if _, err := fx.create(nil, nil); !isUnusable(err, SourceUnusableNotGranted) {
		t.Fatalf("an ungranted run create err = %v, want provider_source_unusable (not_granted)", err)
	}
	if _, err := fx.svc.CreateChatRun(fx.env.ctx, fx.userID, "ungranted chat"); !isUnusable(err, SourceUnusableNotGranted) {
		t.Fatalf("an ungranted chat create err = %v, want provider_source_unusable (not_granted)", err)
	}
	if fx.runCount() != before {
		t.Fatal("a refused create inserted a run")
	}

	fx.grant()
	run, err := fx.create(nil, nil)
	if err != nil {
		t.Fatalf("granted run create: %v", err)
	}
	fx.wantOperatorBound(mustRun(t, fx.env, run.ID))
	chat, err := fx.svc.CreateChatRun(fx.env.ctx, fx.userID, "granted chat")
	if err != nil {
		t.Fatalf("granted chat create: %v", err)
	}
	fx.wantOperatorBound(mustRun(t, fx.env, chat.ID))
	task, err := fx.svc.CreateTaskRun(fx.env.ctx, fx.userID, fx.repoID, "granted task", "main", false, false, false, false, nil)
	if err != nil {
		t.Fatalf("granted task create: %v", err)
	}
	fx.wantOperatorBound(mustRun(t, fx.env, task.ID))

	// frozenProviderKeyID is the per-user-key reader: it never accepts an operator-bound run (the claim
	// dispatches on the frozen mode first and reads the organization key from custody, never user_secrets).
	if _, ok := frozenProviderKeyID(mustRun(t, fx.env, run.ID)); ok {
		t.Fatal("frozenProviderKeyID accepted an operator-bound run: the claim would open the wrong table")
	}
}

// TestOperatorRevokedBeforePreviewUsableFreezeRefusesLiveDB: the preview read usable, the grant is revoked,
// and the create refuses at the freeze (or the resolution) as not_granted with no run row.
func TestOperatorRevokedBeforePreviewUsableFreezeRefusesLiveDB(t *testing.T) {
	fx := newOpGrantFix(t)
	fx.grant()
	res, err := fx.svc.resolveRunHarness(fx.env.ctx, fx.userID, nil)
	if err != nil || res.ProviderSource == nil || !res.ProviderSource.Operator {
		t.Fatalf("preview = %+v err=%v, want a usable operator source", res, err)
	}
	fx.revokeNow(t)
	before := fx.runCount()
	if _, err := fx.create(nil, nil); !isUnusable(err, SourceUnusableNotGranted) {
		t.Fatalf("create after the revoke err = %v, want not_granted", err)
	}
	if fx.runCount() != before {
		t.Fatal("a refused create inserted a run")
	}
}

// TestOperatorFreezeFenceBothOrdersLiveDB: a revoke (FOR NO KEY UPDATE on the definition row) concurrent
// with a freeze either commits first, and the freeze refuses not_granted having waited for it, or waits
// until the run insert commits.
func TestOperatorFreezeFenceBothOrdersLiveDB(t *testing.T) {
	t.Run("revoke holds the definition lock, the freeze waits, then refuses", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		// Under a repeatable-read database default (PRD #4540 M2 acceptance): the refusal pins the explicit
		// READ COMMITTED begin, since the grant re-read after the wait must see the committed revoke.
		rrDefaultPool(t, fx, fx.svc)
		before := fx.runCount()
		finish := fx.revokeTx(t) // the definition row is locked FOR NO KEY UPDATE, the grant still exists
		type result struct {
			run store.Run
			err error
		}
		done := make(chan result, 1)
		go func() {
			run, err := fx.create(nil, nil)
			done <- result{run, err}
		}()
		waitOpBlocked(t, fx.env, "LockSelectedProviderForFreeze")
		select {
		case r := <-done:
			t.Fatalf("the freeze finished (%v) while the revoke held the definition lock", r.err)
		default:
		}
		finish()
		select {
		case r := <-done:
			if !isUnusable(r.err, SourceUnusableNotGranted) {
				t.Fatalf("the freeze that waited for the revoke err = %v, want not_granted", r.err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the freeze never finished after the revoke committed")
		}
		if fx.runCount() != before {
			t.Fatal("the refused freeze inserted a run")
		}
	})

	t.Run("the freeze commits first, the revoke waits for the run insert", func(t *testing.T) {
		fx := newOpGrantFix(t)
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
		run, err := fx.create(nil, nil)
		fx.svc.createBeforeCommitHook = nil
		if err != nil {
			t.Fatalf("the freeze that committed before the revoke: %v", err)
		}
		wg.Wait()
		if revokeErr != nil {
			t.Fatalf("the revoke that waited for the freeze: %v", revokeErr)
		}
		fx.wantOperatorBound(mustRun(t, fx.env, run.ID))
		if fx.grantCount() != 0 {
			t.Fatal("the revoke did not commit after the freeze")
		}
	})
}

// rrDefaultPool opens a pool whose connections default to REPEATABLE READ (the database default is restored
// on cleanup) and wires it as the service's transaction beginner, so a creation that did not begin its own
// READ COMMITTED transaction would read the grant on its first snapshot.
func rrDefaultPool(t *testing.T, fx *opGrantFix, svc *Service) {
	t.Helper()
	ctx := fx.env.ctx
	var db string
	if err := fx.env.pool.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
		t.Fatalf("current_database: %v", err)
	}
	if _, err := fx.env.pool.Exec(ctx, fmt.Sprintf(`ALTER DATABASE %s SET default_transaction_isolation = 'repeatable read'`, pgx.Identifier{db}.Sanitize())); err != nil {
		t.Skipf("cannot change the database default isolation: %v", err)
	}
	t.Cleanup(func() {
		if _, err := fx.env.pool.Exec(context.Background(), fmt.Sprintf(`ALTER DATABASE %s RESET default_transaction_isolation`, pgx.Identifier{db}.Sanitize())); err != nil {
			t.Errorf("restore the database default isolation: %v", err)
		}
	})
	pool, err := store.OpenPool(ctx, os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	var iso string
	if err := pool.QueryRow(ctx, `SHOW default_transaction_isolation`).Scan(&iso); err != nil || iso != "repeatable read" {
		t.Fatalf("pool default isolation = %q (err %v), want repeatable read", iso, err)
	}
	svc.SetTxBeginner(pool)
}

// TestOperatorFreezeReadsGrantOnFreshSnapshotUnderRepeatableReadLiveDB: PRD #4540 R9 rows (b) and (d). With a
// repeatable-read database default, a named-grant DELETE revoke (it locks the definition row without
// updating it) committed after the transaction's first read and before its grant check is still seen by the
// freeze: (b) a fresh chat through createChatRunBound and (d) the createRunAtomic freeze, driven through the
// UNGATED task handoff (no consumer gate repo, so the gate's own isolation set cannot be what makes it
// READ COMMITTED), both refuse not_granted and insert no run.
func TestOperatorFreezeReadsGrantOnFreshSnapshotUnderRepeatableReadLiveDB(t *testing.T) {
	t.Run("b: chat create (createChatRunBound)", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		rrDefaultPool(t, fx, fx.svc)
		revoked := false
		fx.svc.freezeAfterReadHook = func(context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		before := fx.runCount()
		_, err := fx.svc.CreateChatRun(fx.env.ctx, fx.userID, "chat racing a revoke")
		if !revoked {
			t.Fatal("the revoke hook never ran: the freeze is not reached")
		}
		if !isUnusable(err, SourceUnusableNotGranted) {
			t.Fatalf("chat create err = %v, want provider_source_unusable (not_granted)", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused chat inserted a run")
		}
	})

	t.Run("d: createRunAtomic through the ungated task handoff", func(t *testing.T) {
		fx := newOpGrantFix(t)
		fx.grant()
		rrDefaultPool(t, fx, fx.svc)
		// The initial task handoff continues no issue, so it has no consumer gate repo.
		if origin := taskConsumerGateOrigin(false, fx.repoID); origin.ConsumerGateRepo.Valid {
			t.Fatalf("the task handoff origin carries a gate repo %v: the path is not ungated", origin.ConsumerGateRepo)
		}
		revoked := false
		fx.svc.freezeAfterReadHook = func(context.Context) {
			if !revoked {
				revoked = true
				fx.revokeNow(t)
			}
		}
		before := fx.runCount()
		_, err := fx.svc.CreateTaskRun(fx.env.ctx, fx.userID, fx.repoID, "task racing a revoke", "main", false, false, false, false, nil)
		if !revoked {
			t.Fatal("the revoke hook never ran: the freeze is not reached")
		}
		if !isUnusable(err, SourceUnusableNotGranted) {
			t.Fatalf("task create err = %v, want provider_source_unusable (not_granted)", err)
		}
		if fx.runCount() != before {
			t.Fatal("the refused task inserted a run")
		}
	})
}

// TestOperatorJudgeFreezeNotGrantedRecordsProviderSourceUnusableLiveDB: a provider judge whose owner is
// revoked while the judge freezes records the existing provider_source_unusable skip (the not_granted
// refusal wraps ErrProviderSourceUnusable, so judge_skips_reason_check is unchanged) and creates no judge.
func TestOperatorJudgeFreezeNotGrantedRecordsProviderSourceUnusableLiveDB(t *testing.T) {
	fx := newOpGrantFix(t)
	fx.grant()
	judge := judgeEnqueueSvc(fx.env, fx.userID)
	judge.p.ProviderAllowedBaseURLs = fx.svc.p.ProviderAllowedBaseURLs

	granted := seedJudgeTarget(t, fx.env, fx.userID, fx.repoID, "claude", 9801)
	judge.maybeEnqueueJudge(fx.env.ctx, granted)
	jid, _, ok := judgeForTarget(t, fx.env, granted.ID)
	if !ok {
		t.Fatal("a granted owner must get an operator-bound judge")
	}
	fx.wantOperatorBound(mustRun(t, fx.env, jid))

	revoked := false
	judge.freezeAfterReadHook = func(context.Context) {
		if !revoked {
			revoked = true
			fx.revokeNow(t)
		}
	}
	target := seedJudgeTarget(t, fx.env, fx.userID, fx.repoID, "claude", 9802)
	judge.maybeEnqueueJudge(fx.env.ctx, target)
	if !revoked {
		t.Fatal("the revoke hook never ran: the judge freeze is not reached")
	}
	noJudgeAnywhere(t, fx.env, target.ID, "the owner was revoked while the judge froze")
	wantSkip(t, fx.env, target.ID, "claude", JudgeSkipProviderSourceUnusable)
}
