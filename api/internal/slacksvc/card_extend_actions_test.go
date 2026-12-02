package slacksvc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #4846 m3 (unit 3b): the live run card's Extend button. These tests drive CardActions through
// its public seam (HandleBlockAction) against the same fakes as the Cancel tests; the fake run
// service returns the *CardPressError the adapter in main builds, and every assertion is on exact
// text or an exact count.

const (
	wantExtendStale       = "This run's time budget changed since this card was drawn; the card is refreshed"
	wantExtendModeChanged = "This run paused at its time limit; the card now offers Extend and resume"
	wantExtendDisabled    = "Extending runs is turned off on this uzi instance."
	wantExtendLimit       = "This run has reached its total time limit, so it can't be extended."
	wantExtendNotTimed    = "This run can't be extended. Open it in uzi for its options."
	wantExtendFreshResume = "This run is moving to another worker; extend it in uzi once that finishes."
	wantExtendRetry       = "Couldn't extend that run right now — try again, or extend it in uzi."
)

// extendSnapshot is the active snapshot the fixture card was drawn with.
func extendSnapshot() workersvc.CardExtendSnapshot {
	wall := int32(7200)
	return workersvc.CardExtendSnapshot{
		Mode: workersvc.CardExtendModeActive, Ext: 600, StartedAt: time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC),
		WallSeconds: &wall, PausedSeconds: 30, FinalizeSeconds: 120, Secs: 3600,
	}
}

// extendValue is the Extend button's value for the run, as the card draws it.
func extendValue(t *testing.T, runID uuid.UUID, snap workersvc.CardExtendSnapshot) string {
	t.Helper()
	v, ok := workersvc.EncodeCardExtendValue(runID, snap)
	if !ok {
		t.Fatalf("the fixture snapshot %+v does not encode", snap)
	}
	return v
}

// extendPress is an Extend press on the card (D1, message card1) by Uauth.
func (e *cardActionsEnv) extendPress(t *testing.T) BlockAction {
	t.Helper()
	return BlockAction{
		SlackUserID: "Uauth", ActionID: ActionCardExtend, Value: extendValue(t, e.runID, extendSnapshot()),
		ChannelID: "D1", MessageTS: "card1",
	}
}

// A successful extend: the service is called once, as the verified owner, under the press's own card
// fence, with the run and the snapshot the value names; nothing is said and the card is marked once,
// by the service's post-COMMIT callback alone.
func TestCardExtendSuccessMarksOnceThroughTheCallback(t *testing.T) {
	e := newCardActionsEnv()
	e.handle(e.extendPress(t))

	calls := e.svc.extendCalls()
	if len(calls) != 1 {
		t.Fatalf("ExtendRunFromCard called %d times, want 1", len(calls))
	}
	c := calls[0]
	if c.userID != e.user.ID || c.runID != e.runID {
		t.Fatalf("call = user %v run %v, want %v %v", c.userID, c.runID, e.user.ID, e.runID)
	}
	want := extendSnapshot()
	if c.snap.Mode != want.Mode || c.snap.Ext != want.Ext || !c.snap.StartedAt.Equal(want.StartedAt) || c.snap.Secs != want.Secs ||
		c.snap.WallSeconds == nil || *c.snap.WallSeconds != *want.WallSeconds || c.snap.PausedSeconds != want.PausedSeconds || c.snap.FinalizeSeconds != want.FinalizeSeconds {
		t.Fatalf("snapshot = %+v, want %+v", c.snap, want)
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
	if len(e.poster.ephemerals) != 0 {
		t.Fatalf("a successful extend must say nothing, got %+v", e.poster.ephemerals)
	}
	if got := e.decisions(); len(got) != 1 || got[0] != e.runID {
		t.Fatalf("decision marks = %v, want exactly one for run %v", got, e.runID)
	}
	if got := e.refusalRequests(); len(got) != 0 {
		t.Fatalf("refusal refresh requests = %+v after a success, want none", got)
	}
	if got := len(e.svc.calls()); got != 0 {
		t.Fatalf("the cancel entry was called %d times for an extend", got)
	}
}

// CardActions never marks the card itself for a success: a service that succeeds without calling the
// callback leaves no mark.
func TestCardExtendMarksOnlyThroughTheServicesCallback(t *testing.T) {
	e := newCardActionsEnv()
	e.svc.extendCommit = func(*CardFence) {}
	e.handle(e.extendPress(t))
	if got := len(e.decisions()); got != 0 {
		t.Fatalf("decision marks = %d, want 0 when the service never reports a commit", got)
	}
	if got := len(e.refusalRequests()); got != 0 {
		t.Fatalf("refusal refresh requests = %d, want 0", got)
	}
}

// The service's write runs on a context that is not cancelled, and so does the presser's answer.
func TestCardExtendWritesOnAContextThatIsNotCancelled(t *testing.T) {
	e := newCardActionsEnv()
	e.svc.extendErr = &CardPressError{Text: wantExtendDisabled}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.h.HandleBlockAction(ctx, e.extendPress(t))

	calls := e.svc.extendCalls()
	if len(calls) != 1 || calls[0].ctxErr != nil {
		t.Fatalf("service calls = %+v, want one on a live context", calls)
	}
	e.wantOnly(t, wantExtendDisabled)
}

// A press refused as stale or as a mode change asks for exactly one forced redraw, as the presser the
// service just proved owns the run, and never marks the card at decision priority.
func TestCardExtendStaleAndModeChangedRequestOneRefusalRefresh(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"stale", wantExtendStale},
		{"mode changed", wantExtendModeChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCardActionsEnv()
			e.svc.extendErr = &CardPressError{Text: tc.text, Refresh: CardRefreshForced}
			e.handle(e.extendPress(t))

			e.wantOnly(t, tc.text)
			if got := len(e.svc.extendCalls()); got != 1 {
				t.Fatalf("ExtendRunFromCard called %d times, want 1", got)
			}
			if got := e.refusalRequests(); len(got) != 1 || got[0] != (refusalCall{runID: e.runID, ownerID: e.user.ID}) {
				t.Fatalf("refusal refresh requests = %+v, want exactly one for run %v as owner %v", got, e.runID, e.user.ID)
			}
			if got := e.decisions(); len(got) != 0 {
				t.Fatalf("decision marks = %v after a refusal, want none", got)
			}
		})
	}
}

