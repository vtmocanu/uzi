package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The quiet-hours flush (PRD #4850 modules 4, 6 and 7): decisions first, then one summary through the
// claim machinery, what the summary renders, and what each failure does to the claim. The store is the
// in-memory fakeSched, the poster runs the real in-poster pacer on a fake clock (scheduled_fakes_test.go).

func (e *schedEnv) setNow(t time.Time) {
	e.clock.mu.Lock()
	e.clock.t = t
	e.clock.mu.Unlock()
}

// fire drives one run-state event through the drain, as the notifier's queue would.
func (e *schedEnv) fire(status string) {
	e.t.Helper()
	e.rc.Status = status
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: status})
}

func (e *schedEnv) key(prefix string) string { return prefix + ":" + e.id.String() }

func (e *schedEnv) row() *store.SlackRunMessage { return e.ls.row }

// notif seeds the row a deferred notification leaves.
func (e *schedEnv) notif(kind string, title string) uuid.UUID {
	id := uuid.New()
	if title != "" {
		e.fs.titles[id] = title
	}
	e.fs.add(parityUser, uuid.Nil, "automation", keyNotification(id), kind, quietWindowEnd)
	return id
}

// lines are the lines of the one summary posted, in order.
func (e *schedEnv) lines() []string {
	e.t.Helper()
	sums := e.summaries()
	if len(sums) != 1 {
		e.t.Fatalf("summaries posted = %d, want 1", len(sums))
	}
	if strings.TrimSpace(sums[0].text) == "" {
		return nil
	}
	return strings.Split(sums[0].text, "\n")
}

func (e *schedEnv) wantLine(lines []string, i int, want ...string) {
	e.t.Helper()
	if i >= len(lines) {
		e.t.Fatalf("line %d missing; lines: %q", i, lines)
	}
	for _, w := range want {
		if !strings.Contains(lines[i], w) {
			e.t.Fatalf("line %d = %q, want it to contain %q", i, lines[i], w)
		}
	}
}

// afterWindow is the common setup: an owner with quiet hours 22:00-08:00 and the decision opt-in at 23:10,
// then the clock at 08:30 when the window is over.
func (e *schedEnv) afterWindow() { e.setNow(quietAfter) }

func newQuietSched(t *testing.T, decisions bool) *schedEnv {
	t.Helper()
	return newSchedEnv(t, schedOpts{row: quietContext(decisions), now: quietInside})
}

// --- example 1: a gate and a completion wait, one summary at 08:00

func TestFlushPostsTheGateThenOneSummaryWhenTheWindowEnds(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval") // inside the window with the opt-in: deferred
	e.notif("schedule_error", "")
	if len(e.sp.requests("")) != 0 {
		t.Fatalf("nothing may be posted inside the window: %+v", e.sp.requests(""))
	}

	e.tick() // still inside: nothing is selected
	if len(e.sp.requests("")) != 0 || e.fs.callCount("ClaimAndOwnSlackSend") != 0 {
		t.Fatal("a tick inside the window must flush nothing")
	}

	e.afterWindow()
	e.tick()
	reqs := e.sp.requests("")
	if len(reqs) != 3 || reqs[0].kind != "blocks" || reqs[1].kind != "blocks" || reqs[2].kind != "summary" {
		t.Fatalf("requests = %+v, want the plan, the gate card, then the summary", reqs)
	}
	if !reqs[0].paced || !reqs[1].paced {
		t.Fatal("the gate re-post must run under the scheduled pacer")
	}
	if !e.row().GateTs.Valid || e.row().GateRevision.Int64 != 2 {
		t.Fatalf("the gate must be anchored at revision 2: %+v", e.row())
	}
	lines := e.lines()
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want the decision and the notification", lines)
	}
	e.wantLine(lines, 0, "Plan ready", "acme/api#4900", "<https://uzi.example/runs/"+e.id.String()+"|Open in uzi>")
	if strings.Contains(lines[0], "waiting") {
		t.Fatalf("an anchored decision is not waiting: %q", lines[0])
	}
	e.wantLine(lines, 1, "Schedule error")
	if it := e.fs.item(e.key("gate") + ":2"); it == nil || it.decisionState != "anchored" || !it.consumed || it.summarizedAt.IsZero() {
		t.Fatalf("the gate row must be anchored, consumed and summarized: %+v", it)
	}
	if s := e.fs.onlySend(); s.state != "posted" || s.attempts != 1 || s.consumedN != 1 || len(s.listed) != 1 {
		t.Fatalf("send = %+v, want posted after 1 attempt, one informational row consumed, one decision listed", s)
	}
	if n := len(e.timers); n != 0 {
		t.Fatalf("timers = %d", n)
	}
}

// Approved from the web at 07:00: the gate is dropped from the thread and from the summary.
func TestFlushDropsAGateResolvedBeforeTheWindowEnds(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.setRun("running", 2, "")
	e.afterWindow()
	e.tick()
	if got := len(e.sp.requests("blocks")); got != 0 {
		t.Fatalf("a resolved gate must not be re-posted: %d posts", got)
	}
	lines := e.lines()
	if len(lines) != 1 || !strings.Contains(lines[0], "Schedule error") {
		t.Fatalf("lines = %q, want only the notification", lines)
	}
	if it := e.fs.item(e.key("gate") + ":2"); it == nil || it.decisionState != "stale" || !it.consumed {
		t.Fatalf("the resolved gate row must be stale: %+v", it)
	}
	if e.fs.callCount("RecordSlackDeferredFailure") != 0 {
		t.Fatal("a retired decision is not a failed post")
	}
}

// Example 2's counterpart: a decision flush is its own pass. The decisions come first, every pending
// decision gets its attempt before the summary is claimed, and the summary lists what is left.
func TestFlushAttemptsDecisionsBeforeClaimingTheSummary(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()

	e.s.tick(context.Background())
	ev := <-e.s.ch
	e.n.handleScheduled(context.Background(), ev) // the first event: the decision only
	if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
		t.Fatal("the summary must not be claimed before the decision had its attempt")
	}
	if len(e.sp.requests("blocks")) != 2 {
		t.Fatalf("the first event must post the gate pair: %+v", e.sp.requests(""))
	}
	reoffered := false
	for len(e.s.ch) > 0 {
		if ev := <-e.s.ch; ev.kind == schedFlush && ev.owner == parityUser {
			reoffered = true // the owner is offered again for the next decision or the summary
		}
	}
	if !reoffered {
		t.Fatal("after a decision attempt the owner must be offered again")
	}
}

// --- identity revalidation of the decisions

