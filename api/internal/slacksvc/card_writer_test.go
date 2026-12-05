package slacksvc

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 M3 module 4: the single card writer. The tests drive the writer one pass at a time
// (cardWriter.pass) on a fake clock, and the notifier drain one event at a time, against the
// stateful liveStore plus the card bookkeeping queries, a recording poster and a fake run source.
// The reconcile sweep does not exist yet.

// cardLive is the liveStore with the card queries.
type cardLive struct {
	*liveStore
	renders  []store.RecordSlackCardRenderParams
	checks   []store.RecordSlackCardCheckParams
	pending  []store.SetSlackGateClosePendingIfParams
	userRuns []uuid.UUID
}

// InsertSlackRunAnchor is the liveStore's insert-only anchor plus the render metadata.
func (c *cardLive) InsertSlackRunAnchor(ctx context.Context, a store.InsertSlackRunAnchorParams) (store.SlackRunMessage, error) {
	r, err := c.liveStore.InsertSlackRunAnchor(ctx, a)
	if err != nil {
		return r, err
	}
	c.row.CardFingerprint, c.row.CardSeq, c.row.CardRenderedStatus, c.row.CardFinalAt = a.CardFingerprint, a.CardSeq, a.CardRenderedStatus, a.CardFinalAt
	return *c.row, nil
}

