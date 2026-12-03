package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// The Slack adapter translates the plan-gate sentinels so slacksvc can branch on them without a
// workersvc import (PRD #1795 M5 adds the revision mismatch, a pointer error type matched with
// errors.As, wrapped or not).
func TestTranslateGateSubmitErr(t *testing.T) {
	other := errors.New("boom")
	mismatch := &workersvc.GateRevisionMismatchError{Expected: 2, Current: 3}
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"nil", nil, nil},
		{"revision mismatch", mismatch, slacksvc.ErrGateRevisionMismatch},
		{"wrapped revision mismatch", fmt.Errorf("submit: %w", mismatch), slacksvc.ErrGateRevisionMismatch},
		{"revision pending", workersvc.ErrPlanRevisionPending, slacksvc.ErrPlanRevisionPending},
		{"wrapped revision pending", fmt.Errorf("submit: %w", workersvc.ErrPlanRevisionPending), slacksvc.ErrPlanRevisionPending},
		{"revise cap", workersvc.ErrReviseCapReached, slacksvc.ErrReviseCapReached},
		{"approval milestones moved", workersvc.ErrApprovalMilestonesMoved, slacksvc.ErrGateRevisionMismatch},
		{"invalid selection", workersvc.ErrInvalidSelection, slacksvc.ErrSelectionRejected},
		{"follow-up finalizing", workersvc.ErrFollowUpFinalizing, slacksvc.ErrFollowUpFinalizing},
		{"eval-controlled run", fmt.Errorf("submit: %w", workersvc.ErrEvalInputNotAllowed), slacksvc.ErrEvalInputNotAllowed},
		{"other passes through", other, other},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateGateSubmitErr(tc.in); !errors.Is(got, tc.want) || (tc.want == nil && got != nil) {
				t.Fatalf("translateGateSubmitErr(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// A refused linked filing arrives as ErrForgeIssueWrite wrapping the issuesource refusal; Slack
// must get the non-retryable sentinel, not the "press Create again" one.
func TestTranslateConfirmProposalErr(t *testing.T) {
	linked := fmt.Errorf("%w: %w", workersvc.ErrForgeIssueWrite, issuesource.ErrIssueWriteNotOffered)
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"linked repo refusal", linked, slacksvc.ErrChatProposalLinkedRepo},
		{"plain forge write failure", workersvc.ErrForgeIssueWrite, slacksvc.ErrChatProposalForge},
		{"not pending", workersvc.ErrProposalNotPending, slacksvc.ErrChatProposalHandled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateConfirmProposalErr(tc.in); !errors.Is(got, tc.want) {
				t.Fatalf("translateConfirmProposalErr(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// Issue #4953: a steer card on an eval-controlled run points the user to the eval, which owns
// the run's lifecycle, instead of the generic "try again" copy.
func TestSteerRunCardMessageEvalControlledRun(t *testing.T) {
	got := steerRunCardMessage(fmt.Errorf("submit: %w", workersvc.ErrEvalInputNotAllowed))
	if got != "This run is controlled by its eval. To stop it, cancel the eval in uzi." {
		t.Fatalf("steer card copy = %q", got)
	}
}

// Issue #4479: a steer card the finalizing run refuses tells the user so, instead of the generic
// "try again" copy (retrying cannot succeed while the finalize admission is live).
func TestSteerRunCardMessageFollowUpFinalizing(t *testing.T) {
	got := steerRunCardMessage(fmt.Errorf("submit: %w", workersvc.ErrFollowUpFinalizing))
	if got != "That run is finishing; your follow-up was not delivered." {
		t.Fatalf("steer card copy = %q", got)
	}
}