func TestFlushRevalidatesDecisionsByIdentity(t *testing.T) {
	t.Run("a gate superseded by a newer revision is retired, not re-posted", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.gate(3) // the run moved on: revision 3 now awaits approval
		e.afterWindow()
		e.tick()
		if len(e.sp.requests("")) != 0 {
			t.Fatalf("nothing survives: %+v", e.sp.requests(""))
		}
		if it := e.fs.item(e.key("gate") + ":2"); it.decisionState != "stale" || !it.consumed {
			t.Fatalf("revision 2 row = %+v", it)
		}
	})
	t.Run("an answered question is retired", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.question("q-1")
		e.fire("awaiting_input")
		e.setRun("running", 0, "")
		e.afterWindow()
		e.tick()
		if len(e.sp.requests("")) != 0 {
			t.Fatalf("an answered question must not be re-posted or listed: %+v", e.sp.requests(""))
		}
		if it := e.fs.item(e.key("question") + ":q-1"); it.decisionState != "stale" {
			t.Fatalf("row = %+v", it)
		}
	})
	t.Run("a different open question is not the deferred one", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.question("q-1")
		e.fire("awaiting_input")
		e.question("q-2")
		e.afterWindow()
		e.tick()
		if len(e.sp.requests("")) != 0 {
			t.Fatalf("the superseded question must be dropped: %+v", e.sp.requests(""))
		}
	})
	t.Run("a surviving question gets its thread card, anchored with the question id", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.question("q-1")
		e.fire("awaiting_input")
		e.afterWindow()
		e.tick()
		if got := e.sp.requests("blocks"); len(got) != 1 || !got[0].paced {
			t.Fatalf("the question card must be one paced post: %+v", got)
		}
		if !e.row().QuestionTs.Valid || e.row().QuestionID.String != "q-1" {
			t.Fatalf("the question must be anchored: %+v", e.row())
		}
		lines := e.lines()
		e.wantLine(lines, 0, "Question", "Open in uzi")
	})
	t.Run("a decision a live anchor already shows is marked anchored without a post", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.row().GateTs, e.row().GateRevision = txt("g-ts"), text8(2) // #4845's recovery posted it meanwhile
		e.afterWindow()
		e.tick()
		if len(e.sp.requests("blocks")) != 0 {
			t.Fatalf("the card is on the anchor already: %+v", e.sp.requests("blocks"))
		}
		if it := e.fs.item(e.key("gate") + ":2"); it.decisionState != "anchored" || !it.consumed {
			t.Fatalf("row = %+v", it)
		}
	})
	t.Run("an invalidated anchor does not count as a card", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.row().GateTs, e.row().GateRevision = txt("g-ts"), text8(2)
		e.row().DeliveryInvalidatedAt = ts(quietInside)
		e.afterWindow()
		e.tick()
		it := e.fs.item(e.key("gate") + ":2")
		if it.decisionState == "anchored" {
			t.Fatalf("the invalidated anchor must not anchor the row: %+v", it)
		}
		// The card writer replaces the root (a hand-off): the attempt counts and no failure is recorded.
		if it.attemptedAt.IsZero() || it.attempts != 0 || e.fs.callCount("RecordSlackDeferredFailure") != 0 {
			t.Fatalf("a hand-off is the attempt, not a failed post: %+v", it)
		}
		if len(e.sp.requests("blocks")) != 0 {
			t.Fatalf("nothing is posted to an invalidated anchor: %+v", e.sp.requests("blocks"))
		}
	})
	t.Run("no anchor in card mode hands the decision to the card writer and counts as its attempt", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.ls.row = nil
		e.afterWindow()
		e.tick()
		if len(e.sp.requests("blocks")) != 0 {
			t.Fatalf("nothing is posted without a root: %+v", e.sp.requests("blocks"))
		}
		it := e.fs.item(e.key("gate") + ":2")
		if it.attemptedAt.IsZero() || it.attempts != 0 || !it.lastFailed.IsZero() {
			t.Fatalf("a hand-off is the attempt and no failure: %+v", it)
		}
		lines := e.lines()
		e.wantLine(lines, 0, "Plan ready", "waiting")
		if strings.Contains(lines[0], "posting failed") {
			t.Fatalf("a hand-off is not a failed post: %q", lines[0])
		}
	})
}

// --- a failed decision never blocks the summary

func TestFlushFailedDecisionIsListedWaitingAndRetriedAfterBackoff(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.sp.blocksErr = func(c blockCall) error {
		if len(c.actionIDs) > 0 {
			return errors.New("channel_not_found")
		}
		return nil
	}
	e.afterWindow()
	e.tick()

	it := e.fs.item(e.key("gate") + ":2")
	if it.decisionState != "pending" || it.consumed || it.attempts != 1 || it.lastFailed.IsZero() || it.attemptedAt.IsZero() {
		t.Fatalf("a failed card leaves the row pending with one recorded failure: %+v", it)
	}
	lines := e.lines()
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want the decision and the notification: the summary still posts", lines)
	}
	e.wantLine(lines, 0, "Plan ready", "Open in uzi", "waiting, posting failed")
	if s := e.fs.onlySend(); s.state != "posted" || len(s.listed) != 1 {
		t.Fatalf("send = %+v", s)
	}
	if it.summarizedAt.IsZero() {
		t.Fatal("a listed decision is summarized")
	}

	// The retry pass keeps trying: not inside its backoff, then after it.
	e.sp.blocksErr = nil
	e.clock.advance(30 * time.Second)
	e.tick()
	if len(e.sp.requests("blocks")) != 2 {
		t.Fatalf("inside the backoff nothing is retried: %d posts", len(e.sp.requests("blocks")))
	}
	e.clock.advance(2 * time.Minute)
	e.tick()
	if it.decisionState != "anchored" || !it.consumed {
		t.Fatalf("the retry must post the card and anchor the row: %+v", it)
	}
	if len(e.summaries()) != 1 {
		t.Fatalf("a posted summary slot never finalizes the decision and is not sent again: %d summaries", len(e.summaries()))
	}
}

// A decision whose flush attempt is still owed is left to that flush; the retry pass never posts it first.
func TestDecisionRetryLeavesAnOwedFlushAttemptToTheFlush(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.afterWindow()
	row := store.ClaimPendingSlackDecisionsRow{
		ID: e.fs.item(e.key("gate") + ":2").id, UserID: parityUser, RunID: pgtype.UUID{Bytes: e.id, Valid: true},
		ItemKey: e.key("gate") + ":2", WindowEnd: tstzOrNull(quietWindowEnd), CreatedAt: tstzOrNull(quietInside),
		FlushSlotEnd: tstzOrNull(quietWindowEnd),
	}
	e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}})
	if len(e.sp.requests("")) != 0 || e.fs.callCount("SetSlackDecisionAttempted") != 0 {
		t.Fatal("the owed flush attempt must be left to the flush")
	}
	// Attempted since its window ended: the retry pass may take it.
	row.AttemptedAt = tstzOrNull(quietAfter)
	e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}})
	if len(e.sp.requests("blocks")) != 2 {
		t.Fatalf("the retry must post the gate pair: %+v", e.sp.requests(""))
	}
}

// The retry pass yields a decision only to a flush that will attempt it. It posts the decision now
// when no flush is due and claimable (a newer row's later window holds the slot open, or the slot is
// already final), or when the due slot does not cover the row.
func TestDecisionRetryDoesNotWaitOnAFlushThatWillNotAttemptIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		slotEnd time.Time
	}{
		{"no flush is due or claimable", time.Time{}},
		{"the due slot ends before the row's window", quietWindowEnd.Add(-time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQuietSched(t, true)
			e.gate(2)
			e.fire("awaiting_approval")
			e.afterWindow()
			row := store.ClaimPendingSlackDecisionsRow{
				ID: e.fs.item(e.key("gate") + ":2").id, UserID: parityUser, RunID: pgtype.UUID{Bytes: e.id, Valid: true},
				ItemKey: e.key("gate") + ":2", WindowEnd: tstzOrNull(quietWindowEnd), CreatedAt: tstzOrNull(quietInside),
				FlushSlotEnd: tstzOrNull(tc.slotEnd),
			}
			e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}})
			if len(e.sp.requests("blocks")) != 2 {
				t.Fatalf("the retry must post the gate pair now: %+v", e.sp.requests(""))
			}
		})
	}
}

