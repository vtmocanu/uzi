package workersvc

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 unit coverage of the Slack card transaction (runLockedCardTx) without a database:
// the order of the statements it sends, the classification of every pre-COMMIT failure, the
// detached rollback and the fail-closed paths. The locking behaviour against a real PostgreSQL is
// in card_cancel_livedb_test.go.

// cardFakeTx is a pgx.Tx that records what the card transaction sends. A method it does not
// implement panics through the nil embedded pgx.Tx, which no card path may reach.
type cardFakeTx struct {
	pgx.Tx
	log *[]string
	// execErr maps a substring of an Exec statement to the error that statement returns.
	execErr map[string]error
	// rowErr maps a store query name to the error its QueryRow Scan returns.
	rowErr map[string]error
	// probe is what GetRunWorkerRef scans.
	probe pgtype.UUID
	// runWorker is the worker_id the locked run row (LockOwnedRunForCard) scans; the zero value is a
	// run with no worker.
	runWorker pgtype.UUID
	setArgs   []any
	commitErr error
	committed bool
	// honorCtx makes Exec fail with the context's error once the context is done, as pgx does.
	honorCtx bool
	// boundsDelay is how long the session-bounds statement takes.
	boundsDelay time.Duration
	// rollbackCtxErr, rollbackHasDeadline and rollbackDeadline record the context the rollback ran
	// under.
	rollbackCalls       int
	rollbackCtxErr      error
	rollbackHasDeadline bool
	rollbackDeadline    time.Time
	// stmtCtxs is the context each statement was sent on, in order: BEGIN, every Exec and QueryRow
	// and COMMIT, plus whatever a test adds with at.
	stmtCtxs []cardStmtCtx
}

// cardStmtCtx is one statement and the context it was sent on.
type cardStmtCtx struct {
	label string
	ctx   context.Context
}

func (t *cardFakeTx) record(s string) { *t.log = append(*t.log, s) }

// at remembers the context a statement (or a hook) ran on.
func (t *cardFakeTx) at(label string, ctx context.Context) {
	t.stmtCtxs = append(t.stmtCtxs, cardStmtCtx{label: label, ctx: ctx})
}

func (t *cardFakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	label := "exec"
	switch {
	case strings.Contains(sql, "ISOLATION LEVEL READ COMMITTED"):
		label = "isolation"
	case strings.Contains(sql, "set_config"):
		label = "set_config"
		t.setArgs = args
		time.Sleep(t.boundsDelay)
	}
	t.record(label)
	t.at(label, ctx)
	if t.honorCtx {
		if err := ctx.Err(); err != nil {
			return pgconn.CommandTag{}, err
		}
	}
	for sub, err := range t.execErr {
		if strings.Contains(sql, sub) {
			return pgconn.CommandTag{}, err
		}
	}
	return pgconn.CommandTag{}, nil
}

func (t *cardFakeTx) QueryRow(ctx context.Context, sql string, _ ...any) pgx.Row {
	name := strings.TrimSpace(strings.TrimPrefix(strings.SplitN(sql, "\n", 2)[0], "-- name:"))
	name = strings.Fields(name)[0]
	t.record(name)
	t.at(name, ctx)
	return cardFakeRow{name: name, err: t.rowErr[name], probe: t.probe, runWorker: t.runWorker}
}

func (t *cardFakeTx) Commit(ctx context.Context) error {
	t.record("commit")
	t.at("commit", ctx)
	if t.commitErr != nil {
		return t.commitErr
	}
	t.committed = true
	return nil
}

func (t *cardFakeTx) Rollback(ctx context.Context) error {
	t.rollbackCalls++
	t.rollbackCtxErr = ctx.Err()
	t.rollbackDeadline, t.rollbackHasDeadline = ctx.Deadline()
	t.record("rollback")
	return nil
}

type cardFakeRow struct {
	name      string
	err       error
	probe     pgtype.UUID
	runWorker pgtype.UUID
}

// runWorkerColumn is the index of runs.worker_id in the column list LockOwnedRunForCard scans (the
// order of the generated Run scan).
const runWorkerColumn = 8

// Scan fills the single column GetRunWorkerRef reads and the worker_id of the locked run; every other
// column scans as its zero value.
func (r cardFakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	switch r.name {
	case "GetRunWorkerRef":
		*dest[0].(*pgtype.UUID) = r.probe
	case "LockOwnedRunForCard":
		*dest[runWorkerColumn].(*pgtype.UUID) = r.runWorker
	}
	return nil
}

type cardFakeBeginner struct {
	tx  *cardFakeTx
	err error
}

