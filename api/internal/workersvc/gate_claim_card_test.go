package workersvc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4846 unit coverage of the live run card's Cancel seam in submitClaimedGate: which option
// combinations are admitted, that a refusal never opens a transaction, and that the card
// transaction's setup failures are definite not-written outcomes. The locking behaviour against a
// real database is in card_cancel_livedb_test.go.

// countingBeginner counts Begin calls and fails each with err, so a test can tell "refused before
// any transaction" (zero) from "admitted onto the card transaction" (one, failing at BEGIN).
type countingBeginner struct {
	begins atomic.Int32
	err    error
}

func (b *countingBeginner) Begin(context.Context) (pgx.Tx, error) {
	b.begins.Add(1)
	return nil, b.err
}

func plainCardCancelOptions() SubmitInputOptions {
	return SubmitInputOptions{CardAnchor: &CardAnchor{ChannelID: "D1", RootTS: "1.1", PresserSlackID: "U1"}}
}

// A card cancel is exactly a CardAnchor: each other claim option or bypass on a cancel is refused
// before any transaction opens.
func TestCardCancelRefusesEveryOtherOption(t *testing.T) {
	rev := int64(3)
	noop := func(context.Context, *store.Queries, store.Run) error { return nil }
	cases := map[string]struct {
		mutate func(*SubmitInputOptions)
		sel    *AgentSelection
	}{
		"discard pending outcome": {mutate: func(o *SubmitInputOptions) { o.DiscardPendingOutcome = true }},
		"client ref":              {mutate: func(o *SubmitInputOptions) { o.ClientRef = uuid.New() }},
		"expected gate revision":  {mutate: func(o *SubmitInputOptions) { o.ExpectedGateRevision = &rev }},
		"post write":              {mutate: func(o *SubmitInputOptions) { o.PostWrite = noop }},
		"precondition":            {mutate: func(o *SubmitInputOptions) { o.Precondition = noop }},
		"reconciliation":          {mutate: func(o *SubmitInputOptions) { o.Reconciliation = &apitypes.MilestoneReconciliation{} }},
		"override capabilities":   {mutate: func(o *SubmitInputOptions) { o.OverrideCapabilities = true }},
		"semantic approval":       {mutate: func(o *SubmitInputOptions) { o.SemanticApproval = &apitypes.SemanticGateApproval{} }},
		"reset state digest":      {mutate: func(o *SubmitInputOptions) { o.ExpectedResetStateDigest = "digest" }},
		"agent selection":         {mutate: func(*SubmitInputOptions) {}, sel: &AgentSelection{Source: AgentSourceOwn, Exclusions: []string{}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := &countingBeginner{err: errors.New("begin refused")}
			s := &Service{txBeginner: b}
			opts := plainCardCancelOptions()
			tc.mutate(&opts)
			_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), "cancel", "cancelled from Slack", tc.sel, opts)
			if !errors.Is(err, ErrGateClaimNotApplicable) {
				t.Fatalf("err = %v, want ErrGateClaimNotApplicable", err)
			}
			if n := b.begins.Load(); n != 0 {
				t.Fatalf("a refused card cancel opened %d transaction(s)", n)
			}
		})
	}
}

// A cancel that takes the claimed path with no CardAnchor (a Precondition or ClientRef instead) is
// refused: the claim seam belongs to the plan-gate verdicts.
func TestCancelWithoutCardAnchorIsNotApplicable(t *testing.T) {
	noop := func(context.Context, *store.Queries, store.Run) error { return nil }
	for name, opts := range map[string]SubmitInputOptions{
		"precondition": {Precondition: noop},
		"client ref":   {ClientRef: uuid.New()},
	} {
		t.Run(name, func(t *testing.T) {
			b := &countingBeginner{err: errors.New("begin refused")}
			s := &Service{txBeginner: b}
			_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), "cancel", "x", nil, opts)
			if !errors.Is(err, ErrGateClaimNotApplicable) {
				t.Fatalf("err = %v, want ErrGateClaimNotApplicable", err)
			}
			if n := b.begins.Load(); n != 0 {
				t.Fatalf("opened %d transaction(s)", n)
			}
		})
	}
}

// A CardAnchor on any kind but cancel is refused, the plan-gate verdicts included.
func TestCardAnchorOnOtherKindsIsNotApplicable(t *testing.T) {
	for _, kind := range []string{"approve_plan", "reject_plan", "revise_plan", "follow_up", "stop", "extend", "answer"} {
		t.Run(kind, func(t *testing.T) {
			b := &countingBeginner{err: errors.New("begin refused")}
			s := &Service{txBeginner: b}
			var sel *AgentSelection
			if kind == "approve_plan" {
				sel = &AgentSelection{Source: AgentSourceOwn, Exclusions: []string{}}
			}
			_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), kind, "x", sel, plainCardCancelOptions())
			if !errors.Is(err, ErrGateClaimNotApplicable) {
				t.Fatalf("err = %v, want ErrGateClaimNotApplicable", err)
			}
			if n := b.begins.Load(); n != 0 {
				t.Fatalf("opened %d transaction(s)", n)
			}
		})
	}
}