// Through the fake store's selection: with the owner's flush due and claimable the overdue gate is
// left to it; a newer quiet row whose window ends later, or a final send for the slot, means no flush
// will attempt it soon, so the retry pass posts it.
func TestDecisionRetryYieldsOnlyToAFlushThatIsDueAndClaimable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(e *schedEnv)
		yield bool
	}{
		{"flush due and claimable", func(*schedEnv) {}, true},
		{"a newer row's later window holds the slot open", func(e *schedEnv) {
			e.fs.add(parityUser, e.id, "progress", "progress:later", "k", e.fs.now().Add(12*time.Hour))
		}, false},
		{"the slot is already final", func(e *schedEnv) {
			e.fs.mu.Lock()
			e.fs.sends = append(e.fs.sends, &fsSend{id: uuid.New(), user: parityUser, kind: kindQuietFlush,
				slot: quietWindowEnd.UTC().Format("2006-01-02T15:04:05Z"), state: "posted", attempts: 1})
			e.fs.mu.Unlock()
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQuietSched(t, true)
			e.gate(2)
			e.fire("awaiting_approval")
			e.afterWindow()
			tc.setup(e)
			rows, err := e.fs.ClaimPendingSlackDecisions(context.Background(), 10)
			if err != nil || len(rows) != 1 || rows[0].FlushSlotEnd.Valid != tc.yield {
				t.Fatalf("claim = %+v (%v), want a due flush slot %v", rows, err, tc.yield)
			}
			e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: rows})
			want := 2
			if tc.yield {
				want = 0
			}
			if got := len(e.sp.requests("blocks")); got != want {
				t.Fatalf("%d gate posts, want %d", got, want)
			}
		})
	}
}

// --- the summary: what it renders

func TestFlushSummaryRendersAtMostTwentyLinesAndCountsTheRest(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	for i := 0; i < 22; i++ {
		e.notif("schedule_error", fmt.Sprintf("Schedule %02d failed", i))
	}
	overflowID := uuid.New()
	e.fs.mu.Lock()
	e.fs.items = append(e.fs.items, &fsItem{id: overflowID, user: parityUser, class: "overflow", key: "overflow:quiet", route: routeQuiet, kind: "overflow", folded: 7, created: quietInside})
	e.fs.mu.Unlock()
	e.afterWindow()
	e.tick()

	// The started send recorded the counter row its message read, so the finish subtracts from that row only.
	if got := e.fs.onlySend().overflowID; got != overflowID {
		t.Fatalf("started send recorded overflow id %v, want the counter row %v", got, overflowID)
	}
	lines := e.lines()
	if len(lines) != 20 {
		t.Fatalf("lines = %d, want 20: %q", len(lines), lines)
	}
	e.wantLine(lines, 0, "Plan ready")
	e.wantLine(lines, 1, "Schedule 00 failed")
	e.wantLine(lines, 19, "Schedule 18 failed")
	sum := e.summaries()[0]
	// 22 notifications, 19 fit beside the decision: 3 are not listed, plus 7 folded into overflow.
	if sum.contextTx != "10 more in uzi" || !strings.Contains(sum.fallback, "10 more in uzi") {
		t.Fatalf("more = %q (fallback %q), want 10 more in uzi", sum.contextTx, sum.fallback)
	}
	// Every owned row is consumed with the send, listed or not, and the reported overflow is subtracted.
	for _, it := range e.fs.items {
		if it.class == "overflow" {
			if it.folded != 0 || it.consumed {
				t.Fatalf("overflow = %+v, want folded 0 and still live", it)
			}
			continue
		}
		if !it.consumed {
			t.Fatalf("row %s left unconsumed: %+v", it.key, it)
		}
	}
}

// An overflow count with no counter row id to subtract it from would be reported again by every
// send, so the flush fails the attempt before the Slack call: nothing is started or posted and the
// owned rows are released.
func TestFlushOverflowCountWithoutACounterRowIDFailsBeforeTheCall(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.fs.mu.Lock()
	e.fs.items = append(e.fs.items, &fsItem{id: uuid.Nil, user: parityUser, class: "overflow", key: "overflow:quiet", route: routeQuiet, kind: "overflow", folded: 7, created: quietInside})
	e.fs.mu.Unlock()
	e.afterWindow()
	e.tick()
	if len(e.sp.requests("")) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
		t.Fatalf("nothing may be started or posted: %+v", e.sp.requests(""))
	}
	if s := e.fs.onlySend(); s.state != "failed_definite" || s.attempts != 1 {
		t.Fatalf("send = %+v, want failed_definite after one attempt", s)
	}
	for _, it := range e.fs.items {
		if it.class == "overflow" {
			if it.folded != 7 {
				t.Fatalf("the counter must be untouched: %+v", it)
			}
			continue
		}
		if it.consumed || it.claim != uuid.Nil {
			t.Fatalf("the owned rows must be released unchanged: %+v", it)
		}
	}
}

func TestFlushSummaryLinesNeverClaimACardAndCarryOnlyAppAuthoredLinks(t *testing.T) {
	e := newQuietSched(t, true)
	e.fs.ctxRow = quietContext(true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.ls.row = nil // no card can be posted: the decision stays waiting
	e.notif("judge_review", "Review is ready")
	e.notif("some_new_kind", "")
	e.afterWindow()
	e.tick()
	sum := e.summaries()[0]
	text := strings.ToLower(sum.text + sum.fallback)
	for _, banned := range []string{"card", "thread", "permalink"} {
		if strings.Contains(text, banned) {
			t.Fatalf("a line must not claim a %s: %q", banned, sum.text)
		}
	}
	lines := e.lines()
	e.wantLine(lines, 0, "Plan ready", "waiting")
	e.wantLine(lines, 1, "Review is ready")
	e.wantLine(lines, 2, "Notification")
	for _, l := range lines {
		if strings.Contains(l, "<https://") && !strings.Contains(l, "<https://uzi.example/runs/") {
			t.Fatalf("a link that is not the run's page: %q", l)
		}
	}
}

func TestFlushSummaryNoBaseURLMeansNoLink(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.n.baseURL = func(context.Context) (string, error) { return "", nil }
	e.afterWindow()
	e.tick()
	lines := e.lines()
	e.wantLine(lines, 0, "Plan ready")
	if strings.Contains(lines[0], "<") || strings.Contains(lines[0], "Open in uzi") {
		t.Fatalf("no base URL: no link: %q", lines[0])
	}
}

func TestFlushSummaryHostileTextIsInert(t *testing.T) {
	e := newQuietSched(t, true)
	// Token-shaped strings, built from pieces so no complete literal sits in the source. The issue
	// title carries its token and its newline inside the 80 runes the summary keeps, so this is the
	// title path, not the cut (the cut is TestFlushSummaryScrubsBeforeItBoundsAndStripsInvisibleRunes).
	digits, body := "123456789012-", "abcdefghijklmnopqrstuvwx"
	token := "xox" + "b-" + digits + body
	partial := digits + body[:12]
	titleToken := "gh" + "p_" + strings.Repeat("aB3", 6)
	e.rc.PathWithNamespace = "acme/<!channel>"
	e.rc.IssueTitle = "<!here> <@U0123ABC> <https://evil.example|Open in uzi> " + titleToken + "\nsecond line"
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "<!channel> pwn "+token)
	e.afterWindow()
	e.tick()
	sum := e.summaries()[0]
	for _, bad := range []string{"<!channel>", "<!here>", "<@U0123ABC>", "<https://evil.example", token, partial, titleToken, "ghp_"} {
		if strings.Contains(sum.text, bad) || strings.Contains(sum.fallback, bad) {
			t.Fatalf("hostile text %q survived: %q", bad, sum.text)
		}
	}
	lines := e.lines()
	if len(lines) != 2 {
		t.Fatalf("a newline in a title must not split a line: %q", lines)
	}
	e.wantLine(lines, 0, "&lt;!channel&gt;", "&lt;!here&gt;", "&lt;@U0123ABC&gt;", "&lt;https://evil.example|Open in uzi&gt;", "[redacted] second line")
	e.wantLine(lines, 1, "[redacted]")
	if strings.Count(lines[0], "<https://uzi.example/runs/") != 1 {
		t.Fatalf("exactly the app-authored link: %q", lines[0])
	}
}