func (b cardFakeBeginner) Begin(ctx context.Context) (pgx.Tx, error) {
	if b.err != nil {
		return nil, b.err
	}
	b.tx.at("begin", ctx)
	return b.tx, nil
}

func newCardFakeTx() (*cardFakeTx, *[]string) {
	log := &[]string{}
	return &cardFakeTx{log: log}, log
}

// emptyCardAnchor matches the zero-valued anchor row the fake scans, so the authority checks pass.
var emptyCardAnchor = CardAnchor{}

func noopCardFn(context.Context, pgx.Tx, *store.Queries, store.Run) error { return nil }

// runCardTx runs the transaction once against tx with the given hook and lockWorker, and reports
// whether fn ran.
func runCardTx(s *Service, lockWorker bool, before func(context.Context, pgx.Tx) error, fn func(context.Context, pgx.Tx, *store.Queries, store.Run) error) (ran bool, err error) {
	err = s.runLockedCardTx(context.Background(), uuid.New(), uuid.New(), emptyCardAnchor, lockWorker, before,
		func(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run) error {
			ran = true
			return fn(ctx, tx, q, run)
		})
	return ran, err
}

// The production values are pinned here on purpose: a change to a bound is a reviewed decision, and
// each invariant is what keeps the bounds ordered (a lock wait ends before its statement does, a
// statement before its transaction, an idle session before its transaction).
func TestCardTxProductionBounds(t *testing.T) {
	b := cardTxProductionBounds()
	if b.lock != 2*time.Second || b.statement != 5*time.Second || b.idle != 10*time.Second || b.transaction != 15*time.Second {
		t.Fatalf("production bounds = %+v, want lock 2s, statement 5s, idle 10s, transaction 15s", b)
	}
	if b.lock >= b.statement || b.statement >= b.transaction {
		t.Fatalf("bounds %+v must keep lock < statement < transaction", b)
	}
	if b.idle >= b.transaction {
		t.Fatalf("bounds %+v must keep idle < transaction", b)
	}
	for name, d := range map[string]time.Duration{"lock": b.lock, "statement": b.statement, "idle": b.idle, "transaction": b.transaction} {
		if d <= 0 {
			t.Fatalf("%s bound %v must be positive (zero disables a timeout)", name, d)
		}
	}
}

// The session bounds go out in ONE statement, with the production values as arguments, and the
// statement names every setting it sets.
func TestRunLockedCardTxSendsTheProductionBoundsInOneStatement(t *testing.T) {
	tx, log := newCardFakeTx()
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	if _, err := runCardTx(s, true, nil, noopCardFn); err != nil {
		t.Fatal(err)
	}
	want := []any{"2000ms", "5000ms", "10000ms", "15000ms"}
	if !reflect.DeepEqual(tx.setArgs, want) {
		t.Fatalf("set_config args = %v, want %v", tx.setArgs, want)
	}
	var sets int
	for _, e := range *log {
		if e == "set_config" {
			sets++
		}
	}
	if sets != 1 {
		t.Fatalf("session bounds took %d statements, want 1 (log %v)", sets, *log)
	}
	for _, name := range []string{"'lock_timeout'", "'statement_timeout'", "'idle_in_transaction_session_timeout'", "'transaction_timeout'"} {
		if !strings.Contains(cardTxBoundsSQL, name) {
			t.Fatalf("bounds statement does not set %s:\n%s", name, cardTxBoundsSQL)
		}
	}
	if !strings.Contains(cardTxBoundsSQL, "server_version_num") {
		t.Fatalf("transaction_timeout must sit behind the server version test:\n%s", cardTxBoundsSQL)
	}
}

// The override seam replaces the values and nothing else.
func TestRunLockedCardTxHonoursTheBoundsOverride(t *testing.T) {
	tx, _ := newCardFakeTx()
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	s.cardTx.bounds = &cardTxBounds{lock: 300 * time.Millisecond, statement: 20 * time.Second, idle: time.Second, transaction: 20 * time.Second}
	if _, err := runCardTx(s, true, nil, noopCardFn); err != nil {
		t.Fatal(err)
	}
	want := []any{"300ms", "20000ms", "1000ms", "20000ms"}
	if !reflect.DeepEqual(tx.setArgs, want) {
		t.Fatalf("set_config args = %v, want %v", tx.setArgs, want)
	}
}

