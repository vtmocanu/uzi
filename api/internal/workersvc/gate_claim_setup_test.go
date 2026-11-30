package workersvc

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// setupTx is a pgx.Tx whose statements fail at a chosen stage. Only the calls the claimed gate
// transaction makes before its first write are implemented.
type setupTx struct {
	pgx.Tx
	failExecContaining string
	lockErr            error
}

func (t *setupTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if t.failExecContaining != "" && containsStr(sql, t.failExecContaining) {
		return pgconn.CommandTag{}, errors.New("exec failed")
	}
	return pgconn.CommandTag{}, nil
}
func (t *setupTx) Rollback(context.Context) error { return nil }
func (t *setupTx) QueryRow(context.Context, string, ...any) pgx.Row {
	return errRow{t.lockErr}
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

func containsStr(s, sub string) bool { return strings.Contains(s, sub) }

type setupBeginner struct {
	beginErr error
	tx       *setupTx
}

func (b setupBeginner) Begin(context.Context) (pgx.Tx, error) {
	if b.beginErr != nil {
		return nil, b.beginErr
	}
	return b.tx, nil
}

// Every pre-write setup failure of the claimed gate transaction is a definite not-started
// outcome (ErrGateTxNotStarted), for approve, reject and revise alike.
func TestClaimedGateSetupFailuresAreNotStarted(t *testing.T) {
	stages := map[string]setupBeginner{
		"begin":        {beginErr: errors.New("begin failed")},
		"isolation":    {tx: &setupTx{failExecContaining: "ISOLATION"}},
		"lock_timeout": {tx: &setupTx{failExecContaining: "lock_timeout"}},
		"statement":    {tx: &setupTx{failExecContaining: "statement_timeout"}},
		"run lock":     {tx: &setupTx{lockErr: errors.New("lock failed")}},
	}
	for stage, b := range stages {
		for _, kind := range []string{"approve_plan", "reject_plan", "revise_plan"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				s := &Service{txBeginner: b}
				var sel *AgentSelection
				if kind == "approve_plan" {
					sel = &AgentSelection{Source: AgentSourceOwn, Exclusions: []string{}}
				}
				_, err := s.SubmitInputWithOptions(context.Background(), uuid.New(), uuid.New(), kind, "x", sel,
					SubmitInputOptions{ClientRef: uuid.New()})
				if !errors.Is(err, ErrGateTxNotStarted) {
					t.Fatalf("err = %v, want ErrGateTxNotStarted", err)
				}
				if errors.Is(err, ErrCommitUncertain) {
					t.Fatalf("setup failure must not be uncertain: %v", err)
				}
			})
		}
	}
}
