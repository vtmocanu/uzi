package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// PRD #4846 m3 (unit 3b): the adapter between the live run card's Extend button and
// workersvc.ExtendFromCard. Each refusal the service can return becomes a *slacksvc.CardPressError:
// the exact user-safe text and the card refresh the press asks for.

const extendRetryLine = "Couldn't extend that run right now — try again, or extend it in uzi."

func TestTranslateExtendErr(t *testing.T) {
	const (
		stale        = "This run's time budget changed since this card was drawn; the card is refreshed"
		modeChanged  = "This run paused at its time limit; the card now offers Extend and resume"
		disabled     = "Extending runs is turned off on this uzi instance."
		limit        = "This run has reached its total time limit, so it can't be extended."
		notExtension = "This run can't be extended. Open it in uzi for its options."
		freshResume  = "This run is moving to another worker; extend it in uzi once that finishes."
		notYours     = "That run isn't yours, or it no longer exists."
		finished     = "That run has already finished."
		notLive      = "This card is no longer live. Use the newest run card in your uzi DM."
	)
	none, forced, reconcile := slacksvc.CardRefreshNone, slacksvc.CardRefreshForced, slacksvc.CardRefreshReconcile
	for _, tc := range []struct {
		name    string
		err     error
		want    string
		refresh slacksvc.CardRefresh
	}{
		{"stale", workersvc.ErrExtendStale, stale, forced},
		{"mode changed", workersvc.ErrExtendModeChanged, modeChanged, forced},
		{"extending off", workersvc.ErrExtendDisabled, disabled, none},
		{"total limit reached", workersvc.ErrExtensionLimitReached, limit, none},
		{"a kind with no wall clock", workersvc.ErrExtendNotTimed, notExtension, none},
		{"an eval-controlled run", workersvc.ErrEvalInputNotAllowed, "This run is controlled by its eval. To stop it, cancel the eval in uzi.", none},
		{"a base-attestation hold", workersvc.ErrBaseAttestationHeld, notExtension, none},
		{"a fresh resume", workersvc.ErrExtendFreshResume, freshResume, none},
		{"run not found", workersvc.ErrRunNotFound, notYours, none},
		{"run terminal", workersvc.ErrRunTerminal, finished, none},
		{"card anchor moved", workersvc.ErrCardAnchorMoved, notLive, none},
		{"card delivery invalidated", workersvc.ErrCardDeliveryInvalidated, notLive, none},
		{"commit uncertain", workersvc.ErrCommitUncertain, extendRetryLine, reconcile},
		{"transaction not started", workersvc.ErrGateTxNotStarted, extendRetryLine, none},
		{"the run moved under the lock", workersvc.ErrCardRetry, extendRetryLine, none},
		{"a value that does not decode", workersvc.ErrCardValueInvalid, extendRetryLine, none},
		{"extension cap exceeded", workersvc.ErrExtensionCapExceeded, extendRetryLine, none},
		{"unexpected", errors.New("pq: connection reset"), extendRetryLine, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, err := range []error{tc.err, fmt.Errorf("extend from card: %w", fmt.Errorf("locked tx: %w", tc.err))} {
				got := translateExtendErr(err)
				if got == nil || got.Text != tc.want || got.Refresh != tc.refresh {
					t.Fatalf("translateExtendErr(%v) = %+v, want text %q refresh %v", err, got, tc.want, tc.refresh)
				}
				if got.Error() != tc.want {
					t.Errorf("Error() = %q, want the text %q", got.Error(), tc.want)
				}
			}
		})
	}
	if got := translateExtendErr(nil); got != nil {
		t.Fatalf("translateExtendErr(nil) = %+v, want nil", got)
	}
}

// A commit of unknown outcome wraps the commit error; whatever that error says, the press asks for one
// plain mark and never reads the underlying error as a refusal.
func TestTranslateExtendErrCommitUncertainWinsOverItsCause(t *testing.T) {
	for _, cause := range []error{workersvc.ErrExtendStale, workersvc.ErrExtendModeChanged, workersvc.ErrRunTerminal, errors.New("conn closed")} {
		err := fmt.Errorf("%w: %w", workersvc.ErrCommitUncertain, cause)
		if got := translateExtendErr(err); got.Text != extendRetryLine || got.Refresh != slacksvc.CardRefreshReconcile {
			t.Errorf("translateExtendErr(commit uncertain wrapping %v) = %+v, want the retry line and a plain mark", cause, got)
		}
	}
}

type extendCall struct {
	userID, runID uuid.UUID
	snap          workersvc.CardExtendSnapshot
	anchor        workersvc.CardAnchor
}

type extendFake struct {
	calls []extendCall
	err   error
}

func (f *extendFake) fromCard(_ context.Context, userID, runID uuid.UUID, snap workersvc.CardExtendSnapshot, anchor workersvc.CardAnchor) (workersvc.SubmitInputResult, error) {
	f.calls = append(f.calls, extendCall{userID, runID, snap, anchor})
	return workersvc.SubmitInputResult{}, f.err
}