func (c *cardLive) RecordSlackCardRender(_ context.Context, a store.RecordSlackCardRenderParams) (store.SlackRunMessage, error) {
	c.renders = append(c.renders, a)
	if !c.fenced("RecordSlackCardRender", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := c.row
	r.CardFingerprint, r.CardSeq, r.CardRenderedStatus = a.CardFingerprint, a.CardSeq, a.CardRenderedStatus
	if a.Final && !r.CardFinalAt.Valid {
		r.CardFinalAt = ts(time.Now())
	}
	return *r, nil
}

func (c *cardLive) RecordSlackCardCheck(_ context.Context, a store.RecordSlackCardCheckParams) (store.SlackRunMessage, error) {
	c.checks = append(c.checks, a)
	if !c.fenced("RecordSlackCardCheck", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := c.row
	r.CardSeq, r.CardRenderedStatus = a.CardSeq, a.CardRenderedStatus
	if a.Final && !r.CardFinalAt.Valid {
		r.CardFinalAt = ts(time.Now())
	}
	return *r, nil
}

func (c *cardLive) SetSlackGateClosePendingIf(_ context.Context, a store.SetSlackGateClosePendingIfParams) (store.SlackRunMessage, error) {
	c.pending = append(c.pending, a)
	if !c.fenced("SetSlackGateClosePendingIf", a.ChannelID, a.RootTs) {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r := c.row
	// SetSlackGateClosePendingIf is refused while a claim holds the anchor: a close and a claim
	// exclude each other.
	if r.GateState.String == gateStateSubmitting || r.GateTs != a.ExpectedGateTs || r.GateGeneration != a.ExpectedGateGeneration {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	r.GateClosePending = true
	return *r, nil
}

// ListSlackCardRunsForUser pages like the query: ascending run id after AfterID, 200 a page.
func (c *cardLive) ListSlackCardRunsForUser(_ context.Context, a store.ListSlackCardRunsForUserParams) ([]uuid.UUID, error) {
	var out []uuid.UUID
	for _, id := range c.userRuns {
		if bytes.Compare(id[:], a.AfterID[:]) > 0 {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	if len(out) > 200 {
		out = out[:200]
	}
	return out, nil
}

// cardPoster records the blocks of every call and lets a test fail or observe an edit.
type cardPoster struct {
	*fakePoster
	mu     sync.Mutex
	posted [][]slack.Block
	edited [][]slack.Block
	prios  []Priority
	// updErr decides, per UpdateBlocks call (1-based), whether it fails.
	updErr func(call int, ts string, blks []slack.Block) error
	// postErr decides, per PostBlocks call, whether it fails (the attempt is still recorded).
	postErr func(thread string, blks []slack.Block) error
	// postCtxErr and updCtxErr are the ctx.Err() each PostBlocks / UpdateBlocks call saw on entry:
	// the card's lookup deadline must never reach a post or an edit (issue #4952).
	postCtxErr, updCtxErr []error
}

func (p *cardPoster) PostBlocks(ctx context.Context, ch, thread, fb string, blks []slack.Block) (string, error) {
	if err := p.notePost(ctx, thread, blks); err != nil {
		return "", err
	}
	return p.fakePoster.PostBlocks(ctx, ch, thread, fb, blks)
}

func (p *cardPoster) PostThreadBroadcast(ctx context.Context, ch, thread, fb string, blks []slack.Block) (string, error) {
	if err := p.notePost(ctx, thread, blks); err != nil {
		return "", err
	}
	return p.fakePoster.PostThreadBroadcast(ctx, ch, thread, fb, blks)
}

func (p *cardPoster) notePost(ctx context.Context, thread string, blks []slack.Block) error {
	p.mu.Lock()
	p.posted = append(p.posted, blks)
	p.postCtxErr = append(p.postCtxErr, ctx.Err())
	p.mu.Unlock()
	if p.postErr != nil {
		return p.postErr(thread, blks)
	}
	return nil
}

func (p *cardPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, blks []slack.Block) error {
	p.mu.Lock()
	p.edited = append(p.edited, blks)
	p.prios = append(p.prios, slackPriority(ctx))
	p.updCtxErr = append(p.updCtxErr, ctx.Err())
	call := len(p.edited)
	p.mu.Unlock()
	if p.updErr != nil {
		if err := p.updErr(call, ts, blks); err != nil {
			p.updateBlocks = append(p.updateBlocks, updateBlockCall{channel: ch, ts: ts, fallback: fb})
			return err
		}
	}
	return p.fakePoster.UpdateBlocks(ctx, ch, ts, fb, blks)
}

// cardSrc is the run card source: a settable DTO whose budget used grows with the read time, as
// the handler's does.
type cardSrc struct {
	mu     sync.Mutex
	dto    apitypes.RunDTO
	calls  []uuid.UUID
	err    error
	onRead func()
	clk    *budgetClock
	start  time.Time
	seen   chan struct{}
	// rc reads the notifier's run context row; RunCardRow derives the run row from it, so the two
	// agree, and rowEdit (when set) then changes the row. With no rc the row is the zero row.
	rc      func(uuid.UUID) store.GetSlackRunContextRow
	rowEdit func(*store.Run)
}

// RunCardRow is RunCard plus the run row the card draws its controls from (RunCardRowSource).
func (s *cardSrc) RunCardRow(ctx context.Context, owner, runID uuid.UUID) (apitypes.RunDTO, time.Time, store.Run, error) {
	d, at, err := s.RunCard(ctx, owner, runID)
	var row store.Run
	s.mu.Lock()
	rcOf, edit := s.rc, s.rowEdit
	s.mu.Unlock()
	if rcOf != nil {
		row = cardRowOf(rcOf(runID))
	}
	if edit != nil {
		edit(&row)
	}
	return d, at, row, err
}

// rowlessCardSource is a card source without RunCardRow: it draws no controls.
type rowlessCardSource struct{ s *cardSrc }

func (r rowlessCardSource) RunCard(ctx context.Context, owner, runID uuid.UUID) (apitypes.RunDTO, time.Time, error) {
	return r.s.RunCard(ctx, owner, runID)
}

func (s *cardSrc) RunCard(_ context.Context, _, runID uuid.UUID) (apitypes.RunDTO, time.Time, error) {
	s.mu.Lock()
	s.calls = append(s.calls, runID)
	d, hook, err, seen := s.dto, s.onRead, s.err, s.seen
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	readAt := s.clk.now()
	if d.BudgetUsedSeconds != nil {
		used := *d.BudgetUsedSeconds + int(readAt.Sub(s.start)/time.Second)
		d.BudgetUsedSeconds = &used
	}
	if seen != nil {
		select {
		case seen <- struct{}{}:
		default:
		}
	}
	return d, readAt, err
}

func (s *cardSrc) reads() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.calls) }

type writerCardEnv struct {
	t    *testing.T
	n    *Notifier
	cl   *cardLive
	fp   *cardPoster
	src  *cardSrc
	clk  *budgetClock
	id   uuid.UUID
	logs *bytes.Buffer
}

func newWriterCardEnv(t *testing.T, status string) *writerCardEnv {
	t.Helper()
	rc := baseRun(status)
	rc.Kind = "issue"
	rc.LastSeq = 7
	fs := &fakeNotifStore{rc: rc, planCount: 1}
	ls := &liveStore{fakeNotifStore: fs, slackID: "U1", user: store.User{ID: rc.UserID}}
	cl := &cardLive{liveStore: ls}
	fp := &cardPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U1": "D1", "U2": "D2", "U3": "D3"}}}
	clk := &budgetClock{t: cardRead}
	src := &cardSrc{dto: cardDTO(), clk: clk, start: cardRead}
	src.rc = func(id uuid.UUID) store.GetSlackRunContextRow {
		r, _ := cl.GetSlackRunContext(context.Background(), id)
		return r
	}
	logs := &bytes.Buffer{}
	n := NewNotifier(cl, fp, fixedBase, slog.New(slog.NewTextHandler(logs, nil)))
	n.cards.now = clk.now
	n.SetRunCardSource(src)
	return &writerCardEnv{t: t, n: n, cl: cl, fp: fp, src: src, clk: clk, id: rc.ID, logs: logs}
}

func (e *writerCardEnv) rc() *store.GetSlackRunContextRow { return &e.cl.rc }
func (e *writerCardEnv) row() *store.SlackRunMessage      { return e.cl.row }

func (e *writerCardEnv) withPlan() {
	e.rc().PlanMd = txt("1. do the thing")
	e.rc().GateRevision = 3
}

func (e *writerCardEnv) publish(status string) {
	e.rc().Status = status
	e.n.PublishState(e.id, status)
}

// writer runs writer passes until none has anything due; it returns how many runs it served.
func (e *writerCardEnv) writer() int {
	e.t.Helper()
	served := 0
	for i := 0; i < 3000; i++ {
		processed, _ := e.n.cards.pass(context.Background())
		if !processed {
			return served
		}
		served++
	}
	e.t.Fatal("the writer never went quiet")
	return served
}

// drain handles the queued drain events (state, health, reconcile) until none is left.
func (e *writerCardEnv) drain() int {
	e.t.Helper()
	handled := 0
	for i := 0; i < 200; i++ {
		select {
		case ev := <-e.n.ch:
			e.n.handle(context.Background(), ev)
		case hev := <-e.n.healthCh:
			e.n.handleHealth(context.Background(), hev)
		default:
			return handled
		}
		handled++
	}
	e.t.Fatal("the drain never went quiet")
	return handled
}

func (e *writerCardEnv) settle() {
	e.t.Helper()
	for i := 0; i < 100; i++ {
		if e.writer() == 0 && e.drain() == 0 {
			return
		}
	}
	e.t.Fatal("writer and drain never settled")
}

// steady brings the run to a created, current card and a quiet notifier.
func (e *writerCardEnv) steady(status string) {
	e.t.Helper()
	e.publish(status)
	e.settle()
	if e.row() == nil {
		e.t.Fatal("no card was created")
	}
}

func (e *writerCardEnv) bumpNote(text string) {
	e.src.mu.Lock()
	defer e.src.mu.Unlock()
	d := e.src.dto
	p := *d.Progress
	p.NowNote = &apitypes.ProgressNote{Text: text, At: e.clk.now()}
	d.Progress = &p
	e.src.dto = d
}

func (e *writerCardEnv) telemetry() {
	e.n.PublishMessage(e.id, 0, "progress_note", "", "", "", nil, time.Time{})
}

func (e *writerCardEnv) marks() map[uuid.UUID]Priority {
	w := e.n.cards
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[uuid.UUID]Priority{}
	for id, m := range w.dirty {
		out[id] = m.prio
	}
	return out
}

func (e *writerCardEnv) edits() int { return len(e.fp.edited) }

// rootEdits counts the edits made to the card's root message.
func (e *writerCardEnv) rootEdits() int {
	n := 0
	for _, c := range e.fp.updateBlocks {
		if e.row() != nil && c.ts == e.row().RootTs {
			n++
		}
	}
	return n
}

// rootPosts counts the top-level posts (a card is the only one).
func (e *writerCardEnv) rootPosts() int {
	n := 0
	for _, c := range e.fp.blocks {
		if c.thread == "" {
			n++
		}
	}
	return n
}

func TestCardFirstSlackEventIsAGateGetsCardAndGate(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.publish("awaiting_approval")
	e.settle()

	if len(e.fp.blocks) != 3 {
		t.Fatalf("want the card, the plan and the gate card, got %+v", e.fp.blocks)
	}
	card, plan, gate := e.fp.blocks[0], e.fp.blocks[1], e.fp.blocks[2]
	// The card's only button is Cancel run (PRD #4846); the gate's buttons are on the gate card.
	if card.thread != "" || len(card.actionIDs) != 1 || card.actionIDs[0] != ActionCardCancel {
		t.Fatalf("the first post must be the top-level card with only its Cancel run button: %+v", card)
	}
	root := "ts1"
	if plan.thread != root || gate.thread != root || len(gate.actionIDs) == 0 {
		t.Fatalf("the plan and gate card must be in the card's thread: %+v %+v", plan, gate)
	}
	if e.edits() != 0 {
		t.Fatalf("no root edit may be needed: %d", e.edits())
	}
	if len(e.cl.upserted) != 1 || !e.cl.upserted[0].CardFingerprint.Valid || e.cl.upserted[0].CardSeq.Int64 != 7 ||
		e.cl.upserted[0].CardRenderedStatus.String != "awaiting_approval|" {
		t.Fatalf("the insert must carry the render metadata: %+v", e.cl.upserted)
	}
	if !e.row().GateTs.Valid || e.row().GateGeneration.Int32 != 1 {
		t.Fatalf("the gate must be stamped on the new anchor: %+v", e.row())
	}
}

func TestCardSlackLinkedWhileAwaitingApprovalViaLinkerHook(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.cl.slackID = "" // not linked yet
	e.publish("awaiting_approval")
	e.settle()
	if len(e.fp.blocks) != 0 || e.row() != nil {
		t.Fatalf("an unlinked owner must get nothing: %+v", e.fp.blocks)
	}

	e.cl.slackID = "U1"
	e.cl.userRuns = []uuid.UUID{e.id}
	done := make(chan struct{})
	ls := &fakeLinkerStore{confirmRows: 1}
	l := NewLinker(ls, e.fp, nil)
	l.SetOnLinkConfirmed(func(slackID string) {
		if slackID != "U1" {
			t.Errorf("hook got %q", slackID)
		}
		e.n.OnLinkConfirmed(slackID)
		close(done)
	})
	l.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "U1", ActionID: ActionLinkConfirm, ChannelID: "D1", MessageTS: "1.1"})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the link-confirmed hook never fired")
	}
	before := len(e.fp.blocks)
	e.settle()
	got := e.fp.blocks[before:]
	if len(got) != 3 || got[0].thread != "" || len(got[2].actionIDs) == 0 {
		t.Fatalf("linking must end with the card and a gate card in its thread (no sweep): %+v", got)
	}
}

func TestLinkerHookFiresOnlyForAConfirmThatChangedSomething(t *testing.T) {
	fired := make(chan string, 1)
	ls := &fakeLinkerStore{confirmRows: 0}
	l := NewLinker(ls, &fakePoster{}, nil)
	l.SetOnLinkConfirmed(func(id string) { fired <- id })
	l.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "U1", ActionID: ActionLinkConfirm, ChannelID: "D1", MessageTS: "1.1"})
	select {
	case id := <-fired:
		t.Fatalf("a repeated Confirm that linked nothing fired the hook for %q", id)
	case <-time.After(50 * time.Millisecond):
	}
	ls.confirmRows = 1
	l.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "U1", ActionID: ActionLinkConfirm, ChannelID: "D1", MessageTS: "1.1"})
	select {
	case id := <-fired:
		if id != "U1" {
			t.Fatalf("hook got %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a successful confirm must fire the hook")
	}
}

