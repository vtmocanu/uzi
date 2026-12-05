package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The cancel adapter serves two Slack cards through one entry. A nil fence is the chat cancel card
// (PRD #322): the owner-only SubmitInput(cancel) it always was, never the card transaction. A
// fence is the live run card's Cancel run button (PRD #4846): CancelFromCard under the press's
// anchor and presser, with the post-commit hook carried through.

type submitCall struct {
	userID, runID uuid.UUID
	kind, body    string
	sel           *workersvc.AgentSelection
}

type cardCall struct {
	userID, runID uuid.UUID
	reason        string
	anchor        workersvc.CardAnchor
}

// cancelFakes are the two service entries as fakes, with the result each returns.
type cancelFakes struct {
	submits []submitCall
	cards   []cardCall
	res     workersvc.SubmitInputResult
	err     error
}

func (f *cancelFakes) submit(_ context.Context, userID, runID uuid.UUID, kind, body string, sel *workersvc.AgentSelection) (workersvc.SubmitInputResult, error) {
	f.submits = append(f.submits, submitCall{userID, runID, kind, body, sel})
	return f.res, f.err
}

func (f *cancelFakes) fromCard(_ context.Context, userID, runID uuid.UUID, reason string, anchor workersvc.CardAnchor) (workersvc.SubmitInputResult, error) {
	f.cards = append(f.cards, cardCall{userID, runID, reason, anchor})
	return f.res, f.err
}

// A nil fence (the chat cancel card, reason "") is SubmitInput(cancel, "", nil) exactly, and the
// card transaction is never reached. stopping is true unless the cancel was applied server-side.
func TestCancelRunFromCardNilFenceIsTheOwnerOnlySubmitInput(t *testing.T) {
	for _, tc := range []struct {
		name         string
		serverSide   bool
		wantStopping bool
	}{
		{"live worker", false, true},
		{"server side", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &cancelFakes{res: workersvc.SubmitInputResult{ServerSide: tc.serverSide}}
			user, run := uuid.New(), uuid.New()

			stopping, err := cancelRunFromCard(context.Background(), user, run, "", nil, f.submit, f.fromCard)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if stopping != tc.wantStopping {
				t.Errorf("stopping = %v, want %v", stopping, tc.wantStopping)
			}
			if len(f.cards) != 0 {
				t.Fatalf("CancelFromCard was called %d times for the chat card, want 0", len(f.cards))
			}
			if len(f.submits) != 1 {
				t.Fatalf("SubmitInput called %d times, want 1", len(f.submits))
			}
			if got, want := f.submits[0], (submitCall{user, run, "cancel", "", nil}); got != want {
				t.Errorf("SubmitInput call = %+v, want %+v", got, want)
			}
		})
	}
}

// A fence is CancelFromCard with the fence mapped onto the service's anchor and the stop reason
// passed through; SubmitInput is never reached. The hook the service calls after COMMIT is the
// fence's own.
func TestCancelRunFromCardFenceRoutesThroughCancelFromCard(t *testing.T) {
	for _, tc := range []struct {
		name         string
		serverSide   bool
		wantStopping bool
	}{
		{"live worker", false, true},
		{"server side", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &cancelFakes{res: workersvc.SubmitInputResult{ServerSide: tc.serverSide}}
			user, run := uuid.New(), uuid.New()
			hooks := 0
			fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1700000000.000100", SlackUserID: "U1", OnCommitted: func() { hooks++ }}

			stopping, err := cancelRunFromCard(context.Background(), user, run, "cancelled from Slack", fence, f.submit, f.fromCard)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if stopping != tc.wantStopping {
				t.Errorf("stopping = %v, want %v", stopping, tc.wantStopping)
			}
			if len(f.submits) != 0 {
				t.Fatalf("SubmitInput was called %d times for a fenced press, want 0", len(f.submits))
			}
			if len(f.cards) != 1 {
				t.Fatalf("CancelFromCard called %d times, want 1", len(f.cards))
			}
			c := f.cards[0]
			if c.userID != user || c.runID != run || c.reason != "cancelled from Slack" {
				t.Errorf("CancelFromCard call = user %v run %v reason %q, want %v %v %q", c.userID, c.runID, c.reason, user, run, "cancelled from Slack")
			}
			if c.anchor.ChannelID != "D1" || c.anchor.RootTS != "1700000000.000100" || c.anchor.PresserSlackID != "U1" {
				t.Errorf("anchor = %+v, want channel D1, root 1700000000.000100, presser U1", c.anchor)
			}
			if c.anchor.OnCommitted == nil {
				t.Fatal("the post-commit hook was not carried into the anchor")
			}
			c.anchor.OnCommitted()
			if hooks != 1 {
				t.Errorf("the anchor's OnCommitted ran the fence's hook %d times, want 1", hooks)
			}
		})
	}
}

// A fence without a hook maps to an anchor without one.
func TestCancelRunFromCardFenceWithoutHook(t *testing.T) {
	f := &cancelFakes{}
	fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1.1", SlackUserID: "U1"}
	if _, err := cancelRunFromCard(context.Background(), uuid.New(), uuid.New(), "cancelled from Slack", fence, f.submit, f.fromCard); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(f.cards) != 1 || f.cards[0].anchor.OnCommitted != nil {
		t.Fatalf("want one CancelFromCard call with no hook, got %+v", f.cards)
	}
}

// A refusal reaches the caller as an error whose message is the user-safe line, from either entry,
// and never as the raw sentinel text; stopping is false.
func TestCancelRunFromCardRefusalsAreUserSafeMessages(t *testing.T) {
	fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1.1", SlackUserID: "U1"}
	for _, tc := range []struct {
		name  string
		fence *slacksvc.CardFence
		err   error
		want  string
	}{
		{"chat card, terminal", nil, workersvc.ErrRunTerminal, "That run has already finished."},
		{"chat card, eval-controlled run", nil, workersvc.ErrEvalInputNotAllowed, "This run is controlled by its eval. To stop it, cancel the eval in uzi."},
		{"run card, eval-controlled run", fence, fmt.Errorf("cancel: %w", workersvc.ErrEvalInputNotAllowed), "This run is controlled by its eval. To stop it, cancel the eval in uzi."},
		{"chat card, foreign run", nil, workersvc.ErrRunNotFound, "That run isn't yours, or it no longer exists."},
		{"run card, terminal", fence, workersvc.ErrRunTerminal, "That run has already finished."},
		{"run card, pending outcome", fence, fmt.Errorf("cancel: %w", workersvc.ErrOutcomePendingConfirmationRequired), "This run has a result waiting on its worker; resolve it in uzi"},
		{"run card, anchor moved", fence, workersvc.ErrCardAnchorMoved, "This card is no longer live. Use the newest run card in your uzi DM."},
		{"run card, delivery invalidated", fence, workersvc.ErrCardDeliveryInvalidated, "This card is no longer live. Use the newest run card in your uzi DM."},
		{"run card, worker changed", fence, workersvc.ErrCardRetry, "Couldn't cancel that run right now — try again, or cancel it in uzi."},
		{"run card, unexpected", fence, errors.New("pq: connection reset"), "Couldn't cancel that run right now — try again, or cancel it in uzi."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &cancelFakes{err: tc.err}
			stopping, err := cancelRunFromCard(context.Background(), uuid.New(), uuid.New(), "cancelled from Slack", tc.fence, f.submit, f.fromCard)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want the message %q", err, tc.want)
			}
			if stopping {
				t.Error("stopping must be false on a refusal")
			}
		})
	}
}
