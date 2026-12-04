package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 M4: the reconcile sweep, the final card and the upgrade of in-flight runs. The sweep's
// SQL selection is covered by TestClaimSlackCardSweepLiveDB; here the claim is a fake that returns
// the rows a test names, and the tests assert what the notifier does with them.

// sweepLive is the card store with a scripted ClaimSlackCardSweep.
type sweepLive struct {
	*cardLive
	batches [][]store.ClaimSlackCardSweepRow
	claims  int
	kinds   [][]string
	err     error
	called  chan struct{}
}

func (s *sweepLive) ClaimSlackCardSweep(_ context.Context, kinds []string) ([]store.ClaimSlackCardSweepRow, error) {
	if s.called != nil {
		select {
		case s.called <- struct{}{}:
		default:
		}
	}
	s.claims++
	s.kinds = append(s.kinds, kinds)
	if s.err != nil {
		return nil, s.err
	}
	if len(s.batches) == 0 {
		return nil, nil
	}
	b := s.batches[0]
	s.batches = s.batches[1:]
	return b, nil
}

// withSweep installs the scripted claim as the notifier's store.
func (e *writerCardEnv) withSweep() *sweepLive {
	sw := &sweepLive{cardLive: e.cl}
	e.n.store = sw
	e.n.cardStore = sw
	return sw
}

func (s *sweepLive) queue(rows ...store.ClaimSlackCardSweepRow) { s.batches = append(s.batches, rows) }

// sweep runs one sweep now, whatever the tick.
func (e *writerCardEnv) sweep() {
	e.t.Helper()
	e.n.cards.sweepAt = time.Time{}
	e.n.cards.sweepIfDue(context.Background())
}

// restart models a process restart: the dirty set, memos and timers are gone, the store stays.
func (e *writerCardEnv) restart() {
	e.t.Helper()
	w := newCardWriter(e.n)
	w.now = e.clk.now
	e.n.cards = w
	e.n.reconcileQueued.Clear()
}

func (e *writerCardEnv) claimRow(status string, card, thread, invalidated bool) store.ClaimSlackCardSweepRow {
	return store.ClaimSlackCardSweepRow{RunID: e.id, Status: status, NeedsCard: card, NeedsThread: thread, Invalidated: invalidated}
}

func (e *writerCardEnv) final() bool { return e.row() != nil && e.row().CardFinalAt.Valid }

func (e *writerCardEnv) lastRootEditFallback() string {
	for i := len(e.fp.updateBlocks) - 1; i >= 0; i-- {
		if c := e.fp.updateBlocks[i]; e.row() != nil && c.ts == e.row().RootTs {
			return c.fallback
		}
	}
	return ""
}

func TestCardTerminalGoldensM4(t *testing.T) {
	for _, c := range terminalSweepGoldenTable() {
		t.Run(c.name, func(t *testing.T) { renderGolden(t, c.name, c.view()) })
	}
}

