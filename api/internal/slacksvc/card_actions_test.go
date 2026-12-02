package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #4846 M1: the live run card's Cancel run button. These tests drive CardActions through its
// public seam (HandleBlockAction) against fakes: the confirmed-user store, the run service slice,
// the DM verifier and the ephemeral poster. Every assertion is on exact text or an exact count.

const (
	wantBadValue   = "That button can't be used. Open the run in uzi."
	wantNotYours   = "That run isn't yours, or it no longer exists."
	wantRetry      = "Couldn't cancel that run right now — try again, or cancel it in uzi."
	wantNotLive    = "This card is no longer live. Use the newest run card in your uzi DM."
	wantUnverified = "Couldn't check this card right now — try again in a moment."
	wantCancelSent = "Cancel sent; the run stops when its worker sees it."
)

type fakeCardStore struct {
	mu    sync.Mutex
	user  store.User
	err   error
	asked []string
}

func (f *fakeCardStore) GetConfirmedUserBySlackID(_ context.Context, id pgtype.Text) (store.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, id.String)
	return f.user, f.err
}

func (f *fakeCardStore) lookups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

// cardCancelCall is one CancelRunFromCard call as the fake service saw it.
type cardCancelCall struct {
	userID, runID uuid.UUID
	reason        string
	fence         *CardFence
	ctxErr        error
}

// fakeCardSubmitter records every cancel. On success it behaves like the run service: it calls
// fence.OnCommitted exactly once (the post-COMMIT hook), or runs commit instead when a test needs
// to interleave the service's own fan-out with it.
type fakeCardSubmitter struct {
	mu       sync.Mutex
	recorded []cardCancelCall
	stopping bool
	err      error
	commit   func(fence *CardFence)

	extended     []cardExtendCall
	extendErr    error
	extendCommit func(fence *CardFence)
}

func (f *fakeCardSubmitter) CancelRunFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, fence *CardFence) (bool, error) {
	f.mu.Lock()
	f.recorded = append(f.recorded, cardCancelCall{userID: userID, runID: runID, reason: reason, fence: fence, ctxErr: ctx.Err()})
	stopping, err, commit := f.stopping, f.err, f.commit
	f.mu.Unlock()
	if err != nil {
		return false, err
	}
	if commit != nil {
		commit(fence)
	} else if fence != nil && fence.OnCommitted != nil {
		fence.OnCommitted()
	}
	return stopping, nil
}

func (f *fakeCardSubmitter) calls() []cardCancelCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cardCancelCall(nil), f.recorded...)
}

// cardExtendCall is one ExtendRunFromCard call as the fake service saw it.
type cardExtendCall struct {
	userID, runID uuid.UUID
	snap          workersvc.CardExtendSnapshot
	fence         *CardFence
	ctxErr        error
}

// ExtendRunFromCard records the call. On success it behaves like the run service: it calls
// fence.OnCommitted exactly once (the post-COMMIT hook), or runs extendCommit instead when a test
// needs to interleave the service's own fan-out with it.
func (f *fakeCardSubmitter) ExtendRunFromCard(ctx context.Context, userID, runID uuid.UUID, snap workersvc.CardExtendSnapshot, fence *CardFence) error {
	f.mu.Lock()
	f.extended = append(f.extended, cardExtendCall{userID: userID, runID: runID, snap: snap, fence: fence, ctxErr: ctx.Err()})
	err, commit := f.extendErr, f.extendCommit
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if commit != nil {
		commit(fence)
	} else if fence != nil && fence.OnCommitted != nil {
		fence.OnCommitted()
	}
	return nil
}

func (f *fakeCardSubmitter) extendCalls() []cardExtendCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cardExtendCall(nil), f.extended...)
}

type fakeCardVerifier struct {
	mu       sync.Mutex
	channel  string
	slackID  string
	verdict  Verdict
	verified []uuid.UUID
}

func (f *fakeCardVerifier) VerifiedDM(_ context.Context, ownerID uuid.UUID) (string, string, Verdict) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verified = append(f.verified, ownerID)
	return f.channel, f.slackID, f.verdict
}

