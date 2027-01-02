package workersvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// code_cross_check_deadlock_livedb_test.go is issue #5353: SubmitCodeCrossCheck retries its create
// transaction, and only that transaction, when PostgreSQL aborts it as a deadlock victim. Skipped
// unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh (SET LOCAL
// deadlock_timeout needs its superuser role).

const (
	ccdCreateBegin = "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"
	ccdLeadLock    = "-- name: GetRunOwnedByWorkerForUpdate :one"
	ccdRepoLock    = "-- name: GetCodeCrossCheckRepoInputsForUpdate :one"
	ccdChildInsert = "-- name: CreateCodeCrossCheckChild :one"
)

// ccdBeginner wraps a submit's transactions. Only the create transaction forces its isolation level
// (beginReadCommitted), as its first statement, so that statement is what marks and counts a create
// try; the submit's preliminary check transaction is never counted, faulted or held back.
type ccdBeginner struct {
	TxBeginner
	deadlockTimeout string                             // SET LOCAL on every submit transaction when set
	beforeSecond    func(context.Context) error        // runs before the second create transaction's first statement
	fault           func(create int, sql string) error // replaces a create transaction's QueryRow when non-nil
	creates         int
	createPID       uint32
}

func (b *ccdBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := b.TxBeginner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if b.deadlockTimeout != "" {
		if _, err := tx.Exec(ctx, "SET LOCAL deadlock_timeout = '"+b.deadlockTimeout+"'"); err != nil {
			_ = tx.Rollback(ctx)
			return nil, err
		}
	}
	return &ccdTx{Tx: tx, b: b}, nil
}

type ccdTx struct {
	pgx.Tx
	b      *ccdBeginner
	create int // 1-based create try; 0 for the preliminary transaction
}

