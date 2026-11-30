package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Slack plan-gate claim seam (PRD #4847 m4). A Slack gate decision first CLAIMS the anchor
// (store.ClaimSlackRunGate), then writes its verdict input through SubmitInputOptions with a
// Precondition (SlackGatePrecondition) and the claim id as ClientRef, and finally settles,
// restores or clears the claim. The write path and the reconciler both lock the anchor row, so
// a late writer whose claim was restored or replaced is refused with no input written.

var (
	// ErrGateClaimLost is what SlackGatePrecondition returns when the anchor no longer holds
	// the writer's claim (restored, replaced, settled or cleared) or names another gate. Nothing
	// was written.
	ErrGateClaimLost = errors.New("the gate claim is no longer held")
	// ErrGateDeliveryInvalidated is what SlackGatePrecondition returns when the claim is still
	// held but the anchor's delivery was invalidated (PRD #4845): the card the decision was made
	// on is gone, so nothing was written and the claim stays restorable.
	ErrGateDeliveryInvalidated = errors.New("the gate card's delivery was invalidated")
	// ErrGateClaimNotApplicable refuses Precondition/ClientRef on any kind but approve_plan,
	// reject_plan and revise_plan.
	ErrGateClaimNotApplicable = errors.New("a gate claim applies only to approve_plan, reject_plan and revise_plan")
	// ErrGateTxNotStarted wraps a failure of the claimed gate transaction's setup (BEGIN, the
	// SET LOCAL timeouts, or the initial run lock) before anything was written. It is a
	// definite not-written outcome, unlike an error from COMMIT.
	ErrGateTxNotStarted = errors.New("the gate transaction did not start")
)

// gateTxNotStarted wraps a pre-write setup failure in ErrGateTxNotStarted, keeping the cause.
func gateTxNotStarted(err error) error {
	return fmt.Errorf("%w: %w", ErrGateTxNotStarted, err)
}

// gateClaimStaleAfter is how old a claim with no matching input must be before a reconciler
// restores it, so reconciliation never competes with a live request.
const gateClaimStaleAfter = 30 * time.Second

// SlackGatePrecondition builds the SubmitInputOptions.Precondition for a Slack gate verdict. Under
// the run lock it requires the run to be awaiting_approval at gateRevision (the anchor's
// COALESCE(gate_revision, 0)), then locks the run's slack_run_messages row and requires
// gate_state 'submitting', gate_claim_id == claimID, the same channel_id and root_ts (the
// anchor's coordinates), the same gate_ts and the same normalized revision. A run mismatch returns *GateRevisionMismatchError; an anchor mismatch (or a missing
// anchor) returns ErrGateClaimLost. Either refusal wrote nothing.
func SlackGatePrecondition(channelID, rootTS, gateTS string, gateRevision int64, claimID uuid.UUID) func(context.Context, *store.Queries, store.Run) error {
	return func(ctx context.Context, q *store.Queries, run store.Run) error {
		if run.Status != "awaiting_approval" || run.GateRevision != gateRevision {
			return &GateRevisionMismatchError{Expected: gateRevision, Current: run.GateRevision}
		}
		m, err := q.LockSlackRunMessageForUpdate(ctx, run.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrGateClaimLost
		}
		if err != nil {
			return err
		}
		rev := int64(0)
		if m.GateRevision.Valid {
			rev = m.GateRevision.Int64
		}
		if !m.GateState.Valid || m.GateState.String != "submitting" ||
			!m.GateClaimID.Valid || uuid.UUID(m.GateClaimID.Bytes) != claimID ||
			m.ChannelID != channelID || m.RootTs != rootTS ||
			!m.GateTs.Valid || m.GateTs.String != gateTS || rev != gateRevision {
			return ErrGateClaimLost
		}
		if m.DeliveryInvalidatedAt.Valid {
			return ErrGateDeliveryInvalidated
		}
		return nil
	}
}

// SlackGatePostWrite builds the SubmitInputOptions.PostWrite for a Slack gate verdict (PRD
// #4845): inside the verdict's own transaction, immediately before COMMIT, it records the decided
// revision on the held claim (store.RecordSlackGateDecidedRevision), so a committed verdict can
// never exist without it, whichever of the writer, the reconciler or a crash settles the claim.
// It must affect exactly one row; any other count returns ErrGateClaimLost and the transaction
// rolls back. The claim holds the anchor lock taken by SlackGatePrecondition, so the row is
// there unless the precondition was bypassed.
func SlackGatePostWrite(claimID uuid.UUID) func(context.Context, *store.Queries, store.Run) error {
	return func(ctx context.Context, q *store.Queries, run store.Run) error {
		n, err := q.RecordSlackGateDecidedRevision(ctx, store.RecordSlackGateDecidedRevisionParams{RunID: run.ID, ClaimID: claimID})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrGateClaimLost
		}
		return nil
	}
}