func (f *fakeCardVerifier) owners() []uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]uuid.UUID(nil), f.verified...)
}

// cardActionsEnv is a CardActions on a live owner: the presser Uauth is linked to user, whose
// verified DM is D1. Decision marks are recorded in marks.
type cardActionsEnv struct {
	h      *CardActions
	store  *fakeCardStore
	svc    *fakeCardSubmitter
	ver    *fakeCardVerifier
	poster *fakePoster
	user   store.User
	runID  uuid.UUID

	mu       sync.Mutex
	marks    []uuid.UUID
	refusals []refusalCall
}

// refusalCall is one RequestRefusalRefresh the handler asked for.
type refusalCall struct{ runID, ownerID uuid.UUID }

func newCardActionsEnv() *cardActionsEnv {
	e := &cardActionsEnv{
		user:   store.User{ID: uuid.New()},
		runID:  uuid.New(),
		poster: &fakePoster{},
		svc:    &fakeCardSubmitter{stopping: true},
		ver:    &fakeCardVerifier{channel: "D1", slackID: "Uauth", verdict: VerdictMatch},
	}
	e.store = &fakeCardStore{user: e.user}
	e.h = NewCardActions(e.store, e.svc, e.poster, nil)
	e.h.SetDeliveryVerifier(e.ver)
	e.h.SetOnDecision(func(id uuid.UUID) {
		e.mu.Lock()
		e.marks = append(e.marks, id)
		e.mu.Unlock()
	})
	e.h.SetOnRefusalRefresh(func(runID, ownerID uuid.UUID) {
		e.mu.Lock()
		e.refusals = append(e.refusals, refusalCall{runID, ownerID})
		e.mu.Unlock()
	})
	return e
}

func (e *cardActionsEnv) refusalRequests() []refusalCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]refusalCall(nil), e.refusals...)
}

func (e *cardActionsEnv) decisions() []uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]uuid.UUID(nil), e.marks...)
}

// press is a Cancel run press on the card (D1, message card1) by Uauth.
func (e *cardActionsEnv) press() BlockAction {
	return BlockAction{
		SlackUserID: "Uauth", ActionID: ActionCardCancel, Value: encodeCardCancelValue(e.runID),
		ChannelID: "D1", MessageTS: "card1",
	}
}

func (e *cardActionsEnv) handle(a BlockAction) { e.h.HandleBlockAction(context.Background(), a) }

// wantOnly asserts the presser was told exactly text, in the channel they pressed in.
func (e *cardActionsEnv) wantOnly(t *testing.T, text string) {
	t.Helper()
	want := []ephemeralCall{{channel: "D1", user: "Uauth", text: text}}
	if got := e.poster.ephemerals; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("ephemerals = %+v, want exactly %+v", got, want)
	}
}

// wantNoWrite asserts nothing was cancelled and no card refresh was requested.
func (e *cardActionsEnv) wantNoWrite(t *testing.T) {
	t.Helper()
	if got := len(e.svc.calls()); got != 0 {
		t.Fatalf("the run service was called %d times, want 0", got)
	}
	if got := len(e.decisions()); got != 0 {
		t.Fatalf("%d decision marks, want 0", got)
	}
	if got := len(e.svc.extendCalls()); got != 0 {
		t.Fatalf("the run service's extend was called %d times, want 0", got)
	}
	if got := len(e.refusalRequests()); got != 0 {
		t.Fatalf("%d refusal refresh requests, want 0", got)
	}
}

