package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// A judge review DM names the run it reviewed (issue #5021). This file uses only what the notifier
// had before that change, so it runs unchanged against the base: the fallback-to-today cases pass
// there and the labelled cases fail on their assertions.

var (
	runRefUser = uuid.MustParse("00000000-0000-4000-8000-0000000000b1")
	runRefRun  = uuid.MustParse("00000000-0000-4000-8000-0000000000b2")
)

func runRefEvent() notifyEvent {
	return notifyEvent{
		userID: runRefUser, runID: runRefRun, kind: "judge_review",
		title: "Run review ready", emoji: "⚖️",
		facts: []string{"Verdict ✅ *clean*"},
		body:  "All good.",
		link:  "https://uzi.example/runs/r1",
	}
}

func runRefRow(repo, title string) store.GetSlackRunContextRow {
	return store.GetSlackRunContextRow{
		ID: runRefRun, UserID: runRefUser, PathWithNamespace: repo, IssueIid: text8(42), IssueTitle: title,
	}
}

// runRefPost runs handleNotify once and returns the one post it made.
func runRefPost(t *testing.T, fs *fakeNotifStore, ev notifyEvent) (blockCall, []slack.Block) {
	t.Helper()
	fs.delivery = linked("U1")
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleNotify(context.Background(), ev)
	if len(fp.blocks) != 1 {
		t.Fatalf("posts = %d, want 1", len(fp.blocks))
	}
	return fp.blocks[0], fp.blocksRaw[0]
}

// runRefPlain returns the plain_text element the label is rendered in, directly after the title section.
func runRefPlain(t *testing.T, blks []slack.Block) string {
	t.Helper()
	if len(blks) < 2 {
		t.Fatalf("blocks = %d, want a title section and the label after it", len(blks))
	}
	cb, ok := blks[1].(*slack.ContextBlock)
	if !ok || len(cb.ContextElements.Elements) != 1 {
		t.Fatalf("block 1 is %T, want a one-element context block", blks[1])
	}
	to, ok := cb.ContextElements.Elements[0].(*slack.TextBlockObject)
	if !ok || to.Type != slack.PlainTextType {
		t.Fatalf("label element = %#v, want plain_text", cb.ContextElements.Elements[0])
	}
	return to.Text
}

func TestRunRefOwnedRunIsNamedInBothRenders(t *testing.T) {
	call, blks := runRefPost(t, &fakeNotifStore{rc: runRefRow("org/repo", "Fix the thing")}, runRefEvent())
	if got := runRefPlain(t, blks); got != "org/repo#42 Fix the thing" {
		t.Fatalf("label = %q", got)
	}
	const prefix = "Run review ready · org/repo#42 Fix the thing — "
	if !strings.HasPrefix(call.fallback, prefix) {
		t.Fatalf("fallback = %q, want prefix %q", call.fallback, prefix)
	}
}

func TestRunRefEmptyTitleIsJustTheReference(t *testing.T) {
	_, blks := runRefPost(t, &fakeNotifStore{rc: runRefRow("org/repo", "")}, runRefEvent())
	if got := runRefPlain(t, blks); got != "org/repo#42" {
		t.Fatalf("label = %q, want org/repo#42", got)
	}
}

func TestRunRefHostileRepoAndTitleAreInertAndScrubbed(t *testing.T) {
	secret := "sk-" + "ant-" + "abc123DEF"
	repo := "org/*bold*<@U123>"
	title := "<!here> <https://evil|x> & :tada: first\nsecond " + secret
	call, blks := runRefPost(t, &fakeNotifStore{rc: runRefRow(repo, title)}, runRefEvent())

	plain := runRefPlain(t, blks)
	if obj := blks[1].(*slack.ContextBlock).ContextElements.Elements[0].(*slack.TextBlockObject); obj.Emoji == nil || *obj.Emoji {
		t.Fatalf("plain_text Emoji = %v, want an explicit false so :tada: stays literal", obj.Emoji)
	}
	for _, want := range []string{"*bold*", "<@U123>", "<!here>", "<https://evil|x>", "&", ":tada:", "first second"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("plain_text %q lost %q: it is shown literally", plain, want)
		}
	}
	if strings.ContainsAny(plain, "\n\r") || strings.Contains(plain, secret) {
		t.Fatalf("plain_text %q keeps a newline or the secret", plain)
	}

	for _, want := range []string{"&lt;@U123&gt;", "&lt;!here&gt;", "&lt;https://evil|x&gt;", "&amp;"} {
		if !strings.Contains(call.fallback, want) {
			t.Fatalf("fallback %q lacks the escaped %q", call.fallback, want)
		}
	}
	if strings.ContainsAny(call.fallback, "\n\r") || strings.Contains(call.fallback, secret) {
		t.Fatalf("fallback %q keeps a newline or the secret", call.fallback)
	}
}