func TestCardTelemetryMarksCollapseUnderTheFloor(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	base := e.edits()

	for i := 0; i < 10; i++ {
		e.bumpNote(fmt.Sprintf("note %d", i))
		e.telemetry()
		e.clk.advance(500 * time.Millisecond)
		if got := e.writer(); got != 0 {
			t.Fatalf("telemetry mark %d was served inside the 20 s floor", i)
		}
	}
	if e.edits() != base {
		t.Fatalf("no write before the floor, got %d", e.edits()-base)
	}
	e.clk.advance(15 * time.Second) // 20 s after the last write
	if got := e.writer(); got != 1 || e.edits() != base+1 {
		t.Fatalf("ten marks must collapse into one write: served=%d edits=%d", got, e.edits()-base)
	}
	if e.fp.prios[len(e.fp.prios)-1] != PriorityTelemetry {
		t.Fatalf("a telemetry write must be admitted as telemetry: %v", e.fp.prios)
	}

	// The entry is clean now, but the floor still counts from that write.
	e.bumpNote("later")
	e.clk.advance(time.Second)
	e.telemetry()
	if got := e.writer(); got != 0 {
		t.Fatal("a mark after the entry went clean skipped the floor")
	}
	e.clk.advance(19 * time.Second)
	if got := e.writer(); got != 1 || e.edits() != base+2 {
		t.Fatalf("the mark must be served 20 s after the last write: served=%d", got)
	}
}