// A live-poller cancel: the service accepted the cancel for the worker. The presser is told it was
// sent; the service is called once, as the verified owner, under the press's own card fence; the
// card is marked for a decision refresh exactly once, by the service's post-COMMIT callback.
func TestCardCancelLivePollerSendsAndMarksOnce(t *testing.T) {
	e := newCardActionsEnv()
	e.handle(e.press())

	calls := e.svc.calls()
	if len(calls) != 1 {
		t.Fatalf("CancelRunFromCard called %d times, want 1", len(calls))
	}
	c := calls[0]
	if c.userID != e.user.ID || c.runID != e.runID || c.reason != "cancelled from Slack" {
		t.Fatalf("call = user %v run %v reason %q, want %v %v %q", c.userID, c.runID, c.reason, e.user.ID, e.runID, "cancelled from Slack")
	}
	if c.fence == nil || c.fence.ChannelID != "D1" || c.fence.RootTS != "card1" || c.fence.SlackUserID != "Uauth" || c.fence.OnCommitted == nil {
		t.Fatalf("fence = %+v, want the press's channel D1, message card1, presser Uauth and a post-commit hook", c.fence)
	}
	if got := e.store.lookups(); len(got) != 1 || got[0] != "Uauth" {
		t.Fatalf("the actor lookups = %v, want exactly the envelope user [Uauth]", got)
	}
	if got := e.ver.owners(); len(got) != 1 || got[0] != e.user.ID {
		t.Fatalf("VerifiedDM asked for %v, want exactly the actor %v", got, e.user.ID)
	}
	e.wantOnly(t, wantCancelSent)
	if got := e.decisions(); len(got) != 1 || got[0] != e.runID {
		t.Fatalf("decision marks = %v, want exactly one for run %v", got, e.runID)
	}
	if got := e.refusalRequests(); len(got) != 0 {
		t.Fatalf("refusal refresh requests = %+v after a success, want none", got)
	}
}

// A server-side cancel (no live worker) says nothing: the refreshed card shows the cancelled run.
func TestCardCancelServerSideSaysNothingAndMarksOnce(t *testing.T) {
	e := newCardActionsEnv()
	e.svc.stopping = false
	e.handle(e.press())

	if got := len(e.svc.calls()); got != 1 {
		t.Fatalf("CancelRunFromCard called %d times, want 1", got)
	}
	if len(e.poster.ephemerals) != 0 {
		t.Fatalf("a server-side cancel must say nothing, got %+v", e.poster.ephemerals)
	}
	if got := e.decisions(); len(got) != 1 || got[0] != e.runID {
		t.Fatalf("decision marks = %v, want exactly one for run %v", got, e.runID)
	}
	if got := e.refusalRequests(); len(got) != 0 {
		t.Fatalf("refusal refresh requests = %+v after a success, want none", got)
	}
}

// CardActions never marks the card itself: only the service's post-COMMIT callback does. A service
// that succeeds without calling it leaves zero marks, and one that calls it twice leaves two (the
// handler adds none of its own).
func TestCardCancelMarksOnlyThroughTheServicesCallback(t *testing.T) {
	e := newCardActionsEnv()
	e.svc.commit = func(*CardFence) {}
	e.handle(e.press())
	if got := len(e.decisions()); got != 0 {
		t.Fatalf("decision marks = %d, want 0 when the service never reports a commit", got)
	}

	e = newCardActionsEnv()
	e.svc.commit = func(f *CardFence) { f.OnCommitted(); f.OnCommitted() }
	e.handle(e.press())
	if got := len(e.decisions()); got != 2 {
		t.Fatalf("decision marks = %d, want 2 (one per callback, none added by the handler)", got)
	}
}

// A handler wired without a decision listener still cancels, and the callback is safe to call.
func TestCardCancelWithoutDecisionListener(t *testing.T) {
	e := newCardActionsEnv()
	e.h.SetOnDecision(nil)
	e.handle(e.press())
	if got := len(e.svc.calls()); got != 1 {
		t.Fatalf("CancelRunFromCard called %d times, want 1", got)
	}
	e.wantOnly(t, wantCancelSent)
}

// The lane's handler context may already be cancelled (the interactive deadline passed): the write
// and the ephemeral still run on a context that is not.
func TestCardCancelWritesOnAContextThatIsNotCancelled(t *testing.T) {
	e := newCardActionsEnv()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.h.HandleBlockAction(ctx, e.press())

	calls := e.svc.calls()
	if len(calls) != 1 || calls[0].ctxErr != nil {
		t.Fatalf("service calls = %+v, want one on a live context", calls)
	}
	e.wantOnly(t, wantCancelSent)
}

