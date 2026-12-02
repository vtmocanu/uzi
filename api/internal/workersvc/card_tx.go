package workersvc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The Slack run card's write transaction (PRD #4846). A press on a card control is written in ONE
// READ COMMITTED transaction that takes its row locks in the canonical order worker -> run -> anchor
// -> users, so the decision (anchor, Slack link, pending outcome, run state) is made on the same
// committed state the write lands under. The transaction makes a single attempt: it never retries
// and never re-locks, so no path inverts the lock order.

var (
	// ErrCardRetry is what runLockedCardTx returns when the run's worker differs between the
	// unlocked worker read and the run lock (a different worker, a worker that appeared after the
	// read saw none, or a worker that was released after the read saw one), or the worker row it
	// had read was gone when it was locked. Nothing was written, and repeating the press starts
	// again from a fresh read.
	ErrCardRetry = errors.New("the run moved while it was being locked; try again")
)

// cardTxBounds are the server-side limits one card transaction sets on its own session before it
// takes any lock, so a lock wait, a statement or a stalled client cannot hold the run, worker,
// anchor or users rows past them.
type cardTxBounds struct {
	// lock bounds one lock wait (lock_timeout).
	lock time.Duration
	// statement bounds one statement (statement_timeout).
	statement time.Duration
	// idle ends the session when the transaction sits idle between statements while it holds its
	// locks (idle_in_transaction_session_timeout). The bounds are transaction-local settings: a
	// failed statement aborts the transaction, which releases its row locks at once and reverts
	// these settings, so an aborted block that stays open is bounded by no timer.
	idle time.Duration
	// transaction ends the session when the transaction outlives it, on PostgreSQL 17 and later
	// (transaction_timeout). The server counts it from the statement that sets it. It is set
	// transaction-locally, so it does not shorten a transaction_timeout that was already armed
	// when the transaction began (a role, database or server default): that default keeps its own
	// deadline. The other three bounds and the operation timeout (cardTxOperationTimeout) still
	// apply.
	transaction time.Duration
}

// cardTxProductionBounds are the limits every production card transaction runs under.
func cardTxProductionBounds() cardTxBounds {
	return cardTxBounds{
		lock:        2 * time.Second,
		statement:   5 * time.Second,
		idle:        10 * time.Second,
		transaction: 15 * time.Second,
	}
}

// cardTxRollbackTimeout bounds the rollback that ends every card transaction that did not commit.
// The rollback runs on a context detached from the request, created when the rollback starts, so a
// cancelled press still returns its connection to the pool instead of leaving the transaction to the
// server timers.
const cardTxRollbackTimeout = 5 * time.Second

// cardTxOperationTimeout bounds one card press from BEGIN through COMMIT, lock waits included
// (the precedent is terminalTargetCancelTimeout). The server-side bounds (cardTxBounds) end a lock
// wait, a statement or a stalled session on the database side; this one ends a press whose client
// side stalled (a connection that never answers) and one whose request context was cancelled.
const cardTxOperationTimeout = 10 * time.Second

// cardTxBoundsSQL sets the four bounds in one statement. transaction_timeout exists only on
// PostgreSQL 17 and later, so its set_config call sits behind a server_version_num test that the
// server evaluates in the same statement.
var cardTxBoundsSQL = fmt.Sprintf(`SELECT set_config('lock_timeout', $1, true),
       set_config('statement_timeout', $2, true),
       set_config('idle_in_transaction_session_timeout', $3, true),
       CASE WHEN current_setting('server_version_num')::int >= %d
            THEN set_config('transaction_timeout', $4, true) END`, terminalPG17)

// pgMillis renders a duration as a PostgreSQL time setting.
func pgMillis(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) + "ms" }

// cardTxHooks are the test seams of the card transaction. The zero value is production behaviour.
type cardTxHooks struct {
	// bounds replaces cardTxProductionBounds.
	bounds *cardTxBounds
	// wrapDB wraps the transaction-bound DBTX every card query runs on, so a test can observe or
	// interleave around individual statements.
	wrapDB func(store.DBTX) store.DBTX
	// beforeCommit runs on the transaction's queries immediately before COMMIT, after every write of
	// the press. A non-nil error aborts the press with nothing written, as any failure before COMMIT
	// does. It is nil in production.
	beforeCommit func(ctx context.Context, q *store.Queries) error
	// rollbackTimeout replaces cardTxRollbackTimeout when positive.
	rollbackTimeout time.Duration
	// operationTimeout replaces cardTxOperationTimeout when positive.
	operationTimeout time.Duration
}

func (h cardTxHooks) boundsOrDefault() cardTxBounds {
	if h.bounds != nil {
		return *h.bounds
	}
	return cardTxProductionBounds()
}

func (h cardTxHooks) rollbackTimeoutOrDefault() time.Duration {
	if h.rollbackTimeout > 0 {
		return h.rollbackTimeout
	}
	return cardTxRollbackTimeout
}