// terminalSweepGoldenTable is the terminal cases of the sweep milestone.
func terminalSweepGoldenTable() []cardGoldenCase {
	finished := time.Date(2026, 11, 29, 14, 26, 0, 0, time.UTC)
	mr := func(rc *store.GetSlackRunContextRow) {
		rc.MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/4744", Valid: true}
		rc.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
	}
	done := func(n int, ids ...string) func(*apitypes.RunDTO) {
		return func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: "done", MilestoneDone: n, MilestoneTotal: 5}
			d.MilestonesCompleted, d.MilestonesInProgress = ids, nil
			fin := finished
			d.FinishedAt = &fin
			d.BudgetUsedSeconds = ip(41 * 60)
			d.Usage = &apitypes.UsageDTO{InputTokens: 1_800_000, OutputTokens: 120_000, CostUSD: 5.2, CostStatus: "metered"}
		}
	}
	cases := []struct {
		name string
		rc   func(*store.GetSlackRunContextRow)
		dto  func(*apitypes.RunDTO)
	}{
		{"completed_partial", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.StatusSince = "completed", ts(finished)
			rc.StopKind = pgtype.Text{String: "scope_capped", Valid: true}
			mr(rc)
		}, done(3, "M1", "M2", "M3")},
		{"cancelled_with_pr", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.StatusSince = "cancelled", ts(finished)
			mr(rc)
		}, done(2, "M1", "M2")},
		{"needs_landing", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.StatusSince = "failed", ts(finished)
			rc.FailOrigin = pgtype.Text{String: "workflow_scope_missing", Valid: true}
			rc.HasPreservedPatch = true
			rc.FailureReason = pgtype.Text{String: "Push rejected: the branch touches .github/workflows.", Valid: true}
		}, done(4, "M1", "M2", "M3", "M4")},
	}
	var out []cardGoldenCase
	for _, c := range cases {
		rc, dto := cardRCUsage(cardRC()), cardDTO()
		c.rc(&rc)
		c.dto(&dto)
		out = append(out, cardGoldenCase{name: c.name, rc: rc, dto: dto, cap: cardTestCap})
	}
	return out
}

// A terminal status renders the final card and records card_final_at on every write path.
func TestCardFinalIsRecordedOnEveryPath(t *testing.T) {
	t.Run("edit", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		if e.final() {
			t.Fatal("a running card is not final")
		}
		e.publish("completed")
		e.settle()
		if !e.final() || !strings.Contains(e.lastRootEditFallback(), "Completed") {
			t.Fatalf("the terminal edit must record the final card: %+v / %q", e.row(), e.lastRootEditFallback())
		}
	})
	t.Run("post", func(t *testing.T) {
		e := newWriterCardEnv(t, "completed")
		e.publish("completed")
		e.settle()
		if !e.final() {
			t.Fatalf("a first terminal post must record the final card: %+v", e.row())
		}
	})
	t.Run("equal check", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		e.publish("completed")
		e.settle()
		e.row().CardFinalAt = pgtype.Timestamptz{} // as if the bookkeeping write had been lost
		edits := e.edits()
		e.n.markCard(e.id, PriorityTerminal)
		e.settle()
		if e.edits() != edits || !e.final() {
			t.Fatalf("an equal terminal fingerprint makes no edit but records the final form: edits=%d %+v", e.edits()-edits, e.row())
		}
		if last := e.cl.checks[len(e.cl.checks)-1]; !last.Final {
			t.Fatalf("the check must carry final: %+v", last)
		}
	})
	t.Run("swap", func(t *testing.T) {
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		e.cl.slackID = "U2" // the owner relinked
		e.publish("completed")
		e.settle()
		if e.row().ChannelID != "D2" || !e.final() {
			t.Fatalf("a terminal replacement must be final: %+v", e.row())
		}
	})
}

// A never-carded legacy anchor is rendered by an immediate terminal mark, on its own coordinates.
func TestCardImmediateTerminalMarkRendersLegacyNeverCardedAnchor(t *testing.T) {
	e := newWriterCardEnv(t, "completed")
	e.cl.row = &store.SlackRunMessage{RunID: e.id, ChannelID: "D1", RootTs: "1700.1"}
	e.publish("completed")
	e.settle()
	if e.rootPosts() != 0 || e.rootEdits() != 1 {
		t.Fatalf("one edit of the legacy root and no root post: edits=%d posts=%d", e.rootEdits(), e.rootPosts())
	}
	if !e.final() || !e.row().CardFingerprint.Valid {
		t.Fatalf("the legacy anchor must now be a final card: %+v", e.row())
	}
}

