package slacksvc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Rework tests of the quiet-hours flush and the decision retry (PRD #4850): the untrusted text of a
// summary line, when a failed delivery is recorded, which attention rows survive, the retry of a row
// whose window has not ended, the claim and finish steps of a summary, the call-time readiness of a
// gate pair, and the catch-up, multi-decision and rate-limit scenarios at unit level. The fakes are
// scheduled_fakes_test.go's.

// notifAt seeds the row a notification deferred in the window that ends at end leaves.
func (e *schedEnv) notifAt(kind, title string, end time.Time) {
	id := uuid.New()
	if title != "" {
		e.fs.titles[id] = title
	}
	e.fs.add(parityUser, uuid.Nil, "automation", keyNotification(id), kind, end)
}

// fillWindow puts n scheduled call stamps into the pacer's rolling minute, a second apart.
func (e *schedEnv) fillWindow(n int) {
	now := e.clock.now()
	e.b.mu.Lock()
	defer e.b.mu.Unlock()
	for i := n; i >= 1; i-- {
		e.b.stamps = append(e.b.stamps, now.Add(-time.Duration(i+10)*time.Second))
	}
}

// requestsWithButtons are the Block Kit posts that carry the gate card's buttons.
func (e *schedEnv) requestsWithButtons() int {
	n := 0
	for _, c := range e.sp.blocks {
		if len(c.actionIDs) > 0 {
			n++
		}
	}
	return n
}

// --- the untrusted text of a summary line: invisible runes stripped, scrubbed whole, then bounded

func TestFlushSummaryScrubsBeforeItBoundsAndStripsInvisibleRunes(t *testing.T) {
	// A GitHub-shaped token from pieces: 36 characters after its prefix, so a cut that leaves its
	// first ten characters is below the scrubber's 16-character minimum.
	tok := "gh" + "p_" + strings.Repeat("aB3", 12)

	t.Run("a token that straddles the cut is redacted whole", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.rc.PathWithNamespace = "acme/" + strings.Repeat("r", 45) + tok
		e.rc.IssueTitle = strings.Repeat("T", 66) + tok
		e.gate(2)
		e.fire("awaiting_approval")
		e.notif("schedule_error", strings.Repeat("N", 66)+tok)
		e.afterWindow()
		e.tick()
		sum := e.summaries()[0]
		if strings.Contains(sum.text, "ghp_") || strings.Contains(sum.fallback, "ghp_") {
			t.Fatalf("the head of a token survived the cut: %q", sum.text)
		}
		lines := e.lines()
		if len(lines) != 2 {
			t.Fatalf("lines = %q", lines)
		}
		if got := strings.Count(lines[0], "[redacted]"); got != 2 {
			t.Fatalf("the repository and the issue title must each carry the placeholder: %q", lines[0])
		}
		if got := strings.Count(lines[1], "[redacted]"); got != 1 {
			t.Fatalf("the notification title must carry the placeholder: %q", lines[1])
		}
	})

	t.Run("a long title is still cut and marked after the scrub", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.rc.IssueTitle = strings.Repeat("é", 200) + tok
		e.gate(2)
		e.fire("awaiting_approval")
		e.afterWindow()
		e.tick()
		line := e.lines()[0]
		if !strings.Contains(line, "…") || strings.Contains(line, "ghp_") || len([]rune(line)) > 400 {
			t.Fatalf("a long title must be bounded: %q", line)
		}
	})

	t.Run("control and invisible runes are stripped and a token split by one is redacted", func(t *testing.T) {
		e := newQuietSched(t, true)
		split := "gh" + "p_" + "aB3aB3aB3aB3" + "\u200b" + strings.Repeat("aB3", 8)
		e.rc.IssueTitle = "Fix\u202e the\u200b bug\a now " + split
		e.gate(2)
		e.fire("awaiting_approval")
		e.notif("schedule_error", "Back\u200bup\a failed")
		e.afterWindow()
		e.tick()
		sum := e.summaries()[0]
		for _, s := range []string{sum.text, sum.fallback} {
			for _, r := range s {
				if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
					t.Fatalf("U+%04X reached the summary: %q", r, s)
				}
			}
		}
		if strings.Contains(sum.text, "ghp_") {
			t.Fatalf("a token split by an invisible rune survived: %q", sum.text)
		}
		lines := e.lines()
		e.wantLine(lines, 0, "Fix the bug now [redacted]")
		e.wantLine(lines, 1, "Backup failed")
	})
}

// --- the failed-post slot of the real poster

