package slacksvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Second rework of PRD #4845 M3 module 4: an undeliverable owner's quiet run is retried, not
// dropped; a backed-off gate close never delays another mark; the read permit is spent only on a
// deliverable owner's read.

// The owner re-enables slack_notify: no link confirmation fires, so only the writer's own retry can
// give the quiet run its card, and it must within one backoff.
func TestCardQuietRunGetsItsCardWhenOwnerBecomesDeliverableWithoutAConfirm(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_input")
	e.cl.slackID = ""
	e.publish("awaiting_input")
	e.settle()
	if e.rootPosts() != 0 {
		t.Fatalf("nothing may be posted for an undeliverable owner: %d", e.rootPosts())
	}
	calls := e.cl.deliveryCalls
	e.cl.slackID = "U1" // re-enabled; nothing marks the run
	e.clk.advance(10 * time.Second)
	e.settle()
	if e.cl.deliveryCalls != calls || e.rootPosts() != 0 {
		t.Fatal("the memo must hold inside the backoff")
	}
	e.clk.advance(cardBackoffMin)
	e.settle()
	if e.rootPosts() != 1 {
		t.Fatalf("the quiet run must get its card within one backoff of becoming deliverable: %d posts", e.rootPosts())
	}
}

// A link confirmation lands between the writer's delivery read (no row) and its memo.
func TestCardLinkConfirmedBetweenVerifierReadAndMemoStillPostsTheCard(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_input")
	e.cl.slackID = ""
	e.cl.deliveryFn = func(call int) (pgtype.Text, error) {
		if call == 1 {
			e.cl.slackID = "U1"
			e.cl.user = store.User{ID: e.rc().UserID}
			e.cl.userRuns = []uuid.UUID{e.id}
			e.n.OnLinkConfirmed("U1") // inline: clears the memo and re-marks the run
			return pgtype.Text{}, pgx.ErrNoRows
		}
		return txt(e.cl.slackID), nil
	}
	e.publish("awaiting_input")
	e.settle()
	if e.rootPosts() != 1 {
		t.Fatalf("a stale verdict must not memo over a confirmation that raced it: %d posts", e.rootPosts())
	}
}

// Many distinct unlinked owners must burn no read permit: a linked owner's decision is still served.
type distinctOwnerStore struct {
	*cardLive
	owners map[uuid.UUID]uuid.UUID // run id -> its unlinked owner
	bad    map[uuid.UUID]bool
}

func (d *distinctOwnerStore) GetSlackRunContext(ctx context.Context, id uuid.UUID) (store.GetSlackRunContextRow, error) {
	rc, err := d.cardLive.GetSlackRunContext(ctx, id)
	if u, ok := d.owners[id]; ok {
		rc.ID, rc.UserID = id, u
	}
	return rc, err
}

func (d *distinctOwnerStore) GetSlackDeliveryForUser(ctx context.Context, u uuid.UUID) (pgtype.Text, error) {
	if d.bad[u] {
		return pgtype.Text{}, pgx.ErrNoRows
	}
	return d.cardLive.GetSlackDeliveryForUser(ctx, u)
}

func TestCardManyDistinctUnlinkedOwnersBurnNoReadPermits(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	st := &distinctOwnerStore{cardLive: e.cl, owners: map[uuid.UUID]uuid.UUID{}, bad: map[uuid.UUID]bool{}}
	e.n.store = st
	e.n.verifier = NewDeliveryVerifier(st, e.fp, nil)
	base, reads := e.edits(), e.src.reads()
	for i := 0; i < 2*cardReadsPerWindow; i++ {
		id, owner := uuid.New(), uuid.New()
		st.owners[id], st.bad[owner] = owner, true
		e.n.markCard(id, PriorityDecision)
	}
	e.bumpNote("linked")
	e.n.markCard(e.id, PriorityStatus) // below every unlinked mark, so it is served last
	e.writer()
	if e.src.reads() != reads+1 || e.edits() != base+1 {
		t.Fatalf("unlinked owners must cost no read permit, and the linked run must still be served: reads=%d edits=%d",
			e.src.reads()-reads, e.edits()-base)
	}
}

// The terminal card and a decision do not wait out a gate close's backoff.
func TestCardTerminalCardIsNotDelayedByAGateCloseBackoff(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return errors.New("boom")
		}
		return nil
	}
	closes := func() int { return countCloses(e) }
	e.publish("running")
	e.settle()
	c0 := closes()
	if c0 < 1 {
		t.Fatal("the close was never tried")
	}
	edits := e.rootEdits()
	e.publish("completed")
	e.settle()
	if e.rootEdits() <= edits {
		t.Fatal("the terminal card must be written at once, not after the close's backoff")
	}
	if closes() != c0 {
		t.Fatalf("the close must keep backing off: %d -> %d attempts", c0, closes())
	}
	e.fp.updErr = nil
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if closes() != c0+1 || e.row().GateTs.Valid {
		t.Fatalf("the close must be retried after its backoff and land: attempts=%d gate=%v", closes(), e.row().GateTs)
	}
}

func countCloses(e *writerCardEnv) int {
	n := 0
	for _, c := range e.fp.updateBlocks {
		if c.fallback == "Plan gate closed" {
			n++
		}
	}
	return n
}

// After a close landed, the next gate's close failure starts again at the minimum backoff.
func TestCardGateCloseBackoffRestartsAtTheMinimumAfterASuccess(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	e.n.poster = &admitNowPoster{cardPoster: e.fp, clk: e.clk}
	failing := true
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if failing && ts != e.row().RootTs {
			return errors.New("boom")
		}
		return nil
	}
	// Two failures (backoff doubled to 60 s), then the close lands.
	e.publish("running")
	e.settle()
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	failing = false
	e.clk.advance(2 * cardBackoffMin)
	e.settle()
	if e.row().GateTs.Valid {
		t.Fatalf("the first gate's close must have landed: %+v", e.row())
	}
	// A new gate whose close also fails: its first retry is one minimum backoff away.
	e.cl.planCount = 2
	e.rc().GateRevision = 4
	e.publish("awaiting_approval")
	e.settle()
	if !e.row().GateTs.Valid {
		t.Fatal("the second gate was not posted")
	}
	failing = true
	e.publish("running")
	e.settle()
	c0 := countCloses(e)
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if countCloses(e) <= c0 {
		t.Fatal("the backoff must restart at the minimum after a landed close")
	}
}