// No confirmed uzi user behind the Slack account: nothing is verified, written or marked.
func TestCardCancelNoActorRow(t *testing.T) {
	e := newCardActionsEnv()
	e.store.err = pgx.ErrNoRows
	e.handle(e.press())

	e.wantOnly(t, wantNotYours)
	e.wantNoWrite(t)
	if got := len(e.ver.owners()); got != 0 {
		t.Fatalf("VerifiedDM called %d times for an unknown actor, want 0", got)
	}
}

// A store failure is a retryable refusal, never an actor guess.
func TestCardCancelActorStoreError(t *testing.T) {
	e := newCardActionsEnv()
	e.store.err = errors.New("db down")
	e.handle(e.press())

	e.wantOnly(t, wantRetry)
	e.wantNoWrite(t)
}

// The DM fence: only a verified Match on THIS channel, for the pressing Slack account, goes on.
func TestCardCancelDMFence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verifier *fakeCardVerifier // nil leaves the handler without one
		want     string
	}{
		{"mismatch", &fakeCardVerifier{channel: "D2", slackID: "Uauth", verdict: VerdictMismatch}, wantNotLive},
		{"undeliverable", &fakeCardVerifier{verdict: VerdictUndeliverable}, wantNotLive},
		{"unknown", &fakeCardVerifier{verdict: VerdictUnknown}, wantUnverified},
		{"match on another channel", &fakeCardVerifier{channel: "D2", slackID: "Uauth", verdict: VerdictMatch}, wantNotLive},
		{"match with an empty channel", &fakeCardVerifier{channel: "", slackID: "Uauth", verdict: VerdictMatch}, wantNotLive},
		{"match for a different slack account", &fakeCardVerifier{channel: "D1", slackID: "Uother", verdict: VerdictMatch}, wantNotLive},
		{"no verifier fails closed", nil, wantUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCardActionsEnv()
			if tc.verifier == nil {
				e.h.verifier = nil
			} else {
				e.h.SetDeliveryVerifier(tc.verifier)
			}
			e.handle(e.press())

			e.wantOnly(t, tc.want)
			e.wantNoWrite(t)
		})
	}
}

// Every refusal the run service returns reaches the presser as its own text, and leaves no
// decision mark (the service only reports a commit it made).
func TestCardCancelServiceRefusalIsShownVerbatim(t *testing.T) {
	for _, text := range []string{
		"That run has already finished.",
		"This run has a result waiting on its worker; resolve it in uzi",
		wantNotYours,
		wantNotLive,
		wantRetry,
	} {
		t.Run(text, func(t *testing.T) {
			e := newCardActionsEnv()
			e.svc.err = errors.New(text)
			e.handle(e.press())

			e.wantOnly(t, text)
			if got := len(e.svc.calls()); got != 1 {
				t.Fatalf("CancelRunFromCard called %d times, want 1", got)
			}
			if got := len(e.decisions()); got != 0 {
				t.Fatalf("%d decision marks after a refusal, want 0", got)
			}
			if got := e.refusalRequests(); len(got) != 0 {
				t.Fatalf("%d refusal refresh requests after a Cancel refusal, want 0: %+v", len(got), got)
			}
		})
	}
}

// A refusal with no text still tells the presser something.
func TestCardCancelEmptyRefusalFallsBackToRetry(t *testing.T) {
	e := newCardActionsEnv()
	e.svc.err = errors.New("  ")
	e.handle(e.press())
	e.wantOnly(t, wantRetry)
}

// Only the card's own actions are handled; every other id is ignored with no read, no write and no
// ephemeral.
func TestCardActionsIgnoresOtherActions(t *testing.T) {
	for _, id := range []string{ActionGateApprove, ActionChatRunCancel, "slack_q_answer", "slack_card_", ""} {
		t.Run(id, func(t *testing.T) {
			e := newCardActionsEnv()
			a := e.press()
			a.ActionID = id
			e.handle(a)

			e.wantNoWrite(t)
			if len(e.poster.ephemerals) != 0 || len(e.store.lookups()) != 0 || len(e.ver.owners()) != 0 {
				t.Fatalf("action %q was not ignored: ephemerals=%+v lookups=%v verified=%v", id, e.poster.ephemerals, e.store.lookups(), e.ver.owners())
			}
		})
	}
}