func TestRunRefLongMultibyteTitleIsBoundedInBothRenders(t *testing.T) {
	title := strings.Repeat("é", 200)
	bounded := cardText(title, cardTitleMax)
	if len([]rune(bounded)) >= 200 {
		t.Fatalf("the bound did not shorten the title: %d runes", len([]rune(bounded)))
	}
	call, blks := runRefPost(t, &fakeNotifStore{rc: runRefRow("org/repo", title)}, runRefEvent())
	if got, want := runRefPlain(t, blks), "org/repo#42 "+bounded; got != want {
		t.Fatalf("label = %q, want %q", got, want)
	}
	if want := "Run review ready · org/repo#42 " + bounded + " — "; !strings.HasPrefix(call.fallback, want) {
		t.Fatalf("fallback = %q, want prefix %q", call.fallback, want)
	}
}

// TestRunRefFallsBackToTheUnlabelledRender pins the bytes a judge review (or any other kind) posts
// when it gets no label: the fallback text and the JSON of the posted blocks, captured from the
// notifier before the label existed.
func TestRunRefFallsBackToTheUnlabelledRender(t *testing.T) {
	const (
		wantFallback = "Run review ready — Verdict ✅ clean — All good."
		wantBlocks   = `[{"type":"section","text":{"type":"mrkdwn","text":"⚖️ *Run review ready*"}},{"type":"context","block_id":"slack_notify_facts","elements":[{"type":"mrkdwn","text":"Verdict ✅ *clean*"}]},{"type":"section","text":{"type":"mrkdwn","text":"\u003e All good."}},{"type":"context","block_id":"slack_notify_link","elements":[{"type":"mrkdwn","text":"🔗 \u003chttps://uzi.example/runs/r1|Open in uzi\u003e"}]}]`
	)
	owned := runRefRow("org/repo", "Fix the thing")
	other := owned
	other.UserID = uuid.New()
	noIssue := owned
	noIssue.IssueIid.Valid = false

	cases := []struct {
		name string
		fs   *fakeNotifStore
		ev   func(*notifyEvent)
	}{
		{"generic error", &fakeNotifStore{rc: owned, rcErr: errors.New("boom")}, nil},
		{"deadline exceeded", &fakeNotifStore{rc: owned, rcErr: context.DeadlineExceeded}, nil},
		{"no rows", &fakeNotifStore{rc: owned, rcErr: pgx.ErrNoRows}, nil},
		{"owner mismatch", &fakeNotifStore{rc: other}, nil},
		{"invalid issue iid", &fakeNotifStore{rc: noIssue}, nil},
		{"judge review with no run", &fakeNotifStore{rc: owned}, func(e *notifyEvent) { e.runID = uuid.Nil }},
		{"another kind with an owned row", &fakeNotifStore{rc: owned}, func(e *notifyEvent) { e.kind = "ci_autofix_halted" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := runRefEvent()
			if tc.ev != nil {
				tc.ev(&ev)
			}
			call, blks := runRefPost(t, tc.fs, ev)
			raw, err := json.Marshal(blks)
			if err != nil {
				t.Fatal(err)
			}
			if call.fallback != wantFallback {
				t.Errorf("fallback = %q, want %q", call.fallback, wantFallback)
			}
			if string(raw) != wantBlocks {
				t.Errorf("blocks = %s, want %s", raw, wantBlocks)
			}
		})
	}
}