// runGatePostWrite runs opts.PostWrite, when set, on the claimed transaction right before COMMIT.
func runGatePostWrite(ctx context.Context, tx pgx.Tx, run store.Run, opts SubmitInputOptions) error {
	if opts.PostWrite == nil {
		return nil
	}
	return opts.PostWrite(ctx, store.New(tx), run)
}

// setClaimedGateTimeouts bounds lock and statement waits before the first lock is taken;
// SET LOCAL ends with the transaction.
func setClaimedGateTimeouts(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5s'")
	return err
}

// commitGateTx commits a gate transaction. On the claimed (Slack) path EVERY COMMIT error is
// uncertain and wraps ErrCommitUncertain, pgx.ErrTxCommitRollback and *pgconn.PgError included:
// the claim is kept and reconciliation decides by client_ref. The web and CLI path returns the
// error unchanged.
func commitGateTx(ctx context.Context, tx pgx.Tx, claimed bool) error {
	err := tx.Commit(ctx)
	if err != nil && claimed {
		return fmt.Errorf("%w: %w", ErrCommitUncertain, err)
	}
	return err
}

// submitClaimedGate is the Slack gate path of submitInput (opts.Precondition or opts.ClientRef
// set). approve_plan rides admitApproval; reject_plan and revise_plan ride one run-locked
// transaction. A unique violation on the client_ref index means this claim's verdict already
// landed (an earlier attempt committed); it is answered from a new transaction as success with
// SubmitInputResult.AlreadyLanded set.
func (s *Service) submitClaimedGate(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *AgentSelection, opts SubmitInputOptions) (SubmitInputResult, error) {
	var (
		res SubmitInputResult
		err error
	)
	switch kind {
	case "approve_plan":
		res, err = s.admitApproval(ctx, userID, runID, body, sel, opts)
	case "reject_plan", "revise_plan":
		if sel != nil {
			return SubmitInputResult{}, fmt.Errorf("%w: an agent selection is only valid when approving a plan", ErrInvalidSelection)
		}
		res, err = s.submitClaimedVerdict(ctx, userID, runID, kind, body, opts)
	default:
		return SubmitInputResult{}, ErrGateClaimNotApplicable
	}
	if err != nil && opts.ClientRef != uuid.Nil && isClientRefConflict(err) {
		return s.landedByClientRef(ctx, runID, opts.ClientRef)
	}
	return res, err
}

// submitClaimedVerdict writes a reject_plan or revise_plan verdict in ONE read-committed,
// run-locked transaction (lock order: run, then the anchor inside Precondition). The server-side
// reject fan-out runs on the OUTER service only after COMMIT succeeded; any other result skips
// it. The tx-bound service has no broadcaster, so the fan-out must not run there.
func (s *Service) submitClaimedVerdict(ctx context.Context, userID, runID uuid.UUID, kind, body string, opts SubmitInputOptions) (SubmitInputResult, error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return SubmitInputResult{}, errors.New("gate submission requires transaction support")
	}
	opener := &Service{txBeginner: beginner}
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		return SubmitInputResult{}, gateTxNotStarted(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setClaimedGateTimeouts(ctx, tx); err != nil {
		return SubmitInputResult{}, gateTxNotStarted(err)
	}
	q := store.New(tx)
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return SubmitInputResult{}, ErrRunNotFound
	}
	if err != nil {
		return SubmitInputResult{}, gateTxNotStarted(err)
	}
	if run.UserID != userID || run.Kind == runkind.CrossCheck {
		return SubmitInputResult{}, ErrRunNotFound
	}
	if opts.ExpectedGateRevision != nil {
		if err := checkExpectedGateRevision(run, *opts.ExpectedGateRevision); err != nil {
			return SubmitInputResult{}, err
		}
	}
	if opts.Precondition != nil {
		if err := opts.Precondition(ctx, q, run); err != nil {
			return SubmitInputResult{}, err
		}
	}
	var fanOut func(*Service)
	opts.fanOutSink = &fanOut
	res, err := s.boundClaimControlService(q).submitInputForRun(ctx, userID, runID, run, kind, body, nil, opts)
	if err != nil {
		return SubmitInputResult{}, err
	}
	if err := runGatePostWrite(ctx, tx, run, opts); err != nil {
		return SubmitInputResult{}, err
	}
	if err := commitGateTx(ctx, tx, true); err != nil {
		return SubmitInputResult{}, err
	}
	// Committed: from here the verdict is a success whatever the fan-out does.
	if fanOut != nil {
		fanOut(s)
	}
	return res, nil
}

