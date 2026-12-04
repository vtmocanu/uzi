package slacksvc

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Regression tests for the gate and answer fixes of PRD #4847 that had no test of their own.

// hookedSubmitter runs before at the start of every SubmitAnswers call, so a test can move the
// world between the replier's or handler's reads and the notice that follows the submit.
type hookedSubmitter struct {
	*fakeSubmitter
	before func()
}

func (h *hookedSubmitter) SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts AnswerOptions) error {
	if h.before != nil {
		h.before()
	}
	return h.fakeSubmitter.SubmitAnswers(ctx, userID, runID, questionID, answers, opts)
}

// stuckClaim presses Approve with an uncertain commit so the claim stays held, then ages it past
// the stale window and returns the env with the run no longer at the gate.
func stuckClaim(t *testing.T) *gateEnv {
	t.Helper()
	e := newGateEnv(t, openGateAnchor)
	e.cl.submitErr = ErrGateCommitUncertain
	e.press(ActionGateApprove)
	if e.cl.Anchor().GateState.String != gateStateSubmitting {
		t.Fatal("setup: the claim must be held")
	}
	e.cl.mutate(func(a *store.SlackRunMessage) {
		a.GateClaimedAt = pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
	})
	e.sub.run.Status = "running" // the run left the gate
	e.fp.ephemerals, e.fp.updateBlocks = nil, nil
	return e
}

// wantGateClearedAndRetired asserts the production outcome for a stale claim on a run that left
// the gate: the claim is cleared (not restored), gate_ts is dropped, and the card is edited once
// to the button-free "no longer open" notice.
func wantGateClearedAndRetired(t *testing.T, cl *fakeClaimer, fp *fakePoster) {
	t.Helper()
	a := cl.Anchor()
	if len(cl.reconciled) != 1 || cl.cleared != 1 || cl.restored != 0 || a.GateTs.Valid || a.GateState.Valid || a.GateClaimID.Valid {
		t.Fatalf("the stranded claim must be cleared: reconciled=%d cleared=%d restored=%d %+v", len(cl.reconciled), cl.cleared, cl.restored, a)
	}
	if len(fp.updateBlocks) != 1 || fp.updateBlocks[0].fallback != gateNoLongerOpenText || len(fp.updateBlocks[0].actionIDs) != 0 {
		t.Fatalf("want one button-free no-longer-open card edit: %+v", fp.updateBlocks)
	}
}

// A press on a run that already left the gate recovers a claim stranded on the anchor.
func TestGatekeeperPressAfterRunLeftGateReconcilesClaim(t *testing.T) {
	e := stuckClaim(t)
	e.press(ActionGateApprove)
	wantGateClearedAndRetired(t, e.cl, e.fp)
	if len(e.fp.ephemerals) != 1 || !strings.Contains(e.fp.ephemerals[0].text, "already handled") {
		t.Fatalf("the press is still told the plan was handled: %+v", e.fp.ephemerals)
	}
}

// The same recovery on a modal submission for a run that left the gate.
func TestGateModalSubmissionAfterRunLeftGateReconcilesClaim(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	meta := e.open(t)
	e.cl.submitErr = ErrGateCommitUncertain
	e.press(ActionGateApprove)
	e.cl.mutate(func(a *store.SlackRunMessage) {
		a.GateClaimedAt = pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
	})
	e.sub.run.Status = "running"
	e.fp.updateBlocks = nil
	e.submit(CallbackReject, meta, rejectValues(""))
	wantGateClearedAndRetired(t, e.cl, e.fp)
}