// The fence is mapped onto the service's anchor (the presser's Slack id, the press's channel and
// message, and the post-commit hook), and the snapshot, the user and the run reach the service as they
// came.
func TestExtendRunFromCardMapsTheFenceToTheAnchor(t *testing.T) {
	f := &extendFake{}
	user, run := uuid.New(), uuid.New()
	wall := int32(7200)
	snap := workersvc.CardExtendSnapshot{Mode: workersvc.CardExtendModeActive, Ext: 600, StartedAt: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), WallSeconds: &wall, Secs: 3600}
	hooks := 0
	fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1700000000.000100", SlackUserID: "U1", OnCommitted: func() { hooks++ }}

	if err := extendRunFromCard(context.Background(), user, run, snap, fence, f.fromCard); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 1 {
		t.Fatalf("ExtendFromCard called %d times, want 1", len(f.calls))
	}
	c := f.calls[0]
	if c.userID != user || c.runID != run || c.snap.Mode != snap.Mode || c.snap.Ext != 600 || c.snap.Secs != 3600 || c.snap.WallSeconds == nil || *c.snap.WallSeconds != 7200 {
		t.Errorf("call = %+v, want user %v run %v and the snapshot %+v", c, user, run, snap)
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
}

// A fence without a hook maps to an anchor without one.
func TestExtendRunFromCardFenceWithoutHook(t *testing.T) {
	f := &extendFake{}
	fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1.1", SlackUserID: "U1"}
	if err := extendRunFromCard(context.Background(), uuid.New(), uuid.New(), workersvc.CardExtendSnapshot{}, fence, f.fromCard); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 1 || f.calls[0].anchor.OnCommitted != nil {
		t.Fatalf("want one ExtendFromCard call with no hook, got %+v", f.calls)
	}
}

// An extension is only ever written under a card's anchor: a nil fence never reaches the service.
func TestExtendRunFromCardNilFenceIsRefusedBeforeTheService(t *testing.T) {
	f := &extendFake{}
	err := extendRunFromCard(context.Background(), uuid.New(), uuid.New(), workersvc.CardExtendSnapshot{}, nil, f.fromCard)
	var pe *slacksvc.CardPressError
	if !errors.As(err, &pe) || pe.Text != extendRetryLine || pe.Refresh != slacksvc.CardRefreshNone {
		t.Fatalf("err = %v, want the retry line with no refresh", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("ExtendFromCard called %d times for a press with no fence, want 0", len(f.calls))
	}
}

// A refusal comes back as a *CardPressError (the type the handler acts on), never as the raw
// sentinel's text.
func TestExtendRunFromCardRefusalIsACardPressError(t *testing.T) {
	fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1.1", SlackUserID: "U1"}
	for _, tc := range []struct {
		err     error
		want    string
		refresh slacksvc.CardRefresh
	}{
		{workersvc.ErrExtendStale, "This run's time budget changed since this card was drawn; the card is refreshed", slacksvc.CardRefreshForced},
		{fmt.Errorf("extend: %w", workersvc.ErrCommitUncertain), extendRetryLine, slacksvc.CardRefreshReconcile},
		{errors.New("pq: connection reset"), extendRetryLine, slacksvc.CardRefreshNone},
	} {
		f := &extendFake{err: tc.err}
		err := extendRunFromCard(context.Background(), uuid.New(), uuid.New(), workersvc.CardExtendSnapshot{}, fence, f.fromCard)
		var pe *slacksvc.CardPressError
		if !errors.As(err, &pe) || pe.Text != tc.want || pe.Refresh != tc.refresh {
			t.Errorf("err = %v (%T), want a CardPressError with text %q and refresh %v", err, err, tc.want, tc.refresh)
		}
	}
}

// Only an unexpected error is logged at error level: every typed refusal and the retryable lock race
// are routine; an unknown commit outcome, a transaction that did not start and an unknown error are
// not.
func TestExtendRunFromCardLogsOnlyUnexpectedErrors(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	fence := &slacksvc.CardFence{ChannelID: "D1", RootTS: "1.1", SlackUserID: "U1"}
	run := func(err error) string {
		buf.Reset()
		f := &extendFake{err: err}
		_ = extendRunFromCard(context.Background(), uuid.New(), uuid.New(), workersvc.CardExtendSnapshot{}, fence, f.fromCard)
		return buf.String()
	}
	for _, err := range []error{
		workersvc.ErrExtendStale, workersvc.ErrExtendModeChanged, workersvc.ErrExtendDisabled, workersvc.ErrExtensionLimitReached,
		workersvc.ErrExtendNotTimed, workersvc.ErrBaseAttestationHeld, workersvc.ErrEvalInputNotAllowed, workersvc.ErrExtendFreshResume,
		workersvc.ErrRunNotFound, workersvc.ErrRunTerminal, workersvc.ErrCardAnchorMoved, workersvc.ErrCardDeliveryInvalidated, workersvc.ErrCardRetry,
		fmt.Errorf("extend: %w", workersvc.ErrExtendStale),
	} {
		if got := run(err); got != "" {
			t.Errorf("the expected refusal %v was logged: %q", err, got)
		}
	}
	for _, err := range []error{
		workersvc.ErrCommitUncertain, fmt.Errorf("%w: %w", workersvc.ErrCommitUncertain, workersvc.ErrExtendStale),
		workersvc.ErrGateTxNotStarted, errors.New("pq: connection reset"),
	} {
		if got := run(err); got == "" {
			t.Errorf("the unexpected error %v was not logged", err)
		}
	}
	if got := run(nil); got != "" {
		t.Errorf("a success was logged: %q", got)
	}
}