// The post-terminal re-renders: an immediate mark on a final card makes exactly one edit, and a
// telemetry mark makes none (nor any read).
func TestCardPostTerminalChangesReRenderTheFinalCard(t *testing.T) {
	cases := []struct {
		name   string
		status string
		first  func(e *writerCardEnv)
		change func(e *writerCardEnv)
		want   string
	}{
		{"needs landing", "failed",
			func(e *writerCardEnv) { e.rc().FailOrigin = txt("workflow_scope_missing") },
			func(e *writerCardEnv) { e.rc().HasPreservedPatch = true },
			"needs landing"},
		{"cancelled with an existing PR", "cancelled",
			func(e *writerCardEnv) {},
			func(e *writerCardEnv) {
				e.rc().MrWebUrl, e.rc().MrIid = txt("https://github.com/acme/api/pull/9"), text8(9)
			},
			""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			e.steady("running")
			c.first(e)
			e.publish(c.status)
			e.settle()
			if !e.final() {
				t.Fatalf("the card must be final before the change: %+v", e.row())
			}
			before := e.rootEdits()
			c.change(e)
			e.n.PublishState(e.id, c.status)
			e.settle()
			if e.rootEdits() != before+1 {
				t.Fatalf("an immediate mark on a final card must edit it once: %d -> %d", before, e.rootEdits())
			}
			if c.want != "" && !strings.Contains(e.lastRootEditFallback(), c.want) {
				t.Fatalf("the re-render must say %q: %q", c.want, e.lastRootEditFallback())
			}
			if c.name == "cancelled with an existing PR" {
				last := e.fp.edited[len(e.fp.edited)-1]
				if !strings.Contains(fmt.Sprint(emittedText(t, last).all()), "pull/9") {
					t.Fatalf("the cancelled card must carry the PR link")
				}
			}
		})
	}
}

// A publication hold is never terminal: a running, carded run moves to recovery_wait, the card is
// edited once to say publishing is held, and it does not become the final card.
func TestCardPublicationHoldEditsTheLiveCardAndIsNotFinal(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	if e.final() {
		t.Fatal("a running card is not final")
	}
	before := e.rootEdits()
	e.rc().Status = "recovery_wait"
	e.rc().RecoveryWaitCause = txt(forgeUnreachableCause)
	e.cl.crossCheckRun.RecoveryWaitPhase = txt(publicationPhaseWire)
	e.cl.pubSide = &store.RunPublicationResume{HoldReason: txt("publication_source_unavailable")}
	e.n.PublishState(e.id, "recovery_wait")
	e.settle()
	if e.rootEdits() != before+1 {
		t.Fatalf("the hold must edit the card once: %d -> %d", before, e.rootEdits())
	}
	if !strings.Contains(e.lastRootEditFallback(), "publishing held") {
		t.Fatalf("the card must say publishing is held: %q", e.lastRootEditFallback())
	}
	if e.final() {
		t.Fatalf("a publication hold must not record the final card: %+v", e.row())
	}
}

func TestCardNoTelemetryCallAfterFinal(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.publish("completed")
	e.settle()
	if !e.final() {
		t.Fatal("not final")
	}
	reads, edits, posts := e.src.reads(), e.edits(), len(e.fp.posted)
	for i := 0; i < 5; i++ {
		e.bumpNote(fmt.Sprintf("late %d", i))
		e.telemetry()
		e.clk.advance(30 * time.Second)
		e.settle()
	}
	if e.src.reads() != reads || e.edits() != edits || len(e.fp.posted) != posts {
		t.Fatalf("telemetry after the final card must cost nothing: reads+%d edits+%d", e.src.reads()-reads, e.edits()-edits)
	}
	if m := e.marks(); len(m) != 0 {
		t.Fatalf("no dirty entry may be left: %v", m)
	}
}

func TestCardSweepRepairsADroppedTerminalEvent(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	sw := e.withSweep()
	e.rc().Status = "completed" // PublishState never reached the notifier
	sw.queue(e.claimRow("completed", true, false, false))
	e.sweep()
	e.settle()
	if !e.final() || !strings.Contains(e.lastRootEditFallback(), "Completed") {
		t.Fatalf("the sweep must repair the card: %+v / %q", e.row(), e.lastRootEditFallback())
	}
}

