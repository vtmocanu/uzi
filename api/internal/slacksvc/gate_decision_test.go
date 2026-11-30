package slacksvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

type decisionEnv struct {
	runID uuid.UUID
	cl    *fakeClaimer
	fp    *fakePoster
	d     *gateDecider
}

func newDecisionEnv(anchor func(uuid.UUID) store.SlackRunMessage) *decisionEnv {
	e := &decisionEnv{runID: uuid.New(), fp: &fakePoster{}}
	e.cl = newFakeClaimer(anchor(e.runID))
	e.d = newGateDecider(e.cl, &fakeGateStore{cl: e.cl}, e.fp, nil, nil)
	return e
}

func (e *decisionEnv) decide(anchor store.SlackRunMessage, kind string, allowed ...string) gateResult {
	return e.d.decide(context.Background(), gateDecision{UserID: uuid.New(), Anchor: anchor, Kind: kind, Allowed: allowed})
}

// A claimant that lost says why, from the anchor as it stands now.
func TestGateDecisionLoserTexts(t *testing.T) {
	tests := []struct {
		name  string
		setup func(a *store.SlackRunMessage)
		want  string
	}{
		{"gate_ts moved on", func(a *store.SlackRunMessage) { a.GateTs = pgtype.Text{String: "newer", Valid: true} }, gatePlanReplacedText},
		{"same card, higher revision", func(a *store.SlackRunMessage) { a.GateRevision = pgtype.Int8{Int64: gateRev7 + 1, Valid: true} }, gatePlanReplacedText},
		{"a claim holds it", func(a *store.SlackRunMessage) {
			a.GateState = pgtype.Text{String: gateStateSubmitting, Valid: true}
			a.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
		}, gateSendingText},
		{"decided at this revision", func(a *store.SlackRunMessage) {
			a.GateDecidedRevision = pgtype.Int8{Int64: gateRev7, Valid: true}
		}, gateDecidedText},
		{"decided and cleared by a settle", func(a *store.SlackRunMessage) {
			a.GateTs, a.GateState = pgtype.Text{}, pgtype.Text{}
			a.GateDecidedRevision = pgtype.Int8{Int64: gateRev7, Valid: true}
		}, gateDecidedText},
		// A legacy pending gate names the reply the person owes it, not a bare "Already handled".
		{"state not allowed: legacy reject pending", func(a *store.SlackRunMessage) { a.GateState = pgtype.Text{String: gateStateRejectPending, Valid: true} }, gateRejectReplyText},
		{"state not allowed: legacy revise pending", func(a *store.SlackRunMessage) { a.GateState = pgtype.Text{String: gateStateRevisePending, Valid: true} }, gateReviseReplyText},
		{"a gate close is pending", func(a *store.SlackRunMessage) { a.GateClosePending = true }, gateNoLongerOpenText},
		{"the card's delivery was invalidated", func(a *store.SlackRunMessage) {
			a.DeliveryInvalidatedAt = pgtype.Timestamptz{Valid: true}
		}, gateCardReplacedText},
		{"cleared with no decision", func(a *store.SlackRunMessage) { a.GateTs, a.GateState = pgtype.Text{}, pgtype.Text{} }, gateHandledText},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), gateRev7) })
			stale := e.cl.Anchor() // what the handler read before the world moved
			e.cl.mutate(tc.setup)
			res := e.decide(stale, GateClaimApprove, gateStateOpen)
			if res.Outcome != gateLost || res.Notice != tc.want {
				t.Fatalf("got %+v, want a lost claim with %q", res, tc.want)
			}
			if len(e.cl.submits) != 0 || len(e.fp.updateBlocks) != 0 {
				t.Fatalf("a loser does nothing: submits=%v edits=%v", e.cl.submits, e.fp.updateBlocks)
			}
		})
	}
}

// Without a decided-fence classification the third loser text would read "Already handled": this
// pins that a decided revision is named as such, and only at or below the decided revision.
func TestGateDecisionDecidedFenceIsRevisionScoped(t *testing.T) {
	e := newDecisionEnv(func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), gateRev7) })
	e.cl.mutate(func(a *store.SlackRunMessage) { a.GateDecidedRevision = pgtype.Int8{Int64: gateRev7 - 1, Valid: true} })
	if res := e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen); res.Outcome != gateLanded {
		t.Fatalf("a revision above the decided one is claimable: %+v", res)
	}
}