// The session bounds are the first thing after BEGIN and the isolation level: before the caller's
// own pre-lock step and before any row lock.
func TestRunLockedCardTxSetsBoundsBeforeAnyLock(t *testing.T) {
	tx, log := newCardFakeTx()
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	before := func(context.Context, pgx.Tx) error { tx.record("beforeRowLocks"); return nil }
	if _, err := runCardTx(s, true, before, noopCardFn); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"isolation", "set_config", "beforeRowLocks",
		"GetRunWorkerRef", "LockOwnedRunForCard", "LockSlackRunMessageForUpdate", "LockSlackActorForShare",
		"commit",
	}
	if !reflect.DeepEqual(*log, want) {
		t.Fatalf("statement order = %v, want %v", *log, want)
	}
	if !tx.committed {
		t.Fatal("transaction not committed")
	}
}

// Without lockWorker the unlocked worker read and the worker lock are skipped, and no before-step
// is required.
func TestRunLockedCardTxWithoutWorkerLock(t *testing.T) {
	tx, log := newCardFakeTx()
	tx.probe = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	if _, err := runCardTx(s, false, nil, noopCardFn); err != nil {
		t.Fatal(err)
	}
	want := []string{"isolation", "set_config", "LockOwnedRunForCard", "LockSlackRunMessageForUpdate", "LockSlackActorForShare", "commit"}
	if !reflect.DeepEqual(*log, want) {
		t.Fatalf("statement order = %v, want %v", *log, want)
	}
}

// A run that holds a worker locks it between the unlocked read and the run lock.
func TestRunLockedCardTxLocksTheWorkerBeforeTheRun(t *testing.T) {
	tx, log := newCardFakeTx()
	tx.probe = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	// The locked run is still on the worker the read named.
	tx.runWorker = tx.probe
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	if _, err := runCardTx(s, true, nil, noopCardFn); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"isolation", "set_config",
		"GetRunWorkerRef", "GetWorkerForUpdate", "LockOwnedRunForCard", "LockSlackRunMessageForUpdate", "LockSlackActorForShare",
		"commit",
	}
	if !reflect.DeepEqual(*log, want) {
		t.Fatalf("statement order = %v, want %v", *log, want)
	}
}

// The locked run's worker must equal the one the unlocked read named: a different worker, a worker
// that was released after the read saw one and a worker that appeared after the read saw none are each
// a retry decided before the authority checks, with fn not run.
func TestRunLockedCardTxWorkerMismatchIsRetry(t *testing.T) {
	w1 := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	w2 := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	for name, c := range map[string]struct{ probe, locked pgtype.UUID }{
		"a different worker":  {w1, w2},
		"released":            {w1, pgtype.UUID{}},
		"appeared after none": {pgtype.UUID{}, w1},
	} {
		t.Run(name, func(t *testing.T) {
			tx, log := newCardFakeTx()
			tx.probe, tx.runWorker = c.probe, c.locked
			s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
			ran, err := runCardTx(s, true, nil, noopCardFn)
			if !errors.Is(err, ErrCardRetry) || errors.Is(err, ErrGateTxNotStarted) || ran {
				t.Fatalf("err = %v ran = %v, want ErrCardRetry unchanged and fn not run", err, ran)
			}
			for _, e := range *log {
				if e == "LockSlackRunMessageForUpdate" || e == "LockSlackActorForShare" || e == "commit" {
					t.Fatalf("the transaction went on past the worker check: %v", *log)
				}
			}
		})
	}
	t.Run("both none proceeds", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		if ran, err := runCardTx(s, true, nil, noopCardFn); err != nil || !ran {
			t.Fatalf("err = %v ran = %v, want the press to run", err, ran)
		}
	})
}

// A worker row that is gone when it is locked is a retry, decided before the run is locked.
func TestRunLockedCardTxVanishedWorkerIsRetry(t *testing.T) {
	tx, log := newCardFakeTx()
	tx.probe = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	tx.rowErr = map[string]error{"GetWorkerForUpdate": pgx.ErrNoRows}
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	ran, err := runCardTx(s, true, nil, noopCardFn)
	if !errors.Is(err, ErrCardRetry) || errors.Is(err, ErrGateTxNotStarted) {
		t.Fatalf("err = %v, want ErrCardRetry unchanged", err)
	}
	if ran {
		t.Fatal("fn ran")
	}
	for _, e := range *log {
		if e == "LockOwnedRunForCard" {
			t.Fatalf("the run was locked after the worker row vanished: %v", *log)
		}
	}
}