// isClientRefConflict reports a unique violation on run_user_inputs_client_ref_key.
func isClientRefConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "run_user_inputs_client_ref_key"
}

// landedByClientRef answers a client_ref unique violation: the claim's input exists, so the
// verdict already landed. The lookup runs in a NEW transaction (the failed one is aborted). A
// lookup that cannot confirm the row reports ErrCommitUncertain: the claim stays for the
// reconciler.
func (s *Service) landedByClientRef(ctx context.Context, runID, clientRef uuid.UUID) (SubmitInputResult, error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return SubmitInputResult{}, fmt.Errorf("%w: no transaction support for the client_ref lookup", ErrCommitUncertain)
	}
	tx, err := beginner.Begin(ctx)
	if err != nil {
		return SubmitInputResult{}, fmt.Errorf("%w: %w", ErrCommitUncertain, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	in, err := store.New(tx).GetRunUserInputByClientRef(ctx, store.GetRunUserInputByClientRefParams{
		RunID: runID, ClientRef: pgconv.UUID(clientRef),
	})
	if err != nil {
		return SubmitInputResult{}, fmt.Errorf("%w: client_ref lookup: %w", ErrCommitUncertain, err)
	}
	return SubmitInputResult{ID: in.ID, CreatedAt: in.CreatedAt.Time, AlreadyLanded: true}, nil
}

// GateReconcileOutcome is what ReconcileSlackGateClaim did.
type GateReconcileOutcome int

const (
	// GateReconcileNoClaim: the anchor does not hold this claim id (none, settled, restored,
	// cleared or replaced). Nothing was written; the caller must not edit Slack.
	GateReconcileNoClaim GateReconcileOutcome = iota
	// GateReconcileSettled: the claim's input was found (matched by client_ref); the claim was
	// settled and the decided revision recorded. Never reported without an input.
	GateReconcileSettled
	// GateReconcileRestored: no input, the run still awaits approval at the claimed revision and
	// the claim is at least 30 s old; gate_state returned to its prior state.
	GateReconcileRestored
	// GateReconcileCleared: no input and the gate moved on (the run left awaiting_approval or
	// its revision is higher); the anchor's gate was cleared without a decided revision.
	GateReconcileCleared
	// GateReconcilePending: no input yet and the claim is younger than 30 s; left untouched.
	GateReconcilePending
)

// GateReconcileResult carries the outcome and, for every outcome that wrote one row, the anchor
// row as written (0 rows written means Outcome is NoClaim or Pending and Row is zero). The
// caller edits Slack only for Settled, Restored and Cleared.
type GateReconcileResult struct {
	Outcome GateReconcileOutcome
	Row     store.SlackRunMessage
	// ClaimKind is the claim's kind read under the anchor lock (approve, revise, reject).
	ClaimKind string
	// InputKind is the found input's kind (approve_plan, revise_plan, reject_plan) for Settled.
	InputKind string
}

// ReconcileSlackGateClaim decides a stuck claim in ONE read-committed transaction:
//
//  1. lock the anchor FOR UPDATE and require it still holds claimID;
//  2. look up the input whose client_ref is claimID;
//  3. read the run (plain read: no runs FOR UPDATE, so the lock order stays anchor only);
//  4. compare-and-set on the claim id: found settles; not found and the run is still
//     awaiting_approval at COALESCE(gate_revision, 0) restores, but only when the claim is at
//     least 30 s old by the database clock (younger reports Pending); not found and the gate
//     moved on clears, except that a reject claim younger than 30 s on a terminal run at the
//     claimed revision reports Pending (a server-side reject writes no input, so its own writer
//     settles it);
//  5. COMMIT. A COMMIT error wraps ErrCommitUncertain; the call is idempotent, so the caller
//     retries on a later event.
//
// After a successful COMMIT it also replays the run's owed server-side reject fan-out, if a
// run_reject_fanouts marker exists (issue #4868): a reject whose writer lost its COMMIT reply
// leaves the run failed with the marker as proof, and this is where a Slack-driven reject
// recovers. The replay is best-effort and never changes the result; a marker already leased by a
// live writer is left to it.
//
// The writer's SlackGatePrecondition takes the same row lock, so a write and a reconcile end in
// exactly one of: the write committed first and is found, or the reconcile restored first and
// the late writer is refused.
func (s *Service) ReconcileSlackGateClaim(ctx context.Context, runID, claimID uuid.UUID) (GateReconcileResult, error) {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return GateReconcileResult{}, errors.New("gate reconciliation requires transaction support")
	}
	opener := &Service{txBeginner: beginner}
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		return GateReconcileResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setClaimedGateTimeouts(ctx, tx); err != nil {
		return GateReconcileResult{}, err
	}
	q := store.New(tx)
	anchor, err := q.LockSlackRunMessageForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return GateReconcileResult{Outcome: GateReconcileNoClaim}, nil
	}
	if err != nil {
		return GateReconcileResult{}, err
	}
	if !anchor.GateState.Valid || anchor.GateState.String != "submitting" ||
		!anchor.GateClaimID.Valid || uuid.UUID(anchor.GateClaimID.Bytes) != claimID {
		return GateReconcileResult{Outcome: GateReconcileNoClaim}, nil
	}
	res := GateReconcileResult{ClaimKind: anchor.GateClaimKind.String}
	claimRef := pgconv.UUID(claimID)
	in, err := q.GetRunUserInputByClientRef(ctx, store.GetRunUserInputByClientRefParams{RunID: runID, ClientRef: claimRef})
	switch {
	case err == nil:
		res.InputKind = in.Kind
		res.Outcome = GateReconcileSettled
		res.Row, err = q.SettleSlackRunGateClaim(ctx, store.SettleSlackRunGateClaimParams{RunID: runID, ClaimID: claimID})
	case errors.Is(err, pgx.ErrNoRows):
		res, err = s.reconcileUnlanded(ctx, tx, q, runID, claimID, anchor, res)
	}
	if err != nil {
		return GateReconcileResult{}, err
	}
	if err := commitGateTx(ctx, tx, true); err != nil {
		return GateReconcileResult{}, err
	}
	// Committed: replay an owed server-side reject fan-out (issue #4868). Best-effort, on the outer
	// service that owns the broadcaster and lifecycle callbacks.
	if _, ferr := s.runRejectFanOut(ctx, runID); ferr != nil {
		slog.Warn("gate reconcile: reject fan-out replay", "run", runID, "error", ferr)
	}
	return res, nil
}

