package workersvc

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ErrPlanRevisionPending prevents approval until the worker settles feedback.
var ErrPlanRevisionPending = errors.New("plan revision is pending; wait for the revised plan before approving")

// requireNoPendingRevision must be a new statement after GetRunByIDForUpdate,
// so READ COMMITTED observes revisions committed by a preceding lock holder.
func requireNoPendingRevision(ctx context.Context, tx pgx.Tx, run store.Run) error {
	var pending bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_user_inputs
 WHERE run_id=$1 AND kind='revise_plan' AND gate_binding='bound'
 AND gate_revision=$2 AND applied_at IS NULL
 AND disposition IS DISTINCT FROM 'superseded')`, run.ID, run.GateRevision).Scan(&pending)
	if err != nil {
		return err
	}
	if pending {
		return ErrPlanRevisionPending
	}
	return nil
}

// approvalQueries permits injected transactional stores to preserve their query
// implementation. Production binds every query to the pgx transaction.
func approvalQueries(tx pgx.Tx) Store {
	if bound, ok := tx.(interface{ ApprovalStore() Store }); ok {
		return bound.ApprovalStore()
	}
	return store.New(tx)
}

func (s *Service) admitApproval(ctx context.Context, owner, runID uuid.UUID, body string, sel *AgentSelection, opts SubmitInputOptions) (SubmitInputResult, error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return SubmitInputResult{}, errors.New("approval requires transaction support")
	}
	// Keep the transaction opener local: the bound facade must never open a nested transaction.
	opener := &Service{txBeginner: beginner}
	claimed := opts.claimedGate()
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		if claimed {
			err = gateTxNotStarted(err)
		}
		return SubmitInputResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if claimed {
		// Bound the waits before taking any lock; SET LOCAL ends with the transaction.
		if err := setClaimedGateTimeouts(ctx, tx); err != nil {
			return SubmitInputResult{}, gateTxNotStarted(err)
		}
	}
	q := approvalQueries(tx)
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SubmitInputResult{}, ErrRunNotFound
	}
	if err != nil {
		if claimed {
			err = gateTxNotStarted(err)
		}
		return SubmitInputResult{}, err
	}
	if run.UserID != owner {
		return SubmitInputResult{}, ErrRunNotFound
	}
	if claimed && run.Kind == runkind.CrossCheck {
		return SubmitInputResult{}, ErrRunNotFound
	}
	if EvalControlsRun(run.Kind) {
		return SubmitInputResult{}, ErrEvalInputNotAllowed
	}
	// Issue #5068: an approve that reaches the locked run after the plan-approval expiry terminal
	// committed (or that arrives after it) is told the plan expired, ahead of the expected-revision
	// and terminal answers: the run is cancelled and the owner must not refetch and retry.
	if run.PlanExpiredAt.Valid {
		return SubmitInputResult{}, ErrPlanExpired
	}
	// Preserve expected-revision and terminal refusal precedence.
	if opts.ExpectedGateRevision != nil {
		if err := checkExpectedGateRevision(run, *opts.ExpectedGateRevision); err != nil {
			return SubmitInputResult{}, err
		}
	}
	if opts.Precondition != nil {
		txq, ok := q.(*store.Queries)
		if !ok {
			return SubmitInputResult{}, errors.New("gate precondition requires transaction-bound queries")
		}
		if err := opts.Precondition(ctx, txq, run); err != nil {
			return SubmitInputResult{}, err
		}
	}
	if terminalStatuses[run.Status] {
		return SubmitInputResult{}, ErrRunTerminal
	}
	if err := requireNoPendingRevision(ctx, tx, run); err != nil {
		return SubmitInputResult{}, err
	}
	sel = materializeRequestedSelection(run, sel)
	locked := s.boundClaimControlService(q)
	if txq, ok := q.(*store.Queries); ok {
		presentation, coverage, loadErr := loadSemanticGate(ctx, txq, run)
		if loadErr != nil {
			return SubmitInputResult{}, loadErr
		}
		if presentation != nil {
			if s.txBeginner == nil {
				return SubmitInputResult{}, ErrSemanticGateMismatch
			}
			result, err := locked.submitSemanticApproval(ctx, tx, run, body, sel, opts, presentation, coverage)
			if err != nil {
				return SubmitInputResult{}, err
			}
			if err = runGatePostWrite(ctx, tx, run, opts); err != nil {
				return SubmitInputResult{}, err
			}
			if err = commitGateTx(ctx, tx, claimed); err != nil {
				return SubmitInputResult{}, err
			}
			return result, nil
		}
	}
	if opts.SemanticApproval != nil {
		return SubmitInputResult{}, ErrSemanticGateMismatch
	}
	result, err := locked.submitInputForRun(ctx, owner, runID, run, "approve_plan", body, sel, opts)
	if err != nil {
		return SubmitInputResult{}, err
	}
	if err := runGatePostWrite(ctx, tx, run, opts); err != nil {
		return SubmitInputResult{}, err
	}
	if err := commitGateTx(ctx, tx, claimed); err != nil {
		return SubmitInputResult{}, err
	}
	return result, nil
}