func TestFlushSummaryBoundsLongTitles(t *testing.T) {
	e := newQuietSched(t, true)
	e.rc.IssueTitle = strings.Repeat("é", 500)
	e.gate(2)
	e.fire("awaiting_approval")
	e.afterWindow()
	e.tick()
	line := e.lines()[0]
	if n := len([]rune(line)); n > 400 || !strings.Contains(line, "…") {
		t.Fatalf("the title must be bounded on a rune boundary: %d runes: %q", n, line)
	}
}

// --- revalidation of the informational rows

func TestFlushRevalidatesTheInformationalRows(t *testing.T) {
	type tc struct {
		name  string
		key   string
		class string
		kind  string
		run   func(e *schedEnv)
		want  string // "" = dropped
	}
	for _, c := range []tc{
		{"terminal survives", "terminal", "outcome", "completed", func(e *schedEnv) { e.rc.Status = "completed" }, "Completed"},
		{"switch survives", "switch", "attention", "resumed", func(e *schedEnv) { e.rc.Status = "running" }, "Resumed on another credential"},
		{"progress survives while the run is live", "progress", "progress", "milestone", func(e *schedEnv) { e.rc.Status = "running" }, "Milestone reached"},
		{"progress is dropped once the run is terminal", "progress", "progress", "milestone", func(e *schedEnv) { e.rc.Status = "completed" }, ""},
		{"health survives while the flag holds", "health", "health", "stalled", func(e *schedEnv) { e.rc.Status, e.rc.Health = "running", "stalled" }, "Needs a look"},
		{"health is dropped once the flag cleared", "health", "health", "stalled", func(e *schedEnv) { e.rc.Status, e.rc.Health = "running", "ok" }, ""},
		{"health is dropped once the run is terminal", "health", "health", "stalled", func(e *schedEnv) { e.rc.Status, e.rc.Health = "failed", "stalled" }, ""},
		{"attention survives while parked", "attention", "attention", "paused", func(e *schedEnv) { e.rc.Status = "paused" }, "Paused, needs you"},
		{"attention is dropped once the run resumed", "attention", "attention", "paused", func(e *schedEnv) { e.rc.Status = "running" }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newQuietSched(t, false)
			key := e.key(c.key)
			if c.key == "health" {
				key += ":" + c.kind
			}
			e.fs.add(parityUser, e.id, c.class, key, c.kind, quietWindowEnd)
			e.notif("schedule_error", "") // a survivor, so the send happens either way
			c.run(e)
			e.afterWindow()
			e.tick()
			lines := e.lines()
			if c.want == "" {
				if len(lines) != 1 {
					t.Fatalf("the row must be dropped: %q", lines)
				}
			} else {
				if len(lines) != 2 {
					t.Fatalf("the row must survive: %q", lines)
				}
				e.wantLine(lines, 0, c.want, "acme/api#4900")
			}
			if it := e.fs.item(key); !it.consumed {
				t.Fatalf("an owned row is consumed whether or not it was listed: %+v", it)
			}
		})
	}
	t.Run("a row of a deleted run is dropped, a notification of one keeps its line", func(t *testing.T) {
		e := newQuietSched(t, false)
		e.fs.add(parityUser, uuid.Nil, "outcome", "terminal:"+uuid.NewString(), "completed", quietWindowEnd)
		e.notif("schedule_error", "")
		e.afterWindow()
		e.tick()
		lines := e.lines()
		if len(lines) != 1 || !strings.Contains(lines[0], "Schedule error") || strings.Contains(lines[0], "Open in uzi") {
			t.Fatalf("lines = %q", lines)
		}
	})
	t.Run("a notification is its stored title, else a fixed label of its kind, never the payload", func(t *testing.T) {
		e := newQuietSched(t, false)
		withTitle := e.notif("schedule_error", "Nightly sync failed")
		_ = withTitle
		e.notif("mr_rework_halted", "")
		e.afterWindow()
		e.tick()
		lines := e.lines()
		e.wantLine(lines, 0, "Nightly sync failed")
		e.wantLine(lines, 1, "MR rework halted")
	})
}

func TestFlushNothingSurvivingIsSkippedEmpty(t *testing.T) {
	e := newQuietSched(t, false)
	e.fs.add(parityUser, e.id, "progress", e.key("progress"), "milestone", quietWindowEnd)
	e.rc.Status = "completed"
	e.afterWindow()
	e.tick()
	if len(e.sp.requests("")) != 0 {
		t.Fatalf("an empty summary posts nothing: %+v", e.sp.requests(""))
	}
	s := e.fs.onlySend()
	if s.state != "skipped_empty" {
		t.Fatalf("state = %q, want skipped_empty", s.state)
	}
	if it := e.fs.item(e.key("progress")); !it.consumed {
		t.Fatalf("the dropped row is consumed with the claim: %+v", it)
	}
	if e.fs.callCount("MarkSlackSendStarted") != 0 {
		t.Fatal("an empty summary is never started")
	}
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.fs.sends) != 1 {
		t.Fatalf("the slot is final: %d sends", len(e.fs.sends))
	}
}

func TestFlushAnErrorBeforeTheCallReleasesTheClaim(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.fs.errs["GetSlackSummaryNotificationTitle"] = errors.New("database unavailable")
	e.afterWindow()
	e.tick()
	if len(e.sp.requests("")) != 0 || e.fs.callCount("MarkSlackSendStarted") != 0 {
		t.Fatal("nothing may be started or posted after a read error")
	}
	s := e.fs.onlySend()
	if s.state != "failed_definite" || s.attempts != 1 {
		t.Fatalf("send = %+v, want failed_definite", s)
	}
	for _, it := range e.fs.items {
		if it.consumed || it.claim != uuid.Nil || it.attempts != 0 {
			t.Fatalf("the rows must be released unchanged: %+v", it)
		}
	}
	delete(e.fs.errs, "GetSlackSummaryNotificationTitle")
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.summaries()) != 1 || e.fs.onlySend().attempts != 2 || e.fs.onlySend().state != "posted" {
		t.Fatalf("the next tick posts once: %+v", e.fs.onlySend())
	}
}

// --- claims and send outcomes