func TestCardImmediateMarkGoesBeforeTelemetry(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	other := uuid.New()
	e.n.markCard(other, PriorityTelemetry) // never written: due at once
	e.n.markCard(e.id, PriorityStatus)
	before := len(e.src.calls)
	e.n.cards.pass(context.Background())
	if len(e.src.calls) != before+1 || e.src.calls[before] != e.id {
		t.Fatalf("the immediate mark must be served first: %v", e.src.calls[before:])
	}
	e.n.cards.pass(context.Background())
	if e.src.calls[before+1] != other {
		t.Fatalf("then the telemetry mark: %v", e.src.calls[before:])
	}
}

func TestCard429DefersEditsAndNeverBlocksTheDrain(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.withPlan()
	e.steady("running")
	e.fp.updErr = func(call int, _ string, _ []slack.Block) error {
		if call == 1 {
			return &slack.RateLimitedError{RetryAfter: 30 * time.Second}
		}
		return nil
	}
	e.bumpNote("rate limited")
	e.n.markCard(e.id, PriorityStatus)
	if got := e.writer(); got != 1 || e.edits() != 1 {
		t.Fatalf("one edit attempt, got served=%d edits=%d", got, e.edits())
	}
	if e.writer() != 0 {
		t.Fatal("the run must wait out the Retry-After, not spin")
	}
	if _, kept := e.marks()[e.id]; !kept {
		t.Fatal("the mark must be kept through a 429")
	}

	// Another run's edit is deferred too, without even reading it.
	other := uuid.New()
	e.n.markCard(other, PriorityDecision)
	reads := e.src.reads()
	e.writer()
	if e.src.reads() != reads || e.edits() != 1 {
		t.Fatalf("a 429 must defer every card edit: reads %d->%d edits=%d", reads, e.src.reads(), e.edits())
	}

	// The drain is unaffected: the gate still posts.
	e.publish("awaiting_approval")
	blocks := len(e.fp.blocks)
	e.drain()
	if len(e.fp.blocks) != blocks+2 {
		t.Fatalf("the drain must keep posting the plan and gate during a 429: %+v", e.fp.blocks[blocks:])
	}

	e.clk.advance(31 * time.Second)
	e.settle()
	if e.edits() < 2 {
		t.Fatal("the deferred edit must be made after the Retry-After")
	}
	if _, kept := e.marks()[e.id]; kept {
		t.Fatal("the entry must clear once written")
	}
}