func (tx *ccdTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql == ccdCreateBegin && tx.create == 0 {
		tx.b.creates++
		tx.create = tx.b.creates
		tx.b.createPID = tx.Conn().PgConn().PID()
		if tx.create == 2 && tx.b.beforeSecond != nil {
			if err := tx.b.beforeSecond(ctx); err != nil {
				return pgconn.CommandTag{}, err
			}
		}
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

func (tx *ccdTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if tx.create > 0 && tx.b.fault != nil {
		if err := tx.b.fault(tx.create, sql); err != nil {
			return claimProjectionErrorRow{err}
		}
	}
	return tx.Tx.QueryRow(ctx, sql, args...)
}

func ccdSubmit(ctx context.Context, f crossCheckContentionFixture, w store.Worker) (store.CrossCheck, error) {
	return f.svc.SubmitCodeCrossCheck(ctx, w, f.lead, 1, strings.Repeat("a", 40), strings.Repeat("b", 40))
}

// ccdStored counts the lead's stored code attempts and checker children, as another transaction sees them.
func ccdStored(ctx context.Context, f crossCheckContentionFixture) (attempts, children int, err error) {
	err = f.env.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM cross_checks WHERE lead_run_id=$1 AND stage='code'),
		(SELECT count(*) FROM runs WHERE target_run_id=$1 AND kind='cross_check')`, f.lead).Scan(&attempts, &children)
	return attempts, children, err
}

func wantCCDStored(t *testing.T, f crossCheckContentionFixture, want int) {
	t.Helper()
	attempts, children, err := ccdStored(f.env.ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	if attempts != want || children != want {
		t.Fatalf("stored attempts=%d checker children=%d, want %d of each", attempts, children, want)
	}
}

// runCCDDeadlock forces the recovery deadlock on a submit and returns the submit's outcome and its
// create tries. Session B holds the worker row and then, once the create transaction holds the lead,
// waits for that lead through LockWorkerRecoveryParents; the submit's child insert closes the cycle.
// The submit is always the victim: B's own deadlock check is due only after the test context has
// ended, and the cycle already exists when the submit starts waiting. mutate, when set, is B's change
// to the lead before it commits; committed reads that change back on another connection. The second
// create try starts only after B has committed.
func runCCDDeadlock(t *testing.T, f crossCheckContentionFixture, mutate func(context.Context, pgx.Tx) error, committed func(context.Context) error) (store.CrossCheck, int, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.env.ctx, 90*time.Second)
	defer cancel()
	w := wkrRow(t, f.env, f.workerID)

	b, err := f.env.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Rollback(context.Background()) }()
	if _, err := b.Exec(ctx, "SET LOCAL deadlock_timeout = '10min'"); err != nil {
		t.Fatalf("setup: SET LOCAL deadlock_timeout: %v", err)
	}
	if _, err := store.New(b).GetWorkerForUpdate(ctx, f.workerID); err != nil {
		t.Fatalf("setup: lock worker: %v", err)
	}
	bPID := b.Conn().PgConn().PID()

	started := false
	bDone := make(chan struct{})
	var bErr error // written before bDone closes
	recovery := func() error {
		rows, err := store.New(b).LockWorkerRecoveryParents(ctx, store.LockWorkerRecoveryParentsParams{WorkerID: pgconv.UUID(f.workerID)})
		if err != nil {
			return fmt.Errorf("LockWorkerRecoveryParents: %w", err)
		}
		if len(rows) == 0 {
			return errors.New("LockWorkerRecoveryParents selected no run")
		}
		if mutate != nil {
			if err := mutate(ctx, b); err != nil {
				return fmt.Errorf("change the claim: %w", err)
			}
		}
		return b.Commit(ctx)
	}
	awaitB := func(ctx context.Context) error {
		select {
		case <-bDone:
			return bErr
		case <-ctx.Done():
			return fmt.Errorf("session B did not finish: %w", ctx.Err())
		}
	}

	beginner := &ccdBeginner{deadlockTimeout: "250ms"}
	// Armed by the create transaction's first statement, so the preliminary transaction's lead lock
	// does not trigger it. It runs on the submit's goroutine, between the lead lock and the next statement.
	var hookErr error
	hook := &opHookTracer{prefix: ccdLeadLock, armAfter: ccdCreateBegin, fn: func(err error) {
		if err != nil {
			hookErr = fmt.Errorf("create transaction's lead lock: %w", err)
			return
		}
		started = true
		go func() {
			defer close(bDone)
			bErr = recovery()
		}()
		for {
			var blocked bool
			if err := f.env.pool.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))`, beginner.createPID, bPID).Scan(&blocked); err != nil {
				hookErr = fmt.Errorf("waiting for session B to block on the submit: %w", err)
				return
			}
			if blocked {
				return
			}
			select {
			case <-bDone:
				hookErr = fmt.Errorf("session B finished without blocking on the submit: %v", bErr)
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}}
	trace := traceService(t, f.env, f.svc, false, hook)
	beginner.TxBeginner = f.svc.txBeginner
	var committedErr error
	beginner.beforeSecond = func(ctx context.Context) error {
		if err := awaitB(ctx); err != nil {
			return err
		}
		if committed != nil {
			committedErr = committed(ctx)
		}
		return committedErr
	}
	f.svc.SetTxBeginner(beginner)

	cc, submitErr := ccdSubmit(ctx, f, w)

	// Setup checks: none of these is the behaviour under test.
	if hookErr != nil || !started {
		cancel()
		if started {
			<-bDone
		}
		t.Fatalf("setup: the interleaving was not forced (started=%v): %v; submit error: %v", started, hookErr, submitErr)
	}
	if err := awaitB(ctx); err != nil {
		cancel()
		<-bDone
		t.Fatalf("setup: session B did not commit cleanly: %v; submit error: %v", err, submitErr)
	}
	if committedErr != nil {
		t.Fatalf("setup: session B's change was not read back: %v", committedErr)
	}
	deadlocks := 0
	for _, r := range trace.named(ccdChildInsert) {
		if isDeadlock(r.err) {
			deadlocks++
		}
	}
	if deadlocks != 1 {
		t.Fatalf("setup: %d child inserts were aborted with 40P01, want exactly 1; submit error: %v", deadlocks, submitErr)
	}
	attempts, children, err := ccdStored(ctx, f)
	if err != nil {
		t.Fatalf("setup: count stored rows: %v", err)
	}
	t.Logf("setup ok: session B committed, child insert aborted with 40P01 once; submit error=%v (40P01=%v), create tries=%d, attempts=%d, checker children=%d",
		submitErr, isDeadlock(submitErr), beginner.creates, attempts, children)
	return cc, beginner.creates, submitErr
}

