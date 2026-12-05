package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The Slack cancel adapters surface cancelRunCardMessage to the presser, so each typed refusal
// must map to exactly its own user-safe line, a wrapped error included, and everything else (a
// retryable lock race, an uncertain commit, a store failure) to the one generic retry line.
func TestCancelRunCardMessage(t *testing.T) {
	const (
		notYours = "That run isn't yours, or it no longer exists."
		finished = "That run has already finished."
		pending  = "This run has a result waiting on its worker; resolve it in uzi"
		notLive  = "This card is no longer live. Use the newest run card in your uzi DM."
		generic  = "Couldn't cancel that run right now — try again, or cancel it in uzi."
	)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"run not found", workersvc.ErrRunNotFound, notYours},
		{"run terminal", workersvc.ErrRunTerminal, finished},
		{"pending outcome", workersvc.ErrOutcomePendingConfirmationRequired, pending},
		{"card anchor moved", workersvc.ErrCardAnchorMoved, notLive},
		{"card delivery invalidated", workersvc.ErrCardDeliveryInvalidated, notLive},
		{"worker changed under the lock", workersvc.ErrCardRetry, generic},
		{"eval-controlled run", workersvc.ErrEvalInputNotAllowed, "This run is controlled by its eval. To stop it, cancel the eval in uzi."},
		{"transaction not started", workersvc.ErrGateTxNotStarted, generic},
		{"commit uncertain", workersvc.ErrCommitUncertain, generic},
		{"unexpected", errors.New("pq: connection reset"), generic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cancelRunCardMessage(tc.err); got != tc.want {
				t.Errorf("cancelRunCardMessage(%v) = %q, want %q", tc.err, got, tc.want)
			}
			wrapped := fmt.Errorf("cancel from card: %w", fmt.Errorf("locked tx: %w", tc.err))
			if got := cancelRunCardMessage(wrapped); got != tc.want {
				t.Errorf("cancelRunCardMessage(wrapped %v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