// Control: the same stale claim on a run still awaiting approval is restored, not cleared.
func TestGatekeeperPressStaleClaimStillAwaitingRestores(t *testing.T) {
	e := stuckClaim(t)
	e.sub.run.Status = "awaiting_approval"
	e.cl.submitErr = nil
	e.press(ActionGateApprove)
	if len(e.cl.reconciled) != 1 || e.cl.restored != 1 || e.cl.cleared != 0 {
		t.Fatalf("a stale claim on a run at the gate must be restored: reconciled=%d restored=%d cleared=%d", len(e.cl.reconciled), e.cl.restored, e.cl.cleared)
	}
	// The restore left a usable gate: the same press then claimed it and its verdict landed,
	// which settles the claim (fields cleared, decided revision stamped).
	if len(e.cl.submits) != 2 {
		t.Fatalf("the restored gate must take the new press's verdict: %+v", e.cl.submits)
	}
	if e.cl.submits[1].Kind != GateClaimApprove || e.cl.landed[e.cl.submits[1].ClaimID] != "approve_plan" {
		t.Fatalf("the landed verdict must be the approval: submit kind %q landed %q", e.cl.submits[1].Kind, e.cl.landed[e.cl.submits[1].ClaimID])
	}
	if a := e.cl.Anchor(); a.GateClaimID.Valid || a.GateState.String == gateStateSubmitting || !a.GateDecidedRevision.Valid {
		t.Fatalf("the landed verdict must settle the restored gate: %+v", a)
	}
}

// A press from a channel other than the anchor's is superseded, even with the right gate ts.
func TestGatekeeperPressFromOtherChannelIsSuperseded(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	a := gateAction(ActionGateApprove, e.runID)
	a.ChannelID = "D9"
	e.g.HandleBlockAction(context.Background(), a)
	if len(e.cl.claims) != 0 || len(e.cl.submits) != 0 {
		t.Fatalf("nothing may be decided: %+v %+v", e.cl.claims, e.cl.submits)
	}
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSupersededText {
		t.Fatalf("want the superseded notice: %+v", e.fp.ephemerals)
	}
}

// The own-DM rule covers the approve and reject-without-reason presses, not only the modals.
func TestGatekeeperDecisionPressNeedsTheAnchorDM(t *testing.T) {
	for _, id := range []string{ActionGateApprove, ActionGateApproveOwn, ActionGateApproveRepo, ActionGateRejectNoReason} {
		t.Run(id, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.fp.dmChannel = "D2"
			e.press(id)
			if len(e.cl.claims) != 0 || len(e.cl.submits) != 0 {
				t.Fatalf("a press outside the anchor DM must not claim or submit: %+v %+v", e.cl.claims, e.cl.submits)
			}
			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != answerWrongDMText {
				t.Fatalf("want the wrong-DM notice: %+v", e.fp.ephemerals)
			}
		})
	}
}

// R9: the bound counts the raw submitted value. Content just under the limit padded with
// whitespace is over it as submitted and is refused, not trimmed into range.
func TestGateModalRawLengthBound(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	pad := strings.Repeat(" ", 10)
	revise := pad + strings.Repeat("a", maxReviseRunes-5) + pad
	wantFieldError(t, e.submit(CallbackRevise, e.open(t), reviseValues(revise, "")), "feedback", "Keep this to 4000 characters or fewer.")
	reject := pad + strings.Repeat("a", maxRejectRunes-5) + pad
	wantFieldError(t, e.submit(CallbackReject, e.open(t), rejectValues(reject)), "reason", "Keep this to 2000 characters or fewer.")
	if len(e.cl.claims) != 0 {
		t.Fatalf("a refused field must not claim: %+v", e.cl.claims)
	}
}

func TestAnswerModalRawLengthBound(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	padded := "  " + strings.Repeat("a", maxModalTextRunes-1) + "  "
	resp := e.submit(t, e.meta(t, nil), vals("q0_choice", radio("0"), "q0_text", textVal(padded)))
	if resp.Errors["q0_text"] != "Keep this to 2000 characters or fewer." || len(e.sub.answers) != 0 {
		t.Fatalf("a padded over-limit value must be refused: %+v %+v", resp, e.sub.answers)
	}
}

// The replier's uncertain notice is verified like every other: it is dropped when the actor no
// longer owns the run or their DM moved off the anchor's channel, and posted otherwise.
func TestReplierUncertainNoticeIsVerified(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(*fakeSubmitter, *fakePoster)
		want int
	}{
		{"owner and DM unchanged", func(*fakeSubmitter, *fakePoster) {}, 1},
		{"actor lost the run", func(s *fakeSubmitter, _ *fakePoster) { s.runErr = workersvc.ErrRunNotFound }, 0},
		{"DM moved", func(_ *fakeSubmitter, p *fakePoster) { p.dmChannel = "D9" }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			fs := &fakeReplierStore{user: user, anchor: questionAnchor(runID, "q-9", questionCardTS)}
			sub := &fakeSubmitter{run: parkedRun(runID, user.ID), answerErr: ErrAnswerUncertain}
			fp := &fakePoster{}
			h := &hookedSubmitter{fakeSubmitter: sub, before: func() { tc.move(sub, fp) }}
			r := NewReplier(fs, h, fp, nil)
			r.HandleMessage(context.Background(), replyAt("use redis", afterCardTS))
			if len(fp.ephemerals) != tc.want {
				t.Fatalf("notices = %+v, want %d", fp.ephemerals, tc.want)
			}
			if tc.want == 1 && (fp.ephemerals[0].channel != "D1" || fp.ephemerals[0].text != answerUncertainText) {
				t.Fatalf("the notice goes to the anchor's DM: %+v", fp.ephemerals[0])
			}
		})
	}
}