// TestCodeCrossCheckSubmitDeadlockRetriedLiveDB: a submit that loses a real deadlock to worker recovery
// still stores one attempt and one checker child.
func TestCodeCrossCheckSubmitDeadlockRetriedLiveDB(t *testing.T) {
	f := codeFixture(t)
	cc, creates, err := runCCDDeadlock(t, f, nil, nil)
	if err != nil {
		t.Fatalf("behaviour: submit after a deadlock = %v, want success", err)
	}
	if creates != 2 {
		t.Fatalf("behaviour: %d create tries, want 2", creates)
	}
	if cc.Outcome.String != "pending" || !cc.CheckerRunID.Valid {
		t.Fatalf("behaviour: attempt = %+v, want a pending attempt with a checker", cc)
	}
	wantCCDStored(t, f, 1)
}

// TestCodeCrossCheckSubmitDeadlockClaimLostLiveDB: a claim lost between the two tries is refused and
// stores nothing.
func TestCodeCrossCheckSubmitDeadlockClaimLostLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, set string
		other     bool
	}{
		{name: "claim generation advanced", set: "claim_generation=2"},
		{name: "moved to another worker", set: "worker_id=$2", other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := codeFixture(t)
			args := []any{f.lead}
			wantWorker, wantGeneration := f.workerID, int64(2)
			if tc.other {
				wantWorker, wantGeneration = uuid.New(), 1
				f.env.exec("INSERT INTO workers(id,user_id,name,token_hash,status,max_cross_check_slots,protocol_capabilities) SELECT $2,user_id,'other',$2::uuid::text::bytea,'online',1,protocol_capabilities FROM workers WHERE id=$1", f.workerID, wantWorker)
				args = append(args, wantWorker)
			}
			_, creates, err := runCCDDeadlock(t, f, func(ctx context.Context, b pgx.Tx) error {
				_, err := b.Exec(ctx, "UPDATE runs SET "+tc.set+" WHERE id=$1", args...)
				return err
			}, func(ctx context.Context) error {
				var worker uuid.UUID
				var generation int64
				if err := f.env.pool.QueryRow(ctx, "SELECT worker_id, claim_generation FROM runs WHERE id=$1", f.lead).Scan(&worker, &generation); err != nil {
					return err
				}
				if worker != wantWorker || generation != wantGeneration {
					return fmt.Errorf("the claim change is not committed: worker %s generation %d", worker, generation)
				}
				return nil
			})
			if creates != 2 {
				t.Fatalf("%d create tries, want 2 (submit error: %v)", creates, err)
			}
			if !errors.Is(err, ErrCrossCheckRefused) || isDeadlock(err) {
				t.Fatalf("submit = %v, want a plain ErrCrossCheckRefused from the second try", err)
			}
			wantCCDStored(t, f, 0)
		})
	}
}