// A press with no authenticated Slack user is dropped silently.
func TestCardCancelWithoutSlackUserIsDropped(t *testing.T) {
	e := newCardActionsEnv()
	a := e.press()
	a.SlackUserID = " "
	e.handle(a)
	e.wantNoWrite(t)
	if len(e.poster.ephemerals) != 0 || len(e.store.lookups()) != 0 {
		t.Fatalf("a press with no actor must do nothing: ephemerals=%+v lookups=%v", e.poster.ephemerals, e.store.lookups())
	}
}

// The button value is untrusted: anything but the exact canonical value is refused before any read.
func TestCardCancelBadValues(t *testing.T) {
	id := uuid.New()
	s := id.String()
	canonical := `{"run_id":"` + s + `"}`
	backslash := string(rune(0x5c)) // built at runtime: a JSON unicode escape of the id's first digit
	pad := 201 - len(`{"run_id":"`+s+`","pad":""}`)
	cases := map[string]string{
		"empty":                     "",
		"not json":                  "run_id",
		"truncated":                 `{"run_id":`,
		"201 bytes":                 `{"run_id":"` + s + `","pad":"` + strings.Repeat("a", pad) + `"}`,
		"unknown field":             `{"run_id":"` + s + `","mode":"active"}`,
		"key case variant":          `{"RUN_ID":"` + s + `"}`,
		"mixed key case":            `{"Run_Id":"` + s + `"}`,
		"duplicate key":             `{"run_id":"` + uuid.New().String() + `","run_id":"` + s + `"}`,
		"duplicate equal key":       `{"run_id":"` + s + `","run_id":"` + s + `"}`,
		"trailing second value":     canonical + canonical,
		"trailing garbage":          canonical + "x",
		"trailing space":            canonical + " ",
		"leading space":             " " + canonical,
		"space after colon":         `{"run_id": "` + s + `"}`,
		"newline":                   canonical + "\n",
		"upper-case uuid":           `{"run_id":"` + strings.ToUpper(s) + `"}`,
		"uuid without dashes":       `{"run_id":"` + strings.ReplaceAll(s, "-", "") + `"}`,
		"urn uuid":                  `{"run_id":"urn:uuid:` + s + `"}`,
		"braced uuid":               `{"run_id":"{` + s + `}"}`,
		"escaped uuid":              `{"run_id":"` + backslash + `u0030` + s[1:] + `"}`,
		"number run id":             `{"run_id":5}`,
		"null run id":               `{"run_id":null}`,
		"empty run id":              `{"run_id":""}`,
		"empty object":              `{}`,
		"array":                     `[` + canonical + `]`,
		"bare string":               `"` + s + `"`,
		"null":                      `null`,
		"extend snapshot, not ours": `{"run_id":"` + s + `","mode":"active","ext":0,"dl":"x","secs":3600}`,
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCardActionsEnv()
			a := e.press()
			a.Value = value
			e.handle(a)

			e.wantOnly(t, wantBadValue)
			e.wantNoWrite(t)
			if got := len(e.store.lookups()); got != 0 {
				t.Fatalf("a bad value must be refused before any read, got %d actor lookups", got)
			}
			if got := len(e.ver.owners()); got != 0 {
				t.Fatalf("a bad value must be refused before any read, got %d DM verifications", got)
			}
		})
	}
	if len(cases["201 bytes"]) != 201 {
		t.Fatalf("the oversize case is %d bytes, want 201", len(cases["201 bytes"]))
	}
}