// Every other refusal asks for no refresh at all, and says what the service says.
func TestCardExtendOtherRefusalsRequestNothing(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"extending is off", wantExtendDisabled},
		{"total limit reached", wantExtendLimit},
		{"a job, an eval trial, an attestation hold or an untimed kind", wantExtendNotTimed},
		{"a fresh resume", wantExtendFreshResume},
		{"not yours", wantNotYours},
		{"terminal", "That run has already finished."},
		{"the card is not live", wantNotLive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCardActionsEnv()
			e.svc.extendErr = &CardPressError{Text: tc.text, Refresh: CardRefreshNone}
			e.handle(e.extendPress(t))

			e.wantOnly(t, tc.text)
			if got := len(e.svc.extendCalls()); got != 1 {
				t.Fatalf("ExtendRunFromCard called %d times, want 1", got)
			}
			if got := len(e.decisions()); got != 0 {
				t.Fatalf("%d decision marks after a refusal, want 0", got)
			}
			if got := e.refusalRequests(); len(got) != 0 {
				t.Fatalf("refusal refresh requests = %+v after a refusal that asks for none", got)
			}
		})
	}
}

// A commit whose outcome is unknown marks the card exactly once at plain decision priority, so the next
// render shows whichever way it went, asks for no forced redraw, and tells the presser to retry.
func TestCardExtendCommitUncertainMarksOnceAndRequestsNoRefusal(t *testing.T) {
	e := newCardActionsEnv()
	e.svc.extendErr = &CardPressError{Text: wantExtendRetry, Refresh: CardRefreshReconcile}
	e.handle(e.extendPress(t))

	e.wantOnly(t, wantExtendRetry)
	if got := e.decisions(); len(got) != 1 || got[0] != e.runID {
		t.Fatalf("decision marks = %v, want exactly one for run %v", got, e.runID)
	}
	if got := e.refusalRequests(); len(got) != 0 {
		t.Fatalf("refusal refresh requests = %+v after an uncertain commit, want none", got)
	}
}