type cardBudgetPoster struct {
	*cardPoster
	b *SlackBudget
}

func (p *cardBudgetPoster) UpdateBlocks(ctx context.Context, ch, ts, fb string, blks []slack.Block) error {
	if !p.b.Admit(MethodChatUpdate, slackPriority(ctx)) {
		return ErrSlackBudgetDenied
	}
	return p.cardPoster.UpdateBlocks(ctx, ch, ts, fb, blks)
}

func (p *cardBudgetPoster) NextAdmission(method string, prio Priority) time.Time {
	return p.b.NextAdmit(method, prio)
}

func TestCardDeniedAdmissionKeepsTheMarkUntilNextTokenAndNeverBlocks(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	b := newSlackBudget(e.clk.now)
	for i := 0; i < int(budgetCapacity); i++ {
		b.Admit(MethodChatUpdate, PriorityDecision)
	}
	e.n.poster = &cardBudgetPoster{cardPoster: e.fp, b: b}
	base := e.edits()
	e.bumpNote("budget")
	e.n.markCard(e.id, PriorityStatus)

	done := make(chan int)
	go func() { done <- e.writer() }()
	select {
	case got := <-done:
		if got != 1 {
			t.Fatalf("served %d", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a denied admission blocked the writer")
	}
	if e.edits() != base {
		t.Fatal("a denied edit reached the poster")
	}
	e.clk.advance(7 * time.Second) // status needs 5 tokens: 7.5 s
	if e.writer() != 0 {
		t.Fatal("the run must wait for the budget's next token time")
	}
	e.clk.advance(time.Second)
	if e.writer() != 1 || e.edits() != base+1 {
		t.Fatalf("the edit must go through once a token is due: edits=%d", e.edits()-base)
	}
}

func TestCardUnchangedRenderMakesNoAPICall(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	base := e.edits()
	checks := len(e.cl.checks)
	for i := 0; i < 3; i++ {
		e.n.markCard(e.id, PriorityDecision)
		e.clk.advance(time.Second)
		e.writer()
	}
	if e.edits() != base || len(e.fp.blocks) != 1 {
		t.Fatalf("an unchanged card must make no Slack call: edits=%d posts=%d", e.edits()-base, len(e.fp.blocks))
	}
	if len(e.cl.checks) != checks+3 || e.cl.checks[checks].CardSeq.Int64 != 7 || e.cl.checks[checks].CardRenderedStatus.String != "running|" {
		t.Fatalf("every unchanged pass must record a check: %+v", e.cl.checks)
	}
}

func TestCardIdleRunSameBucketRendersIdentically(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.showDetails() // the budget figure ages only on the details-on card (compact: TestCardCompactIdleRunDoesNotAgeByBudgetBucket)
	e.steady("running")
	base := e.edits()
	e.clk.advance(3 * time.Minute) // 14:35, same 10-minute bucket
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != base {
		t.Fatal("an idle run re-read inside the same 10-minute bucket must not be edited")
	}
	e.clk.advance(6 * time.Minute) // 14:41: the next bucket
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != base+1 {
		t.Fatalf("the next bucket ages the budget figure: %d edits", e.edits()-base)
	}
}

func TestCardInvalidBlocksFallsBackToPlanListAndRemembers(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.showDetails() // each edit here is driven by a now-note change, which a compact card does not show
	e.fp.updErr = func(_ int, _ string, blks []slack.Block) error {
		if hasPlanBlock(blks) {
			return slack.SlackErrorResponse{Err: "invalid_blocks"}
		}
		return nil
	}
	e.steady("running") // created with a plan block (a post, which Slack accepted in this fake)
	if !hasPlanBlock(e.fp.posted[0]) {
		t.Fatal("the first card must carry the plan block")
	}
	e.bumpNote("one")
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != 2 || !hasPlanBlock(e.fp.edited[0]) || hasPlanBlock(e.fp.edited[1]) {
		t.Fatalf("invalid_blocks must be retried once with the plan as a list: %d edits", e.edits())
	}
	if e.cl.renders[len(e.cl.renders)-1].CardFingerprint.String == "" {
		t.Fatal("the retried render must be recorded")
	}
	e.bumpNote("two")
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	if e.edits() != 3 || hasPlanBlock(e.fp.edited[2]) {
		t.Fatalf("after the memo no plan block is sent again: %d edits", e.edits())
	}
	if got := strings.Count(e.logs.String(), "plan blocks rejected"); got != 1 {
		t.Fatalf("the memo must be logged once, got %d", got)
	}
}

func TestCardPlanWindowKeepsTheActiveMilestone(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	var ms []apitypes.Milestone
	var done []string
	for i := 1; i <= 60; i++ {
		id := fmt.Sprintf("M%d", i)
		ms = append(ms, apitypes.Milestone{ID: id, Title: "milestone " + id})
		if i < 52 {
			done = append(done, id)
		}
	}
	e.src.dto.Milestones, e.src.dto.MilestonesCompleted, e.src.dto.MilestonesInProgress = ms, done, []string{"M52"}
	e.src.dto.Progress = &apitypes.RunProgress{State: "percent", Pct: ip(86), ActiveMilestoneID: "M52", Phase: "implement"}
	e.steady("running")

	var plan *planBlock
	for _, b := range e.fp.posted[0] {
		if pb, ok := b.(planBlock); ok {
			plan = &pb
		}
	}
	if plan == nil {
		t.Fatal("no plan block in the writer's card")
	}
	if len(plan.tasks) > cardPlanWindow {
		t.Fatalf("the plan window is %d tasks, got %d", cardPlanWindow, len(plan.tasks))
	}
	found := false
	for _, task := range plan.tasks {
		if task.ID == "M52" && task.Status == "in_progress" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the active milestone must stay in the window: %+v", plan.tasks)
	}
}

func TestCardWakeAtFiresOncePerKey(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	at := e.clk.now().Add(10 * time.Second)
	e.n.WakeAt(e.id, at, "deadline-1")
	e.n.WakeAt(e.id, at, "deadline-1") // armed already
	reads := e.src.reads()
	e.clk.advance(9 * time.Second)
	if e.writer() != 0 {
		t.Fatal("the wake fired early")
	}
	e.clk.advance(2 * time.Second)
	if e.writer() != 1 || e.src.reads() != reads+1 {
		t.Fatalf("the wake must produce exactly one pass, reads %d->%d", reads, e.src.reads())
	}
	e.n.WakeAt(e.id, e.clk.now().Add(time.Second), "deadline-1") // consumed: not re-armed
	e.clk.advance(5 * time.Second)
	if e.writer() != 0 {
		t.Fatal("a consumed key was re-armed")
	}
	e.n.WakeAt(e.id, e.clk.now().Add(time.Second), "deadline-2")
	e.clk.advance(5 * time.Second)
	if e.writer() != 1 {
		t.Fatal("a new key must fire")
	}
}

func TestCardKindExclusionsMakeNoSlackCall(t *testing.T) {
	for _, kind := range []string{"cross_check", "judge", "self_improve", "chat"} {
		t.Run(kind, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			if kind == "chat" {
				e.cl.rcErr = pgx.ErrNoRows // a chat run is repo-less: the run context has no row
			} else {
				e.rc().Kind = kind
			}
			e.telemetry()
			if e.writer() != 1 {
				t.Fatal("the mark must be taken and dropped")
			}
			if len(e.fp.blocks)+len(e.fp.updateBlocks)+len(e.fp.posts)+len(e.fp.deletes)+e.fp.openCalls != 0 || e.src.reads() != 0 {
				t.Fatalf("an excluded kind must make no Slack call and no card read: %+v", e.fp.fakePoster)
			}
			e.telemetry()
			if len(e.marks()) != 0 {
				t.Fatal("an excluded run must stop being marked")
			}
		})
	}
}

func TestCardReadsRunContextBeforeTheCard(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.src.onRead = func() { e.rc().LastSeq++ } // an event lands between the two reads
	e.publish("running")
	e.settle()
	if got := e.cl.upserted[0].CardSeq.Int64; got != 7 {
		t.Fatalf("card_seq must be the last_seq read BEFORE the card was read, got %d", got)
	}
	if int64(e.rc().LastSeq) <= e.cl.upserted[0].CardSeq.Int64 {
		t.Fatal("the event must leave last_seq above card_seq so a later check re-reads")
	}
}

func TestCardReadPermitBoundsReadsPerMinute(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	start := e.src.reads()
	for i := 0; i < 1000; i++ {
		e.n.markCard(uuid.New(), PriorityStatus)
	}
	e.writer()
	if got := e.src.reads() - start; got > cardReadsPerWindow {
		t.Fatalf("%d card reads inside one minute, at most %d allowed", got, cardReadsPerWindow)
	}
	e.clk.advance(61 * time.Second)
	e.writer()
	if got := e.src.reads() - start; got > 2*cardReadsPerWindow {
		t.Fatalf("%d card reads in two windows", got)
	}
	if len(e.marks()) == 0 {
		t.Fatal("a mark that found no permit must be kept")
	}
}

func TestCardRelinkWithChatUpdateBlockedStillPostsCardAndGate(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.withPlan()
	e.steady("running")
	e.fp.updateErr = fmt.Errorf("blocked: %w", ErrSlackBudgetDenied) // chat.update fully blocked
	e.cl.slackID = "U2"
	mark := len(e.fp.blocks)
	e.publish("awaiting_approval")
	e.settle()

	got := e.fp.blocks[mark:]
	if len(got) != 3 || got[0].channel != "D2" || got[0].thread != "" {
		t.Fatalf("the new card must be posted (not edited) in the new DM: %+v", got)
	}
	newRoot := fmt.Sprintf("ts%d", mark+1)
	if got[1].thread != newRoot || got[2].thread != newRoot || got[2].channel != "D2" || len(got[2].actionIDs) == 0 {
		t.Fatalf("the plan and gate must follow into the new thread: %+v", got)
	}
	if e.row().ChannelID != "D2" || !e.row().GateTs.Valid {
		t.Fatalf("anchor not moved or gate not re-stamped: %+v", e.row())
	}
	if len(e.cl.swapped) != 1 || !e.cl.swapped[0].CardFingerprint.Valid {
		t.Fatalf("the swap must carry the render metadata: %+v", e.cl.swapped)
	}
}

func TestCardDrainDropsAPostOnMismatchAndMarks(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.withPlan()
	e.steady("running")
	e.cl.slackID = "U2"
	e.rc().Status = "awaiting_approval"
	mark := len(e.fp.blocks)
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
	if len(e.fp.blocks) != mark || len(e.cl.swapped) != 0 || len(e.cl.invalidated) != 0 {
		t.Fatalf("with a card source the drain must not post or replace: %+v", e.fp.blocks[mark:])
	}
	if _, ok := e.marks()[e.id]; !ok {
		t.Fatal("the dropped post must mark the run for the writer")
	}
	e.settle()
	if e.row().ChannelID != "D2" || !e.row().GateTs.Valid {
		t.Fatalf("the writer must replace the root and the gate re-post: %+v", e.row())
	}
}

func TestCardDrainFindingNoAnchorMarksAndDrops(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
	if len(e.fp.blocks)+len(e.fp.updateBlocks) != 0 || len(e.cl.upserted) != 0 {
		t.Fatalf("the drain must not create the root: %+v", e.fp.blocks)
	}
	if p := e.marks()[e.id]; p != PriorityStatus {
		t.Fatalf("it must mark the run immediate, got %v", p)
	}
}

func TestCardOneWriterHandleAndUpdateRootNeverTouchTheRoot(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	posts, edits := e.rootPosts(), e.rootEdits()
	anchor := *e.row()
	rc := *e.rc()
	for _, status := range []string{"running", "paused", "queued"} {
		rc.Status = status
		*e.rc() = rc
		e.n.handle(context.Background(), stateEvent{runID: e.id, status: status})
	}
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet"})
	e.rc().Health = "stalled"
	e.n.handleHealth(context.Background(), healthEvent{runID: e.id, health: "stalled", reason: "quiet", nudge: false})
	e.n.updateRoot(context.Background(), *e.rc(), &anchor, func() (string, []slack.Block) { return "x", nil })
	if e.rootPosts() != posts || e.rootEdits() != edits {
		t.Fatalf("handle, handleHealth and updateRoot must not post or edit the root: posts %d->%d edits %d->%d",
			posts, e.rootPosts(), edits, e.rootEdits())
	}
	if len(e.n.rootRenders) != 0 {
		t.Fatal("rootRenders must stay untouched")
	}
	if p := e.marks()[e.id]; p < PriorityStatus {
		t.Fatalf("they must mark the run immediate, got %v", p)
	}
}

func TestCardWriterDrainsAfterCreateAndEnqueuesReconcile(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.n.markCard(e.id, PriorityStatus)
	e.writer()
	select {
	case ev := <-e.n.ch:
		if ev.runID != e.id || !ev.reconcile {
			t.Fatalf("unexpected handoff event %+v", ev)
		}
	default:
		t.Fatal("creating the root must enqueue a thread reconcile for the drain")
	}
}

func TestCardRunStartsAndJoinsTheWriter(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.n.cards.now = time.Now // the real clock: Run owns the loop
	seen := make(chan struct{}, 1)
	e.src.mu.Lock()
	e.src.seen = seen
	e.src.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { e.n.Run(ctx); close(stopped) }()
	e.n.markCard(e.id, PriorityDecision)
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("the writer goroutine never served the mark")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Run must join the writer and return when its context ends")
	}
}