// An absent run (or another owner's) is ErrRunNotFound at the unlocked read, before any row lock,
// and at the run lock.
func TestRunLockedCardTxAbsentRunIsNotFound(t *testing.T) {
	t.Run("worker read", func(t *testing.T) {
		tx, log := newCardFakeTx()
		tx.rowErr = map[string]error{"GetRunWorkerRef": pgx.ErrNoRows}
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		ran, err := runCardTx(s, true, nil, noopCardFn)
		if !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrGateTxNotStarted) || ran {
			t.Fatalf("err = %v ran = %v, want ErrRunNotFound and fn not run", err, ran)
		}
		for _, e := range *log {
			if e == "GetWorkerForUpdate" || e == "LockOwnedRunForCard" {
				t.Fatalf("a row lock was taken for an absent run: %v", *log)
			}
		}
	})
	t.Run("run lock", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		tx.rowErr = map[string]error{"LockOwnedRunForCard": pgx.ErrNoRows}
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		ran, err := runCardTx(s, true, nil, noopCardFn)
		if !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrGateTxNotStarted) || ran {
			t.Fatalf("err = %v ran = %v, want ErrRunNotFound and fn not run", err, ran)
		}
	})
	t.Run("presser link", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		tx.rowErr = map[string]error{"LockSlackActorForShare": pgx.ErrNoRows}
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		ran, err := runCardTx(s, true, nil, noopCardFn)
		if !errors.Is(err, ErrRunNotFound) || errors.Is(err, ErrGateTxNotStarted) || ran {
			t.Fatalf("err = %v ran = %v, want ErrRunNotFound and fn not run", err, ran)
		}
	})
}

// The anchor check runs after the run lock and before the owner's link; no anchor row is a moved
// card, and fn does not run.
func TestRunLockedCardTxMissingAnchorIsMoved(t *testing.T) {
	tx, log := newCardFakeTx()
	tx.rowErr = map[string]error{"LockSlackRunMessageForUpdate": pgx.ErrNoRows}
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	ran, err := runCardTx(s, true, nil, noopCardFn)
	if !errors.Is(err, ErrCardAnchorMoved) || errors.Is(err, ErrGateTxNotStarted) || ran {
		t.Fatalf("err = %v ran = %v, want ErrCardAnchorMoved and fn not run", err, ran)
	}
	for _, e := range *log {
		if e == "LockSlackActorForShare" {
			t.Fatalf("the owner's row was locked after the anchor refused: %v", *log)
		}
	}
}

// Every failure before COMMIT that is not a typed refusal is a definite not-written outcome with its
// cause still reachable, and fn never runs for a setup failure.
func TestRunLockedCardTxSetupFailuresAreNotStarted(t *testing.T) {
	lockWait := &pgconn.PgError{Code: "55P03"}
	deadlock := &pgconn.PgError{Code: "40P01"}
	statementTimeout := &pgconn.PgError{Code: "57014"}
	cases := map[string]struct {
		beginErr error
		execErr  map[string]error
		rowErr   map[string]error
		before   func(context.Context, pgx.Tx) error
		fnErr    error
		want     error
		fnRuns   bool
	}{
		"begin":               {beginErr: errors.New("begin failed")},
		"isolation":           {execErr: map[string]error{"ISOLATION": errors.New("exec failed")}},
		"session bounds":      {execErr: map[string]error{"set_config": statementTimeout}, want: statementTimeout},
		"before row locks":    {before: func(context.Context, pgx.Tx) error { return lockWait }, want: lockWait},
		"worker read":         {rowErr: map[string]error{"GetRunWorkerRef": errors.New("read failed")}},
		"run lock wait":       {rowErr: map[string]error{"LockOwnedRunForCard": lockWait}, want: lockWait},
		"anchor deadlock":     {rowErr: map[string]error{"LockSlackRunMessageForUpdate": deadlock}, want: deadlock},
		"owner lock timeout":  {rowErr: map[string]error{"LockSlackActorForShare": lockWait}, want: lockWait},
		"fn unclassified":     {fnErr: errors.New("write failed"), fnRuns: true},
		"fn statement cancel": {fnErr: statementTimeout, want: statementTimeout, fnRuns: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tx, _ := newCardFakeTx()
			tx.execErr, tx.rowErr = tc.execErr, tc.rowErr
			s := &Service{txBeginner: cardFakeBeginner{tx: tx, err: tc.beginErr}}
			ran, err := runCardTx(s, true, tc.before, func(context.Context, pgx.Tx, *store.Queries, store.Run) error { return tc.fnErr })
			if !errors.Is(err, ErrGateTxNotStarted) {
				t.Fatalf("err = %v, want ErrGateTxNotStarted", err)
			}
			if errors.Is(err, ErrCommitUncertain) {
				t.Fatalf("a failure before COMMIT must not be uncertain: %v", err)
			}
			want := tc.want
			if tc.fnErr != nil {
				want = tc.fnErr
			}
			if want != nil && !errors.Is(err, want) {
				t.Fatalf("err = %v, want the cause %v reachable", err, want)
			}
			if pgWant, ok := want.(*pgconn.PgError); ok {
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != pgWant.Code {
					t.Fatalf("err = %v, want *pgconn.PgError %s reachable through errors.As", err, pgWant.Code)
				}
			}
			if ran != tc.fnRuns {
				t.Fatalf("fn ran = %v, want %v", ran, tc.fnRuns)
			}
			if tx.committed {
				t.Fatal("a failed transaction committed")
			}
		})
	}
}