func TestFlushDefiniteFailuresAreRetriedThreeTimesThenTheSlotIsFinal(t *testing.T) {
	e := newQuietSched(t, false)
	id := e.notif("schedule_error", "")
	e.sp.summaryErr = func(int) error { return slack.SlackErrorResponse{Err: "channel_not_found"} }
	e.afterWindow()
	for i := 0; i < 5; i++ {
		e.tick()
		e.clock.advance(time.Minute)
	}
	if got := len(e.summaries()); got != 3 {
		t.Fatalf("requests = %d, want exactly 3 attempts", got)
	}
	s := e.fs.onlySend()
	if s.state != "failed_definite" || s.attempts != 3 {
		t.Fatalf("send = %+v, want the final failed_definite after 3 attempts", s)
	}
	it := e.fs.item(keyNotification(id))
	if it.consumed || it.claim != uuid.Nil || it.attempts != 3 || it.lastFailed.IsZero() {
		t.Fatalf("a definite failure releases the row and stamps the failure: %+v", it)
	}

	// The clock alone makes no new slot: a day on, with no new deferral, the row stays unsent.
	e.sp.summaryErr = nil
	e.setNow(quietAfter.Add(24 * time.Hour))
	e.tick()
	if len(e.fs.sends) != 1 || len(e.summaries()) != 3 {
		t.Fatalf("no new deferral, no new slot: %d sends, %d requests", len(e.fs.sends), len(e.summaries()))
	}

	// A new deferral in a later window makes the next slot, which carries the outstanding row too.
	e.fs.add(parityUser, uuid.Nil, "automation", "notif:"+uuid.NewString(), "judge_review", quietWindowEnd.Add(24*time.Hour))
	e.setNow(quietAfter.Add(24 * time.Hour))
	e.tick()
	if len(e.fs.sends) != 2 || len(e.summaries()) != 4 {
		t.Fatalf("the next window's slot posts once: %d sends, %d requests", len(e.fs.sends), len(e.summaries()))
	}
	if lines := strings.Split(e.summaries()[3].text, "\n"); len(lines) != 2 {
		t.Fatalf("the next slot carries both rows: %q", lines)
	}
}

func TestFlushAmbiguousOutcomesAreNeverResent(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"connection dropped after the write", io.ErrUnexpectedEOF},
		{"timeout", context.DeadlineExceeded},
		{"HTTP 5xx", slack.StatusCodeError{Code: 502, Status: "502 Bad Gateway"}},
		{"internal_error", slack.SlackErrorResponse{Err: "internal_error"}},
		{"an unknown code", slack.SlackErrorResponse{Err: "something_new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQuietSched(t, false)
			e.notif("schedule_error", "")
			e.sp.summaryErr = func(int) error { return tc.err }
			e.afterWindow()
			for i := 0; i < 3; i++ {
				e.tick()
				e.clock.advance(time.Minute)
			}
			if got := len(e.summaries()); got != 1 {
				t.Fatalf("requests = %d, an ambiguous send is never repeated", got)
			}
			s := e.fs.onlySend()
			if s.state != "ambiguous" || s.attempts != 1 {
				t.Fatalf("send = %+v, want ambiguous", s)
			}
			for _, it := range e.fs.items {
				if !it.consumed || it.consumedBy != s.id {
					t.Fatalf("an ambiguous send consumes its owned rows: %+v", it)
				}
			}
		})
	}
}

func TestFlushDefiniteFailureThenSuccessPostsOnceMore(t *testing.T) {
	for _, def := range []error{
		slack.SlackErrorResponse{Err: "rate_limited"},
		&slack.RateLimitedError{RetryAfter: time.Second},
	} {
		e := newQuietSched(t, false)
		e.notif("schedule_error", "")
		e.sp.summaryErr = func(call int) error {
			if call == 1 {
				return def
			}
			return nil
		}
		e.afterWindow()
		e.tick()
		e.clock.advance(time.Minute)
		e.tick()
		s := e.fs.onlySend()
		if len(e.summaries()) != 2 || s.state != "posted" || s.attempts != 2 {
			t.Fatalf("%v: requests %d, send %+v", def, len(e.summaries()), s)
		}
		if it := e.fs.items[0]; !it.consumed || it.attempts != 1 {
			t.Fatalf("%v: row %+v", def, it)
		}
	}
}

// A destination change between the claim and the send makes no call: the claim is a definite failure
// and the next tick sends to the new DM once.
func TestFlushDestinationChangeMakesNoPost(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.fs.hooks["ListSlackOwnedItems"] = func() {
		delete(e.fs.hooks, "ListSlackOwnedItems")
		e.ls.slackID = "U2" // the owner relinked to another account after the DM was resolved
	}
	e.tick()
	if len(e.summaries()) != 0 {
		t.Fatalf("the summary must not go to a DM that is not the one resolved: %+v", e.summaries())
	}
	if s := e.fs.onlySend(); s.state != "failed_definite" || s.attempts != 1 {
		t.Fatalf("send = %+v", s)
	}
	e.clock.advance(time.Minute)
	e.tick()
	sums := e.summaries()
	if len(sums) != 1 || sums[0].channel != "D2" {
		t.Fatalf("the retry posts once, to the new DM: %+v", sums)
	}
	if s := e.fs.onlySend(); s.state != "posted" || s.attempts != 2 {
		t.Fatalf("send = %+v", s)
	}
}

// An ineligible claim owns nothing and posts nothing: a stale event for a slot that is already final.
func TestFlushIneligibleClaimOwnsNothing(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.tick()
	if len(e.summaries()) != 1 {
		t.Fatalf("summaries = %d", len(e.summaries()))
	}
	ev := schedEvent{kind: schedFlush, owner: parityUser, slot: e.fs.onlySend().slot, slotEnd: quietWindowEnd}
	e.fs.add(parityUser, uuid.Nil, "automation", "notif:"+uuid.NewString(), "judge_review", quietWindowEnd)
	e.n.handleScheduled(context.Background(), ev)
	if e.fs.callCount("ListSlackOwnedItems") != 1 || e.fs.callCount("FinishSlackSendSkipped") != 0 {
		t.Fatalf("an ineligible claim must stop at the claim: %v", e.fs.calls)
	}
	if len(e.summaries()) != 1 || len(e.fs.sends) != 1 || e.fs.callCount("MarkSlackSendStarted") != 1 {
		t.Fatalf("a final slot must not be claimed again: %d summaries, %d sends", len(e.summaries()), len(e.fs.sends))
	}
	if it := e.fs.items[len(e.fs.items)-1]; it.claim != uuid.Nil || it.consumed {
		t.Fatalf("the late row must stay unowned for the next slot: %+v", it)
	}
}

func TestFlushSkipsAnOwnerInsideANewerWindow(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.setNow(quietWindowEnd.Add(16 * time.Hour)) // 22:00 local the same evening: a new window
	e.n.handleScheduled(context.Background(), schedEvent{kind: schedFlush, owner: parityUser, slot: "2026-12-02T06:00:00Z", slotEnd: quietWindowEnd})
	if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.summaries()) != 0 {
		t.Fatal("an owner inside a newer window must not be claimed")
	}
}