func TestCardSweepRepairsAFailedFinalEditAfterARestart(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	sw := e.withSweep()
	e.fp.updErr = func(int, string, []slack.Block) error { return errors.New("boom") }
	e.publish("completed")
	e.settle()
	if e.final() {
		t.Fatal("a failed final edit must not record the final card")
	}
	e.fp.updErr = nil
	e.restart()
	e.settle()
	if e.final() {
		t.Fatal("nothing remembers the run after a restart")
	}
	sw.queue(e.claimRow("completed", true, false, false))
	e.sweep()
	e.settle()
	if !e.final() {
		t.Fatalf("the next sweep must complete the final edit: %+v", e.row())
	}
}

func TestCardSweepRepairsADroppedTelemetryEvent(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	sw := e.withSweep()
	e.bumpNote("progress the worker reported while the process was down")
	e.rc().LastSeq += 3
	sw.queue(e.claimRow("running", true, false, false))
	e.clk.advance(30 * time.Second) // telemetry keeps the writer's per-run floor
	edits := e.edits()
	e.sweep()
	e.settle()
	if e.edits() != edits+1 || e.row().CardSeq.Int64 != int64(e.rc().LastSeq) {
		t.Fatalf("the sweep must refresh the card to the run's seq: edits+%d seq=%v", e.edits()-edits, e.row().CardSeq)
	}
}

func TestCardSweepTerminalReplacementAcrossARestart(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	sw := e.withSweep()
	// The process died after the invalidation: the run finished meanwhile and the owner relinked.
	e.row().DeliveryInvalidatedAt = ts(e.clk.now())
	e.cl.slackID = "U2"
	e.rc().Status = "completed"
	e.restart()
	posts := e.rootPosts()
	sw.queue(e.claimRow("completed", true, false, true))
	e.sweep()
	e.settle()
	if e.row().ChannelID != "D2" || e.row().DeliveryInvalidatedAt.Valid || !e.final() {
		t.Fatalf("the sweep must replace the anchor with the final card: %+v", e.row())
	}
	if e.rootPosts() != posts+1 {
		t.Fatalf("exactly one replacement root: %d", e.rootPosts()-posts)
	}
}

func TestCardSweepRecoversAFinalizedInvalidatedRowAfterARestart(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	e.publish("completed")
	e.settle()
	if !e.final() {
		t.Fatal("not final")
	}
	sw := e.withSweep()
	e.row().DeliveryInvalidatedAt = ts(e.clk.now())
	e.cl.slackID = "U2"
	e.restart()
	sw.queue(e.claimRow("completed", true, false, true))
	e.sweep()
	e.settle()
	if e.row().ChannelID != "D2" || e.row().DeliveryInvalidatedAt.Valid || !e.final() {
		t.Fatalf("a final card on an invalidated anchor must still be replaced: %+v", e.row())
	}
}

func TestCardSweepCompletesAFailedReplacementPost(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.steady("running")
	sw := e.withSweep()
	e.cl.slackID = "U2"
	e.fp.postErr = func(string, []slack.Block) error { return errors.New("slack: down") }
	e.n.markCard(e.id, PriorityStatus)
	e.settle()
	if !e.row().DeliveryInvalidatedAt.Valid || e.row().ChannelID != "D1" {
		t.Fatalf("a failed replacement post leaves the anchor invalidated: %+v", e.row())
	}
	e.fp.postErr = nil
	e.restart()
	sw.queue(e.claimRow("running", true, false, true))
	e.sweep()
	e.settle()
	if e.row().ChannelID != "D2" || e.row().DeliveryInvalidatedAt.Valid {
		t.Fatalf("the next sweep must complete the replacement: %+v", e.row())
	}
}