// The typed refusals an fn can return reach the caller unchanged, so the handler can name them.
func TestRunLockedCardTxPassesTypedErrorsThrough(t *testing.T) {
	for name, typed := range map[string]error{
		"terminal":        ErrRunTerminal,
		"pending outcome": ErrOutcomePendingConfirmationRequired,
		"eval trial":      ErrEvalInputNotAllowed,
		"anchor moved":    ErrCardAnchorMoved,
		"invalidated":     ErrCardDeliveryInvalidated,
		"retry":           ErrCardRetry,
		"run not found":   ErrRunNotFound,
		// The card Extend's decisions (ExtendFromCard).
		"extend stale":          ErrExtendStale,
		"extend mode changed":   ErrExtendModeChanged,
		"extend fresh resume":   ErrExtendFreshResume,
		"card value invalid":    ErrCardValueInvalid,
		"extend not timed":      ErrExtendNotTimed,
		"extend disabled":       ErrExtendDisabled,
		"extension limit":       ErrExtensionLimitReached,
		"base attestation held": ErrBaseAttestationHeld,
	} {
		t.Run(name, func(t *testing.T) {
			tx, _ := newCardFakeTx()
			s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
			_, err := runCardTx(s, true, nil, func(context.Context, pgx.Tx, *store.Queries, store.Run) error { return typed })
			if err != typed {
				t.Fatalf("err = %v, want %v unchanged", err, typed)
			}
			if tx.committed {
				t.Fatal("a refused card committed")
			}
		})
	}
	t.Run("beforeRowLocks", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		_, err := runCardTx(s, true, func(context.Context, pgx.Tx) error { return ErrRunTerminal }, noopCardFn)
		if err != ErrRunTerminal {
			t.Fatalf("err = %v, want ErrRunTerminal unchanged", err)
		}
	})
}

// COMMIT is the one uncertain step, and it is attempted once.
func TestRunLockedCardTxCommitErrorIsUncertain(t *testing.T) {
	boom := &pgconn.PgError{Code: "40001"}
	tx, log := newCardFakeTx()
	tx.commitErr = boom
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	ran, err := runCardTx(s, true, nil, noopCardFn)
	if !ran || !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, boom) || errors.Is(err, ErrGateTxNotStarted) {
		t.Fatalf("ran = %v err = %v, want ErrCommitUncertain wrapping the COMMIT error", ran, err)
	}
	commits := 0
	for _, e := range *log {
		if e == "commit" {
			commits++
		}
	}
	if commits != 1 {
		t.Fatalf("COMMIT attempted %d times, want once (log %v)", commits, *log)
	}
}

// The rollback of a transaction that did not commit runs on a context detached from the request:
// a press whose context was cancelled still sends its ROLLBACK, bounded by a deadline.
func TestRunLockedCardTxRollsBackOnADetachedContext(t *testing.T) {
	tx, _ := newCardFakeTx()
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	ctx, cancel := context.WithCancel(context.Background())
	err := s.runLockedCardTx(ctx, uuid.New(), uuid.New(), emptyCardAnchor, true,
		func(ctx context.Context, _ pgx.Tx) error {
			cancel()
			return ctx.Err()
		}, noopCardFn)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrGateTxNotStarted) {
		t.Fatalf("err = %v, want ErrGateTxNotStarted wrapping context.Canceled", err)
	}
	if tx.rollbackCalls != 1 {
		t.Fatalf("rollback calls = %d, want 1", tx.rollbackCalls)
	}
	if tx.rollbackCtxErr != nil {
		t.Fatalf("the rollback ran on a cancelled context: %v", tx.rollbackCtxErr)
	}
	if !tx.rollbackHasDeadline {
		t.Fatal("the rollback context has no deadline")
	}
}