func TestCardMarksPerImmediateSource(t *testing.T) {
	type marker func(e *writerCardEnv)
	question := func(e *writerCardEnv) {
		e.rc().Status = "awaiting_input"
		e.rc().LatestQuestionID = "q-1"
		e.cl.question = questionJSON(t, "q-1", questionItem())
	}
	cases := []struct {
		name string
		prep func(e *writerCardEnv)
		do   marker
		want Priority
	}{
		{"state", func(e *writerCardEnv) {}, func(e *writerCardEnv) { e.publish("paused") }, PriorityStatus},
		{"terminal state", func(e *writerCardEnv) {}, func(e *writerCardEnv) { e.publish("completed") }, PriorityTerminal},
		{"health", func(e *writerCardEnv) {}, func(e *writerCardEnv) { e.rc().Health = "stalled"; e.n.PublishHealth(e.id, "stalled", "quiet", false) }, PriorityStatus},
		{"gate open", func(e *writerCardEnv) { e.withPlan() }, func(e *writerCardEnv) {
			e.rc().Status = "awaiting_approval"
			e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
		}, PriorityDecision},
		{"gate close", func(e *writerCardEnv) {
			e.withPlan()
			e.rc().Status = "awaiting_approval"
			e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
			e.writer()
		}, func(e *writerCardEnv) {
			e.rc().Status = "running"
			e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"})
		}, PriorityDecision},
		{"question open", func(e *writerCardEnv) {}, func(e *writerCardEnv) {
			question(e)
			e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_input"})
		}, PriorityDecision},
		{"gatekeeper resolve", func(e *writerCardEnv) {
			e.withPlan()
			e.rc().Status = "awaiting_approval"
			e.n.handle(context.Background(), stateEvent{runID: e.id, status: "awaiting_approval"})
			e.writer()
		}, func(e *writerCardEnv) {
			sub := &fakeSubmitter{run: awaitingRun(e.id, e.rc().UserID)}
			sub.cl = newFakeClaimer(*e.row())
			g := NewGatekeeper(e.cl, sub, e.fp, nil)
			g.SetOnDecision(e.n.MarkDecision)
			a := gateAction(ActionGateApprove, e.id)
			a.MessageTS = e.row().GateTs.String
			g.HandleBlockAction(context.Background(), a)
		}, PriorityDecision},
		{"replier answer", func(e *writerCardEnv) {}, func(e *writerCardEnv) {
			fs := &fakeReplierStore{user: store.User{ID: e.rc().UserID}, anchor: questionAnchor(e.id, "q-9", questionCardTS)}
			sub := &fakeSubmitter{run: parkedRun(e.id, e.rc().UserID)}
			r := NewReplier(fs, sub, e.fp, nil)
			r.SetOnDecision(e.n.MarkDecision)
			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))
		}, PriorityDecision},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.steady("running")
			tc.prep(e)
			e.settle()
			if len(e.marks()) != 0 {
				t.Fatal("setup left marks behind")
			}
			if _, ok := e.n.store.(CardSweepStore); ok {
				t.Fatal("the sweep must be off: this test counts what the source alone writes")
			}
			base := e.rootEdits()
			// Every source changes what the card shows (a new note, and on a compact card the
			// footer's Updated time it moves), so a lost or doubled write is
			// visible: exactly one edit, never none and never two.
			e.bumpNote("after " + tc.name)
			tc.do(e)
			if got := e.marks()[e.id]; got != tc.want {
				t.Fatalf("the source must mark the run at priority %v, got %v", tc.want, got)
			}
			if got := e.writer(); got != 1 {
				t.Fatalf("one mark must produce one card pass, got %d", got)
			}
			if got := e.rootEdits() - base; got != 1 {
				t.Fatalf("one source must produce exactly one card edit, got %d", got)
			}
		})
	}
}