func (h cardTxHooks) operationTimeoutOrDefault() time.Duration {
	if h.operationTimeout > 0 {
		return h.operationTimeout
	}
	return cardTxOperationTimeout
}

func (h cardTxHooks) queries(tx pgx.Tx) *store.Queries {
	if h.wrapDB != nil {
		return store.New(h.wrapDB(tx))
	}
	return store.New(tx)
}

// cardTx is the pgx.Tx a card transaction runs on. It remembers that COMMIT was attempted, because
// after that the transaction is over (committed, or its connection closed by pgx) and there is
// nothing left to roll back.
type cardTx struct {
	pgx.Tx
	commitSent atomic.Bool
}

func (t *cardTx) Commit(ctx context.Context) error {
	t.commitSent.Store(true)
	return t.Tx.Commit(ctx)
}

// beginCardTx opens the card transaction: BEGIN on opCtx, then the isolation level READ COMMITTED as
// the first statement. It returns the transaction and a release function that ends it.
//
// Ownership of the cleanup is the point of this helper. release rolls the transaction back on a
// context that is detached from parent (its values only) and bounded by the rollback timeout, and
// that context is created when release runs, not when the transaction began, so a press that
// outlasts the rollback timeout still rolls back on a live context. release is idempotent and does
// nothing once COMMIT was attempted. When the isolation statement fails the helper calls release
// itself, on that same detached context, and returns no transaction (and a release that does
// nothing), so a failure while opCtx is already cancelled still rolls back and returns the
// connection; on success the caller owns release and defers it. The rollback error is dropped: a
// rollback that fails makes pgx close the connection, and PostgreSQL ends the backend's transaction
// and releases its locks.
//
// parent is the request context the press arrived with, opCtx its operation context (a child of
// parent with the operation deadline).
func (s *Service) beginCardTx(opCtx, parent context.Context) (pgx.Tx, func(), error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return nil, func() {}, gateTxNotStarted(errors.New("card submission requires transaction support"))
	}
	raw, err := beginner.Begin(opCtx)
	if err != nil {
		return nil, func() {}, err
	}
	tx := &cardTx{Tx: raw}
	rollbackTimeout := s.cardTx.rollbackTimeoutOrDefault()
	var once sync.Once
	release := func() {
		once.Do(func() {
			if tx.commitSent.Load() {
				return
			}
			rctx, cancel := context.WithTimeout(context.WithoutCancel(parent), rollbackTimeout)
			defer cancel()
			_ = tx.Rollback(rctx)
		})
	}
	if _, err := tx.Exec(opCtx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		release()
		return nil, func() {}, err
	}
	return tx, release, nil
}

// cardPassThrough lists the typed errors a card transaction returns unchanged. Every other error
// raised before COMMIT is wrapped in ErrGateTxNotStarted by cardTxError.
var cardPassThrough = []error{
	ErrRunNotFound,
	ErrCardAnchorMoved,
	ErrCardDeliveryInvalidated,
	ErrCardRetry,
	ErrEvalInputNotAllowed,
	ErrRunTerminal,
	ErrOutcomePendingConfirmationRequired,
	ErrGateTxNotStarted,
	ErrCommitUncertain,
	// The card Extend's decisions (ExtendFromCard).
	ErrExtendStale,
	ErrExtendModeChanged,
	ErrExtendFreshResume,
	ErrCardValueInvalid,
	ErrExtendNotTimed,
	ErrExtendDisabled,
	ErrExtensionLimitReached,
	ErrBaseAttestationHeld,
}

// cardTxError classifies an error raised before COMMIT: a typed error stays as it is, anything else
// (a *pgconn.PgError such as 55P03, 40P01 or 57014, a cancelled context, an unclassified failure)
// becomes ErrGateTxNotStarted with the cause kept reachable through errors.Is and errors.As.
func cardTxError(err error) error {
	if err == nil {
		return nil
	}
	for _, typed := range cardPassThrough {
		if errors.Is(err, typed) {
			return err
		}
	}
	return gateTxNotStarted(err)
}

