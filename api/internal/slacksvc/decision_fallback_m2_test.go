package slacksvc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// PRD #4845 x #4847 M2: a landed verdict whose card edit did not reach Slack is told another way.
// The verdict itself is recorded either way.

// A press: the presser gets the card's end text as an ephemeral on the interaction's channel, and
// the card writer is told once.
func TestGatekeeperPressTellsThePresserWhenTheCardEditIsDenied(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.fp.updateErr = fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
	decided := 0
	e.g.SetOnDecision(func(uuid.UUID) { decided++ })
	e.press(ActionGateApprove)

	if len(e.cl.submits) != 1 || decided != 1 {
		t.Fatalf("the verdict must land and be announced once: submits %d decided %d", len(e.cl.submits), decided)
	}
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].channel != "D1" || e.fp.ephemerals[0].user != "Uauth" ||
		!strings.Contains(e.fp.ephemerals[0].text, "Plan approved") {
		t.Fatalf("the presser must get the end text on the interaction channel: %+v", e.fp.ephemerals)
	}
}

// A delivered edit sends no ephemeral.
func TestGatekeeperPressSendsNoNoticeWhenTheCardEditIsDelivered(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.press(ActionGateApprove)
	if len(e.fp.updateBlocks) != 1 || len(e.fp.ephemerals) != 0 {
		t.Fatalf("edits %+v ephemerals %+v, want the edit and no notice", e.fp.updateBlocks, e.fp.ephemerals)
	}
}

// A legacy thread reply: the author gets the end text as an ephemeral, and the ack still lands.
func TestReplierLegacyReplyTellsTheAuthorWhenTheCardEditIsDenied(t *testing.T) {
	e := newReplierEnv(t, pendingAnchor(gateStateRejectPending))
	e.fp.updateErr = fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
	e.say("wrong approach")

	if len(e.cl.submits) != 1 || len(e.fp.reactions) != 1 {
		t.Fatalf("the verdict lands and is acked: submits %d reactions %+v", len(e.cl.submits), e.fp.reactions)
	}
	if len(e.fp.ephemerals) != 1 || !strings.Contains(e.fp.ephemerals[0].text, "Plan rejected") {
		t.Fatalf("the author must get the end text: %+v", e.fp.ephemerals)
	}
}

// A landed modal verdict whose edit missed sends its notice only after the ACK, once, through the
// async worker's offer, and re-verifies the person (postVerifiedNotice) when it runs.
func TestGateModalLandedVerdictNoticeWaitsForTheACK(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	e.sub.currentGateRevision = 2
	e.fp.updateErr = fmt.Errorf("edit: %w", ErrSlackBudgetDenied)
	e.fp.dmChannel = "D1"
	decided := 0
	e.m.SetOnDecision(func(uuid.UUID) { decided++ })
	v := ViewSubmission{SlackUserID: "Uauth", CallbackID: CallbackRevise, PrivateMetadata: e.open(t), Values: reviseValues("use a pool", ""), ViewID: "V1"}
	if resp := e.m.HandleViewSubmission(context.Background(), v); !resp.isEmpty() {
		t.Fatalf("a landed verdict closes the modal: %+v", resp)
	}
	if decided != 1 || len(e.cl.submits) != 1 {
		t.Fatalf("decided %d submits %d", decided, len(e.cl.submits))
	}
	if len(e.fp.ephemerals) != 0 {
		t.Fatalf("no notice may be posted before the ACK: %+v", e.fp.ephemerals)
	}
	var jobs []func(context.Context)
	e.m.AfterResponse(context.Background(), v, func(job func(context.Context)) bool { jobs = append(jobs, job); return true })
	e.m.AfterResponse(context.Background(), v, func(job func(context.Context)) bool { jobs = append(jobs, job); return true })
	if len(jobs) != 1 {
		t.Fatalf("exactly one notice job after the ACK, got %d", len(jobs))
	}
	e.gs.user = store.User{ID: e.user.ID}
	jobs[0](context.Background())
	if len(e.fp.ephemerals) != 1 || !strings.Contains(e.fp.ephemerals[0].text, "Revising the plan") {
		t.Fatalf("the job must post the end text after re-verifying the person: %+v", e.fp.ephemerals)
	}
}