func TestCardSweepRePostsAFailedDecisionPost(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	sw := e.withSweep()
	gateFails := true
	e.fp.blocksErr = func(c blockCall) error {
		if gateFails && isGateCard(c) {
			return errors.New("slack: boom")
		}
		return nil
	}
	e.publish("awaiting_approval")
	e.settle()
	if e.row().GateTs.Valid {
		t.Fatal("the gate post failed")
	}
	gateFails = false
	e.restart()
	e.drain()
	if e.row().GateTs.Valid {
		t.Fatal("nothing re-drives the gate after a restart")
	}
	sw.queue(e.claimRow("awaiting_approval", false, true, false))
	e.sweep()
	if e.rootEdits() != 0 {
		t.Fatal("a thread candidate never edits the root")
	}
	e.settle()
	if !e.row().GateTs.Valid {
		t.Fatalf("the sweep's threadReconcile must re-post the gate: %+v", e.row())
	}
}

// A row with both card and thread work must still get its reconcile when the card edit is refused:
// writeCard returns before cardThreadWork then, so the gate would starve every sweep.
func TestCardSweepRePostsAMissingGateWhenTheRootEditIsRefused(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	sw := e.withSweep()
	gateFails := true
	e.fp.blocksErr = func(c blockCall) error {
		if gateFails && isGateCard(c) {
			return errors.New("slack: boom")
		}
		return nil
	}
	e.steady("awaiting_approval")
	if e.row().GateTs.Valid {
		t.Fatal("the gate post failed")
	}
	gateFails = false
	e.restart()
	e.bumpNote("progress while the gate was missing")
	e.rc().LastSeq += 3
	e.fp.updErr = func(int, string, []slack.Block) error { return fmt.Errorf("edit: %w", ErrSlackBudgetDenied) }
	e.clk.advance(time.Minute)
	sw.queue(e.claimRow("awaiting_approval", true, true, false))
	e.sweep()
	e.settle()
	if !e.row().GateTs.Valid {
		t.Fatalf("the sweep's reconcile must re-post the gate although the root edit is refused: %+v", e.row())
	}
}

// A claimed row that is Invalidated AND NeedsThread gets both a card mark and a reconcile. The
// plan and the gate land once under the new root and nothing is posted or edited at the old
// coordinates. settle runs the writer before the drain, so the drain-first order is not pinned here.
func TestCardSweepInvalidatedRowWithThreadWorkReplacesTheAnchorAndRePostsTheGate(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	sw := e.withSweep()
	gateFails := true
	e.fp.blocksErr = func(c blockCall) error {
		if gateFails && isGateCard(c) {
			return errors.New("slack: boom")
		}
		return nil
	}
	e.steady("awaiting_approval")
	if e.row().GateTs.Valid {
		t.Fatal("the gate post failed")
	}
	gateFails = false
	oldRoot := e.row().RootTs
	if e.row().ChannelID != "D1" {
		t.Fatalf("setup: the old anchor must be in D1: %+v", e.row())
	}
	e.row().DeliveryInvalidatedAt = ts(e.clk.now())
	e.cl.slackID = "U2" // the owner relinked
	e.restart()
	blocks, updates, posts, plain := len(e.fp.blocks), len(e.fp.updateBlocks), len(e.fp.posts), len(e.fp.updates)
	sw.queue(e.claimRow("awaiting_approval", true, true, true))
	e.sweep()
	e.settle()

	for _, c := range e.fp.blocks[blocks:] {
		if c.channel == "D1" {
			t.Fatalf("a post went to the old channel: %+v", c)
		}
	}
	for _, c := range e.fp.updateBlocks[updates:] {
		if c.channel == "D1" || c.ts == oldRoot {
			t.Fatalf("an edit went to the old coordinates: %+v", c)
		}
	}
	if len(e.fp.posts) != posts || len(e.fp.updates) != plain {
		t.Fatalf("no plain post or update expected: posts+%d updates+%d", len(e.fp.posts)-posts, len(e.fp.updates)-plain)
	}
	r := e.row()
	if r.ChannelID != "D2" || r.RootTs == oldRoot || r.DeliveryInvalidatedAt.Valid {
		t.Fatalf("the anchor must move to the new DM: %+v", r)
	}
	if !r.GateTs.Valid {
		t.Fatalf("the gate must be posted under the new root: %+v", r)
	}
	rootPosts, threadPosts, gates := 0, 0, 0
	for _, c := range e.fp.blocks[blocks:] {
		switch {
		case c.thread == "":
			rootPosts++
		case c.channel == "D2" && c.thread == r.RootTs:
			threadPosts++
			if isGateCard(c) {
				gates++
			}
		default:
			t.Fatalf("a post outside the new root: %+v", c)
		}
	}
	if rootPosts != 1 || threadPosts != 2 || gates != 1 {
		t.Fatalf("one new root, then the plan and the gate once each: root=%d thread=%d gates=%d", rootPosts, threadPosts, gates)
	}
}