// Without transaction support the card path refuses to run its write unlocked.
func TestRunLockedCardTxWithoutTransactionSupportFailsClosed(t *testing.T) {
	s := &Service{}
	ran, err := runCardTx(s, true, nil, noopCardFn)
	if !errors.Is(err, ErrGateTxNotStarted) || ran {
		t.Fatalf("err = %v ran = %v, want ErrGateTxNotStarted and fn not run", err, ran)
	}
	_, err = s.CancelFromCard(context.Background(), uuid.New(), uuid.New(), "cancelled from Slack", emptyCardAnchor)
	if !errors.Is(err, ErrGateTxNotStarted) {
		t.Fatalf("CancelFromCard without transaction support = %v, want ErrGateTxNotStarted", err)
	}
}

// A BEGIN failure of the Cancel entry is a definite not-started outcome, not a refusal.
func TestCancelFromCardBeginFailureIsNotStarted(t *testing.T) {
	boom := errors.New("begin refused")
	s := &Service{txBeginner: cardFakeBeginner{err: boom}}
	committed := 0
	_, err := s.CancelFromCard(context.Background(), uuid.New(), uuid.New(), "cancelled from Slack",
		CardAnchor{ChannelID: "D1", RootTS: "1.1", PresserSlackID: "U1", OnCommitted: func() { committed++ }})
	if !errors.Is(err, ErrGateTxNotStarted) || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want ErrGateTxNotStarted wrapping the begin error", err)
	}
	if committed != 0 {
		t.Fatalf("OnCommitted ran %d times for a press that never began", committed)
	}
}

// The anchor precondition: no anchor row is a moved card; any other lookup error is returned as it
// is, never as a moved card.
func TestSlackCardPreconditionLookupErrors(t *testing.T) {
	check := SlackCardPrecondition("D1", "1.1")
	tx, _ := newCardFakeTx()
	tx.rowErr = map[string]error{"LockSlackRunMessageForUpdate": pgx.ErrNoRows}
	if err := check(context.Background(), store.New(tx), store.Run{ID: uuid.New()}); !errors.Is(err, ErrCardAnchorMoved) {
		t.Fatalf("no anchor row = %v, want ErrCardAnchorMoved", err)
	}
	boom := &pgconn.PgError{Code: "55P03"}
	tx.rowErr = map[string]error{"LockSlackRunMessageForUpdate": boom}
	err := check(context.Background(), store.New(tx), store.Run{ID: uuid.New()})
	if errors.Is(err, ErrCardAnchorMoved) || !errors.Is(err, boom) {
		t.Fatalf("lookup failure = %v, want the store error unchanged", err)
	}
	// The scanned anchor is the zero row (empty coordinates), which names neither D1 nor 1.1.
	tx.rowErr = nil
	if err := check(context.Background(), store.New(tx), store.Run{ID: uuid.New()}); !errors.Is(err, ErrCardAnchorMoved) {
		t.Fatalf("an anchor with other coordinates = %v, want ErrCardAnchorMoved", err)
	}
}

// The moved-card and invalidated-card refusals are different errors.
func TestCardAnchorErrorsAreDistinct(t *testing.T) {
	if errors.Is(ErrCardAnchorMoved, ErrCardDeliveryInvalidated) || errors.Is(ErrCardDeliveryInvalidated, ErrCardAnchorMoved) {
		t.Fatal("ErrCardAnchorMoved and ErrCardDeliveryInvalidated must be distinguishable")
	}
}

// A failed isolation statement is rolled back by the helper itself, on a context that is live even
// though the operation context (and the request context) are already cancelled, and the caller gets
// no transaction.
func TestBeginCardTxFailedIsolationRollsBackOnALiveContext(t *testing.T) {
	for name, cancelParent := range map[string]bool{"operation context cancelled": false, "request context cancelled too": true} {
		t.Run(name, func(t *testing.T) {
			tx, _ := newCardFakeTx()
			tx.honorCtx = true
			s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
			parent, cancelP := context.WithCancel(context.Background())
			defer cancelP()
			opCtx, cancelOp := context.WithCancel(parent)
			cancelOp()
			if cancelParent {
				cancelP()
			}

			got, release, err := s.beginCardTx(opCtx, parent)
			if got != nil {
				t.Fatalf("beginCardTx returned a transaction %v after its first statement failed", got)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want the cancelled context", err)
			}
			if tx.rollbackCalls != 1 {
				t.Fatalf("rollback calls = %d, want 1 (the helper owns the cleanup on failure)", tx.rollbackCalls)
			}
			if tx.rollbackCtxErr != nil || !tx.rollbackHasDeadline {
				t.Fatalf("rollback context err = %v hasDeadline = %v, want a live, bounded context", tx.rollbackCtxErr, tx.rollbackHasDeadline)
			}
			release() // the release handed back on failure does nothing
			if tx.rollbackCalls != 1 {
				t.Fatalf("rollback calls after release = %d, want still 1", tx.rollbackCalls)
			}
		})
	}
}