// A plain card cancel is admitted: it reaches the card transaction (one Begin), and a BEGIN failure
// is a definite not-started outcome.
func TestCardCancelIsAdmittedOntoItsTransaction(t *testing.T) {
	boom := errors.New("begin refused")
	b := &countingBeginner{err: boom}
	s := &Service{txBeginner: b}
	_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), "cancel", "cancelled from Slack", nil, plainCardCancelOptions())
	if !errors.Is(err, ErrGateTxNotStarted) || !errors.Is(err, boom) {
		t.Fatalf("err = %v, want ErrGateTxNotStarted wrapping the begin error", err)
	}
	if n := b.begins.Load(); n != 1 {
		t.Fatalf("Begin calls = %d, want 1", n)
	}
}

// Without transaction support the card cancel fails closed instead of cancelling unlocked.
func TestCardCancelWithoutTransactionSupportFailsClosed(t *testing.T) {
	s := &Service{}
	_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), "cancel", "x", nil, plainCardCancelOptions())
	if err == nil {
		t.Fatal("card cancel with no transaction support succeeded")
	}
}

// Every pre-write setup failure of the card transaction is a definite not-started outcome, and the
// lookup of an absent (or foreign) run is ErrRunNotFound.
func TestCardCancelSetupFailuresAreNotStarted(t *testing.T) {
	stages := map[string]setupBeginner{
		"begin":        {beginErr: errors.New("begin failed")},
		"isolation":    {tx: &setupTx{failExecContaining: "ISOLATION"}},
		"lock_timeout": {tx: &setupTx{failExecContaining: "lock_timeout"}},
		"statement":    {tx: &setupTx{failExecContaining: "statement_timeout"}},
		"worker read":  {tx: &setupTx{lockErr: errors.New("read failed")}},
	}
	for stage, b := range stages {
		t.Run(stage, func(t *testing.T) {
			s := &Service{txBeginner: b}
			_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), "cancel", "x", nil, plainCardCancelOptions())
			if !errors.Is(err, ErrGateTxNotStarted) {
				t.Fatalf("err = %v, want ErrGateTxNotStarted", err)
			}
			if errors.Is(err, ErrCommitUncertain) {
				t.Fatalf("setup failure must not be uncertain: %v", err)
			}
		})
	}
	t.Run("absent run", func(t *testing.T) {
		s := &Service{txBeginner: setupBeginner{tx: &setupTx{lockErr: pgx.ErrNoRows}}}
		_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), "cancel", "x", nil, plainCardCancelOptions())
		if !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("err = %v, want ErrRunNotFound", err)
		}
	})
}

// beforeRowLocks runs after the timeouts and before any row lock; its failure is a definite
// not-started outcome that keeps the cause reachable (a lock_timeout is a *pgconn.PgError 55P03),
// and fn never runs.
func TestRunLockedCardTxBeforeRowLocksFailureIsNotStarted(t *testing.T) {
	lockTimeout := &pgconn.PgError{Code: "55P03"}
	var order []string
	s := &Service{txBeginner: recordingBeginner{tx: &recordingSetupTx{log: &order}}}
	called := false
	err := s.runLockedCardTx(context.Background(), uuid.New(), uuid.New(), false,
		func(context.Context, pgx.Tx) error {
			order = append(order, "beforeRowLocks")
			return lockTimeout
		},
		func(context.Context, pgx.Tx, *store.Queries, store.Run) error {
			called = true
			return nil
		})
	var pgErr *pgconn.PgError
	if !errors.Is(err, ErrGateTxNotStarted) || !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("err = %v, want ErrGateTxNotStarted wrapping the 55P03", err)
	}
	if called {
		t.Fatal("fn ran after beforeRowLocks failed")
	}
	want := []string{"SET TRANSACTION ISOLATION LEVEL READ COMMITTED", "SET LOCAL lock_timeout = '2s'", "SET LOCAL statement_timeout = '5s'", "beforeRowLocks"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

// recordingSetupTx logs the statements Exec sees, so a test can pin the order of the setup
// statements against a caller-supplied step.
type recordingSetupTx struct {
	setupTx
	log *[]string
}

func (t *recordingSetupTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	*t.log = append(*t.log, sql)
	return t.setupTx.Exec(ctx, sql, args...)
}

type recordingBeginner struct{ tx *recordingSetupTx }

func (b recordingBeginner) Begin(context.Context) (pgx.Tx, error) { return b.tx, nil }

// The anchor precondition: no row is a moved card; any other lookup error is returned as it is
// (the caller maps lock waits), never as a moved card.
func TestSlackCardPreconditionLookupErrors(t *testing.T) {
	check := SlackCardPrecondition("D1", "1.1")
	if err := check(context.Background(), store.New(&setupTx{lockErr: pgx.ErrNoRows}), store.Run{ID: uuid.New()}); !errors.Is(err, ErrCardAnchorMoved) {
		t.Fatalf("no anchor row = %v, want ErrCardAnchorMoved", err)
	}
	boom := &pgconn.PgError{Code: "55P03"}
	err := check(context.Background(), store.New(&setupTx{lockErr: boom}), store.Run{ID: uuid.New()})
	if errors.Is(err, ErrCardAnchorMoved) || !errors.Is(err, boom) {
		t.Fatalf("lookup failure = %v, want the store error unchanged", err)
	}
}