func TestCardSweepFinalRowWithThreadWorkOnlyGetsAReconcile(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_approval")
	e.withPlan()
	e.steady("awaiting_approval")
	gateTs := e.row().GateTs.String
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		if ts == gateTs {
			return errors.New("boom") // the close fails; the root edit lands
		}
		return nil
	}
	e.publish("completed")
	e.settle()
	if !e.final() || !e.row().GateTs.Valid {
		t.Fatalf("a final card with its gate still open: %+v", e.row())
	}
	e.fp.updErr = nil
	sw := e.withSweep()
	e.restart()
	root := e.rootEdits()
	sw.queue(e.claimRow("completed", false, true, false))
	e.sweep()
	if m := e.marks(); len(m) != 0 {
		t.Fatalf("the sweep must not card-mark a final row: %v", m)
	}
	e.settle()
	if e.row().GateTs.Valid {
		t.Fatalf("the reconcile must close the open gate: %+v", e.row())
	}
	if e.rootEdits() != root { // the close's own decision mark may re-read the card, which is then unchanged
		t.Fatalf("thread work on a final card must not edit the root: +%d", e.rootEdits()-root)
	}
}

func TestCardSweepUnchangedRunAfterTenMinutesMakesNoAPICall(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.src.dto.BudgetUsedSeconds = nil
	e.src.dto.BudgetTotalSeconds = nil
	e.steady("running")
	sw := e.withSweep()
	edits, posts, reads, upd := e.edits(), len(e.fp.posted), e.src.reads(), len(e.fp.updateBlocks)
	e.clk.advance(11 * time.Minute)
	sw.queue(e.claimRow("running", true, false, false))
	e.sweep()
	e.settle()
	if e.edits() != edits || len(e.fp.posted) != posts || len(e.fp.updateBlocks) != upd {
		t.Fatalf("an unchanged render must make no Slack call: edits+%d", e.edits()-edits)
	}
	if e.src.reads() != reads+1 {
		t.Fatalf("one read for the check: %d", e.src.reads()-reads)
	}
}

// An in-flight legacy anchor (no card fields) becomes a card on the first sweep: one chat.update
// to the legacy coordinates and no post.
func TestCardSweepUpgradesALegacyInFlightAnchor(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	e.cl.row = &store.SlackRunMessage{RunID: e.id, ChannelID: "D1", RootTs: "1700.1"}
	sw := e.withSweep()
	row := e.claimRow("running", true, false, false)
	row.StatusChanged = true // a never-carded row has no rendered status
	sw.queue(row)
	e.sweep()
	e.settle()
	if len(e.fp.edited) != 1 || e.rootEdits() != 1 || e.fp.updateBlocks[0].ts != "1700.1" || e.fp.updateBlocks[0].channel != "D1" {
		t.Fatalf("one chat.update at the legacy coordinates: edits=%d %+v", len(e.fp.edited), e.fp.updateBlocks)
	}
	if len(e.fp.posted) != 0 || len(e.fp.blocks) != 0 {
		t.Fatalf("no post: %d %d", len(e.fp.posted), len(e.fp.blocks))
	}
	if !e.row().CardFingerprint.Valid || e.row().RootTs != "1700.1" {
		t.Fatalf("the legacy row must carry the card now: %+v", e.row())
	}
}