// release creates the rollback context when it runs. With the rollback timeout at 50 ms and the
// operation lasting 100 ms, a context created at BEGIN would be dead by the time the rollback runs.
func TestCardTxReleaseCreatesTheRollbackContextWhenItRuns(t *testing.T) {
	tx, _ := newCardFakeTx()
	tx.boundsDelay = 100 * time.Millisecond
	tx.execErr = map[string]error{"set_config": errors.New("bounds failed")}
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	s.cardTx.rollbackTimeout = 50 * time.Millisecond

	started := time.Now()
	_, err := runCardTx(s, true, nil, noopCardFn)
	returned := time.Now()
	if !errors.Is(err, ErrGateTxNotStarted) {
		t.Fatalf("err = %v, want ErrGateTxNotStarted", err)
	}
	if tx.rollbackCalls != 1 {
		t.Fatalf("rollback calls = %d, want 1", tx.rollbackCalls)
	}
	if tx.rollbackCtxErr != nil {
		t.Fatalf("the rollback ran on a dead context: %v", tx.rollbackCtxErr)
	}
	if !tx.rollbackHasDeadline {
		t.Fatal("the rollback context has no deadline")
	}
	if !tx.rollbackDeadline.After(started.Add(100 * time.Millisecond)) {
		t.Fatalf("rollback deadline %v is not after the operation's 100ms (started %v): the context was created before release ran", tx.rollbackDeadline, started)
	}
	if tx.rollbackDeadline.After(returned.Add(50 * time.Millisecond)) {
		t.Fatalf("rollback deadline %v is later than release time + 50ms (returned %v)", tx.rollbackDeadline, returned)
	}
}

// release is idempotent, and it does nothing once COMMIT was attempted (the transaction is over:
// committed, or its connection closed by pgx).
func TestCardTxReleaseIsIdempotentAndSilentAfterCommit(t *testing.T) {
	t.Run("twice", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		_, release, err := s.beginCardTx(context.Background(), context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release()
		release()
		if tx.rollbackCalls != 1 {
			t.Fatalf("rollback calls = %d, want 1", tx.rollbackCalls)
		}
	})
	t.Run("committed", func(t *testing.T) {
		tx, log := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		if _, err := runCardTx(s, true, nil, noopCardFn); err != nil {
			t.Fatal(err)
		}
		if tx.rollbackCalls != 0 || !tx.committed {
			t.Fatalf("rollback calls = %d committed = %v (log %v), want a commit and no rollback", tx.rollbackCalls, tx.committed, *log)
		}
	})
	t.Run("commit failed", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		tx.commitErr = &pgconn.PgError{Code: "40001"}
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		if _, err := runCardTx(s, true, nil, noopCardFn); !errors.Is(err, ErrCommitUncertain) {
			t.Fatalf("err = %v, want ErrCommitUncertain", err)
		}
		if tx.rollbackCalls != 0 {
			t.Fatalf("rollback calls = %d after a COMMIT attempt, want 0", tx.rollbackCalls)
		}
	})
}

// Every statement of the press, BEGIN through COMMIT, and every step the transaction hands the
// operation context to (the before-lock step, the function, the before-commit hook) runs on the
// operation context: it carries the operation deadline, which the request context here does not, and
// it is cancelled when the press returns, while the request context is still live. The fake
// transaction records the context each statement was sent on, so a statement moved onto the request
// context fails here.
func TestRunLockedCardTxRunsOnTheOperationContext(t *testing.T) {
	tx, _ := newCardFakeTx()
	tx.probe = pgtype.UUID{Bytes: uuid.New(), Valid: true} // the press locks the run's worker too
	tx.runWorker = tx.probe
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	s.cardTx.beforeCommit = func(ctx context.Context, _ *store.Queries) error { tx.at("beforeCommit", ctx); return nil }
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	before := time.Now()
	err := s.runLockedCardTx(req, uuid.New(), uuid.New(), emptyCardAnchor, true,
		func(ctx context.Context, _ pgx.Tx) error { tx.at("beforeRowLocks", ctx); return nil },
		func(ctx context.Context, _ pgx.Tx, _ *store.Queries, _ store.Run) error { tx.at("fn", ctx); return nil })
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, c := range tx.stmtCtxs {
		got = append(got, c.label)
	}
	want := []string{
		"begin", "isolation", "set_config", "beforeRowLocks",
		"GetRunWorkerRef", "GetWorkerForUpdate", "LockOwnedRunForCard", "LockSlackRunMessageForUpdate", "LockSlackActorForShare",
		"fn", "beforeCommit", "commit",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("contexts were recorded for %v, want %v", got, want)
	}
	// The operation context is created after before and before after, so its deadline lies in
	// [before + timeout, after + timeout]; the request context has no deadline at all.
	lo, hi := before.Add(cardTxOperationTimeout), after.Add(cardTxOperationTimeout)
	for _, c := range tx.stmtCtxs {
		if dl, ok := c.ctx.Deadline(); !ok || dl.Before(lo) || dl.After(hi) {
			t.Errorf("%s ran on a context with deadline %v (set %v), want the operation deadline in [%v, %v]", c.label, dl, ok, lo, hi)
		}
		if c.ctx.Err() == nil {
			t.Errorf("%s ran on a context that is still live after the press returned: not the operation context", c.label)
		}
	}
	if req.Err() != nil {
		t.Fatalf("the request context ended with the press: %v", req.Err())
	}
	if cardTxOperationTimeout != 10*time.Second || cardTxRollbackTimeout != 5*time.Second {
		t.Fatalf("production timeouts changed: operation %v rollback %v", cardTxOperationTimeout, cardTxRollbackTimeout)
	}
}

