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

// PRD #4845 x #4847 M2: the anchor replacement, the close and the thread-work mirror.

// heldClaim puts a young claim of the given kind on the live anchor and returns a claimer whose
// reconcile does what res says.
func heldClaim(e *liveEnv, res func(c *fakeClaimer) (GateReconcileResult, error)) *fakeClaimer {
	row := e.ls.row
	row.GateTs, row.GateGeneration = txt("gate-v1"), pgtype.Int4{Int32: 1, Valid: true}
	row.GateState = txt(gateStateSubmitting)
	row.GateClaimKind, row.GateClaimPriorState = txt(GateClaimApprove), txt(gateStateOpen)
	row.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
	row.GateClaimedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	cl := newFakeClaimer(*row)
	cl.reconcileResult = res
	return cl
}

// A relink while a claim holds the anchor reconciles the claim BEFORE any new root is posted: a
// claim that is still held (or a notifier with no claimer) posts and swaps nothing; a settled
// claim lets the replacement proceed, and the old card is never edited.
func TestReplaceAnchorCardReconcilesAHeldClaimBeforeSendingARoot(t *testing.T) {
	relinked := func(t *testing.T, wire func(e *liveEnv) *fakeClaimer) (*liveEnv, *fakeClaimer, callMark) {
		e := newLiveEnv(t, "running")
		e.state("running")
		cl := wire(e)
		if cl != nil {
			e.n.SetGateClaimer(cl)
		}
		m := e.mark()
		e.relink("U2")
		e.state("running")
		return e, cl, m
	}

	t.Run("still held: nothing is posted or swapped", func(t *testing.T) {
		e, cl, m := relinked(t, func(e *liveEnv) *fakeClaimer {
			return heldClaim(e, func(*fakeClaimer) (GateReconcileResult, error) {
				return GateReconcileResult{Outcome: GateReconcilePending}, nil // a young claim stays
			})
		})
		if len(cl.reconciled) != 1 || cl.reconciled[0] != uuid.UUID(e.ls.row.GateClaimID.Bytes) {
			t.Fatalf("the held claim must be reconciled once by its id: %v", cl.reconciled)
		}
		if len(e.fp.blocks) != m.blocks || len(e.ls.swapped) != 0 {
			t.Fatalf("a held claim must block the replacement root: posts %+v swaps %+v", e.fp.blocks[m.blocks:], e.ls.swapped)
		}
		if !e.ls.row.DeliveryInvalidatedAt.Valid || e.ls.row.ChannelID != "D1" {
			t.Fatalf("the anchor stays invalidated for the next event: %+v", e.ls.row)
		}
	})

	t.Run("no claimer wired: nothing is posted or swapped", func(t *testing.T) {
		e, _, m := relinked(t, func(e *liveEnv) *fakeClaimer { heldClaim(e, nil); return nil })
		if len(e.fp.blocks) != m.blocks || len(e.ls.swapped) != 0 {
			t.Fatalf("posts %+v swaps %+v", e.fp.blocks[m.blocks:], e.ls.swapped)
		}
	})

	t.Run("a reconcile that fails keeps the root back", func(t *testing.T) {
		e, cl, m := relinked(t, func(e *liveEnv) *fakeClaimer {
			return heldClaim(e, func(*fakeClaimer) (GateReconcileResult, error) { return GateReconcileResult{}, errors.New("db down") })
		})
		if len(cl.reconciled) != 1 || len(e.fp.blocks) != m.blocks || len(e.ls.swapped) != 0 {
			t.Fatalf("reconciled %v posts %+v swaps %+v", cl.reconciled, e.fp.blocks[m.blocks:], e.ls.swapped)
		}
	})

	t.Run("settled: the replacement proceeds and the old card is not edited", func(t *testing.T) {
		var e0 *liveEnv
		e, cl, m := relinked(t, func(e *liveEnv) *fakeClaimer {
			e0 = e
			return heldClaim(e, func(*fakeClaimer) (GateReconcileResult, error) {
				// The verdict had landed: the claim is settled and the gate cleared.
				r := e0.ls.row
				r.GateState, r.GateTs, r.GateGeneration = pgtype.Text{}, pgtype.Text{}, pgtype.Int4{}
				r.GateClaimKind, r.GateClaimPriorState = pgtype.Text{}, pgtype.Text{}
				r.GateClaimID, r.GateClaimedAt = pgtype.UUID{}, pgtype.Timestamptz{}
				return GateReconcileResult{Outcome: GateReconcileSettled, ClaimKind: GateClaimApprove}, nil
			})
		})
		if len(cl.reconciled) != 1 {
			t.Fatalf("reconciled %v", cl.reconciled)
		}
		e.assertOnlyDM(m, "D2")
		e.assertMovedTo("D2")
		if _, edited := findUpdateBlock(e.fp.updateBlocks[m.updates:], "gate-v1"); edited {
			t.Fatal("the invalidated old card must not be edited by the reconcile")
		}
	})
}