func TestCardSweepTicksEveryMinuteAndPassesTheExcludedKinds(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	sw := e.withSweep()
	w := e.n.cards
	if cardSweepEvery != time.Minute {
		t.Fatalf("the sweep period is one minute: %v", cardSweepEvery)
	}
	next := w.sweepIfDue(context.Background())
	if sw.claims != 1 || !next.Equal(e.clk.now().Add(time.Minute)) {
		t.Fatalf("the first sweep runs at once: claims=%d next=%v", sw.claims, next)
	}
	e.clk.advance(time.Minute - time.Second)
	w.sweepIfDue(context.Background())
	if sw.claims != 1 {
		t.Fatalf("no sweep before the minute is out: %d", sw.claims)
	}
	e.clk.advance(time.Second)
	w.sweepIfDue(context.Background())
	sw.err = errors.New("db down")
	e.clk.advance(time.Minute)
	w.sweepIfDue(context.Background())
	sw.err = nil
	e.clk.advance(time.Minute)
	w.sweepIfDue(context.Background())
	if sw.claims != 4 {
		t.Fatalf("one claim per minute, a failed one included: %d", sw.claims)
	}
	want := []string{runkind.Chat, runkind.CrossCheck, runkind.Judge, runkind.SelfImprove}
	if fmt.Sprint(sw.kinds[0]) != fmt.Sprint(want) {
		t.Fatalf("the claim must exclude %v, got %v", want, sw.kinds[0])
	}
	if !strings.Contains(e.logs.String(), "card sweep claim") {
		t.Fatalf("a failed claim must be logged: %s", e.logs.String())
	}
	if m := e.marks(); len(m) != 0 {
		t.Fatalf("an empty claim marks nothing: %v", m)
	}
}

func TestCardSweepRunLoopSweepsOnItsOwn(t *testing.T) {
	e := newWriterCardEnv(t, "running")
	sw := e.withSweep()
	sw.called = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.n.cards.run(ctx); close(done) }()
	select {
	case <-sw.called:
	case <-time.After(5 * time.Second):
		t.Error("the writer goroutine must run the first sweep at once")
	}
	cancel()
	<-done
}

// A never-carded terminal anchor (a legacy anchor of a run that finished before the card existed)
// reached only through thread work is untouched: closing its gate must not make the card writer edit
// the legacy root into a final card, nor post a new root for a relinked owner.
func TestCardSweepNeverCardedTerminalAnchorIsUntouched(t *testing.T) {
	for _, relinked := range []bool{false, true} {
		name := "same DM"
		if relinked {
			name = "relinked"
		}
		t.Run(name, func(t *testing.T) {
			e := newWriterCardEnv(t, "completed")
			e.cl.row = &store.SlackRunMessage{
				RunID: e.id, ChannelID: "D1", RootTs: "1700.1",
				GateTs: txt("1700.2"), GateGeneration: pgtype.Int4{Int32: 1, Valid: true},
			}
			if relinked {
				e.cl.slackID = "U2"
			}
			sw := e.withSweep()
			sw.queue(e.claimRow("completed", false, true, false))
			e.sweep()
			e.settle()
			if e.rootPosts() != 0 || e.rootEdits() != 0 || len(e.fp.updateBlocks) != 0 || len(e.fp.posted) != 0 {
				t.Fatalf("thread work must not touch a never-carded terminal anchor: rootPosts=%d rootEdits=%d updates=%d posts=%d",
					e.rootPosts(), e.rootEdits(), len(e.fp.updateBlocks), len(e.fp.posted))
			}
			if r := e.row(); r.CardFingerprint.Valid || r.ChannelID != "D1" || r.RootTs != "1700.1" || !r.GateTs.Valid {
				t.Fatalf("the anchor must be left as it was: %+v", r)
			}
			if m := e.marks(); len(m) != 0 {
				t.Fatalf("no card mark may be left: %v", m)
			}
		})
	}
}

