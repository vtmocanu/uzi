package workersvc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Slack plan-gate claim seam (PRD #4847 m4). A Slack gate decision first CLAIMS the anchor
// (store.ClaimSlackRunGate), then writes its verdict input through SubmitInputOptions with a
// Precondition (SlackGatePrecondition) and the claim id as ClientRef, and finally settles,
// restores or clears the claim. The write path and the reconciler both lock the anchor row, so
// a late writer whose claim was restored or replaced is refused with no input written.
//
// The same file holds the live run card's Cancel (PRD #4846): submitClaimedGate routes a `cancel`
// that carries SubmitInputOptions.CardAnchor to submitCardCancel, which runs in runLockedCardTx.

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
	// reject_plan and revise_plan, and CardAnchor on any kind but a plain `cancel` (a card
	// cancel carries no Precondition, ClientRef, PostWrite, ExpectedGateRevision,
	// Reconciliation, DiscardPendingOutcome, OverrideCapabilities or agent selection, so a
	// `cancel` that carries Precondition or ClientRef instead of a CardAnchor is refused too).
	ErrGateClaimNotApplicable = errors.New("a gate claim applies only to approve_plan, reject_plan and revise_plan, and a card anchor only to cancel")
	// ErrGateTxNotStarted wraps a failure of the claimed gate transaction's setup (BEGIN, the
	// SET LOCAL timeouts, a lock taken before the row locks, or the worker and run row locks)
	// before anything was written. It is a definite not-written outcome, unlike an error from
	// COMMIT.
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

// submitClaimedGate is the Slack path of submitInput (opts.Precondition, opts.ClientRef or
// opts.CardAnchor set). approve_plan rides admitApproval; reject_plan and revise_plan ride one
// run-locked transaction; `cancel` rides the live run card's transaction (submitCardCancel) and only
// with a CardAnchor. A unique violation on the client_ref index means this claim's verdict already
// landed (an earlier attempt committed); it is answered from a new transaction as success with
// SubmitInputResult.AlreadyLanded set. Every other kind, a CardAnchor on a gate verdict, and a
// card cancel carrying any other claim option are ErrGateClaimNotApplicable.
func (s *Service) submitClaimedGate(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *AgentSelection, opts SubmitInputOptions) (SubmitInputResult, error) {
	var (
		res SubmitInputResult
		err error
	)
	switch kind {
	case "approve_plan":
		if opts.CardAnchor != nil {
			return SubmitInputResult{}, ErrGateClaimNotApplicable
		}
		res, err = s.admitApproval(ctx, userID, runID, body, sel, opts)
	case "reject_plan", "revise_plan":
		if opts.CardAnchor != nil {
			return SubmitInputResult{}, ErrGateClaimNotApplicable
		}
		if sel != nil {
			return SubmitInputResult{}, fmt.Errorf("%w: an agent selection is only valid when approving a plan", ErrInvalidSelection)
		}
		res, err = s.submitClaimedVerdict(ctx, userID, runID, kind, body, opts)
	case "cancel":
		if !isPlainCardCancel(sel, opts) {
			return SubmitInputResult{}, ErrGateClaimNotApplicable
		}
		// The card cancel has no client_ref, so the unique-violation answer below never applies.
		return s.submitCardCancel(ctx, userID, runID, body, opts)
	default:
		return SubmitInputResult{}, ErrGateClaimNotApplicable
	}
	if err != nil && opts.ClientRef != uuid.Nil && isClientRefConflict(err) {
		return s.landedByClientRef(ctx, runID, opts.ClientRef)
	}
	return res, err
}

// isPlainCardCancel reports whether (sel, opts) are exactly a live run card Cancel: a CardAnchor and
// no other bypass or claim option. Everything else a cancel can carry (the pending-outcome discard,
// a client_ref, an expected gate revision, a post-write hook, another precondition, a reconciliation,
// the capability override, an approval-only digest or semantic approval, an agent selection) belongs
// to another path, so the card never silently drops one.
func isPlainCardCancel(sel *AgentSelection, opts SubmitInputOptions) bool {
	return opts.CardAnchor != nil && sel == nil &&
		!opts.DiscardPendingOutcome && !opts.OverrideCapabilities &&
		opts.ClientRef == uuid.Nil && opts.ExpectedGateRevision == nil &&
		opts.PostWrite == nil && opts.Precondition == nil && opts.Reconciliation == nil &&
		opts.SemanticApproval == nil && opts.ExpectedResetStateDigest == ""
}

// submitCardCancel writes the live run card's Cancel (PRD #4846) in ONE run-locked card
// transaction (runLockedCardTx with the worker lock, no settings lock). Under the worker, run,
// anchor and users locks it requires the anchor to still name the card (SlackCardPrecondition:
// ErrCardAnchorMoved), the presser to still be the owner's confirmed, active, notify-on Slack link
// (LockSlackActorForShare: ErrRunNotFound when it is not) and the run not to be an eval trial
// (ErrEvalInputNotAllowed), then runs the unchanged cancel branch of submitInputForRun on the
// tx-bound facade. That branch refuses a pending terminal outcome
// (ErrOutcomePendingConfirmationRequired: the inner options never carry DiscardPendingOutcome),
// cancels a run without a live poller server-side, and stamps stop_kind and stop_reason plus one
// cancel input for a run with a live poller. The server-side terminal fan-out is captured through
// fanOutSink and runs on the OUTER service only after COMMIT succeeded; any other result skips it.
// body is the cancel reason.
func (s *Service) submitCardCancel(ctx context.Context, userID, runID uuid.UUID, body string, opts SubmitInputOptions) (SubmitInputResult, error) {
	anchor := *opts.CardAnchor
	precondition := SlackCardPrecondition(anchor.ChannelID, anchor.RootTS)
	var (
		res    SubmitInputResult
		fanOut func(*Service)
	)
	err := s.runLockedCardTx(ctx, userID, runID, true, nil, func(ctx context.Context, _ pgx.Tx, q *store.Queries, run store.Run) error {
		fanOut = nil
		if err := precondition(ctx, q, run); err != nil {
			return err
		}
		// The users row is the LAST row lock (worker, run, anchor, users): it is held FOR SHARE to
		// COMMIT, so a link revocation either committed before this statement (no row) or waits.
		_, err := q.LockSlackActorForShare(ctx, store.LockSlackActorForShareParams{
			OwnerID: userID, PresserSlackID: pgconv.TextOrNull(anchor.PresserSlackID),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRunNotFound
		}
		if err != nil {
			return err
		}
		if run.Kind == runkind.EvalTrial {
			return ErrEvalInputNotAllowed
		}
		inner := SubmitInputOptions{fanOutSink: &fanOut}
		r, err := s.boundClaimControlService(q).submitInputForRun(ctx, userID, runID, run, "cancel", body, nil, inner)
		if err != nil {
			return err
		}
		res = r
		return nil
	})
	if err != nil {
		return SubmitInputResult{}, err
	}
	// Committed: from here the cancel is a success whatever the fan-out does.
	if fanOut != nil {
		fanOut(s)
	}
	return res, nil
}

// runLockedCardTx runs fn in ONE READ COMMITTED transaction (lock_timeout 2s, statement_timeout 5s)
// that takes its row locks in the canonical order, so a Slack card press decides on the same
// committed state it writes under (PRD #4846 D16). Inside the transaction:
//
//  1. BEGIN, READ COMMITTED, setClaimedGateTimeouts;
//  2. beforeRowLocks, when set, before any row lock (a Slack card Extend passes
//     store.LockSettingsAdmission here; Cancel passes nil and takes no settings lock). A failure is
//     ErrGateTxNotStarted;
//  3. when lockWorker is set: GetRunWorkerRef (an owner-scoped read used ONLY to order the locks;
//     no row is ErrRunNotFound), then GetWorkerForUpdate on the observed worker (no row counts as
//     "moved");
//  4. GetRunByIDForUpdate, the one decision read (no row is ErrRunNotFound; another owner's run and
//     a cross_check run are ErrRunNotFound too);
//  5. when lockWorker is set and the locked run's worker is not the observed one (or the observed
//     worker row was gone): the transaction is rolled back and the WHOLE sequence repeats ONCE in a
//     NEW transaction. The locks are never re-taken inside the same transaction, which would invert
//     worker -> run; a second mismatch is ErrCardRetry;
//  6. fn, then COMMIT through commitGateTx: every COMMIT error wraps ErrCommitUncertain.
//
// A failure of steps 1 to 4 is ErrGateTxNotStarted (a definite not-written outcome; the cause, a
// pgconn.PgError such as 55P03 or 40P01 included, stays reachable through errors.As). An error from
// fn is returned as is. fn runs at most once, only on the attempt whose locks matched. The caller
// runs any post-commit fan-out on the outer service after this returns nil.
func (s *Service) runLockedCardTx(ctx context.Context, userID, runID uuid.UUID, lockWorker bool,
	beforeRowLocks func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run) error,
) error {
	beginner := s.txBeginner
	if beginner == nil {
		beginner, _ = s.q.(TxBeginner)
	}
	if beginner == nil {
		return errors.New("card submission requires transaction support")
	}
	attempts := 1
	if lockWorker {
		attempts = 2
	}
	for range attempts {
		moved, err := runLockedCardTxOnce(ctx, beginner, userID, runID, lockWorker, beforeRowLocks, fn)
		if err != nil || !moved {
			return err
		}
	}
	return ErrCardRetry
}

// runLockedCardTxOnce is one transaction of runLockedCardTx. It reports moved=true, having written
// nothing and rolled back, when lockWorker is set and the run's worker changed between the unlocked
// worker read and the run lock.
func runLockedCardTxOnce(ctx context.Context, beginner TxBeginner, userID, runID uuid.UUID, lockWorker bool,
	beforeRowLocks func(ctx context.Context, tx pgx.Tx) error,
	fn func(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run) error,
) (moved bool, err error) {
	opener := &Service{txBeginner: beginner}
	tx, err := opener.beginReadCommitted(ctx)
	if err != nil {
		return false, gateTxNotStarted(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := setClaimedGateTimeouts(ctx, tx); err != nil {
		return false, gateTxNotStarted(err)
	}
	if beforeRowLocks != nil {
		if err := beforeRowLocks(ctx, tx); err != nil {
			return false, gateTxNotStarted(err)
		}
	}
	q := store.New(tx)
	var observed pgtype.UUID
	workerGone := false
	if lockWorker {
		observed, err = q.GetRunWorkerRef(ctx, store.GetRunWorkerRefParams{ID: runID, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, ErrRunNotFound
		}
		if err != nil {
			return false, gateTxNotStarted(err)
		}
		if observed.Valid {
			// The worker row is locked BEFORE the run row (workers, then runs, then users: the
			// order every lease writer and the stale-worker passes use), so a lease or overflow
			// writer either committed before the run is read below or waits for our COMMIT.
			if _, err := q.GetWorkerForUpdate(ctx, uuid.UUID(observed.Bytes)); errors.Is(err, pgx.ErrNoRows) {
				workerGone = true
			} else if err != nil {
				return false, gateTxNotStarted(err)
			}
		}
	}
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrRunNotFound
	}
	if err != nil {
		return false, gateTxNotStarted(err)
	}
	if run.UserID != userID || run.Kind == runkind.CrossCheck {
		return false, ErrRunNotFound
	}
	if lockWorker && (workerGone || run.WorkerID.Valid != observed.Valid || (observed.Valid && run.WorkerID.Bytes != observed.Bytes)) {
		return true, nil
	}
	if err := fn(ctx, tx, q, run); err != nil {
		return false, err
	}
	if err := commitGateTx(ctx, tx, true); err != nil {
		return false, err
	}
	return false, nil
}

// submitClaimedVerdict writes a reject_plan or revise_plan verdict in ONE read-committed,
// run-locked transaction (lock order: run, then the anchor inside Precondition). The server-side
// reject fan-out runs on the OUTER service only after COMMIT succeeded; any other result skips
// it. The tx-bound service has no broadcaster, so the fan-out must not run there. The live run
// card's Cancel is not a gate verdict: it has its own transaction (runLockedCardTx), which also
// locks the run's worker first.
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
	// terminal status at the claimed revision. Its own writer settles the claim right after COMMIT,
	// so a young reject claim on such a run is left to that writer (Pending) instead of being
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