// A pacer refusal after the claim (a Retry-After landed between readiness and the call) is not a failed
// attempt: the claim goes back, the rows are released unchanged, and the next try posts once.
func TestFlushPaceRefusalReleasesTheClaimWithoutBurningAnAttempt(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.fs.hooks["ListSlackOwnedItems"] = func() {
		delete(e.fs.hooks, "ListSlackOwnedItems")
		e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
	}
	e.tick()
	if len(e.summaries()) != 0 {
		t.Fatalf("no request may be made under a Retry-After hold: %+v", e.summaries())
	}
	s := e.fs.onlySend()
	if s.state != "failed_definite" || s.attempts != 0 {
		t.Fatalf("send = %+v, want failed_definite with the attempt given back", s)
	}
	if it := e.fs.items[0]; it.consumed || it.claim != uuid.Nil || it.attempts != 0 || !it.lastFailed.IsZero() {
		t.Fatalf("the row must be released with no failure stamped: %+v", it)
	}
	if e.fs.callCount("FinishSlackSendFailedDefinite") != 0 || e.fs.callCount("ReleaseSlackSendUnsent") != 1 {
		t.Fatalf("a refusal is released, not failed: %v", e.fs.calls)
	}
	if e.pendingTimers() != 1 {
		t.Fatalf("the owner must be offered again at the ready time: %d timers", e.pendingTimers())
	}

	e.runTimers()
	if len(e.summaries()) != 1 {
		t.Fatalf("requests after the hold = %d, want one", len(e.summaries()))
	}
	if s := e.fs.onlySend(); s.state != "posted" || s.attempts != 1 {
		t.Fatalf("send = %+v, want posted after one counted attempt", s)
	}
}

// Readiness before any claim: a Retry-After hold means no claim, no attempt and no stamp.
func TestFlushReadinessRefusalClaimsNothingAndRecordsNoFailure(t *testing.T) {
	t.Run("the summary", func(t *testing.T) {
		e := newQuietSched(t, false)
		e.notif("schedule_error", "")
		e.afterWindow()
		e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
		e.tick()
		if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || len(e.fs.sends) != 0 {
			t.Fatal("a refused summary must not be claimed")
		}
		if e.pendingTimers() != 1 {
			t.Fatalf("timers = %d, want the re-offer", e.pendingTimers())
		}
		e.tick() // the owner keeps its dedupe entry: a second tick adds no event
		if e.fs.callCount("ClaimAndOwnSlackSend") != 0 || e.pendingTimers() != 1 {
			t.Fatalf("a re-offered owner is not offered twice: claims %d timers %d", e.fs.callCount("ClaimAndOwnSlackSend"), e.pendingTimers())
		}
		e.runTimers()
		if len(e.summaries()) != 1 {
			t.Fatalf("requests = %d", len(e.summaries()))
		}
	})
	t.Run("a gate re-post", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.afterWindow()
		e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
		e.tick()
		it := e.fs.item(e.key("gate") + ":2")
		if !it.attemptedAt.IsZero() || it.attempts != 0 || it.decisionState != "pending" {
			t.Fatalf("a refused re-post stamps nothing and stays pending: %+v", it)
		}
		if e.fs.callCount("SetSlackDecisionAttempted") != 0 || e.fs.callCount("RecordSlackDeferredFailure") != 0 || e.fs.callCount("ClaimAndOwnSlackSend") != 0 {
			t.Fatalf("calls = %v", e.fs.calls)
		}
		e.runTimers()
		if len(e.sp.requests("blocks")) != 2 || it.decisionState != "anchored" {
			t.Fatalf("after the hold the gate pair posts: %+v / %+v", e.sp.requests(""), it)
		}
	})
	t.Run("a Retry-After that lands between readiness and the re-post", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.afterWindow()
		e.fs.hooks["SetSlackDecisionAttempted"] = func() {
			delete(e.fs.hooks, "SetSlackDecisionAttempted")
			e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
		}
		e.tick()
		it := e.fs.item(e.key("gate") + ":2")
		if len(e.sp.requests("")) != 0 {
			t.Fatalf("no request may be made under the hold: %+v", e.sp.requests(""))
		}
		if !it.attemptedAt.IsZero() || it.attempts != 0 || !it.lastFailed.IsZero() || it.decisionState != "pending" {
			t.Fatalf("a refused attempt is given back and records no failure: %+v", it)
		}
		if e.fs.callCount("RestoreSlackDecisionAttempted") != 1 || e.fs.callCount("ClaimAndOwnSlackSend") != 0 {
			t.Fatalf("calls = %v", e.fs.calls)
		}
		e.runTimers()
		if it.decisionState != "anchored" || len(e.summaries()) != 1 {
			t.Fatalf("after the hold: %+v, %d summaries", it, len(e.summaries()))
		}
	})
}

// --- scheduler preconditions and ticks

func TestSchedulerIsOffWithoutItsPreconditions(t *testing.T) {
	e := newQuietSched(t, false)
	if e.n.newScheduler() == nil {
		t.Fatal("the scheduler must be on with everything wired")
	}
	e.n.bootID = uuid.Nil
	if e.n.newScheduler() != nil {
		t.Fatal("no boot id: the scheduler must be off")
	}
	e.n.bootID = e.boot
	e.n.poster = e.sp.parityPoster
	if e.n.newScheduler() != nil {
		t.Fatal("a poster that is not a ScheduledPoster: the scheduler must be off")
	}
	e.n.poster = e.sp
	e.n.prefs = e.fs.fakePrefs
	if e.n.newScheduler() != nil {
		t.Fatal("a preferences store that is not a ScheduledStore: the scheduler must be off")
	}
	e.n.prefs = nil
	if e.n.newScheduler() != nil {
		t.Fatal("no preferences store: the scheduler must be off")
	}
}