// The codec: the encoding is exactly {"run_id":"<uuid>"}, well under the 200-byte cap, and decodes
// back to the run id; decode and encode agree on one canonical form.
func TestCardCancelValueRoundTrip(t *testing.T) {
	id := uuid.MustParse("0b0c0d0e-1111-4222-8333-444455556666")
	v := encodeCardCancelValue(id)
	if want := `{"run_id":"0b0c0d0e-1111-4222-8333-444455556666"}`; v != want {
		t.Fatalf("encoded value = %q, want %q", v, want)
	}
	if len(v) > maxCardValueBytes {
		t.Fatalf("encoded value is %d bytes, over the %d cap", len(v), maxCardValueBytes)
	}
	got, ok := decodeCardCancelValue(v)
	if !ok || got != id {
		t.Fatalf("decode(%q) = %v, %v; want %v, true", v, got, ok, id)
	}
	for i := 0; i < 50; i++ {
		r := uuid.New()
		if got, ok := decodeCardCancelValue(encodeCardCancelValue(r)); !ok || got != r {
			t.Fatalf("round trip of %v = %v, %v", r, got, ok)
		}
	}
}

// ---- the transport: the shared flood window, once, before the lane ----

// A card press draws once on the user's shared window: 21 presses inside the window reach the
// handler 20 times, so CardActions does not count a press a second time; the 21st is dropped
// (ACKed, not run, no notice) without a busy reply.
func TestCardPressesDrawOnTheSharedFloodWindowOnce(t *testing.T) {
	e := newCardActionsEnv()
	notices := &ephRecorder{}
	i := &Interactive{Limiter: NewLimiter(), Notices: notices, Mux: InboundMux{e.h}}
	d := newDeps(t, i)
	ack := &fakeAcker{}

	for n := 1; n <= inboundMax+1; n++ {
		env := fmt.Sprintf("e%d", n)
		handleInteractive(context.Background(), ack, d, req(env), pressValueCB("Uauth", ActionCardCancel, encodeCardCancelValue(e.runID)))
		eventually(t, "press "+env+" handled", func() bool { return ack.count(env) == 1 && lanesIdle(d) })
		if want := min(n, inboundMax); len(e.svc.calls()) != want {
			t.Fatalf("after press %d the service was called %d times, want %d", n, len(e.svc.calls()), want)
		}
	}
	if got := len(e.poster.ephemerals); got != inboundMax {
		t.Fatalf("%d \"Cancel sent\" ephemerals, want exactly %d (none for the dropped press)", got, inboundMax)
	}
	if got := notices.snapshot(); len(got) != 0 {
		t.Fatalf("the dropped press must get no busy notice, got %+v", got)
	}
}

// The window is checked BEFORE lane admission: with the user's lane full, an over-window card
// press is dropped silently, while a press that does reach the full lane (the control) is told it
// is busy. The one notice worker is FIFO, so a notice for the card press would arrive before the
// control's.
func TestOverWindowCardPressIsDroppedBeforeTheLane(t *testing.T) {
	lim := NewLimiter()
	for n := 0; n < inboundMax; n++ {
		lim.Allow("Uauth")
	}
	e := newCardActionsEnv()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var blocked sync.Once
	blocker := funcInbound(func(_ context.Context, a BlockAction) {
		if a.ActionID == ActionGateApprove {
			blocked.Do(func() { started <- struct{}{} })
			<-release
		}
	})
	notices := &ephRecorder{}
	i := &Interactive{Limiter: lim, Notices: notices, Mux: InboundMux{blocker, e.h}}
	d := newDeps(t, i)
	releaseOnCleanup(t, release)
	ack := &fakeAcker{}

	// Fill the lane: one running gate press and laneDepth queued behind it. Gate buttons are not limited.
	handleInteractive(context.Background(), ack, d, req("g0"), pressCB("Uauth", ActionGateApprove))
	<-started
	for n := 1; n <= laneDepth; n++ {
		handleInteractive(context.Background(), ack, d, req(fmt.Sprintf("g%d", n)), pressCB("Uauth", ActionGateApprove))
	}
	if got := len(notices.snapshot()); got != 0 {
		t.Fatalf("no busy reply expected while the lane has room, got %d", got)
	}

	handleInteractive(context.Background(), ack, d, req("card"), pressValueCB("Uauth", ActionCardCancel, encodeCardCancelValue(e.runID)))
	if ack.count("card") != 1 {
		t.Fatal("a dropped card press must still be ACKed")
	}
	control := pressCB("Uauth", ActionGateApprove)
	control.Container.ChannelID = "DCTL"
	handleInteractive(context.Background(), ack, d, req("control"), control)
	eventually(t, "the control's busy notice", func() bool {
		for _, c := range notices.snapshot() {
			if c.channel == "DCTL" {
				return true
			}
		}
		return false
	})
	if got := notices.snapshot(); len(got) != 1 || got[0] != (ephemeralCall{channel: "DCTL", user: "Uauth", text: busyText}) {
		t.Fatalf("notices = %+v, want only the control's busy reply (the card press is dropped before the lane)", got)
	}

	close(release)
	eventually(t, "the lane drained", func() bool { return lanesIdle(d) })
	if got := len(e.svc.calls()); got != 0 {
		t.Fatalf("the over-window card press ran the handler %d times, want 0", got)
	}
}