// TestCodeCrossCheckSubmitDeadlockAfterWritesLiveDB: a try that fails after both inserts leaves neither
// row, and the retry stores one fresh attempt and child. The error is injected at the pre-commit seam,
// so this is the normal rollback path; the test above covers the server's own abort.
func TestCodeCrossCheckSubmitDeadlockAfterWritesLiveDB(t *testing.T) {
	f := codeFixture(t)
	w := wkrRow(t, f.env, f.workerID)
	var discarded uuid.UUID
	calls := 0
	f.svc.createBeforeCommitErrHook = func(run store.Run) error {
		calls++
		if calls > 1 {
			return nil
		}
		discarded = run.ID
		ctx, cancel := context.WithTimeout(f.env.ctx, 10*time.Second)
		defer cancel()
		if attempts, children, err := ccdStored(ctx, f); err != nil || attempts != 0 || children != 0 {
			t.Errorf("before commit another connection sees attempts=%d children=%d (err %v), want none", attempts, children, err)
		}
		return &pgconn.PgError{Code: "40P01", Message: "injected"}
	}
	cc, err := ccdSubmit(f.env.ctx, f, w)
	if err != nil || calls != 2 {
		t.Fatalf("submit = %v after %d tries, want success after 2", err, calls)
	}
	wantCCDStored(t, f, 1)
	if discarded == uuid.Nil || uuid.UUID(cc.CheckerRunID.Bytes) == discarded {
		t.Fatalf("attempt's checker %v, discarded checker %v: want two different runs", cc.CheckerRunID, discarded)
	}
	var left int
	if err := f.env.pool.QueryRow(f.env.ctx, "SELECT count(*) FROM runs WHERE id=$1", discarded).Scan(&left); err != nil || left != 0 {
		t.Fatalf("discarded checker rows = %d (err %v), want 0", left, err)
	}
}

// TestCodeCrossCheckSubmitRetryBoundsLiveDB: only 40P01 is retried, at most three tries run, and a
// deadlock on a read that maps failures to a refusal is still retried.
func TestCodeCrossCheckSubmitRetryBoundsLiveDB(t *testing.T) {
	deadlock := &pgconn.PgError{Code: "40P01", Message: "injected"}
	for _, tc := range []struct {
		name    string
		stmt    string
		fail    error
		always  bool
		creates int
		refused bool // the returned error keeps the refusal class
	}{
		{name: "serialization failure", stmt: ccdChildInsert, fail: &pgconn.PgError{Code: "40001"}, always: true, creates: 1},
		{name: "lock not available", stmt: ccdChildInsert, fail: &pgconn.PgError{Code: "55P03"}, always: true, creates: 1},
		{name: "plain error", stmt: ccdChildInsert, fail: errors.New("injected"), always: true, creates: 1},
		{name: "deadlock every time", stmt: ccdChildInsert, fail: deadlock, always: true, creates: 3},
		{name: "deadlock once at the lead lock", stmt: ccdLeadLock, fail: deadlock, creates: 2},
		{name: "deadlock once at the repo lock", stmt: ccdRepoLock, fail: deadlock, creates: 2},
		{name: "deadlock every time at the lead lock", stmt: ccdLeadLock, fail: deadlock, always: true, creates: 3, refused: true},
		{name: "deadlock every time at the repo lock", stmt: ccdRepoLock, fail: deadlock, always: true, creates: 3, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := codeFixture(t)
			w := wkrRow(t, f.env, f.workerID)
			injected := 0
			beginner := &ccdBeginner{TxBeginner: f.svc.txBeginner, fault: func(create int, sql string) error {
				if !strings.HasPrefix(sql, tc.stmt) || (!tc.always && create > 1) {
					return nil
				}
				injected++
				return tc.fail
			}}
			f.svc.SetTxBeginner(beginner)
			_, err := ccdSubmit(f.env.ctx, f, w)
			if injected == 0 {
				t.Fatalf("the fault at %q was never injected (submit error: %v)", tc.stmt, err)
			}
			if beginner.creates != tc.creates {
				t.Fatalf("%d create tries, want %d (submit error: %v)", beginner.creates, tc.creates, err)
			}
			if !tc.always {
				if err != nil {
					t.Fatalf("submit = %v, want success on the retry", err)
				}
				wantCCDStored(t, f, 1)
				return
			}
			if !errors.Is(err, tc.fail) || errors.Is(err, ErrCrossCheckRefused) != tc.refused {
				t.Fatalf("submit = %v, want the injected error (refusal class %v)", err, tc.refused)
			}
			wantCCDStored(t, f, 0)
		})
	}
}