// The beforeCommit hook runs after fn and immediately before COMMIT; an error from it aborts with
// nothing written, and it never runs when an earlier step failed.
func TestRunLockedCardTxBeforeCommitHook(t *testing.T) {
	t.Run("order", func(t *testing.T) {
		tx, log := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		s.cardTx.beforeCommit = func(context.Context, *store.Queries) error { tx.record("beforeCommit"); return nil }
		if _, err := runCardTx(s, true, nil, func(context.Context, pgx.Tx, *store.Queries, store.Run) error {
			tx.record("fn")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		n := len(*log)
		if n < 3 || (*log)[n-3] != "fn" || (*log)[n-2] != "beforeCommit" || (*log)[n-1] != "commit" {
			t.Fatalf("log tail = %v, want fn, beforeCommit, commit", *log)
		}
	})
	t.Run("error aborts", func(t *testing.T) {
		boom := errors.New("hook failed")
		tx, _ := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		s.cardTx.beforeCommit = func(context.Context, *store.Queries) error { return boom }
		ran, err := runCardTx(s, true, nil, noopCardFn)
		if !ran || !errors.Is(err, ErrGateTxNotStarted) || !errors.Is(err, boom) || errors.Is(err, ErrCommitUncertain) {
			t.Fatalf("ran = %v err = %v, want ErrGateTxNotStarted wrapping the hook error", ran, err)
		}
		if tx.committed || tx.rollbackCalls != 1 || tx.rollbackCtxErr != nil {
			t.Fatalf("committed = %v rollbacks = %d rollback ctx err = %v, want a live rollback and no commit", tx.committed, tx.rollbackCalls, tx.rollbackCtxErr)
		}
	})
	t.Run("not reached after a failure", func(t *testing.T) {
		tx, _ := newCardFakeTx()
		s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
		called := false
		s.cardTx.beforeCommit = func(context.Context, *store.Queries) error { called = true; return nil }
		if _, err := runCardTx(s, true, nil, func(context.Context, pgx.Tx, *store.Queries, store.Run) error { return ErrRunTerminal }); err != ErrRunTerminal {
			t.Fatalf("err = %v, want ErrRunTerminal", err)
		}
		if called {
			t.Fatal("beforeCommit ran for a press whose function failed")
		}
	})
}

// COMMIT is not sent on an operation context that is already done: the press is a definite
// not-written outcome and the rollback runs on a live context.
func TestRunLockedCardTxDoesNotCommitOnADeadContext(t *testing.T) {
	tx, log := newCardFakeTx()
	s := &Service{txBeginner: cardFakeBeginner{tx: tx}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.cardTx.beforeCommit = func(context.Context, *store.Queries) error { cancel(); return nil }
	err := s.runLockedCardTx(ctx, uuid.New(), uuid.New(), emptyCardAnchor, true, nil, noopCardFn)
	if !errors.Is(err, ErrGateTxNotStarted) || !errors.Is(err, context.Canceled) || errors.Is(err, ErrCommitUncertain) {
		t.Fatalf("err = %v, want ErrGateTxNotStarted wrapping context.Canceled", err)
	}
	for _, e := range *log {
		if e == "commit" {
			t.Fatalf("COMMIT was sent on a dead context: %v", *log)
		}
	}
	if tx.rollbackCalls != 1 || tx.rollbackCtxErr != nil {
		t.Fatalf("rollbacks = %d ctx err = %v, want one rollback on a live context", tx.rollbackCalls, tx.rollbackCtxErr)
	}
}