// ---- the refresh: the service's post-COMMIT callback reaches the card writer first ----

// With the real card writer: the service's callback marks the card at decision priority before
// its own state fan-out, so the writer's first serve of the cancelled card is a decision-priority
// edit (not a terminal-priority one) and the edited card has no buttons.
func TestCardCancelRefreshIsServedAtDecisionPriority(t *testing.T) {
	cancelled := func(t *testing.T, commitFirst bool) (*writerCardEnv, int) {
		t.Helper()
		e := newWriterCardEnv(t, "running")
		e.steady("running")
		if len(e.fp.posted) != 1 {
			t.Fatalf("want exactly the card posted, got %d posts", len(e.fp.posted))
		}
		if btns := actionButtons(e.fp.posted[0]); len(btns) != 1 || btns[0].ActionID != ActionCardCancel || btns[0].Value != encodeCardCancelValue(e.id) {
			t.Fatalf("the posted card must carry only its Cancel run button for run %v, got %+v", e.id, btns)
		}
		before := len(e.fp.prios)

		svc := &fakeCardSubmitter{}
		svc.commit = func(f *CardFence) {
			if commitFirst {
				f.OnCommitted()
				e.publish("cancelled")
				return
			}
			// The control: the state fan-out reaches the writer, and the writer serves it, before
			// the callback.
			e.publish("cancelled")
			e.settle()
			f.OnCommitted()
		}
		h := NewCardActions(&fakeCardStore{user: e.cl.user}, svc, e.fp, nil)
		h.SetDeliveryVerifier(&fakeCardVerifier{channel: "D1", slackID: "U1", verdict: VerdictMatch})
		h.SetOnDecision(e.n.MarkDecision)

		h.HandleBlockAction(context.Background(), BlockAction{
			SlackUserID: "U1", ActionID: ActionCardCancel, Value: encodeCardCancelValue(e.id),
			ChannelID: "D1", MessageTS: e.row().RootTs,
		})
		if commitFirst {
			if got := e.marks()[e.id]; got != PriorityDecision {
				t.Fatalf("right after the commit the card's mark is %v, want PriorityDecision (%v)", got, PriorityDecision)
			}
		}
		e.settle()
		if got := len(svc.calls()); got != 1 {
			t.Fatalf("CancelRunFromCard called %d times, want 1", got)
		}
		return e, before
	}

	t.Run("callback before the fan-out", func(t *testing.T) {
		e, before := cancelled(t, true)
		if len(e.fp.prios) != before+1 {
			t.Fatalf("%d root edits after the cancel, want exactly 1", len(e.fp.prios)-before)
		}
		if got := e.fp.prios[before]; got != PriorityDecision {
			t.Fatalf("the first serve of the cancelled card was at priority %v, want PriorityDecision (%v)", got, PriorityDecision)
		}
		if btns := actionButtons(e.fp.edited[before]); len(btns) != 0 {
			t.Fatalf("the cancelled card must have no buttons, got %+v", btns)
		}
	})

	// The control shows the assertion above can fail: when the fan-out is served first, the first
	// serve is at terminal priority.
	t.Run("fan-out served before the callback (control)", func(t *testing.T) {
		e, before := cancelled(t, false)
		if len(e.fp.prios) <= before {
			t.Fatal("the control made no root edit")
		}
		if got := e.fp.prios[before]; got != PriorityTerminal {
			t.Fatalf("with the fan-out first the first serve was at priority %v, want PriorityTerminal (%v)", got, PriorityTerminal)
		}
	})
}