// The button-path uncertain notice is verified the same way, owner check included.
func TestQuestionUncertainNoticeSuppressedWhenRunNotOwned(t *testing.T) {
	e := newQEnv(t, qShapes()["single"])
	e.sub.answerErr = ErrAnswerUncertain
	h := &hookedSubmitter{fakeSubmitter: e.sub, before: func() { e.sub.runErr = workersvc.ErrRunNotFound }}
	e.qa = NewQuestionActions(e.st, h, e.poster, fixedBase, NewLimiter(), nil)
	e.press(t, "slack_q_option_0")
	if len(e.poster.ephemerals) != 0 {
		t.Fatalf("no notice may go to an actor who lost the run: %+v", e.poster.ephemerals)
	}
}

// With 80 long options, the listed suggestions are split on option boundaries into sections that
// each fit the prompt bound, and every label survives whole.
func TestSuggestedAnswerSectionsBoundAndKeepLabels(t *testing.T) {
	var labels []string
	var options []runquestion.Option
	for i := 0; i < 80; i++ {
		l := fmt.Sprintf("L%03d-%s", i, strings.Repeat("x", 65))
		labels = append(labels, l)
		options = append(options, runquestion.Option{Label: l})
	}
	sections := suggestedAnswerSections(runquestion.Item{Question: "Pick", Options: options})
	if len(sections) < 2 {
		t.Fatalf("80 long options need several sections, got %d", len(sections))
	}
	seen := map[string]int{}
	for i, s := range sections {
		if n := len([]rune(s)); n > maxModalPromptRunes {
			t.Fatalf("section %d has %d runes, over %d", i, n, maxModalPromptRunes)
		}
		for _, line := range strings.Split(s, "\n") {
			if line == "Suggested answers:" {
				continue
			}
			seen[strings.TrimPrefix(line, "• ")]++
		}
	}
	for _, l := range labels {
		if seen[l] != 1 {
			t.Fatalf("label %q appears %d times whole across the sections", l, seen[l])
		}
	}
	if len(seen) != len(labels) {
		t.Fatalf("sections hold %d distinct lines for %d labels (a label was split)", len(seen), len(labels))
	}
}

// A payload whose modal would exceed Slack's block cap gets the link notice and opens no modal.
func TestAnswerButtonOverBlockCapGetsLinkNotModal(t *testing.T) {
	var items []runquestion.Item
	for q := 0; q < 3; q++ {
		var options []runquestion.Option
		for i := 0; i < 1000; i++ {
			options = append(options, runquestion.Option{Label: fmt.Sprintf("Q%d option %04d %s", q, i, strings.Repeat("y", 60))})
		}
		items = append(items, runquestion.Item{Question: fmt.Sprintf("Question %d", q), Options: options})
	}
	e := newQEnv(t, runquestion.Payload{QuestionID: "q-1", Questions: items})
	if n := len(answerModalView(e.payload, "{}").Blocks.BlockSet); n <= maxModalBlocks {
		t.Fatalf("setup: the view has %d blocks, want more than %d", n, maxModalBlocks)
	}
	e.press(t, ActionQuestionAnswer)
	if len(e.opener.views) != 0 {
		t.Fatalf("no modal may open over the block cap: %d views", len(e.opener.views))
	}
	got := e.lastEphemeral(t)
	if !strings.HasPrefix(got, strings.TrimSuffix(answerTooManyText, ".")) || !strings.Contains(got, e.runID.String()) {
		t.Fatalf("want the too-many notice with the run link, got %q", got)
	}
}