// An error that is not a *CardPressError (the adapter always returns one) is never shown raw: the
// presser is told to retry, and nothing is refreshed. A *CardPressError with no text is unrecognised
// too: its refresh request (forced here) is not applied either.
func TestCardExtendUnrecognisedErrorsTakeTheRetryText(t *testing.T) {
	for name, err := range map[string]error{
		"plain":      errors.New("pq: connection reset by peer"),
		"empty":      errors.New("  "),
		"wrapped":    errors.New("extend: " + wantExtendStale),
		"empty text": &CardPressError{Text: "  ", Refresh: CardRefreshForced},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCardActionsEnv()
			e.svc.extendErr = err
			e.handle(e.extendPress(t))

			e.wantOnly(t, wantExtendRetry)
			if got := len(e.decisions()); got != 0 {
				t.Fatalf("%d decision marks, want 0", got)
			}
			if got := e.refusalRequests(); len(got) != 0 {
				t.Fatalf("refusal refresh requests = %+v, want none", got)
			}
		})
	}
}

// The handler works with no listeners wired.
func TestCardExtendWithoutListeners(t *testing.T) {
	e := newCardActionsEnv()
	e.h.SetOnDecision(nil)
	e.h.SetOnRefusalRefresh(nil)
	e.svc.extendErr = &CardPressError{Text: wantExtendStale, Refresh: CardRefreshForced}
	e.handle(e.extendPress(t))
	e.wantOnly(t, wantExtendStale)

	e = newCardActionsEnv()
	e.h.SetOnDecision(nil)
	e.svc.extendErr = &CardPressError{Text: wantExtendRetry, Refresh: CardRefreshReconcile}
	e.handle(e.extendPress(t))
	e.wantOnly(t, wantExtendRetry)

	e = newCardActionsEnv()
	e.h.SetOnDecision(nil)
	e.handle(e.extendPress(t))
	if got := len(e.svc.extendCalls()); got != 1 || len(e.poster.ephemerals) != 0 {
		t.Fatalf("an extend with no decision listener: %d calls, ephemerals %+v", got, e.poster.ephemerals)
	}
}

// The button value is untrusted: anything but the exact canonical value is refused before any read,
// and nothing is written, marked or requested.
func TestCardExtendBadValues(t *testing.T) {
	e0 := newCardActionsEnv()
	valid := extendValue(t, e0.runID, extendSnapshot())
	body := valid[:len(valid)-1] // the value without its closing brace
	pad := 201 - len(body+`,"pad":""}`)
	cases := map[string]string{
		"empty":                   "",
		"not json":                "extend",
		"truncated":               valid[:len(valid)/2],
		"201 bytes":               body + `,"pad":"` + strings.Repeat("a", pad) + `"}`,
		"unknown field":           body + `,"x":1}`,
		"key case variant":        strings.Replace(valid, `"mode"`, `"Mode"`, 1),
		"upper-case run id key":   strings.Replace(valid, `"run_id"`, `"RUN_ID"`, 1),
		"duplicate key":           strings.Replace(valid, `"secs":3600}`, `"secs":3600,"secs":3600}`, 1),
		"reordered keys":          `{"mode":"active",` + strings.TrimPrefix(valid, "{"),
		"trailing data":           valid + "x",
		"a second object":         valid + valid,
		"trailing space":          valid + " ",
		"leading space":           " " + valid,
		"whitespace inside":       strings.Replace(valid, `"ext":600`, `"ext": 600`, 1),
		"step below the floor":    strings.Replace(valid, `"secs":3600`, `"secs":59`, 1),
		"step above an hour":      strings.Replace(valid, `"secs":3600`, `"secs":3601`, 1),
		"a cancel value":          `{"run_id":"` + e0.runID.String() + `"}`,
		"upper-case run id value": strings.Replace(valid, e0.runID.String(), strings.ToUpper(e0.runID.String()), 1),
		"null":                    "null",
		"array":                   "[" + valid + "]",
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCardActionsEnv()
			a := e.extendPress(t)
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
	// The refusal never echoes the value.
	e := newCardActionsEnv()
	a := e.extendPress(t)
	a.Value = body + `,"x":1}`
	e.handle(a)
	for _, c := range e.poster.ephemerals {
		if strings.Contains(c.text, "run_id") || strings.Contains(c.text, e.runID.String()) {
			t.Fatalf("the refusal echoes the value: %q", c.text)
		}
	}
}

// A press with no authenticated Slack user is dropped silently.
func TestCardExtendWithoutSlackUserIsDropped(t *testing.T) {
	e := newCardActionsEnv()
	a := e.extendPress(t)
	a.SlackUserID = " "
	e.handle(a)
	e.wantNoWrite(t)
	if len(e.poster.ephemerals) != 0 || len(e.store.lookups()) != 0 {
		t.Fatalf("a press with no actor must do nothing: ephemerals=%+v lookups=%v", e.poster.ephemerals, e.store.lookups())
	}
}

// The actor and the DM are resolved exactly as for Cancel, and a refusal before the service writes
// nothing, marks nothing and requests nothing.
func TestCardExtendActorAndDMFence(t *testing.T) {
	t.Run("no actor row", func(t *testing.T) {
		e := newCardActionsEnv()
		e.store.err = pgx.ErrNoRows
		e.handle(e.extendPress(t))
		e.wantOnly(t, wantNotYours)
		e.wantNoWrite(t)
		if got := len(e.ver.owners()); got != 0 {
			t.Fatalf("VerifiedDM called %d times for an unknown actor, want 0", got)
		}
	})
	t.Run("a store failure says it is an extend", func(t *testing.T) {
		e := newCardActionsEnv()
		e.store.err = errors.New("db down")
		e.handle(e.extendPress(t))
		e.wantOnly(t, wantExtendRetry)
		e.wantNoWrite(t)
	})
	for _, tc := range []struct {
		name     string
		verifier *fakeCardVerifier // nil leaves the handler without one
		want     string
	}{
		{"mismatch", &fakeCardVerifier{channel: "D2", slackID: "Uauth", verdict: VerdictMismatch}, wantNotLive},
		{"undeliverable", &fakeCardVerifier{verdict: VerdictUndeliverable}, wantNotLive},
		{"unknown", &fakeCardVerifier{verdict: VerdictUnknown}, wantUnverified},
		{"match on another channel", &fakeCardVerifier{channel: "D2", slackID: "Uauth", verdict: VerdictMatch}, wantNotLive},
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
			e.handle(e.extendPress(t))
			e.wantOnly(t, tc.want)
			e.wantNoWrite(t)
		})
	}
}

