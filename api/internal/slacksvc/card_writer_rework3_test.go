package slacksvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Third rework of PRD #4845 M3 module 4: a memo hit retries a live run instead of dropping it, and
// the woken gate close is served at decision priority.

// perRunAnchors gives each run its own anchor row over the single-row card store.
type perRunAnchors struct {
	*distinctOwnerStore
	rows map[uuid.UUID]*store.SlackRunMessage
}

func (p *perRunAnchors) GetSlackRunMessage(_ context.Context, id uuid.UUID) (store.SlackRunMessage, error) {
	if r, ok := p.rows[id]; ok {
		return *r, nil
	}
	return store.SlackRunMessage{}, pgx.ErrNoRows
}

func (p *perRunAnchors) InsertSlackRunAnchor(ctx context.Context, a store.InsertSlackRunAnchorParams) (store.SlackRunMessage, error) {
	p.row = nil
	r, err := p.cardLive.InsertSlackRunAnchor(ctx, a)
	if err == nil {
		p.rows[a.RunID] = p.row
	}
	return r, err
}

// Two live runs of one unlinked owner: the first pass memoes the owner, the second hits the memo.
// The owner becomes deliverable with no link confirmation; one backoff later both cards are posted.
func TestCardMemoHitRetriesEveryLiveRunOfTheOwner(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	second, owner := uuid.New(), uuid.New()
	st := &perRunAnchors{
		distinctOwnerStore: &distinctOwnerStore{
			cardLive: e.cl, owners: map[uuid.UUID]uuid.UUID{e.id: owner, second: owner}, bad: map[uuid.UUID]bool{owner: true},
		},
		rows: map[uuid.UUID]*store.SlackRunMessage{},
	}
	e.n.store = st
	e.n.cardStore = st
	e.n.verifier = NewDeliveryVerifier(st, e.fp, nil)
	e.n.markCard(e.id, PriorityDecision)
	e.n.markCard(second, PriorityDecision)
	e.writer()
	if e.rootPosts() != 0 {
		t.Fatalf("nothing may be posted for an undeliverable owner: %d", e.rootPosts())
	}
	delete(st.bad, owner) // re-enabled; no OnLinkConfirmed
	e.clk.advance(cardBackoffMin + time.Second)
	e.writer()
	if e.rootPosts() != 2 {
		t.Fatalf("both live runs must get their card after one backoff: %d posts", e.rootPosts())
	}
	r1, r2 := st.rows[e.id], st.rows[second]
	if r1 == nil || r2 == nil {
		t.Fatalf("each live run must own an anchor row: first=%v second=%v", r1, r2)
	}
	if r1.RunID != e.id || r2.RunID != second {
		t.Fatalf("each row must belong to its own run: %v/%v and %v/%v", r1.RunID, e.id, r2.RunID, second)
	}
	if r1.RootTs == "" || r2.RootTs == "" || r1.RootTs == r2.RootTs {
		t.Fatalf("the two cards must have distinct nonempty root timestamps: %q vs %q", r1.RootTs, r2.RootTs)
	}
}

// Accepted deviation: a terminal run of an undeliverable owner is dropped, with no dirty entry left.
func TestCardTerminalRunOfMemoedOwnerIsDropped(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.slackID = ""
	e.publish("running")
	e.settle() // memoes the owner
	e.publish("completed")
	e.settle()
	if e.rootPosts() != 0 {
		t.Fatalf("a terminal run of an undeliverable owner gets no card: %d posts", e.rootPosts())
	}
	if m := e.marks(); len(m) != 0 {
		t.Fatalf("a dropped terminal run must leave no dirty entry: %v", m)
	}
	e.cl.slackID = "U1"
	e.clk.advance(2 * cardBackoffMin)
	e.settle()
	if e.rootPosts() != 0 {
		t.Fatalf("the dropped terminal run must not be revived: %d posts", e.rootPosts())
	}
}

// statusStarvedPoster denies root edits below decision priority, as an exhausted status budget does.
type statusStarvedPoster struct {
	*cardPoster
	clk  *budgetClock
	root string
	deny bool
}

func (p *statusStarvedPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, blks []slack.Block) error {
	if p.deny && ts == p.root && slackPriority(ctx) < PriorityDecision {
		return ErrSlackBudgetDenied
	}
	return p.cardPoster.UpdateBlocks(ctx, ch, ts, fb, blks)
}

func (p *statusStarvedPoster) NextAdmission(_ string, prio Priority) time.Time {
	if p.deny && prio < PriorityDecision {
		return p.clk.now().Add(24 * time.Hour)
	}
	return p.clk.now()
}

// The budget admits a decision but denies status: the woken gate close must still land.
func TestCardWokenGateCloseIsServedAtDecisionPriority(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	sp := &statusStarvedPoster{cardPoster: e.fp, clk: e.clk, root: e.row().RootTs}
	e.n.poster = sp
	failing := true
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if failing && ts == gateTs {
			return errors.New("boom")
		}
		return nil
	}
	e.publish("running")
	e.settle()
	if countCloses(e) < 1 || !e.row().GateTs.Valid {
		t.Fatal("the first close must have been tried and failed")
	}
	failing = false
	sp.deny = true
	e.bumpNote("changed while the close waited") // the card needs an edit, which only decision priority gets
	e.clk.advance(cardBackoffMin + time.Second)
	e.settle()
	if e.row().GateTs.Valid {
		t.Fatalf("the woken close must land under a status-starved budget: %+v", e.row())
	}
}