// Telemetry-only drift (a newer seq or the 10-minute re-check) is marked at telemetry priority,
// so it keeps the writer's per-run floor; a real status change is marked at status priority and a
// terminal run at terminal priority.
func TestCardSweepMarksAtThePriorityTheDriftWarrants(t *testing.T) {
	cases := []struct {
		name    string
		status  string
		changed bool
		invalid bool
		want    Priority
	}{
		{"telemetry only", "running", false, false, PriorityTelemetry},
		{"status changed", "running", true, false, PriorityStatus},
		{"invalidated", "running", false, true, PriorityStatus},
		{"terminal", "completed", false, false, PriorityTerminal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newWriterCardEnv(t, "running")
			sw := e.withSweep()
			row := e.claimRow(c.status, true, false, c.invalid)
			row.StatusChanged = c.changed
			sw.queue(row)
			e.sweep()
			if got, ok := e.marks()[e.id]; !ok || got != c.want {
				t.Fatalf("mark priority = %v (marked %v), want %v", got, ok, c.want)
			}
		})
	}
}

// A legacy anchor (a question card recorded with no digest) is selected by the sweep's needs_thread
// arm. The sweep's reconcile reaches handleQuestion even though the root edit is refused, retires
// the old card and posts a fresh one that records a digest.
func TestCardSweepRecardsALegacyQuestionAnchorWhenTheRootEditIsRefused(t *testing.T) {
	e := newWriterCardEnv(t, "awaiting_input")
	sw := e.withSweep()
	e.rc().LatestQuestionID = "q-1"
	e.cl.question = questionJSON(t, "q-1", questionItem())
	e.publish("awaiting_input")
	e.settle()
	if e.row() == nil || !e.row().QuestionTs.Valid || !e.row().QuestionDigest.Valid {
		t.Fatalf("setup: the question card must be recorded with a digest: %+v", e.row())
	}
	oldTS := e.row().QuestionTs.String
	e.row().QuestionDigest = pgtype.Text{} // the row a previous release wrote
	posts := len(e.fp.blocks)

	e.restart()
	rootTS := e.row().RootTs
	var rootRefusals []error
	e.fp.updErr = func(_ int, ts string, _ []slack.Block) error {
		err := fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
		if ts == rootTS {
			rootRefusals = append(rootRefusals, err)
		}
		return err
	}
	// A changed root render (a new progress note and sequence), so the card writer really attempts
	// the root edit instead of skipping an unchanged card.
	e.bumpNote("progress while the card was legacy")
	e.rc().LastSeq += 3
	e.clk.advance(time.Minute)
	sw.queue(e.claimRow("awaiting_input", true, true, false))
	e.sweep()
	e.settle()

	if len(rootRefusals) == 0 || e.rootEdits() == 0 {
		t.Fatalf("the root edit must have reached the fake and been refused: refusals=%d rootEdits=%d", len(rootRefusals), e.rootEdits())
	}
	if !errors.Is(rootRefusals[0], ErrSlackBudgetDenied) {
		t.Fatalf("the root edit must return the injected error: %v", rootRefusals[0])
	}
	if len(e.fp.blocks) != posts+1 {
		t.Fatalf("one fresh question card must post: %d -> %d", posts, len(e.fp.blocks))
	}
	if got := e.row(); !got.QuestionDigest.Valid || got.QuestionDigest.String == "" || got.QuestionTs.String == oldTS {
		t.Fatalf("the anchor must record the new card and its digest: %+v", got)
	}
}