func TestGateDecisionClaimErrorWritesNothing(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	e.cl.claimErr = errors.New("db down")
	res := e.decide(e.cl.Anchor(), GateClaimReject, gateStateOpen)
	if res.Outcome != gateFailed || len(e.cl.submits) != 0 || len(e.fp.updateBlocks) != 0 {
		t.Fatalf("a failed claim writes and edits nothing: %+v", res)
	}
}

// noSettle is a claimer whose settle never writes: the claim was already settled or replaced.
type noSettle struct{ *fakeClaimer }

func (noSettle) SettleGateClaim(context.Context, uuid.UUID, uuid.UUID) (store.SlackRunMessage, bool, error) {
	return store.SlackRunMessage{}, false, nil
}

// "Edit only if wrote": a settle that wrote nothing (0 rows) must not edit the card, since another
// writer owns its end state now.
func TestGateDecisionZeroRowSettleMakesNoEdit(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	e.d.claimer = noSettle{e.cl}
	if res := e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen); res.Outcome != gateLanded {
		t.Fatalf("the verdict landed: %+v", res)
	}
	if len(e.fp.updateBlocks) != 0 {
		t.Fatalf("a settle that wrote nothing must not edit the card: %+v", e.fp.updateBlocks)
	}
}

// The mirror: a settle that wrote edits.
func TestGateDecisionSettleThatWroteEdits(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen)
	if len(e.fp.updateBlocks) != 1 {
		t.Fatalf("a settle that wrote edits the card once: %+v", e.fp.updateBlocks)
	}
}

// A settle that errors leaves the claim for reconciliation and edits nothing; the verdict landed.
func TestGateDecisionSettleErrorLeavesClaim(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	e.cl.settleErr = errors.New("db down")
	res := e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen)
	if res.Outcome != gateLanded || len(e.fp.updateBlocks) != 0 || e.cl.Anchor().GateState.String != gateStateSubmitting {
		t.Fatalf("res=%+v anchor=%+v", res, e.cl.Anchor())
	}
}

// A claim that is not ours any more (the fence refused the write) is not restored and edits
// nothing.
func TestGateDecisionClaimLostAtWrite(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	e.cl.beforeSubmit = func(c *fakeClaimer, _ GateSubmitRequest) {
		c.mutate(func(a *store.SlackRunMessage) { a.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true} })
	}
	res := e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen)
	if res.Outcome != gateRefused || e.cl.restored != 0 || len(e.fp.updateBlocks) != 0 {
		t.Fatalf("res=%+v restored=%d edits=%v", res, e.cl.restored, e.fp.updateBlocks)
	}
}

// Only a claim older than 30 s is reconciled by a press, and it uses the injected clock.
func TestGateDecisionReconcilesOnlyStaleClaims(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	now := time.Now()
	e.d.now = func() time.Time { return now }
	e.cl.mutate(func(a *store.SlackRunMessage) {
		a.GateState = pgtype.Text{String: gateStateSubmitting, Valid: true}
		a.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
		a.GateClaimedAt = pgtype.Timestamptz{Time: now.Add(-gateClaimStaleAfter + time.Second), Valid: true}
	})
	if res := e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen); res.Outcome != gateLost || len(e.cl.reconciled) != 0 {
		t.Fatalf("a young claim is left to its writer: %+v reconciled=%d", res, len(e.cl.reconciled))
	}
	now = now.Add(2 * time.Second)
	e.decide(e.cl.Anchor(), GateClaimApprove, gateStateOpen)
	if len(e.cl.reconciled) != 1 {
		t.Fatalf("a claim at 30 s is reconciled: %d", len(e.cl.reconciled))
	}
}

// pgx.ErrNoRows from the anchor re-read is "Already handled", not a failure.
func TestGateDecisionLoserWithNoAnchor(t *testing.T) {
	e := newDecisionEnv(openGateAnchor)
	stale := e.cl.Anchor()
	e.cl.mutate(func(a *store.SlackRunMessage) { a.GateState = pgtype.Text{String: gateStateRejectPending, Valid: true} })
	e.d.anchors = errAnchors{pgx.ErrNoRows}
	if res := e.decide(stale, GateClaimApprove, gateStateOpen); res.Notice != gateHandledText {
		t.Fatalf("%+v", res)
	}
}

type errAnchors struct{ err error }

func (e errAnchors) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	return store.SlackRunMessage{}, e.err
}
