package workersvc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	// ErrCardRetry is what runLockedCardTx returns when the run's worker changed between the
	// unlocked worker read and the run lock, or the worker row it had read was gone when it was
	// locked. Nothing was written, and repeating the press starts again from a fresh read.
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
	// (transaction_timeout). The server counts it from the statement that sets it.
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
// The rollback runs on a context detached from the request, so a cancelled press still returns its
// connection to the pool instead of leaving the transaction to the server timers.
const cardTxRollbackTimeout = 5 * time.Second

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
}

func (h cardTxHooks) boundsOrDefault() cardTxBounds {
	if h.bounds != nil {
		return *h.bounds
	}
	return cardTxProductionBounds()
}

func (h cardTxHooks) queries(tx pgx.Tx) *store.Queries {
	if h.wrapDB != nil {
		return store.New(h.wrapDB(tx))
	}
	return store.New(tx)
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

// runLockedCardTx runs fn in ONE READ COMMITTED transaction on the card write path. In order:
//
//  1. BEGIN, then a deferred rollback on a context detached from ctx;
//  2. the session bounds (cardTxBounds) in one statement, before any lock;
//  3. beforeRowLocks, when set (a card Extend passes store.LockSettingsAdmission);
//  4. when lockWorker is set: GetRunWorkerRef, an owner-scoped unlocked read used only to order the
//     locks (no row is ErrRunNotFound), then GetWorkerForUpdate on the worker it names (a worker
//     row that is gone is ErrCardRetry); a run without a worker locks none;
//  5. LockOwnedRunForCard, the one decision read (no row is ErrRunNotFound, which also covers
//     another owner's run and a cross_check run);
//  6. when lockWorker is set: a locked run whose worker_id is NULL or the one read in step 4
//     proceeds; any other worker (a NULL read that became set included) is ErrCardRetry. The
//     worker lock is never taken after the run lock;
//  7. the authority checks, in lock order: SlackCardPrecondition (the anchor still names anchor's
//     message), LockSlackActorForShare (anchor.PresserSlackID is the owner's confirmed, active,
//     notify-on Slack link; no row is ErrRunNotFound), and an eval trial is ErrEvalInputNotAllowed;
//  8. fn, then COMMIT through commitGateTx (every COMMIT error wraps ErrCommitUncertain).
//
// There is one attempt, no retry. A typed error (cardPassThrough) is returned unchanged; every other
// error before COMMIT, fn's included, is ErrGateTxNotStarted wrapping its cause: nothing was
// written. fn runs at most once. The caller runs any post-commit fan-out on the outer service when
// this returns nil.
func (s *Service) runLockedCardTx(ctx context.Context, userID, runID uuid.UUID, anchor CardAnchor, lockWorker bool,
	beforeRowLocks func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run) error,
) error {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return gateTxNotStarted(errors.New("card submission requires transaction support"))
	}
	opener := &Service{txBeginner: beginner}
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		return cardTxError(err)
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cardTxRollbackTimeout)
		defer cancel()
		_ = tx.Rollback(rctx)
	}()

	b := s.cardTx.boundsOrDefault()
	if _, err := tx.Exec(ctx, cardTxBoundsSQL, pgMillis(b.lock), pgMillis(b.statement), pgMillis(b.idle), pgMillis(b.transaction)); err != nil {
		return cardTxError(err)
	}
	if beforeRowLocks != nil {
		if err := beforeRowLocks(ctx, tx); err != nil {
			return cardTxError(err)
		}
	}

	q := s.cardTx.queries(tx)
	var probed pgtype.UUID
	if lockWorker {
		probed, err = q.GetRunWorkerRef(ctx, store.GetRunWorkerRefParams{ID: runID, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunNotFound
		}
		if err != nil {
			return cardTxError(err)
		}
		if probed.Valid {
			// Workers, then runs: the order the lease writers and the stale-worker passes take.
			_, err = q.GetWorkerForUpdate(ctx, uuid.UUID(probed.Bytes))
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrCardRetry
			}
			if err != nil {
				return cardTxError(err)
			}
		}
	}
	run, err := q.LockOwnedRunForCard(ctx, store.LockOwnedRunForCardParams{ID: runID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRunNotFound
	}
	if err != nil {
		return cardTxError(err)
	}
	if lockWorker && run.WorkerID.Valid && (!probed.Valid || run.WorkerID.Bytes != probed.Bytes) {
		return ErrCardRetry
	}

	if err := SlackCardPrecondition(anchor.ChannelID, anchor.RootTS)(ctx, q, run); err != nil {
		return cardTxError(err)
	}
	_, err = q.LockSlackActorForShare(ctx, store.LockSlackActorForShareParams{
		OwnerID: userID, PresserSlackID: pgconv.TextOrNull(anchor.PresserSlackID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRunNotFound
	}
	if err != nil {
		return cardTxError(err)
	}
	if run.Kind == runkind.EvalTrial {
		return ErrEvalInputNotAllowed
	}

	if err := fn(ctx, tx, q, run); err != nil {
		return cardTxError(err)
	}
	return commitGateTx(ctx, tx, true)
}