// ---- the render: the Cancel run button ----

// The Cancel button is on every non-terminal card (every run status, every kind but the two whose
// eval owns their lifecycle, eval_trial and eval_holdout),
// absent from every terminal one, and always the last block before the footer. These fixtures are
// far from any deadline, so the row holds that one button.
func TestCardCancelButtonVisibility(t *testing.T) {
	render := func(status, kind string) []slack.Block {
		rc, dto := cardRCUsage(cardRC()), cardDTO()
		rc.Status, rc.Kind = status, kind
		dto.Status = status
		return mustBlocks(withTestControls(projectCard(dto, rc, nil, cardRead), rc, cardTestCap))
	}
	for _, status := range apitypes.RunStatuses {
		blocks := render(status, runkind.Issue)
		btns := actionButtons(blocks)
		if apitypes.IsTerminalRunStatus(status) {
			if len(btns) != 0 {
				t.Errorf("status %s: a terminal card must have no action row, got %+v", status, btns)
			}
			continue
		}
		if len(btns) != 1 || btns[0].ActionID != ActionCardCancel || btns[0].Value != encodeCardCancelValue(cardRunID) {
			t.Errorf("status %s: want one Cancel run button for run %v, got %+v", status, cardRunID, btns)
		}
		n := len(blocks)
		if row, ok := blocks[n-2].(*slack.ActionBlock); !ok || row.BlockID != "card_actions" {
			t.Errorf("status %s: the action row must be the last block before the footer, got %T at %d", status, blocks[n-2], n-2)
		}
		if f, ok := blocks[n-1].(*slack.ContextBlock); !ok || f.BlockID != "card_footer" {
			t.Errorf("status %s: the footer must be last, got %T", status, blocks[n-1])
		}
	}
	for _, kind := range runkind.All() {
		want := kind != runkind.EvalTrial && kind != runkind.EvalHoldout
		if got := len(actionButtons(render("running", kind))) == 1; got != want {
			t.Errorf("kind %s: Cancel button shown = %v, want %v", kind, got, want)
		}
	}
}

// The button's wording and its confirm dialog are fixed text.
func TestCardCancelButtonShape(t *testing.T) {
	rc := cardRCUsage(cardRC())
	blocks := mustBlocks(withTestControls(projectCard(cardDTO(), rc, nil, cardRead), rc, cardTestCap))
	btns := actionButtons(blocks)
	if len(btns) != 1 {
		t.Fatalf("want one button, got %d", len(btns))
	}
	b := btns[0]
	if b.ActionID != "slack_card_cancel" || b.Text.Text != "Cancel run" || b.Text.Type != slack.PlainTextType || b.Style != slack.StyleDanger {
		t.Fatalf("button = %q %q type %q style %q", b.ActionID, b.Text.Text, b.Text.Type, b.Style)
	}
	c := b.Confirm
	if c == nil || c.Title.Text != "Cancel this run?" || c.Text.Text != "An open PR stays open. Work not yet pushed or captured may be lost." ||
		c.Confirm.Text != "Cancel run" || c.Deny.Text != "Keep running" || c.Style != slack.StyleDanger {
		t.Fatalf("confirm = %+v", c)
	}
	if run, ok := decodeCardCancelValue(b.Value); !ok || run != cardRunID {
		t.Fatalf("the button's value %q must decode to the run %v", b.Value, cardRunID)
	}
}