// ---- the refresh: the service's post-COMMIT callback reaches the card writer first ----

// With the real card writer and a wall-park extend: the service's callback marks the card at
// decision priority before the state fan-out (the resume's queued publication) reaches it, so the
// writer's first serve of the resumed card is a decision-priority edit, and the edited card no
// longer offers Extend.
func TestCardExtendRefreshIsServedAtDecisionPriority(t *testing.T) {
	extended := func(t *testing.T, commitFirst bool) (*writerCardEnv, int) {
		t.Helper()
		e := newWriterCardEnv(t, "paused")
		e.enableExtend(cardTestCap)
		e.parkAtWall(0, e.clk.now().Add(-time.Minute))
		e.steady("paused")
		if b := e.buttons()[ActionCardExtend]; b == nil || b.Text.Text != "Extend 1 h and resume" {
			t.Fatalf("the parked card must offer Extend 1 h and resume, got %+v", e.buttons())
		}
		snap := decodeExtend(t, e.id, e.buttons()[ActionCardExtend].Value)
		if snap.Secs != 3600 {
			t.Fatalf("the parked card's step = %ds, want 3600", snap.Secs)
		}
		before := len(e.fp.prios)

		// The service's write: an hour more, the run leaves the park and is queued again.
		resume := func() {
			e.rc().HoldReason = pgtype.Text{}
			e.rc().BudgetExtensionSeconds += 3600
			e.rc().StatusSince = ts(e.clk.now())
			e.publish("queued")
		}
		svc := &fakeCardSubmitter{}
		svc.extendCommit = func(f *CardFence) {
			if commitFirst {
				f.OnCommitted()
				resume()
				return
			}
			resume()
			e.settle()
			f.OnCommitted()
		}
		h := NewCardActions(&fakeCardStore{user: e.cl.user}, svc, e.fp, nil)
		h.SetDeliveryVerifier(&fakeCardVerifier{channel: "D1", slackID: "U1", verdict: VerdictMatch})
		h.SetOnDecision(e.n.MarkDecision)

		h.HandleBlockAction(context.Background(), BlockAction{
			SlackUserID: "U1", ActionID: ActionCardExtend, Value: e.buttons()[ActionCardExtend].Value,
			ChannelID: "D1", MessageTS: e.row().RootTs,
		})
		if commitFirst {
			if got := e.marks()[e.id]; got != PriorityDecision {
				t.Fatalf("right after the commit the card's mark is %v, want PriorityDecision (%v)", got, PriorityDecision)
			}
		}
		e.settle()
		if got := len(svc.extendCalls()); got != 1 {
			t.Fatalf("ExtendRunFromCard called %d times, want 1", got)
		}
		return e, before
	}

	t.Run("callback before the fan-out", func(t *testing.T) {
		e, before := extended(t, true)
		if len(e.fp.prios) != before+1 {
			t.Fatalf("%d root edits after the extend, want exactly 1", len(e.fp.prios)-before)
		}
		if got := e.fp.prios[before]; got != PriorityDecision {
			t.Fatalf("the first serve of the resumed card was at priority %v, want PriorityDecision (%v)", got, PriorityDecision)
		}
		for _, b := range actionButtons(e.fp.edited[before]) {
			if b.ActionID == ActionCardExtend {
				t.Fatalf("the resumed card still offers Extend: %+v", b)
			}
		}
	})

	// The control shows the assertion above can fail: when the fan-out is served first, the first
	// serve is at status priority.
	t.Run("fan-out served before the callback (control)", func(t *testing.T) {
		e, before := extended(t, false)
		if len(e.fp.prios) <= before {
			t.Fatal("the control made no root edit")
		}
		if got := e.fp.prios[before]; got != PriorityStatus {
			t.Fatalf("with the fan-out first the first serve was at priority %v, want PriorityStatus (%v)", got, PriorityStatus)
		}
	})
}

