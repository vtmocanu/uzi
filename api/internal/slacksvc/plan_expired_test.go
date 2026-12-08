package slacksvc

import (
	"strings"
	"testing"
)

// Issue #5068: a verdict that lost the race to the plan-approval expiry is refused before COMMIT
// (ErrPlanExpired). Slack tells the person the plan expired and the decision was not applied, never
// shows the approved / revising / rejected end text, and releases the claim.
func TestGatekeeperPlanExpiredIsNeverSuccess(t *testing.T) {
	for _, actionID := range []string{ActionGateApprove, ActionGateApproveOwn, ActionGateApproveRepo} {
		t.Run(actionID, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.cl.submitErr = notWritten(ErrPlanExpired)

			e.press(actionID)

			if len(e.cl.submits) != 1 {
				t.Fatalf("the approval was not attempted: %+v", e.cl.submits)
			}
			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != planExpiredText {
				t.Fatalf("want the plan-expired notice, got %+v", e.fp.ephemerals)
			}
			for _, b := range e.fp.updateBlocks {
				for _, banned := range []string{gateApprovedText, gateRevisingText, gateRejectedText} {
					if strings.Contains(b.sectionText, banned) {
						t.Fatalf("the card was edited to a success text %q after a plan expiry", b.sectionText)
					}
				}
			}
			if a := e.cl.Anchor(); a.GateClaimID.Valid {
				t.Fatalf("the claim must be released after a refused verdict: %+v", a)
			}
		})
	}
}

// The revise modal (the only revise path since the thread-reply states were removed): an
// expired plan answers the submission with the plan-expired field error, never the "Revising"
// end text, and releases the claim.
func TestGateModalRevisePlanExpiredIsNeverSuccess(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	e.cl.submitErr = notWritten(ErrPlanExpired)
	resp := e.submit(CallbackRevise, e.open(t), reviseValues("one more change please", ""))

	wantFieldError(t, resp, "feedback", planExpiredText)
	if len(e.cl.submits) != 1 {
		t.Fatalf("the revise was not attempted: %+v", e.cl.submits)
	}
	for _, b := range e.fp.updateBlocks {
		if strings.Contains(b.sectionText, gateRevisingText) {
			t.Fatalf("the card was edited to %q after a plan expiry", b.sectionText)
		}
	}
	if a := e.cl.Anchor(); a.GateClaimID.Valid {
		t.Fatalf("the claim must be released after a refused verdict: %+v", a)
	}
}