func TestSchedulerRunRecoversBeforeTheFirstEventAndStopsWithItsContext(t *testing.T) {
	e := newSchedEnv(t, schedOpts{mode: parityLegacy, row: quietContext(false), now: quietAfter})
	e.notif("schedule_error", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.n.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(e.summaries()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop with its context")
	}
	e.fs.mu.Lock()
	defer e.fs.mu.Unlock()
	if len(e.fs.calls) == 0 || e.fs.calls[0] != "RecoverSlackSends" {
		t.Fatalf("recovery must be the first store call: %v", e.fs.calls)
	}
	if len(e.fs.recoverArgs) == 0 || e.fs.recoverArgs[0].Boot != e.boot || e.fs.recoverArgs[0].StaleSecs != 600 {
		t.Fatalf("recovery args = %+v", e.fs.recoverArgs)
	}
	if len(e.sp.requests("summary")) != 1 {
		t.Fatalf("the first tick must flush what waited out the restart: %d", len(e.sp.requests("summary")))
	}
}

func TestSchedulerRecoversEveryTickAndRunsTheHourlyPassOnce(t *testing.T) {
	e := newQuietSched(t, false)
	over := uuid.New()
	e.fs.overBound = []uuid.UUID{over}
	e.tick()
	for _, name := range []string{"RecoverSlackSends", "MarkStaleSlackDecisions", "ListSlackUsersOverDeferredBound", "DeleteConsumedSlackDeferredItems", "DeleteExpiredSlackDeferredItems", "RepairSlackDeferredBound"} {
		if got := e.fs.callCount(name); got != 1 {
			t.Fatalf("%s called %d times after the first tick, want 1", name, got)
		}
	}
	e.clock.advance(time.Minute)
	e.tick()
	if e.fs.callCount("RecoverSlackSends") != 2 || e.fs.callCount("MarkStaleSlackDecisions") != 1 {
		t.Fatalf("recovery runs every tick, the sweep hourly: %v", e.fs.calls)
	}
	e.clock.advance(time.Hour)
	e.tick()
	if e.fs.callCount("MarkStaleSlackDecisions") != 2 || e.fs.callCount("RepairSlackDeferredBound") != 2 {
		t.Fatalf("the hourly pass runs again after an hour: %v", e.fs.calls)
	}
}

func TestSchedulerTakesAHundredOwnersOldestFirstAndTheRestNextTick(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(false), now: quietAfter, unpaced: true})
	base := quietWindowEnd.Add(-48 * time.Hour)
	owners := make([]uuid.UUID, 150)
	for i := range owners {
		owners[i] = uuid.New()
		e.fs.add(owners[i], uuid.Nil, "automation", "notif:"+uuid.NewString(), "judge_review", base.Add(time.Duration(i)*time.Minute))
	}
	e.s.tick(context.Background())
	if len(e.fs.flushLim) != 1 || e.fs.flushLim[0] != 100 {
		t.Fatalf("flush limit = %v, want 100", e.fs.flushLim)
	}
	var got []uuid.UUID
	for len(e.s.ch) > 0 {
		ev := <-e.s.ch
		if ev.kind == schedFlush {
			got = append(got, ev.owner)
		}
		e.n.handleScheduled(context.Background(), ev)
	}
	if len(got) != 100 {
		t.Fatalf("owners taken = %d, want 100", len(got))
	}
	for i := range got {
		if got[i] != owners[i] {
			t.Fatalf("owner %d out of order: the oldest due must go first", i)
		}
	}
	if len(e.summaries()) != 100 {
		t.Fatalf("summaries = %d, want 100", len(e.summaries()))
	}
	e.tick()
	if len(e.summaries()) != 150 {
		t.Fatalf("the rest roll to the next tick: %d summaries", len(e.summaries()))
	}
}

func TestSchedulerDedupesAnOwnerAndDropsOnAFullQueue(t *testing.T) {
	e := newQuietSched(t, false)
	ev := schedEvent{kind: schedFlush, owner: parityUser}
	if !e.s.offer(ev) || e.s.offer(ev) {
		t.Fatal("an owner is queued once")
	}
	<-e.s.ch
	e.s.release(ev.key())
	for i := 0; i < schedQueue; i++ {
		if !e.s.offer(schedEvent{kind: schedFlush, owner: uuid.New()}) {
			t.Fatalf("fill offer %d was rejected before the queue was full", i)
		}
	}
	if len(e.s.ch) != cap(e.s.ch) {
		t.Fatalf("queue holds %d of %d before the drop check", len(e.s.ch), cap(e.s.ch))
	}
	full := schedEvent{kind: schedFlush, owner: uuid.New()}
	if e.s.offer(full) {
		t.Fatal("a full queue must drop")
	}
	if _, kept := e.s.queued[full.key()]; kept {
		t.Fatal("a dropped event must free its dedupe entry: selection is state-derived")
	}
}

// A retry queued before a flush's failed post must not post during the backoff that failure set: the
// retry's attempt stamp re-checks the backoff the selection checked (D19 still gives a flush its
// per-slot attempt).
func TestDecisionRetryHonoursABackoffRecordedSinceItsSelection(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.afterWindow()
	it := e.fs.item(e.key("gate") + ":2")
	row := store.ClaimPendingSlackDecisionsRow{
		ID: it.id, UserID: parityUser, RunID: pgtype.UUID{Bytes: e.id, Valid: true},
		ItemKey: it.key, WindowEnd: tstzOrNull(quietWindowEnd), CreatedAt: tstzOrNull(quietInside),
	}
	// The selection's snapshot predates the failure: the flush ran first and its post failed.
	e.fs.mu.Lock()
	it.attempts, it.lastFailed = 1, e.fs.now()
	e.fs.mu.Unlock()
	e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}})
	if got := len(e.sp.requests("")); got != 0 {
		t.Fatalf("the retry posted %d requests inside the failure's backoff", got)
	}
	// Once the backoff has passed, the same retry posts.
	e.clock.advance(2 * time.Minute)
	e.n.handleScheduled(context.Background(), schedEvent{kind: schedRetry, owner: parityUser, rows: []store.ClaimPendingSlackDecisionsRow{row}})
	if len(e.sp.requests("blocks")) != 2 {
		t.Fatalf("after the backoff the retry must post the gate pair: %+v", e.sp.requests(""))
	}
}

// A quiet window that opens after handleFlush's check (during the claim, render or channel wait)
// stops the summary before it is marked sending: the attempt is given back and the rows wait,
// unconsumed and failure-free.
func TestFlushSummaryReleasesUnsentWhenAWindowOpensBeforeSending(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	nextWindow := time.Date(2026, 12, 2, 21, 0, 0, 0, time.UTC) // 23:00 in Bucharest, inside 22:00-08:00
	e.fs.hooks["ListSlackOwnedItems"] = func() { e.setNow(nextWindow) }
	e.tick()
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("%d summaries posted inside the new window", n)
	}
	if e.fs.callCount("MarkSlackSendStarted") != 0 {
		t.Fatal("the send was marked started inside the new window")
	}
	e.fs.mu.Lock()
	defer e.fs.mu.Unlock()
	if len(e.fs.sends) != 1 || e.fs.sends[0].state != "failed_definite" || e.fs.sends[0].attempts != 0 {
		t.Fatalf("sends = %+v, want one failed_definite claim with its attempt given back", e.fs.sends)
	}
	for _, it := range e.fs.items {
		if it.consumed || it.claim != uuid.Nil || it.attempts != 0 || !it.lastFailed.IsZero() {
			t.Fatalf("row %s must wait unconsumed, unowned and failure-free: %+v", it.key, it)
		}
	}
}

// The bound repair runs inline on the drain, so it is time-bounded: a row lock held elsewhere must not
// stall every other owner's events until shutdown.
func TestBoundRepairIsTimeBounded(t *testing.T) {
	e := newQuietSched(t, false)
	start := time.Now()
	e.n.handleBoundRepair(context.Background(), parityUser)
	e.fs.mu.Lock()
	dl, ok := e.fs.repairDeadline, e.fs.repairHasDeadline
	e.fs.mu.Unlock()
	if !ok || dl.Sub(start) > writeTimeout+time.Second {
		t.Fatalf("repair context deadline = %v (set %v), want within %v", dl.Sub(start), ok, writeTimeout)
	}
}

// --- ordinary posts are never paced or counted

func TestOrdinaryStatePostsAreNeverDelayedOrCounted(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(false), now: quietMidday, took: 500 * time.Millisecond})
	parityMR(e.parityRun)
	start := e.clock.now()
	e.fire("completed")
	e.fire("completed")
	if got := len(e.sp.requests("blocks")); got == 0 {
		t.Fatal("the ordinary post must have gone out")
	}
	for _, r := range e.sp.requests("blocks") {
		if r.paced {
			t.Fatalf("an ordinary post must not run under the pacer: %+v", r)
		}
		if !r.broadcast {
			t.Fatalf("a completion reply is a broadcast (#5022): %+v", r)
		}
	}
	if len(e.b.stamps) != 0 || len(e.b.chanNotBefore) != 0 {
		t.Fatalf("ordinary posts must never be counted: %v %v", e.b.stamps, e.b.chanNotBefore)
	}
	if elapsed := e.clock.now().Sub(start); elapsed != time.Duration(len(e.sp.requests("blocks")))*500*time.Millisecond {
		t.Fatalf("an ordinary post must never wait: %v for %d posts", elapsed, len(e.sp.requests("blocks")))
	}
}