// A stale Extend press through the real path: CardActions wired to the real writer's
// RequestRefusalRefresh, a service that refuses with the translated stale refusal (the *CardPressError
// the adapter in main builds) and a root whose stored fingerprint already equals the render. After the
// telemetry floor exactly one forced pass edits the root (one chat.update, one recorded render), the
// presser was told what the service said, nothing was marked at decision priority, and no further
// pass follows as the clock advances.
func TestCardExtendStalePressRefreshesTheRootOnceThroughTheRealWriter(t *testing.T) {
	r := newRefreshEnv(t, "A")
	r.enableExtend(cardTestCap)
	r.startRun(10*time.Minute, 0)
	r.steady()
	btn := r.buttons()[ActionCardExtend]
	if btn == nil {
		t.Fatalf("setup: the card must offer Extend, got %+v", r.buttons())
	}
	if got := r.row().CardFingerprint.String; got != r.currentRender() {
		t.Fatalf("setup: the stored fingerprint %q must equal the render %q", got, r.currentRender())
	}

	svc := &fakeCardSubmitter{extendErr: &CardPressError{Text: wantExtendStale, Refresh: CardRefreshForced}}
	h := NewCardActions(&fakeCardStore{user: r.cl.user}, svc, r.fp, nil)
	h.SetDeliveryVerifier(&fakeCardVerifier{channel: "D1", slackID: "U1", verdict: VerdictMatch})
	h.SetOnDecision(r.n.MarkDecision)
	h.SetOnRefusalRefresh(r.n.RequestRefusalRefresh)
	base := r.counts()

	h.HandleBlockAction(context.Background(), BlockAction{
		SlackUserID: "U1", ActionID: ActionCardExtend, Value: btn.Value, ChannelID: "D1", MessageTS: r.root(),
	})

	if got := len(svc.extendCalls()); got != 1 {
		t.Fatalf("ExtendRunFromCard called %d times, want 1", got)
	}
	if got := r.fp.ephemerals; len(got) != 1 || got[0].text != wantExtendStale {
		t.Fatalf("ephemerals = %+v, want exactly the service's stale text", got)
	}
	if !r.refusalPending(r.id) {
		t.Fatal("the stale refusal must leave a pending refusal request on the real writer")
	}
	if got := r.marks(); len(got) != 0 {
		t.Fatalf("a refusal marks nothing at decision priority, got %v", got)
	}

	// The request is paced to the telemetry floor after the run's last write: nothing before it.
	r.serve(0)
	r.clk.advance(cardTelemetryFloor - time.Second)
	r.serve(0)
	r.wantSince(base, counts{})
	r.clk.advance(time.Second)
	r.serve(1)
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	if r.refusalPending(r.id) {
		t.Fatal("the forced pass must consume the request")
	}

	// Nothing further: no second forced pass, no check, no read, however long the clock runs.
	for range 20 {
		r.clk.advance(30 * time.Second)
		r.serve(0)
	}
	r.wantSince(base, counts{edits: 1, renders: 1, reads: 1})
	if got := len(svc.extendCalls()); got != 1 {
		t.Fatalf("ExtendRunFromCard called %d times in all, want 1", got)
	}
}