// A paced Post or PostBlocks that was tried and failed marks the context's slot; a success, a pacer
// refusal and a call on an ordinary context do not. A token that cannot be read is a failed post too.
func TestPosterMarksOnlyAPacedPostThatWasTriedAndFailed(t *testing.T) {
	var failing atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failing.Load() {
			_, _ = w.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"channel":"C1","ts":"1.2"}`))
	}))
	t.Cleanup(srv.Close)
	build := func(e *paceEnv, token func(context.Context) (string, error)) *slackPoster {
		p := NewPoster(token, srv.Client(), e.b).(*slackPoster)
		p.apiURL = srv.URL
		return p
	}
	okToken := func(context.Context) (string, error) { return "test-bot-token", nil }
	posts := map[string]func(ctx context.Context, p *slackPoster) error{
		"PostBlocks": func(ctx context.Context, p *slackPoster) error {
			_, err := p.PostBlocks(ctx, "D1", "", "x", nil)
			return err
		},
		"PostThreadBroadcast": func(ctx context.Context, p *slackPoster) error {
			_, err := p.PostThreadBroadcast(ctx, "D1", "1.0", "x", nil)
			return err
		},
		"Post": func(ctx context.Context, p *slackPoster) error {
			_, err := p.Post(ctx, "D1", "", "x")
			return err
		},
	}
	for name, post := range posts {
		t.Run(name, func(t *testing.T) {
			failing.Store(false)
			p := build(newPaceEnv(), okToken)
			ctx := WithScheduledPacing(context.Background())
			if err := post(ctx, p); err != nil || ScheduledPostFailed(ctx) || ScheduledPaceRefused(ctx) {
				t.Fatalf("a success marks nothing: err=%v failed=%v refused=%v", err, ScheduledPostFailed(ctx), ScheduledPaceRefused(ctx))
			}

			failing.Store(true)
			ctx = WithScheduledPacing(context.Background())
			if err := post(ctx, p); err == nil || errors.Is(err, ErrScheduledPaceRefused) {
				t.Fatalf("the server's refusal must be returned: %v", err)
			}
			if !ScheduledPostFailed(ctx) || ScheduledPaceRefused(ctx) {
				t.Fatalf("a tried and failed post: failed=%v refused=%v", ScheduledPostFailed(ctx), ScheduledPaceRefused(ctx))
			}

			ctx = WithScheduledPacing(context.Background())
			bad := build(newPaceEnv(), func(context.Context) (string, error) { return "", errors.New("vault locked") })
			if err := post(ctx, bad); err == nil || !ScheduledPostFailed(ctx) {
				t.Fatalf("a token that cannot be read is a failed post: err=%v failed=%v", err, ScheduledPostFailed(ctx))
			}

			// A Retry-After hold refuses before any request: refused, not failed.
			e := newPaceEnv()
			held := build(e, okToken)
			e.b.Observe(MethodChatPostMessage, &slack.RateLimitedError{RetryAfter: time.Minute})
			ctx = WithScheduledPacing(context.Background())
			if err := post(ctx, held); !errors.Is(err, ErrScheduledPaceRefused) {
				t.Fatalf("err = %v, want the pacer's refusal", err)
			}
			if ScheduledPostFailed(ctx) || !ScheduledPaceRefused(ctx) {
				t.Fatalf("a refusal made no request: failed=%v refused=%v", ScheduledPostFailed(ctx), ScheduledPaceRefused(ctx))
			}

			// An ordinary context has no slot to mark.
			ordinary := context.Background()
			if err := post(ordinary, p); err == nil || ScheduledPostFailed(ordinary) {
				t.Fatalf("an ordinary post: err=%v failed=%v", err, ScheduledPostFailed(ordinary))
			}
		})
	}
}

// --- a failure is recorded only for a post that was tried and failed

func TestFlushRecordsAFailureOnlyForAPostThatWasTriedAndFailed(t *testing.T) {
	t.Run("a plan count that cannot be read posts nothing and records no failure", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval") // deferred inside the window
		e.afterWindow()
		e.ls.planCountErr = errors.New("database unavailable")
		e.tick()
		it := e.fs.item(e.key("gate") + ":2")
		if got := len(e.sp.requests("blocks")); got != 0 {
			t.Fatalf("nothing can be posted without a plan count: %d posts", got)
		}
		if e.fs.callCount("SetSlackDecisionAttempted") != 1 || it.attemptedAt.IsZero() {
			t.Fatalf("the attempt itself was made: %+v, calls %v", it, e.fs.calls)
		}
		if it.attempts != 0 || !it.lastFailed.IsZero() || e.fs.callCount("RecordSlackDeferredFailure") != 0 || it.decisionState != "pending" {
			t.Fatalf("no post failed, so no failure is recorded: %+v", it)
		}
		lines := e.lines()
		e.wantLine(lines, 0, "Plan ready", "waiting")
		if strings.Contains(lines[0], "posting failed") {
			t.Fatalf("a decision whose post was never tried is not a failed post: %q", lines[0])
		}

		// The count heals: the retry pass posts the pair and anchors the row.
		e.ls.planCountErr = nil
		e.tick()
		if it.decisionState != "anchored" || len(e.sp.requests("blocks")) != 2 {
			t.Fatalf("the healed retry must post the pair and anchor the row: %+v, %d posts", it, len(e.sp.requests("blocks")))
		}
	})

	t.Run("a plan post that fails records one failure and the card is not tried", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.afterWindow()
		e.sp.blocksErr = func(c blockCall) error {
			if len(c.actionIDs) == 0 {
				return errors.New("channel_not_found")
			}
			return nil
		}
		e.tick()
		it := e.fs.item(e.key("gate") + ":2")
		if got := len(e.sp.requests("blocks")); got != 1 || e.requestsWithButtons() != 0 {
			t.Fatalf("only the plan is tried: %d posts, %d with buttons", got, e.requestsWithButtons())
		}
		if it.attempts != 1 || it.lastFailed.IsZero() || it.decisionState != "pending" || e.fs.callCount("RecordSlackDeferredFailure") != 1 {
			t.Fatalf("a failed plan post records one failure: %+v", it)
		}
		e.wantLine(e.lines(), 0, "Plan ready", "waiting, posting failed")
	})
}

// --- an attention row survives only while the hold it was written for is in place

func TestFlushAttentionRowSurvivesOnlyWhileItsHoldIsInPlace(t *testing.T) {
	publicationHold := func(e *schedEnv) {
		e.rc.Status, e.rc.RecoveryWaitCause = "recovery_wait", txt("forge_unreachable")
		e.ls.crossCheckRun = store.Run{ID: e.id, UserID: parityUser, Status: "recovery_wait", RecoveryWaitPhase: txt("publication")}
	}
	for _, c := range []struct {
		name string
		kind string
		run  func(e *schedEnv)
		want string // "" = dropped
	}{
		{"the same pause", "paused", func(e *schedEnv) { e.rc.Status = "paused" }, "Paused, needs you"},
		{"a pause that became a timed usage-limit wait", "paused", func(e *schedEnv) { e.rc.Status = "limit_wait" }, ""},
		{"the same usage-limit wait", "limit_wait", func(e *schedEnv) { e.rc.Status = "limit_wait" }, "Waiting on a usage limit"},
		{"a usage-limit wait that became a pause", "limit_wait", func(e *schedEnv) { e.rc.Status = "paused" }, ""},
		{"the same recovery wait", "recovery_wait", func(e *schedEnv) { e.rc.Status = "recovery_wait" }, "Needs your attention"},
		{"a publication hold that is still held", parkKindForgePublicationHold, publicationHold, "Publishing held"},
		{"a publication hold that became an ordinary recovery wait", parkKindForgePublicationHold, func(e *schedEnv) { e.rc.Status = "recovery_wait" }, ""},
		{"a recovery wait that became a publication hold", "recovery_wait", publicationHold, ""},
		{"a hold that has ended", "paused", func(e *schedEnv) { e.rc.Status = "running" }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newQuietSched(t, false)
			e.fs.add(parityUser, e.id, "attention", e.key("attention"), c.kind, quietWindowEnd)
			e.notif("schedule_error", "") // a survivor, so the send happens either way
			c.run(e)
			e.afterWindow()
			e.tick()
			lines := e.lines()
			if c.want == "" {
				if len(lines) != 1 {
					t.Fatalf("the row of a hold that is no longer in place must be dropped: %q", lines)
				}
			} else {
				if len(lines) != 2 {
					t.Fatalf("the row must survive: %q", lines)
				}
				e.wantLine(lines, 0, c.want, "acme/api#4900")
			}
			if it := e.fs.item(e.key("attention")); !it.consumed {
				t.Fatalf("an owned row is consumed whether or not it was listed: %+v", it)
			}
		})
	}
}

// --- a decision whose window has not ended is not owed to a flush

// The owner turns quiet hours off while the window's end is still ahead: no flush selects the row
// before that end, so the retry pass posts it now instead of leaving it to a flush that is not due.
func TestDecisionRetryPostsARowWhoseWindowHasNotEnded(t *testing.T) {
	for _, mode := range []parityMode{parityCard, parityLegacy} {
		t.Run(string(mode), func(t *testing.T) {
			e := newSchedEnv(t, schedOpts{mode: mode, row: quietContext(true), now: quietInside})
			e.gate(2)
			e.fire("awaiting_approval") // deferred inside the window
			if len(e.sp.requests("blocks")) != 0 {
				t.Fatalf("the gate must wait: %+v", e.sp.requests(""))
			}
			off := quietContext(true)
			off.QuietStart, off.QuietEnd = pgtype.Time{}, pgtype.Time{}
			e.fs.ctxRow = off
			e.tick()
			it := e.fs.item(e.key("gate") + ":2")
			if len(e.sp.requests("blocks")) != 2 || it.decisionState != "anchored" || !it.consumed {
				t.Fatalf("the gate pair must be posted at once: %+v, %+v", it, e.sp.requests(""))
			}
			if e.fs.callCount("ClaimAndOwnSlackSend") != 0 {
				t.Fatalf("no flush is due: %v", e.fs.calls)
			}
		})
	}
}

// --- the summary's claim and send steps

// The claim moves between the claim and the commit to send (recovery, or another boot): nothing is
// posted and nothing of that claim is finished by this boot.
func TestFlushPostsNothingWhenTheClaimMovedBeforeItsSend(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.fs.hooks["MarkSlackSendStarted"] = func() {
		delete(e.fs.hooks, "MarkSlackSendStarted")
		s := e.fs.onlySend()
		e.fs.mu.Lock()
		s.owner = uuid.New() // another boot owns the claim now
		e.fs.mu.Unlock()
	}
	e.tick()
	if len(e.summaries()) != 0 {
		t.Fatalf("a claim this boot no longer owns must not be sent: %+v", e.summaries())
	}
	s := e.fs.onlySend()
	if s.state != "claimed" {
		t.Fatalf("the claim is left to its owner: %+v", s)
	}
	for _, name := range []string{"FinishSlackSendPosted", "FinishSlackSendFailedDefinite", "FinishSlackSendFailedBeforeCall", "FinishSlackSendAmbiguous", "ReleaseSlackSendUnsent", "FinishSlackSendSkipped"} {
		if e.fs.callCount(name) != 0 {
			t.Fatalf("%s must not run for a claim that moved: %v", name, e.fs.calls)
		}
	}
	if it := e.fs.items[0]; it.consumed || it.claim != s.id {
		t.Fatalf("the rows stay with the claim: %+v", it)
	}
	// The next tick's recovery resolves the claim another boot left (a claimed one is a definite
	// failure that releases its rows), and the slot's second attempt then posts exactly once.
	e.clock.advance(time.Minute)
	e.tick()
	if got := e.fs.onlySend(); len(e.summaries()) != 1 || got.state != "posted" || got.attempts != 2 {
		t.Fatalf("recovery then one post: %d summaries, send %+v", len(e.summaries()), got)
	}
}

// The channel's not-before is waited out before the claim turns sending, so the in-poster wait is
// zero: the claim must not turn sending a second before the request can start.
func TestFlushWaitsOutTheChannelNotBeforeBeforeTheClaimTurnsSending(t *testing.T) {
	e := newSchedEnv(t, schedOpts{row: quietContext(true), now: quietInside, took: 100 * time.Millisecond})
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()
	var sendingAt time.Time
	e.fs.hooks["MarkSlackSendStarted"] = func() { sendingAt = e.clock.now() }
	e.tick()
	reqs := e.sp.requests("")
	if len(reqs) != 3 || reqs[2].kind != "summary" {
		t.Fatalf("requests = %+v, want the plan, the card and the summary", reqs)
	}
	if gap := sendingAt.Sub(reqs[1].ret); gap < time.Second {
		t.Fatalf("the claim turned sending %v after the card returned: the not-before was not waited out first", gap)
	}
	if !reqs[2].start.Equal(sendingAt) {
		t.Fatalf("the summary started %v after the claim turned sending, want no wait inside the poster", reqs[2].start.Sub(sendingAt))
	}
}

// The finish runs detached from the drain's context: a shutdown that begins while the request is in
// flight still records what was posted.
func TestFlushFinishIsRecordedAfterTheDrainContextEnds(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.sp.summaryErr = func(int) error { cancel(); return nil } // the request was made and succeeded
	e.s.tick(ctx)
	for len(e.s.ch) > 0 {
		e.n.handleScheduled(ctx, <-e.s.ch)
	}
	if len(e.summaries()) != 1 {
		t.Fatalf("summaries = %d", len(e.summaries()))
	}
	if s := e.fs.onlySend(); s.state != "posted" || s.consumedN != 1 {
		t.Fatalf("the post must be recorded though the drain's context ended: %+v", s)
	}
}

// The finish is retried in process: two failures then a success records it once; a finish that never
// succeeds is tried exactly three times and left to recovery.
func TestFlushFinishIsRetriedInProcessThreeTimes(t *testing.T) {
	t.Run("two failures then a success records the post once", func(t *testing.T) {
		e := newQuietSched(t, false)
		e.notif("schedule_error", "")
		e.afterWindow()
		calls := 0
		e.fs.errs["FinishSlackSendPosted"] = errors.New("connection reset")
		e.fs.hooks["FinishSlackSendPosted"] = func() {
			calls++
			if calls == 3 {
				delete(e.fs.errs, "FinishSlackSendPosted")
			}
		}
		e.tick()
		s := e.fs.onlySend()
		if got := e.fs.callCount("FinishSlackSendPosted"); got != 3 || s.state != "posted" || s.consumedN != 1 {
			t.Fatalf("finish calls = %d, send %+v: want recorded once on the third try", got, s)
		}
		e.clock.advance(time.Minute)
		e.tick()
		if len(e.summaries()) != 1 {
			t.Fatalf("a recorded post is never sent again: %d summaries", len(e.summaries()))
		}
	})
	t.Run("a finish that never succeeds is bounded at three tries", func(t *testing.T) {
		e := newQuietSched(t, false)
		e.notif("schedule_error", "")
		e.afterWindow()
		e.fs.errs["FinishSlackSendPosted"] = errors.New("connection reset")
		e.tick()
		if got := e.fs.callCount("FinishSlackSendPosted"); got != 3 {
			t.Fatalf("finish calls = %d, want exactly 3", got)
		}
		if s := e.fs.onlySend(); s.state != "sending" {
			t.Fatalf("the unrecorded claim is left to recovery: %+v", s)
		}
		if len(e.summaries()) != 1 {
			t.Fatalf("summaries = %d", len(e.summaries()))
		}
	})
}

// --- a gate pair is admitted only when the window has room for the whole pair

func TestFlushGatePairNeedsRoomForTheWholeBurstInTheRollingWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   parityMode
		stamps int
		posts  int // 0 = nothing posted and nothing attempted
	}{
		{"card mode, 29 of 30 used: the pair needs two", parityCard, 29, 0},
		{"card mode, 28 of 30 used: room for the pair", parityCard, 28, 2},
		{"legacy mode, 28 of 30 used: a full pass may need three", parityLegacy, 28, 0},
		{"legacy mode, 27 of 30 used: room for three", parityLegacy, 27, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSchedEnv(t, schedOpts{mode: tc.mode, row: quietContext(true), now: quietInside})
			e.gate(2)
			e.fire("awaiting_approval")
			e.afterWindow()
			e.fillWindow(tc.stamps)
			e.tick()
			it := e.fs.item(e.key("gate") + ":2")
			if got := len(e.sp.requests("blocks")); got != tc.posts {
				t.Fatalf("posts = %d, want %d", got, tc.posts)
			}
			if tc.posts == 0 {
				if e.fs.callCount("SetSlackDecisionAttempted") != 0 || !it.attemptedAt.IsZero() || e.fs.callCount("RecordSlackDeferredFailure") != 0 {
					t.Fatalf("nothing may be attempted before the window has room: %+v, %v", it, e.fs.calls)
				}
				if e.pendingTimers() != 1 {
					t.Fatalf("the owner must be offered again when the window has room: %d timers", e.pendingTimers())
				}
				return
			}
			if it.decisionState != "anchored" {
				t.Fatalf("the pair must be posted and anchored: %+v", it)
			}
		})
	}
}

// --- the fake's MarkSlackDecisionAnchored checks what the statement checks

func TestFlushAnchorPrecheckIsByTheGateRevisionAndTheQuestionId(t *testing.T) {
	t.Run("a question the live anchor already shows is marked anchored without a post", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.question("q-1")
		e.fire("awaiting_input")
		e.row().QuestionTs, e.row().QuestionID = txt("q-ts"), txt("q-1")
		e.afterWindow()
		e.tick()
		if len(e.sp.requests("blocks")) != 0 {
			t.Fatalf("the card is on the anchor already: %+v", e.sp.requests("blocks"))
		}
		if it := e.fs.item(e.key("question") + ":q-1"); it.decisionState != "anchored" || !it.consumed {
			t.Fatalf("row = %+v", it)
		}
		e.wantLine(e.lines(), 0, "Question")
	})
	t.Run("an anchor that shows another question does not anchor this one", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.question("q-1")
		e.fire("awaiting_input")
		e.row().QuestionTs, e.row().QuestionID = txt("old-ts"), txt("q-0")
		e.afterWindow()
		e.tick()
		if got := len(e.sp.requests("blocks")); got != 1 {
			t.Fatalf("the question card must be posted: %d posts", got)
		}
		if it := e.fs.item(e.key("question") + ":q-1"); it.decisionState != "anchored" || e.row().QuestionID.String != "q-1" {
			t.Fatalf("the card posted must anchor q-1: %+v, anchor %+v", it, e.row())
		}
	})
	t.Run("an anchor that shows another revision of the gate does not anchor this one", func(t *testing.T) {
		e := newQuietSched(t, true)
		e.gate(2)
		e.fire("awaiting_approval")
		e.row().GateTs, e.row().GateRevision = txt("old-ts"), text8(1)
		e.afterWindow()
		e.tick()
		if got := len(e.sp.requests("blocks")); got != 2 {
			t.Fatalf("the plan and the card must be posted: %d posts", got)
		}
		if it := e.fs.item(e.key("gate") + ":2"); it.decisionState != "anchored" || e.row().GateRevision.Int64 != 2 {
			t.Fatalf("the card posted must anchor revision 2: %+v, anchor %+v", it, e.row())
		}
	})
}

// --- catch-up, settings changes, several decisions and rate limits, at unit level

// The process was down for three days: one tick surfaces every deferred row of every window that
// ended since, as one summary on the latest window's slot.
func TestFlushAfterThreeDaysOfDowntimeSurfacesEveryRowInOneSummary(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval") // today's window: a decision
	titles := []string{"Night one failed", "Night two failed", "Night three failed"}
	for i, title := range titles {
		e.notifAt("schedule_error", title, quietWindowEnd.Add(-time.Duration(3-i)*24*time.Hour))
	}
	e.notifAt("judge_review", "Review is ready", quietWindowEnd)
	e.afterWindow()
	e.tick()

	lines := e.lines()
	if len(lines) != 5 {
		t.Fatalf("lines = %q, want the decision and the four notifications", lines)
	}
	e.wantLine(lines, 0, "Plan ready")
	for _, want := range append(titles, "Review is ready") {
		found := 0
		for _, l := range lines {
			if strings.Contains(l, want) {
				found++
			}
		}
		if found != 1 {
			t.Fatalf("%q listed %d times in %q", want, found, lines)
		}
	}
	if len(e.fs.sends) != 1 || e.fs.onlySend().slot != "2026-12-02T06:00:00Z" || e.fs.onlySend().state != "posted" {
		t.Fatalf("one send on the latest window's slot: %+v", e.fs.sends)
	}
	for _, it := range e.fs.items {
		if !it.consumed {
			t.Fatalf("row %s left unconsumed: %+v", it.key, it)
		}
	}
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.summaries()) != 1 {
		t.Fatalf("nothing is left for a second summary: %d", len(e.summaries()))
	}
}

// The slot is the stored window's end: an owner who changes the zone or the quiet hours between a
// definite failure and its retry gets the retry on the same slot, not a second send.
func TestFlushKeepsTheSlotWhenTheOwnerChangesSettingsBetweenAttempts(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.sp.summaryErr = func(call int) error {
		if call == 1 {
			return slack.SlackErrorResponse{Err: "channel_not_found"}
		}
		return nil
	}
	e.tick()
	first := e.fs.onlySend()
	if first.state != "failed_definite" || first.attempts != 1 || first.slot != "2026-12-02T06:00:00Z" {
		t.Fatalf("send = %+v", first)
	}

	// 23:00-05:00 in Tokyo: the owner is outside it at 15:30 local, but it is not the window the row was deferred in.
	moved := quietContext(false)
	moved.FencedTz, moved.QuietStart, moved.QuietEnd = "Asia/Tokyo", clockTime(23, 0), clockTime(5, 0)
	e.fs.ctxRow = moved
	e.clock.advance(time.Minute)
	e.tick()
	if len(e.fs.sends) != 1 {
		t.Fatalf("a settings change must not open a second slot: %d sends", len(e.fs.sends))
	}
	if s := e.fs.onlySend(); s.slot != first.slot || s.attempts != 2 || s.state != "posted" {
		t.Fatalf("the retry must be the same slot's second attempt: %+v", s)
	}
	if len(e.summaries()) != 2 {
		t.Fatalf("requests = %d, want the failed one and the retry", len(e.summaries()))
	}
}

// Several decisions in one flush: answered or superseded ones are dropped wherever they stand in the
// list (before, between and after the live one), the live gate is posted, and the summary follows.
func TestFlushWithSeveralDecisionsDropsTheAnsweredOnesAndPostsTheLiveGate(t *testing.T) {
	e := newQuietSched(t, true)
	e.question("q-0")
	e.fire("awaiting_input")
	e.gate(2)
	e.fire("awaiting_approval")
	e.gate(3)
	e.fire("awaiting_approval")
	e.question("q-1")
	e.fire("awaiting_input")
	e.gate(3) // the run now awaits the third plan: the questions were answered and revision 2 superseded
	e.afterWindow()
	e.tick()

	for _, key := range []string{e.key("question") + ":q-0", e.key("gate") + ":2", e.key("question") + ":q-1"} {
		if it := e.fs.item(key); it.decisionState != "stale" || !it.consumed {
			t.Fatalf("%s must be retired: %+v", key, it)
		}
	}
	live := e.fs.item(e.key("gate") + ":3")
	if live.decisionState != "anchored" || len(e.sp.requests("blocks")) != 2 || e.row().GateRevision.Int64 != 3 {
		t.Fatalf("the live gate must be posted and anchored: %+v, %d posts", live, len(e.sp.requests("blocks")))
	}
	lines := e.lines()
	if len(lines) != 1 {
		t.Fatalf("lines = %q, want the live decision alone", lines)
	}
	e.wantLine(lines, 0, "Plan ready")
	if e.fs.callCount("RecordSlackDeferredFailure") != 0 {
		t.Fatalf("a retired decision is not a failed post: %v", e.fs.calls)
	}
}

// A gate re-post whose plan is answered with a 429: the hold is observed, the card is not posted, the
// failure is recorded, and the summary and the retried pair follow once the hold and the backoff are over.
func TestFlushGateRepostWhosePlanIsRateLimitedDoesNotPostTheCard(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()
	limited := false
	e.sp.blocksErr = func(blockCall) error {
		if !limited {
			limited = true
			return &slack.RateLimitedError{RetryAfter: 30 * time.Second}
		}
		return nil
	}
	e.tick()

	it := e.fs.item(e.key("gate") + ":2")
	if got := len(e.sp.requests("blocks")); got != 1 || e.requestsWithButtons() != 0 {
		t.Fatalf("only the plan was tried: %d posts, %d with buttons", got, e.requestsWithButtons())
	}
	if ready, _ := e.sp.ScheduledReady("D1", PriorityDecision, 1); ready {
		t.Fatal("the 429 must be observed as a postMessage hold")
	}
	if it.attempts != 1 || it.lastFailed.IsZero() || it.decisionState != "pending" {
		t.Fatalf("a rate-limited plan post is a failed attempt: %+v", it)
	}
	if len(e.summaries()) != 0 || e.pendingTimers() != 1 {
		t.Fatalf("the summary must wait for the hold: %d summaries, %d timers", len(e.summaries()), e.pendingTimers())
	}

	e.runTimers()
	lines := e.lines()
	e.wantLine(lines, 0, "Plan ready", "waiting, posting failed")
	if e.requestsWithButtons() != 0 {
		t.Fatalf("the card must not be posted by the summary event: %d", e.requestsWithButtons())
	}

	e.clock.advance(2 * time.Minute)
	e.tick()
	if it.decisionState != "anchored" || e.requestsWithButtons() != 1 || len(e.sp.requests("blocks")) != 3 {
		t.Fatalf("after the backoff the plan and the card are posted: %+v, %d posts", it, len(e.sp.requests("blocks")))
	}
}

// A burst whose decision also needs a replacement root (the live card is off and the root is gone)
// and whose owners are spread over two DM channels: no rolling minute holds more than 30 scheduled
// requests, each channel's requests start a second after its previous one returned, and the root,
// the plan and the card of the decision follow one another.
func TestSchedulerPacingBurstWithAReplacementRootAndTwoChannels(t *testing.T) {
	e := newSchedEnv(t, schedOpts{mode: parityLegacy, row: quietContext(true), now: quietInside, took: 100 * time.Millisecond})
	e.ls.row = nil
	e.gate(2)
	e.n.handle(context.Background(), stateEvent{runID: e.id, status: "running"}) // the root, outside any decision
	e.fire("awaiting_approval")                                                  // inside the window with the opt-in: deferred
	e.ls.row = nil                                                               // the root is gone: the flush posts a replacement
	const owners = 44
	e.ls.slackByUser = map[uuid.UUID]string{}
	for i := 0; i < owners; i++ {
		id := uuid.New()
		if i%2 == 1 {
			e.ls.slackByUser[id] = "U2" // the other channel
		}
		e.fs.add(id, uuid.Nil, "automation", "notif:"+uuid.NewString(), "judge_review", quietWindowEnd)
	}
	l := &lcg{s: 20261202}
	vary := func(slow, quick int64) time.Duration {
		if l.n(4) == 0 {
			return time.Duration(slow) * time.Millisecond
		}
		return time.Duration(l.n(quick)) * time.Millisecond
	}
	e.fs.hooks["ClaimAndOwnSlackSend"] = func() { e.clock.advance(vary(3000, 300)) }
	e.fs.hooks["ListSlackOwnedItems"] = func() { e.clock.advance(vary(2000, 200)) }
	e.sp.tokenDelay = func(string) time.Duration { return vary(1500, 150) }
	e.afterWindow()
	e.tick()
	e.runTimers()

	all := e.sp.requests("")
	if want := 1 + 3 + 1 + owners; len(all) != want {
		t.Fatalf("requests = %d, want %d (the first root, then root, plan and card, and every summary)", len(all), want)
	}
	reqs := all[1:] // everything after the unpaced first root
	var starts []time.Time
	prevReturn := map[string]time.Time{}
	channels := map[string]int{}
	firstBlocks := -1
	for i, r := range reqs {
		if !r.paced {
			t.Fatalf("request %d ran unpaced: %+v", i, r)
		}
		starts = append(starts, r.start)
		if i > 0 && r.start.Before(reqs[i-1].ret) {
			t.Fatalf("request %d started before request %d returned", i, i-1)
		}
		if prev, ok := prevReturn[r.channel]; ok && r.start.Sub(prev) < time.Second {
			t.Fatalf("request %d (%s to %s) started %v after that channel's previous request returned", i, r.kind, r.channel, r.start.Sub(prev))
		}
		prevReturn[r.channel] = r.ret
		if r.kind == "summary" {
			channels[r.channel]++
		} else if firstBlocks < 0 {
			firstBlocks = i
		}
	}
	if most := maxInWindow(starts); most > 30 {
		t.Fatalf("a rolling 60s window holds %d scheduled requests, want at most 30", most)
	}
	if len(channels) != 2 || channels["D1"] == 0 || channels["D2"] == 0 {
		t.Fatalf("summaries per channel = %v, want both D1 and D2", channels)
	}
	if firstBlocks < 0 || firstBlocks+2 >= len(reqs) {
		t.Fatalf("the decision's posts are missing: %+v", reqs)
	}
	root, plan, card := reqs[firstBlocks], reqs[firstBlocks+1], reqs[firstBlocks+2]
	if root.kind != "blocks" || root.thread != "" || plan.kind != "blocks" || plan.thread == "" || card.kind != "blocks" || card.thread == "" {
		t.Fatalf("want the replacement root, then the plan and the card under it: %+v %+v %+v", root, plan, card)
	}
	if len(e.timers) == 0 {
		t.Fatal("the burst never met the window limit, so it proves nothing about it")
	}
	if it := e.fs.item(e.key("gate") + ":2"); it.decisionState != "anchored" {
		t.Fatalf("the decision must be anchored: %+v", it)
	}
}

// otherBootRecovery is a later boot's recovery pass over the claims this boot left in flight.
func (e *schedEnv) otherBootRecovery() {
	e.t.Helper()
	if _, err := e.fs.RecoverSlackSends(context.Background(), store.RecoverSlackSendsParams{Boot: uuid.New(), StaleSecs: schedStaleSecs}); err != nil {
		e.t.Fatal(err)
	}
}

// A quiet-hours summary whose start mark committed but whose answer was lost made no Slack request: the
// slot is given back unsent, so recovery never reads it as an ambiguous send (#5029).
func TestFlushStartMarkAppliedWithLostAnswerIsReleasedUnsent(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"a dropped connection", errors.New("connection reset by peer")},
		{"its deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQuietSched(t, false)
			e.notif("schedule_error", "")
			notice := e.fs.items[0]
			e.afterWindow()
			e.fs.startAppliedErr = tc.err
			e.tick()
			if n := len(e.sp.requests("")); n != 0 {
				t.Fatalf("%d requests after a failed start mark, want none", n)
			}
			if s := e.fs.onlySend(); s.state != "failed_definite" || s.attempts != 0 || notice.consumed || notice.claim != uuid.Nil {
				t.Fatalf("send %+v row %+v: an applied start with a lost answer must be released unsent", s, notice)
			}
			e.fs.startAppliedErr = nil
			e.otherBootRecovery()
			if s := e.fs.onlySend(); s.state != "failed_definite" || s.attempts != 0 || notice.consumed || notice.claim != uuid.Nil {
				t.Fatalf("send %+v row %+v after recovery", s, notice)
			}
			e.clock.advance(time.Minute)
			e.tick()
			if len(e.summaries()) != 1 || e.fs.onlySend().state != "posted" || !notice.consumed {
				t.Fatalf("the retry: %+v row %+v, %d summaries", e.fs.onlySend(), notice, len(e.summaries()))
			}
		})
	}
}

// The same loss with a decision listed on the started claim: recovery must not mark the decision summarized.
func TestFlushLostStartAnswerKeepsAListedDecisionUnsummarized(t *testing.T) {
	e := newQuietSched(t, true)
	e.gate(2)
	e.fire("awaiting_approval")
	e.notif("schedule_error", "")
	e.afterWindow()
	e.fs.startAppliedErr = errors.New("connection reset by peer")
	e.tick()
	dec := e.fs.item(e.key("gate") + ":2")
	if dec == nil {
		t.Fatal("the gate decision row is missing")
	}
	s := e.fs.onlySend()
	found := false
	for _, id := range s.listed {
		if id == dec.id {
			found = true
		}
	}
	if !found {
		t.Fatalf("listed = %v, want it to contain the decision %s (the setup must list one)", s.listed, dec.id)
	}
	if n := len(e.summaries()); n != 0 {
		t.Fatalf("%d summaries posted after a failed start mark", n)
	}
	e.fs.startAppliedErr = nil
	e.otherBootRecovery()
	if !dec.summarizedAt.IsZero() {
		t.Fatalf("the decision was marked summarized by recovery: %+v", dec)
	}
}

// The release itself failing leaves the slot to recovery, which is the pre-existing resolution.
func TestFlushLostStartAnswerWithFailingReleaseLeavesTheSlotToRecovery(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	notice := e.fs.items[0]
	e.afterWindow()
	e.fs.startAppliedErr = errors.New("connection reset by peer")
	e.fs.errs["ReleaseSlackSendUnsent"] = errors.New("connection refused")
	e.tick()
	if got := e.fs.callCount("FinishSlackSendFailedBeforeCall"); got != 1 {
		t.Fatalf("FinishSlackSendFailedBeforeCall calls = %d, want 1", got)
	}
	if got := e.fs.callCount("ReleaseSlackSendUnsent"); got != schedFinishTries {
		t.Fatalf("ReleaseSlackSendUnsent calls = %d, want %d", got, schedFinishTries)
	}
	if n := len(e.sp.requests("")); n != 0 {
		t.Fatalf("%d requests, want none", n)
	}
	if s := e.fs.onlySend(); s.state != "sending" {
		t.Fatalf("send %+v, want it still sending", s)
	}
	delete(e.fs.errs, "ReleaseSlackSendUnsent")
	e.fs.startAppliedErr = nil
	e.otherBootRecovery()
	if s := e.fs.onlySend(); s.state != "ambiguous" || !notice.consumed {
		t.Fatalf("send %+v row %+v, want ambiguous and consumed", s, notice)
	}
}

// Control: a start mark that errored without applying fails before the call, with no release.
func TestFlushStartMarkNotAppliedFailsBeforeCallWithoutRelease(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	notice := e.fs.items[0]
	e.afterWindow()
	e.fs.errs["MarkSlackSendStarted"] = errors.New("connection refused")
	e.tick()
	if s := e.fs.onlySend(); s.state != "failed_definite" || s.attempts != 1 || notice.consumed || notice.claim != uuid.Nil {
		t.Fatalf("send %+v row %+v", s, notice)
	}
	if got := e.fs.callCount("ReleaseSlackSendUnsent"); got != 0 {
		t.Fatalf("ReleaseSlackSendUnsent calls = %d, want 0", got)
	}
	if n := len(e.sp.requests("")); n != 0 {
		t.Fatalf("%d requests, want none", n)
	}
	delete(e.fs.errs, "MarkSlackSendStarted")
	e.clock.advance(time.Minute)
	e.tick()
	if s := e.fs.onlySend(); len(e.summaries()) != 1 || s.state != "posted" || s.attempts != 2 {
		t.Fatalf("the retry: %+v, %d summaries", s, len(e.summaries()))
	}
}

// Control: when every finish try errors, nothing more is tried and recovery resolves the slot.
func TestFlushLostStartAnswerWithErroringFinishTriesNoRelease(t *testing.T) {
	e := newQuietSched(t, false)
	e.notif("schedule_error", "")
	e.afterWindow()
	e.fs.startAppliedErr = errors.New("connection reset by peer")
	e.fs.errs["FinishSlackSendFailedBeforeCall"] = errors.New("connection refused")
	e.tick()
	if got := e.fs.callCount("ReleaseSlackSendUnsent"); got != 0 {
		t.Fatalf("ReleaseSlackSendUnsent calls = %d, want 0", got)
	}
	if n := len(e.sp.requests("")); n != 0 {
		t.Fatalf("%d requests, want none", n)
	}
	if s := e.fs.onlySend(); s.state != "sending" {
		t.Fatalf("send %+v, want it still sending", s)
	}
	delete(e.fs.errs, "FinishSlackSendFailedBeforeCall")
	e.fs.startAppliedErr = nil
	e.otherBootRecovery()
	if s := e.fs.onlySend(); s.state != "ambiguous" {
		t.Fatalf("send %+v, want ambiguous", s)
	}
}
