package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeClaimer is an in-memory GateClaimer that models the anchor row the real queries guard: the
// claim is a compare-and-set on gate_ts, revision, state and the decided fence; settle, restore
// and clear are fenced on the claim id; the verdict write is refused unless the anchor still holds
// the writer's claim (the SlackGatePrecondition). The stores the handlers read serve its anchor,
// so a claim made by one handler is what the next handler's loser classification reads.
type fakeClaimer struct {
	mu     sync.Mutex
	anchor store.SlackRunMessage
	// live, when set, replaces anchor: the claimer operates on a liveStore's current row, so the
	// notifier's writes (a re-card, a swap) and the claimer's see one anchor.
	live *liveStore
	now  func() time.Time

	claims  []GateClaimRequest
	submits []GateSubmitRequest
	// landed maps a claim id to the kind (approve_plan, ...) of the input written under it.
	landed map[uuid.UUID]string

	// claimErr fails ClaimGate with no state change.
	claimErr error
	// submitErr is returned by SubmitClaimedGate after the fence check. landedAfterErr records
	// the verdict anyway: a COMMIT that failed on the wire after the server committed.
	submitErr      error
	landedAfterErr bool
	// serverRevision models the service's expected-revision check when > 0.
	serverRevision int64
	// beforeClaim runs at the start of ClaimGate, before the compare-and-set: an interleaving point
	// for a writer that acts between a handler's anchor read and its claim.
	beforeClaim func(c *fakeClaimer, req GateClaimRequest)
	// beforeSubmit runs at the start of SubmitClaimedGate, before the fence check: an
	// interleaving point for race tests.
	beforeSubmit func(c *fakeClaimer, req GateSubmitRequest)
	// afterSubmit runs after the write was decided and before the caller sees the result: the
	// window in which reconciliation can restore the claim under a slow writer.
	afterSubmit func(c *fakeClaimer, req GateSubmitRequest)

	settleErr, restoreErr error
	settled, restored     int
	cleared               int
	reconciled            []uuid.UUID
	// reconcileResult, when set, replaces the default reconciliation.
	reconcileResult func(c *fakeClaimer) (GateReconcileResult, error)
}

func newFakeClaimer(anchor store.SlackRunMessage) *fakeClaimer {
	return &fakeClaimer{anchor: anchor, now: time.Now, landed: map[uuid.UUID]string{}}
}

// newLiveClaimer is a claimer over ls's current anchor row (it follows a swap to a new row).
func newLiveClaimer(ls *liveStore) *fakeClaimer {
	return &fakeClaimer{live: ls, now: time.Now, landed: map[uuid.UUID]string{}}
}

// cur is the anchor the claimer reads and writes.
func (c *fakeClaimer) cur() *store.SlackRunMessage {
	if c.live != nil {
		return c.live.row
	}
	return &c.anchor
}

// Anchor is the current anchor row.
func (c *fakeClaimer) Anchor() store.SlackRunMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return *c.cur()
}

func (c *fakeClaimer) mutate(f func(*store.SlackRunMessage)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c.cur())
}

func (c *fakeClaimer) holds(id uuid.UUID) bool {
	return c.cur().GateState.String == gateStateSubmitting && c.cur().GateClaimID.Valid && uuid.UUID(c.cur().GateClaimID.Bytes) == id
}

func (c *fakeClaimer) clearClaim() {
	c.cur().GateClaimKind, c.cur().GateClaimPriorState = pgtype.Text{}, pgtype.Text{}
	c.cur().GateClaimedAt, c.cur().GateClaimID = pgtype.Timestamptz{}, pgtype.UUID{}
}