// The close's pending mark must write: a failing mark makes no edit and clears nothing.
func TestCardGateCloseStopsWhenThePendingMarkFails(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.n = NewNotifier(&markErrStore{cardLive: e.cl}, e.fp, fixedBase, nil)
	e.n.cards.now = e.clk.now
	e.n.SetRunCardSource(e.src)
	e.rc().Status = "running"
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
	if _, ok := findUpdateBlock(e.fp.updateBlocks, gateTs); ok {
		t.Fatal("a close whose mark failed must not edit the card")
	}
	if !e.row().GateTs.Valid || len(e.cl.gateCleared) != 0 {
		t.Fatalf("and must clear nothing: %+v", e.row())
	}
}

type markErrStore struct{ *cardLive }

func (markErrStore) SetSlackGateClosePendingIf(context.Context, store.SetSlackGateClosePendingIfParams) (store.SlackRunMessage, error) {
	return store.SlackRunMessage{}, errors.New("db down")
}

// A gate revision already decided for the anchor is not carded again after the anchor moved; an
// earlier decided revision does not suppress the new gate.
func TestHandleGateSkipsAGateWhoseRevisionWasDecided(t *testing.T) {
	for _, tc := range []struct {
		name    string
		decided int64
		posts   bool
	}{
		{"decided at the gate's revision", 3, false},
		{"decided past the gate's revision", 4, false},
		{"decided an older revision", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLiveEnv(t, "running")
			e.state("running") // the anchor
			e.withPlan()       // gate revision 3
			e.ls.row.GateDecidedRevision = pgtype.Int8{Int64: tc.decided, Valid: true}
			m := e.mark()
			e.state("awaiting_approval")
			posted := len(e.fp.blocks) > m.blocks
			if posted != tc.posts {
				t.Fatalf("posted = %v, want %v: %+v", posted, tc.posts, e.fp.blocks[m.blocks:])
			}
			if !tc.posts && e.ls.row.GateTs.Valid {
				t.Fatalf("a decided gate was carded: %+v", e.ls.row)
			}
		})
	}
}

// cardThreadWork is the Go twin of the sweep's needs_thread: a NULL stored revision reads as 0, a
// revision already decided is not asked for again, and a stale claim counts only with a claimer.
func TestCardThreadWorkMirrorsTheSweep(t *testing.T) {
	queued := func(e *writerCardEnv) bool {
		select {
		case <-e.n.ch:
			e.n.reconcileQueued.Delete(e.id)
			return true
		default:
			return false
		}
	}
	anchor := func(e *writerCardEnv) store.SlackRunMessage {
		return store.SlackRunMessage{
			RunID: e.id, ChannelID: "D1", RootTs: "root1", GateGeneration: pgtype.Int4{Int32: 1, Valid: true},
			GateTs: txt("g1"), GateState: txt(gateStateOpen),
		}
	}
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan() // run gate revision 3, one plan message

	t.Run("a NULL stored revision is revision 0", func(t *testing.T) {
		a := anchor(e)
		e.n.cardThreadWork(context.Background(), *e.rc(), a)
		if !queued(e) {
			t.Fatal("a NULL-revision card under revision 3 needs a re-card")
		}
	})
	t.Run("a decided revision is not asked for again", func(t *testing.T) {
		a := anchor(e)
		a.GateDecidedRevision = pgtype.Int8{Int64: 3, Valid: true}
		e.n.cardThreadWork(context.Background(), *e.rc(), a)
		if queued(e) {
			t.Fatal("a gate decided at its revision needs no thread work")
		}
		a.GateDecidedRevision = pgtype.Int8{Int64: 2, Valid: true}
		e.n.cardThreadWork(context.Background(), *e.rc(), a)
		if !queued(e) {
			t.Fatal("an older decided revision does not suppress the newer gate")
		}
	})
	t.Run("a stale claim needs a claimer", func(t *testing.T) {
		a := anchor(e)
		a.GateRevision = pgtype.Int8{Int64: 3, Valid: true} // current card: no re-card needed
		a.GateState = txt(gateStateSubmitting)
		a.GateClaimedAt = pgtype.Timestamptz{Time: e.clk.now().Add(-2 * gateClaimStaleAfter), Valid: true}
		e.n.cardThreadWork(context.Background(), *e.rc(), a)
		if queued(e) {
			t.Fatal("without a claimer a stale claim cannot be reconciled")
		}
		e.n.SetGateClaimer(newFakeClaimer(a))
		e.n.cardThreadWork(context.Background(), *e.rc(), a)
		if !queued(e) {
			t.Fatal("a claim older than 30s is thread work for the reconciler")
		}
		a.GateClaimedAt = pgtype.Timestamptz{Time: e.clk.now().Add(-time.Second), Valid: true}
		e.n.cardThreadWork(context.Background(), *e.rc(), a)
		if queued(e) {
			t.Fatal("a young claim is left to its live writer")
		}
	})
	_ = pgx.ErrNoRows
}