func TestCardTelemetryKindsMarkAndOthersDoNot(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	for _, kind := range []string{"text", "status", "thinking", "user_message"} {
		e.n.PublishMessage(e.id, 0, kind, "", "", "", nil, time.Time{})
	}
	for len(e.n.msgCh) > 0 { // the chat path still gets its own frames, unchanged
		<-e.n.msgCh
	}
	if len(e.marks()) != 0 {
		t.Fatalf("only tool_use, progress_note and result are telemetry marks: %v", e.marks())
	}
	for _, kind := range []string{"tool_use", "progress_note", "result"} {
		e = newWriterCardEnv(t, "running")
		e.n.chatDecided.Store(e.id, false) // already classified non-chat: the chat path skips it
		e.n.PublishMessage(e.id, 0, kind, "", "", "", nil, time.Time{})
		if p := e.marks()[e.id]; p != PriorityTelemetry {
			t.Fatalf("%s must mark telemetry before the chat filters, got %v", kind, p)
		}
	}
}

func TestCardWriterOffWithoutSourceOrStore(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.n.SetRunCardSource(nil)
	e.n.PublishState(e.id, "running")
	e.telemetry()
	if len(e.marks()) != 0 {
		t.Fatal("no source: nothing may be marked")
	}
	n := NewNotifier(&fakeNotifStore{rc: baseRun("running")}, &fakePoster{}, fixedBase, nil)
	n.SetRunCardSource(&cardSrc{clk: e.clk})
	n.markCard(uuid.New(), PriorityStatus)
	if len(n.cards.dirty) != 0 || n.cardActive() {
		t.Fatal("a store without the card queries must leave the writer off")
	}
}

func questionItem() runquestion.Item {
	return runquestion.Item{Header: "Store", Question: "Which store?"}
}