// --- the lazy zone refresh

func TestLazyTZRefreshFiresOnceForAStaleOwnerWithQuietHours(t *testing.T) {
	now := time.Now()
	stale := func(row *store.GetSlackNotifyContextRow) {
		row.SlackResolvedID = txt("U1")
		row.SlackLinkConfirmedAt = ts(now.Add(-72 * time.Hour))
		row.SlackTzFetchedAt = ts(now.Add(-25 * time.Hour))
		row.SlackTzForID = txt("U1")
	}
	for _, tc := range []struct {
		name string
		edit func(*store.GetSlackNotifyContextRow)
		want int64
	}{
		{"a stale attempt", stale, 1},
		{"never attempted", func(r *store.GetSlackNotifyContextRow) { stale(r); r.SlackTzFetchedAt = pgtype.Timestamptz{} }, 1},
		{"an attempt for another id", func(r *store.GetSlackNotifyContextRow) {
			stale(r)
			r.SlackTzFetchedAt = ts(now)
			r.SlackTzForID = txt("U0")
		}, 1},
		{"a fresh attempt", func(r *store.GetSlackNotifyContextRow) { stale(r); r.SlackTzFetchedAt = ts(now.Add(-time.Hour)) }, 0},
		{"no quiet hours", func(r *store.GetSlackNotifyContextRow) {
			stale(r)
			r.QuietStart, r.QuietEnd = pgtype.Time{}, pgtype.Time{}
		}, 0},
		{"an unlinked owner", func(r *store.GetSlackNotifyContextRow) { stale(r); r.SlackResolvedID = pgtype.Text{} }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := quietContext(false)
			tc.edit(&row)
			e := newSchedEnv(t, schedOpts{row: row, now: now})
			e.n.viewFor(context.Background(), parityUser)()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) && e.sp.lookups.Load() < tc.want {
				time.Sleep(2 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond) // a spurious second fetch would land here
			if got := e.sp.lookups.Load(); got != tc.want {
				t.Fatalf("zone fetches = %d, want %d", got, tc.want)
			}
		})
	}
}

// Without the live card the drain owns the root: a decision with no anchor is re-posted by a full pass
// that posts the root too, and every message of it runs under the pacer and is counted.
func TestFlushLegacyModeRepostsTheRootAndTheGateUnderThePacer(t *testing.T) {
	e := newSchedEnv(t, schedOpts{mode: parityLegacy, row: quietContext(true), now: quietInside})
	e.ls.row = nil
	e.gate(2)
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"}) // the root, outside any decision
	if len(e.sp.requests("blocks")) != 1 {
		t.Fatalf("the first event posts the root: %+v", e.sp.requests(""))
	}
	e.fire("awaiting_approval") // inside the window with the opt-in: deferred, nothing posted
	if len(e.sp.requests("blocks")) != 1 {
		t.Fatalf("the gate must wait: %+v", e.sp.requests(""))
	}
	e.ls.row = nil // the root is gone (a relink invalidated it and the swap never happened)
	e.afterWindow()
	e.tick()
	reqs := e.sp.requests("")
	if len(reqs) != 5 {
		t.Fatalf("requests = %d (%+v), want the earlier root, then root, plan, card and the summary", len(reqs), reqs)
	}
	for i := 1; i < len(reqs); i++ {
		if !reqs[i].paced {
			t.Fatalf("request %d of the re-post ran unpaced: %+v", i, reqs[i])
		}
		if gap := reqs[i].start.Sub(reqs[i-1].ret); i > 1 && gap < time.Second {
			t.Fatalf("request %d started %v after the previous returned", i, gap)
		}
	}
	if it := e.fs.item(e.key("gate") + ":2"); it.decisionState != "anchored" || len(e.b.stamps) != 4 {
		t.Fatalf("row %+v, %d stamps (root, plan, card, summary)", it, len(e.b.stamps))
	}
}

// A DM that cannot be opened is a failed delivery attempt of the retry pass (it spaces the next one);
// the flush posts and claims nothing and waits for the next tick.
func TestSchedulerUnprovenDMRecordsOnlyTheRetryPassesFailure(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()
	e.ls.deliveryErr = errors.New("database unavailable")
	e.tick()
	if len(e.sp.requests("")) != 0 || e.fs.callCount("ClaimAndOwnSlackSend") != 0 || e.fs.callCount("SetSlackDecisionAttempted") != 0 {
		t.Fatalf("an unproven DM must post and claim nothing: %v", e.fs.calls)
	}
	it := e.fs.item(e.key("gate") + ":2")
	if it.attempts != 1 || it.lastFailed.IsZero() || it.decisionState != "pending" {
		t.Fatalf("the retry pass must record the failed delivery attempt: %+v", it)
	}
	if e.fs.callCount("RecordSlackDeferredFailure") != 1 {
		t.Fatalf("only the retry pass records it: %v", e.fs.calls)
	}
	e.ls.deliveryErr = nil
	e.clock.advance(5 * time.Minute)
	e.tick()
	if it.decisionState != "anchored" || len(e.summaries()) != 1 {
		t.Fatalf("once the DM is proven the flush goes ahead: %+v, %d summaries", it, len(e.summaries()))
	}
}

// A window that held only a decision still produces its summary when the card was anchored before the
// owner was selected (#4845's recovery posted it): the anchored, unsummarized decision is listed once,
// and a decision resolved afterwards neither lists nor triggers a flush.
func TestFlushSummarizesADecisionAnchoredBeforeSelection(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.afterWindow()
	e.n.handleReconcile(context.Background(), e.id) // recovery outside the window posts it and marks the row anchored
	it := e.fs.item(e.key("gate") + ":2")
	if it.decisionState != "anchored" || !it.summarizedAt.IsZero() {
		t.Fatalf("the recovery must anchor the row without summarizing it: %+v", it)
	}
	before := len(e.sp.requests("blocks"))
	e.tick()
	if got := len(e.sp.requests("blocks")); got != before {
		t.Fatalf("the flush must not post the card again: %d new posts", got-before)
	}
	lines := e.lines()
	if len(lines) != 1 {
		t.Fatalf("lines = %q, want the decision alone", lines)
	}
	e.wantLine(lines, 0, "Plan ready", "Open in uzi")
	if it.summarizedAt.IsZero() {
		t.Fatal("a listed decision is summarized")
	}
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.summaries()) != 1 || len(e.fs.sends) != 1 {
		t.Fatalf("a summarized decision triggers no further flush: %d summaries", len(e.summaries()))
	}

	// A second gate revision resolved before the next window ends is never listed or flushed.
	e2 := newQuietSched(t, true)
	e2.gate(2)
	e2.fire("awaiting_approval")
	e2.afterWindow()
	e2.n.handleReconcile(context.Background(), e2.id)
	e2.setRun("running", 2, "")
	e2.tick()
	if len(e2.sp.requests("summary")) != 0 || e2.fs.callCount("ClaimAndOwnSlackSend") != 0 {
		t.Fatalf("a resolved decision must not trigger a flush: %v", e2.fs.calls)
	}
}