// runLockedCardTx runs fn in ONE READ COMMITTED transaction on the card write path. Every statement
// from BEGIN through COMMIT runs on an operation context (cardTxOperationTimeout, a child of ctx).
// In order:
//
//  1. BEGIN and the isolation level through beginCardTx, whose release rolls the transaction back on
//     a context detached from ctx (deferred here once beginCardTx succeeded);
//  2. the session bounds (cardTxBounds) in one statement, before any lock;
//  3. beforeRowLocks, when set (a card Extend passes store.LockSettingsAdmission);
//  4. when lockWorker is set: GetRunWorkerRef, an owner-scoped unlocked read used only to order the
//     locks (no row is ErrRunNotFound), then GetWorkerForUpdate on the worker it names (a worker
//     row that is gone is ErrCardRetry); a run without a worker locks none;
//  5. LockOwnedRunForCard, the one decision read (no row is ErrRunNotFound, which also covers
//     another owner's run and a cross_check run);
//  6. when lockWorker is set: the locked run's worker_id must equal the one read in step 4 (both
//     NULL, or both set to the same worker); anything else is ErrCardRetry, a NULL read that became
//     set and a worker that was released between the read and the lock included. The worker lock is
//     never taken after the run lock, so a mismatch ends the transaction instead of locking the
//     other worker;
//  7. the authority checks, in lock order: SlackCardPrecondition (the anchor still names anchor's
//     message), LockSlackActorForShare (anchor.PresserSlackID is the owner's confirmed, active,
//     notify-on Slack link; no row is ErrRunNotFound), and an eval-controlled run (EvalControlsRun) is
//     ErrEvalInputNotAllowed;
//  8. fn;
//  9. the beforeCommit test hook, then COMMIT through commitGateTx (every COMMIT error wraps
//     ErrCommitUncertain). COMMIT is not sent on an operation context that is already done: that is
//     a definite not-written outcome, and the release rolls the transaction back.
//
// There is one attempt, no retry. A typed error (cardPassThrough) is returned unchanged; every other
// error before COMMIT, fn's included, is ErrGateTxNotStarted wrapping its cause: nothing was
// written. fn runs at most once. The caller runs anchor.OnCommitted and any post-commit fan-out
// when this returns nil; neither runs here.
//
// The context fn receives is the operation context, which this function cancels when it returns. A
// closure fn hands to a post-commit fan-out must therefore not capture it (CancelFromCard shows how
// the cancel arm's fan-out keeps the request context).
func (s *Service) runLockedCardTx(ctx context.Context, userID, runID uuid.UUID, anchor CardAnchor, lockWorker bool,
	beforeRowLocks func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run) error,
) error {
	opCtx, cancel := context.WithTimeout(ctx, s.cardTx.operationTimeoutOrDefault())
	defer cancel()
	tx, release, err := s.beginCardTx(opCtx, ctx)
	if err != nil {
		return cardTxError(err)
	}
	defer release()

	b := s.cardTx.boundsOrDefault()
	if _, err := tx.Exec(opCtx, cardTxBoundsSQL, pgMillis(b.lock), pgMillis(b.statement), pgMillis(b.idle), pgMillis(b.transaction)); err != nil {
		return cardTxError(err)
	}
	if beforeRowLocks != nil {
		if err := beforeRowLocks(opCtx, tx); err != nil {
			return cardTxError(err)
		}
	}

	q := s.cardTx.queries(tx)
	var probed pgtype.UUID
	if lockWorker {
		probed, err = q.GetRunWorkerRef(opCtx, store.GetRunWorkerRefParams{ID: runID, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunNotFound
		}
		if err != nil {
			return cardTxError(err)
		}
		if probed.Valid {
			// Workers, then runs: the order the lease writers and the stale-worker passes take.
			_, err = q.GetWorkerForUpdate(opCtx, uuid.UUID(probed.Bytes))
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCardRetry
			}
			if err != nil {
				return cardTxError(err)
			}
		}
	}
	run, err := q.LockOwnedRunForCard(opCtx, store.LockOwnedRunForCardParams{ID: runID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRunNotFound
	}
	if err != nil {
		return cardTxError(err)
	}
	if lockWorker && (run.WorkerID.Valid != probed.Valid || (run.WorkerID.Valid && run.WorkerID.Bytes != probed.Bytes)) {
		return ErrCardRetry
	}

	if err := SlackCardPrecondition(anchor.ChannelID, anchor.RootTS)(opCtx, q, run); err != nil {
		return cardTxError(err)
	}
	_, err = q.LockSlackActorForShare(opCtx, store.LockSlackActorForShareParams{
		OwnerID: userID, PresserSlackID: pgconv.TextOrNull(anchor.PresserSlackID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRunNotFound
	}
	if err != nil {
		return cardTxError(err)
	}
	if EvalControlsRun(run.Kind) {
		return ErrEvalInputNotAllowed
	}

	if err := fn(opCtx, tx, q, run); err != nil {
		return cardTxError(err)
	}
	if h := s.cardTx.beforeCommit; h != nil {
		if err := h(opCtx, q); err != nil {
			return cardTxError(err)
		}
	}
	if err := opCtx.Err(); err != nil {
		return gateTxNotStarted(err)
	}
	return commitGateTx(opCtx, tx, true)
}

// EvalControlsRun reports a run kind whose lifecycle its eval owns: an eval trial, and an eval
// holdout, whose cancellation must go through the eval so its attempt is revoked. A Slack card
// offers such a run no control, and the locked card transaction refuses a press on one.
func EvalControlsRun(kind string) bool {
	return kind == runkind.EvalTrial || kind == runkind.EvalHoldout
}