func (c *fakeClaimer) ClaimGate(_ context.Context, req GateClaimRequest) (store.SlackRunMessage, bool, error) {
	if c.beforeClaim != nil {
		c.beforeClaim(c, req)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claims = append(c.claims, req)
	if c.claimErr != nil {
		return store.SlackRunMessage{}, false, c.claimErr
	}
	a := *c.cur()
	allowed := false
	for _, s := range req.Allowed {
		allowed = allowed || s == a.GateState.String
	}
	rev := anchorRevision(a)
	// The same fences as store.ClaimSlackRunGate (PRD #4845): the caller's anchor coordinates, a
	// live delivery and no pending gate close.
	if a.ChannelID != req.ChannelID || a.RootTs != req.RootTS ||
		a.DeliveryInvalidatedAt.Valid || a.GateClosePending {
		return store.SlackRunMessage{}, false, nil
	}
	if !a.GateTs.Valid || a.GateTs.String != req.GateTS || rev != req.GateRevision || !a.GateState.Valid || !allowed ||
		(a.GateDecidedRevision.Valid && rev <= a.GateDecidedRevision.Int64) {
		return store.SlackRunMessage{}, false, nil
	}
	c.cur().GateClaimPriorState = a.GateState
	c.cur().GateState = pgtype.Text{String: gateStateSubmitting, Valid: true}
	c.cur().GateClaimKind = pgtype.Text{String: req.Kind, Valid: true}
	c.cur().GateClaimID = pgtype.UUID{Bytes: req.ClaimID, Valid: true}
	c.cur().GateClaimedAt = pgtype.Timestamptz{Time: c.now(), Valid: true}
	return *c.cur(), true, nil
}

func inputKindOf(kind string) string { return kind + "_plan" }

func (c *fakeClaimer) SubmitClaimedGate(_ context.Context, req GateSubmitRequest) error {
	if c.beforeSubmit != nil {
		c.beforeSubmit(c, req)
	}
	err := c.submit(req)
	if c.afterSubmit != nil {
		c.afterSubmit(c, req)
	}
	return err
}

func (c *fakeClaimer) submit(req GateSubmitRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.submits = append(c.submits, req)
	if !c.holds(req.ClaimID) {
		return fmt.Errorf("%w: %w", ErrGateNotWritten, ErrGateClaimLost)
	}
	// The write is bound to the claim's coordinates, not only its id. Order mirrors
	// SlackGatePrecondition's anchor branch: binding first, then the delivery fence. Known
	// divergence: production checks the RUN's revision first and reports a mismatch as
	// ErrGateRevisionMismatch (superseded), and a wrong run id never reaches this anchor; the
	// fake reports both as ErrGateClaimLost. Either way nothing lands, which is what this pins;
	// a handler test that depends on the refusal kind must model the run revision itself.
	if a := *c.cur(); req.RunID != a.RunID || req.ChannelID != a.ChannelID || req.RootTS != a.RootTs ||
		!a.GateTs.Valid || a.GateTs.String != req.GateTS || req.GateRevision != anchorRevision(a) {
		return fmt.Errorf("%w: %w", ErrGateNotWritten, ErrGateClaimLost)
	}
	// SlackGatePrecondition: a held claim on an invalidated delivery writes nothing.
	if c.cur().DeliveryInvalidatedAt.Valid {
		return fmt.Errorf("%w: %w", ErrGateNotWritten, ErrGateDeliveryInvalidated)
	}
	if c.serverRevision > 0 && req.ExpectedGateRevision != nil && *req.ExpectedGateRevision != c.serverRevision {
		return errors.Join(ErrGateNotWritten, ErrGateRevisionMismatch)
	}
	if c.submitErr != nil {
		if c.landedAfterErr {
			c.landed[req.ClaimID] = inputKindOf(req.Kind)
			c.cur().GateDecidedRevision = pgtype.Int8{Int64: anchorRevision(*c.cur()), Valid: true}
		}
		return c.submitErr
	}
	c.landed[req.ClaimID] = inputKindOf(req.Kind)
	// SlackGatePostWrite: the decided revision is recorded in the verdict's own transaction.
	c.cur().GateDecidedRevision = pgtype.Int8{Int64: anchorRevision(*c.cur()), Valid: true}
	return nil
}

func (c *fakeClaimer) SettleGateClaim(_ context.Context, _, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.settleErr != nil {
		return store.SlackRunMessage{}, false, c.settleErr
	}
	if !c.holds(claimID) {
		return store.SlackRunMessage{}, false, nil
	}
	c.cur().GateDecidedRevision = pgtype.Int8{Int64: anchorRevision(*c.cur()), Valid: true}
	c.cur().GateTs, c.cur().GateState = pgtype.Text{}, pgtype.Text{}
	c.cur().GateClosePending = false
	c.clearClaim()
	c.settled++
	return *c.cur(), true, nil
}

func (c *fakeClaimer) RestoreGateClaim(_ context.Context, _, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restoreErr != nil {
		return store.SlackRunMessage{}, false, c.restoreErr
	}
	if !c.holds(claimID) {
		return store.SlackRunMessage{}, false, nil
	}
	c.cur().GateState = c.cur().GateClaimPriorState
	c.clearClaim()
	c.restored++
	return *c.cur(), true, nil
}

func (c *fakeClaimer) ClearGateClaim(_ context.Context, _, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.holds(claimID) {
		return store.SlackRunMessage{}, false, nil
	}
	c.cur().GateTs, c.cur().GateState = pgtype.Text{}, pgtype.Text{}
	c.cur().GateClosePending = false
	c.clearClaim()
	c.cleared++
	return *c.cur(), true, nil
}

// ReconcileGateClaim is the default reconciliation for a run still at the gate: an input written
// under the claim id settles it; otherwise a claim at least gateClaimStaleAfter old is restored
// and a younger one is pending.
func (c *fakeClaimer) ReconcileGateClaim(ctx context.Context, runID, claimID uuid.UUID) (GateReconcileResult, error) {
	return c.reconcileAt(ctx, runID, claimID, true)
}

// reconcileAt mirrors workersvc.ReconcileSlackGateClaim: with no input, a stale claim on a run
// still awaiting approval is restored, and one on a run that left the gate is cleared (gate_ts
// and gate_state dropped, no decided revision).
func (c *fakeClaimer) reconcileAt(_ context.Context, _, claimID uuid.UUID, awaiting bool) (GateReconcileResult, error) {
	c.mu.Lock()
	c.reconciled = append(c.reconciled, claimID)
	override := c.reconcileResult
	c.mu.Unlock()
	if override != nil {
		return override(c)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.holds(claimID) {
		return GateReconcileResult{Outcome: GateReconcileNoClaim, Row: *c.cur()}, nil
	}
	claimKind := c.cur().GateClaimKind.String
	if in, ok := c.landed[claimID]; ok {
		c.cur().GateDecidedRevision = pgtype.Int8{Int64: anchorRevision(*c.cur()), Valid: true}
		c.cur().GateTs, c.cur().GateState = pgtype.Text{}, pgtype.Text{}
		c.clearClaim()
		c.settled++
		return GateReconcileResult{Outcome: GateReconcileSettled, Row: *c.cur(), ClaimKind: claimKind, InputKind: in}, nil
	}
	// workersvc.reconcileUnlanded: an invalidated anchor on a run still awaiting approval counts as
	// stale at once (its card is gone), so the swap that replaces it is not held up for 30 s.
	stale := c.cur().DeliveryInvalidatedAt.Valid && awaiting
	if !stale && c.now().Sub(c.cur().GateClaimedAt.Time) < gateClaimStaleAfter {
		return GateReconcileResult{Outcome: GateReconcilePending, Row: *c.cur(), ClaimKind: claimKind}, nil
	}
	if !awaiting {
		c.cur().GateTs, c.cur().GateState = pgtype.Text{}, pgtype.Text{}
		c.clearClaim()
		c.cleared++
		return GateReconcileResult{Outcome: GateReconcileCleared, Row: *c.cur(), ClaimKind: claimKind}, nil
	}
	c.cur().GateState = c.cur().GateClaimPriorState
	c.clearClaim()
	c.restored++
	return GateReconcileResult{Outcome: GateReconcileRestored, Row: *c.cur(), ClaimKind: claimKind}, nil
}

var _ GateClaimer = (*fakeClaimer)(nil)

// ---- the claimer seam on the shared fakes ----

var errNoClaimer = errors.New("test: no fakeClaimer wired")

func (f *fakeSubmitter) ClaimGate(ctx context.Context, req GateClaimRequest) (store.SlackRunMessage, bool, error) {
	if f.cl == nil {
		return store.SlackRunMessage{}, false, errNoClaimer
	}
	return f.cl.ClaimGate(ctx, req)
}

func (f *fakeSubmitter) SubmitClaimedGate(ctx context.Context, req GateSubmitRequest) error {
	if f.onSubmit != nil {
		f.onSubmit()
	}
	if f.cl == nil {
		return errNoClaimer
	}
	if f.currentGateRevision > 0 {
		f.cl.serverRevision = f.currentGateRevision
	}
	return f.cl.SubmitClaimedGate(ctx, req)
}

func (f *fakeSubmitter) SettleGateClaim(ctx context.Context, runID, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	if f.cl == nil {
		return store.SlackRunMessage{}, false, errNoClaimer
	}
	return f.cl.SettleGateClaim(ctx, runID, claimID)
}

func (f *fakeSubmitter) RestoreGateClaim(ctx context.Context, runID, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	if f.cl == nil {
		return store.SlackRunMessage{}, false, errNoClaimer
	}
	return f.cl.RestoreGateClaim(ctx, runID, claimID)
}

func (f *fakeSubmitter) ClearGateClaim(ctx context.Context, runID, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	if f.cl == nil {
		return store.SlackRunMessage{}, false, errNoClaimer
	}
	return f.cl.ClearGateClaim(ctx, runID, claimID)
}

// ReconcileGateClaim reconciles against the fake run's status, as production reads the run.
func (f *fakeSubmitter) ReconcileGateClaim(ctx context.Context, runID, claimID uuid.UUID) (GateReconcileResult, error) {
	if f.cl == nil {
		return GateReconcileResult{}, errNoClaimer
	}
	return f.cl.reconcileAt(ctx, runID, claimID, f.run.Status == "awaiting_approval")
}

// gateRev7 is the fixture revision the revision-bound tests stamp on an anchor.
const gateRev7 = int64(7)

// withRevision stamps a revision on an anchor row.
func withRevision(a store.SlackRunMessage, rev int64) store.SlackRunMessage {
	a.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
	return a
}

// assertNoLegacyGateVerdict fails when a gate verdict reached the service through SubmitInput or
// SubmitApproval instead of the claimed write.
func assertNoLegacyGateVerdict(t *testing.T, sub *fakeSubmitter) {
	t.Helper()
	for _, in := range sub.submitted {
		if in.kind == "revise_plan" || in.kind == "reject_plan" || in.kind == "approve_plan" {
			t.Errorf("gate verdict %q went through SubmitInput, not SubmitClaimedGate", in.kind)
		}
	}
	if len(sub.approvals) != 0 {
		t.Errorf("approvals went through SubmitApproval: %+v", sub.approvals)
	}
	if sub.cl != nil {
		for _, s := range sub.cl.submits {
			if s.ClaimID == uuid.Nil {
				t.Errorf("claimed write without a claim id: %+v", s)
			}
		}
	}
}