// reconcileUnlanded handles a claim whose client_ref input does not exist (steps 3 and 4 of
// ReconcileSlackGateClaim). The anchor lock is held by the caller.
func (s *Service) reconcileUnlanded(ctx context.Context, tx pgx.Tx, q *store.Queries, runID, claimID uuid.UUID, anchor store.SlackRunMessage, res GateReconcileResult) (GateReconcileResult, error) {
	run, err := q.GetRunByID(ctx, runID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return res, err
	}
	claimRev := int64(0)
	if anchor.GateRevision.Valid {
		claimRev = anchor.GateRevision.Int64
	}
	if err == nil && run.Status == "awaiting_approval" && run.GateRevision == claimRev {
		// An invalidated anchor (PRD #4845) counts as stale at once: its card is gone, so waiting
		// out the 30 s window would only hold up the swap that replaces it.
		old := anchor.DeliveryInvalidatedAt.Valid
		if !old {
			old, err = claimIsStale(ctx, tx, anchor)
			if err != nil {
				return res, err
			}
		}
		if !old {
			res.Outcome = GateReconcilePending
			return res, nil
		}
		res.Outcome = GateReconcileRestored
		res.Row, err = q.RestoreSlackRunGateClaim(ctx, store.RestoreSlackRunGateClaimParams{RunID: runID, ClaimID: claimID})
		return res, err
	}
	// A server-side reject (no live poller) writes no input row: it moves the run straight to a
	// terminal status at the claimed revision. Its own writer settles the claim right after COMMIT
	// and runs its terminal fan-out from the run_reject_fanouts marker (a lost COMMIT reply is replayed
	// by ReconcileSlackGateClaim itself and by the sweep), so a young reject claim on such a run is left to that writer (Pending) instead of being
	// cleared under it, which would show "no longer open" instead of "Plan rejected". Once the
	// claim is 30 s old it is cleared as any moved-on gate. Without a client_ref input the
	// reconciler never settles: a terminal run is "moved on".
	if err == nil && anchor.GateClaimKind.String == "reject" && terminalStatuses[run.Status] && run.GateRevision == claimRev {
		old, err := claimIsStale(ctx, tx, anchor)
		if err != nil {
			return res, err
		}
		if !old {
			res.Outcome = GateReconcilePending
			return res, nil
		}
	}
	res.Outcome = GateReconcileCleared
	res.Row, err = q.ClearSlackRunGateClaim(ctx, store.ClearSlackRunGateClaimParams{RunID: runID, ClaimID: claimID})
	return res, err
}

// claimIsStale reports whether the claim is at least gateClaimStaleAfter old by the database clock.
func claimIsStale(ctx context.Context, tx pgx.Tx, anchor store.SlackRunMessage) (bool, error) {
	var old bool
	err := tx.QueryRow(ctx, "SELECT now() - $1::timestamptz >= make_interval(secs => $2::double precision)", anchor.GateClaimedAt, gateClaimStaleAfter.Seconds()).Scan(&old)
	return old, err
}
