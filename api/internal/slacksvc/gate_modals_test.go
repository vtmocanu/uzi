package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func goldenMilestones() []gateMilestone {
	var out []gateMilestone
	for _, m := range []struct{ id, title string }{{"M1", "Schema and store"}, {"M2", "Handlers"}, {"M3", "Docs"}} {
		out = appendGateMilestone(out, apitypes.Milestone{ID: m.id, Title: m.title})
	}
	return out
}

func TestGateModalGoldens(t *testing.T) {
	meta := `{"v":1,"kind":"gate"}`
	assertGolden(t, "gate_modal_revise.golden.json", reviseModalView(meta, goldenMilestones()))
	assertGolden(t, "gate_modal_revise_no_milestones.golden.json", reviseModalView(meta, nil))
	assertGolden(t, "gate_modal_reject.golden.json", rejectModalView(meta))
}

// R10: model-authored milestone text is normalized before it is scrubbed, so a credential split
// by a zero-width space is redacted whole, never shown split or joined.
func TestGateModalMilestoneTextIsNormalizedAndScrubbed(t *testing.T) {
	token := "ghp_" + strings.Repeat("A", 36)
	split := token[:16] + "\u200b" + token[16:]
	raw, _ := json.Marshal([]map[string]string{{"id": "M1", "title": "use " + split}})
	ms := gateModalMilestones(store.Run{MilestonesCandidate: raw})
	view, _ := json.Marshal(reviseModalView("{}", ms))
	s := string(view)
	for _, bad := range []string{token, token[:16], "ghp_", "\u200b", "\\u200b", strings.Repeat("A", 20)} {
		if strings.Contains(s, bad) {
			t.Errorf("modal leaks %q:\n%s", bad, s)
		}
	}
	if !strings.Contains(s, "[redacted]") {
		t.Errorf("the credential must be redacted:\n%s", s)
	}
}

// modalEnv is a gate env with the modal handler over the same claimer.
type modalEnv struct {
	*gateEnv
	m *GateModals
}

func newModalEnv(t *testing.T, anchor func(uuid.UUID) store.SlackRunMessage) *modalEnv {
	t.Helper()
	e := newGateEnv(t, anchor)
	return &modalEnv{gateEnv: e, m: NewGateModals(e.gs, e.sub, e.fp, nil)}
}

// open returns the private_metadata a modal opened NOW would carry.
func (e *modalEnv) open(t *testing.T) string {
	t.Helper()
	meta, err := gateModalMetadata(e.runID, e.cl.Anchor())
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func (e *modalEnv) submit(callback, meta string, vals map[string]map[string]slack.BlockAction) ViewResponse {
	return e.m.HandleViewSubmission(context.Background(), ViewSubmission{
		SlackUserID: "Uauth", CallbackID: callback, PrivateMetadata: meta, Values: vals,
	})
}

func reviseValues(feedback, milestone string) map[string]map[string]slack.BlockAction {
	v := map[string]map[string]slack.BlockAction{
		"feedback": {"feedback_input": {Value: feedback}},
	}
	if milestone != "" {
		v["milestone"] = map[string]slack.BlockAction{"milestone_select": {SelectedOption: slack.OptionBlockObject{Value: milestone}}}
	}
	return v
}

func rejectValues(reason string) map[string]map[string]slack.BlockAction {
	return map[string]map[string]slack.BlockAction{"reason": {"reason_input": {Value: reason}}}
}

func revisionAt(rev int64) func(uuid.UUID) store.SlackRunMessage {
	return func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), rev) }
}

func wantFieldError(t *testing.T, resp ViewResponse, block, msg string) {
	t.Helper()
	if resp.ResponseAction != "errors" || len(resp.Errors) != 1 || resp.Errors[block] != msg {
		t.Fatalf("want one field error %s=%q, got %+v", block, msg, resp)
	}
}

// PRD example 3, success half: Request changes at revision 2 with no newer plan sends a revise
// bound to revision 2, closes the modal, and closes the gate card as today ("Revising…").
func TestGateModalReviseSuccessBindsRevision(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	e.sub.currentGateRevision = 2
	resp := e.submit(CallbackRevise, e.open(t), reviseValues("use a worker pool instead", ""))

	if !resp.isEmpty() {
		t.Fatalf("a landed revise closes the modal: %+v", resp)
	}
	if len(e.cl.claims) != 1 || e.cl.claims[0].Kind != GateClaimRevise || strings.Join(e.cl.claims[0].Allowed, ",") != gateStateOpen || e.cl.claims[0].GateRevision != 2 {
		t.Fatalf("the modal claims a revise from {open} at revision 2: %+v", e.cl.claims)
	}
	if len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimRevise || e.cl.submits[0].Body != "use a worker pool instead" ||
		e.cl.submits[0].ExpectedGateRevision == nil || *e.cl.submits[0].ExpectedGateRevision != 2 || e.cl.submits[0].ClaimID == uuid.Nil {
		t.Fatalf("the revise is the claimed write bound to revision 2: %+v", e.cl.submits)
	}
	assertNoLegacyGateVerdict(t, e.sub)
	if a := e.cl.Anchor(); a.GateTs.Valid || a.GateState.Valid || a.GateClaimID.Valid || a.GateDecidedRevision.Int64 != 2 {
		t.Fatalf("a revise settles: gate_ts and gate_state cleared, revision 2 decided: %+v", a)
	}
	if len(e.fp.updateBlocks) != 1 || e.fp.updateBlocks[0].ts != "gts" || len(e.fp.updateBlocks[0].actionIDs) != 0 ||
		!strings.Contains(e.fp.updateBlocks[0].sectionText, "Revising the plan") {
		t.Fatalf("the card closes as today: %+v", e.fp.updateBlocks)
	}
	if strings.Contains(e.fp.updateBlocks[0].sectionText, "worker pool") {
		t.Fatal("the feedback must not be echoed to Slack")
	}
}

// PRD example 3, superseded half: revision 3 replaced the plan after the modal opened at
// revision 2. The submission returns the field error and nothing is claimed or sent.
func TestGateModalReviseOnReplacedPlan(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	meta := e.open(t)
	e.cl.mutate(func(a *store.SlackRunMessage) { // the notifier re-carded at revision 3
		a.GateTs, a.GateRevision = pgtype.Text{String: "gts3", Valid: true}, pgtype.Int8{Int64: 3, Valid: true}
	})
	resp := e.submit(CallbackRevise, meta, reviseValues("feedback", ""))

	wantFieldError(t, resp, "feedback", "This plan was replaced. Open the newer one in the thread")
	if len(e.cl.claims) != 0 || len(e.cl.submits) != 0 || len(e.fp.updateBlocks) != 0 {
		t.Fatalf("nothing is claimed, sent or edited: claims=%v submits=%v edits=%v", e.cl.claims, e.cl.submits, e.fp.updateBlocks)
	}
}

// The server refusing the modal's revision (the revision advanced before the notifier re-carded)
// shows the same field error and KEEPS the claim: the gate is superseded.
func TestGateModalServerRevisionMismatchKeepsClaim(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	e.sub.currentGateRevision = 3
	resp := e.submit(CallbackReject, e.open(t), rejectValues("no"))
	wantFieldError(t, resp, "reason", "This plan was replaced. Open the newer one in the thread")
	if a := e.cl.Anchor(); a.GateState.String != gateStateSubmitting || e.cl.restored != 0 || len(e.fp.updateBlocks) != 0 {
		t.Fatalf("a superseded gate keeps its claim and edits no card: %+v", a)
	}
}

func TestGateModalMilestonePrefix(t *testing.T) {
	raw, _ := json.Marshal([]map[string]string{{"id": "M1", "title": "Schema"}, {"id": "M3", "title": "Docs"}})
	t.Run("chosen", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		e.sub.run.MilestonesCandidate = raw
		resp := e.submit(CallbackRevise, e.open(t), reviseValues("split the migration", "1"))
		if !resp.isEmpty() || len(e.cl.submits) != 1 || e.cl.submits[0].Body != "Milestone M3: split the migration" {
			t.Fatalf("the chosen milestone is prepended: resp=%+v submits=%+v", resp, e.cl.submits)
		}
	})
	t.Run("omitted is valid", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		e.sub.run.MilestonesCandidate = raw
		resp := e.submit(CallbackRevise, e.open(t), reviseValues("split the migration", ""))
		if !resp.isEmpty() || len(e.cl.submits) != 1 || e.cl.submits[0].Body != "split the migration" {
			t.Fatalf("an omitted milestone sends the bare feedback: resp=%+v submits=%+v", resp, e.cl.submits)
		}
	})
	t.Run("out of range index", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		e.sub.run.MilestonesCandidate = raw
		resp := e.submit(CallbackRevise, e.open(t), reviseValues("x", "7"))
		wantFieldError(t, resp, "milestone", "That milestone is no longer available. Open the form again.")
		if len(e.cl.claims) != 0 {
			t.Fatal("a forged index must not claim")
		}
	})
}

// R9: the limits are checked in RUNES on the server, before anything is claimed, and the error
// names the field's real block id.
func TestGateModalRuneLimitsBeforeClaim(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	// 4001 two-byte runes: far past 4000 bytes' worth and one rune over the limit.
	over := strings.Repeat("é", maxReviseRunes+1)
	wantFieldError(t, e.submit(CallbackRevise, e.open(t), reviseValues(over, "")), "feedback", "Keep this to 4000 characters or fewer.")
	wantFieldError(t, e.submit(CallbackReject, e.open(t), rejectValues(strings.Repeat("é", maxRejectRunes+1))), "reason", "Keep this to 2000 characters or fewer.")
	wantFieldError(t, e.submit(CallbackRevise, e.open(t), reviseValues("  \n ", "")), "feedback", "Write what should change.")
	if len(e.cl.claims) != 0 || len(e.cl.submits) != 0 {
		t.Fatalf("a refused field must not claim: %+v", e.cl.claims)
	}
	// Exactly at the limit is accepted.
	if resp := e.submit(CallbackRevise, e.open(t), reviseValues(strings.Repeat("é", maxReviseRunes), "")); !resp.isEmpty() {
		t.Fatalf("4000 runes is valid: %+v", resp)
	}
}

func TestGateModalRejectReasonBlankIsValid(t *testing.T) {
	e := newModalEnv(t, revisionAt(4))
	e.sub.currentGateRevision = 4
	resp := e.submit(CallbackReject, e.open(t), rejectValues("   "))
	if !resp.isEmpty() || len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimReject || e.cl.submits[0].Body != "" {
		t.Fatalf("a blank reason rejects with no reason: resp=%+v submits=%+v", resp, e.cl.submits)
	}
	if len(e.fp.updateBlocks) != 1 || !strings.Contains(e.fp.updateBlocks[0].sectionText, "rejected") {
		t.Fatalf("the card closes as rejected: %+v", e.fp.updateBlocks)
	}
	assertNoLegacyGateVerdict(t, e.sub)
}

// A reasoned rejection reaches the worker only: the card closes as rejected without the reason,
// and no notice echoes it back to Slack.
func TestGateModalRejectReasonIsNotEchoedOnTheCard(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	const reason = "wrong approach, use pgx"
	resp := e.submit(CallbackReject, e.open(t), rejectValues(reason))
	if !resp.isEmpty() || len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimReject || e.cl.submits[0].Body != reason {
		t.Fatalf("the reasoned reject must be submitted with its reason: resp=%+v submits=%+v", resp, e.cl.submits)
	}
	if len(e.fp.updateBlocks) != 1 || !strings.Contains(e.fp.updateBlocks[0].sectionText, "rejected") {
		t.Fatalf("the card closes as rejected: %+v", e.fp.updateBlocks)
	}
	if c := e.fp.updateBlocks[0]; strings.Contains(c.sectionText+c.fallback, "wrong approach") {
		t.Fatalf("the rejection reason must NOT be echoed on the card: %+v", c)
	}
	for _, n := range e.fp.ephemerals {
		if strings.Contains(n.text, "wrong approach") {
			t.Fatalf("the rejection reason must NOT be echoed in a notice: %+v", e.fp.ephemerals)
		}
	}
}

func TestGateModalReasonIsScrubbed(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	token := "ghp_" + strings.Repeat("B", 36)
	e.submit(CallbackReject, e.open(t), rejectValues("it leaks "+token))
	if len(e.cl.submits) != 1 || strings.Contains(e.cl.submits[0].Body, token) {
		t.Fatalf("the reason must be scrubbed before it is sent: %+v", e.cl.submits)
	}
}

// Everything the client could have forged is re-verified: the actor, the owner-scoped run, the DM,
// the run's status and the exact live gate.
func TestGateModalVerification(t *testing.T) {
	t.Run("unlinked", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		e.gs.userErr = pgx.ErrNoRows
		wantFieldError(t, e.submit(CallbackReject, e.open(t), rejectValues("")), "reason", answerUnlinkedText)
	})
	t.Run("not the owner", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		e.sub.runErr = pgx.ErrNoRows
		wantFieldError(t, e.submit(CallbackReject, e.open(t), rejectValues("")), "reason", answerNotYoursText)
	})
	t.Run("wrong DM", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		meta := e.open(t)
		e.fp.dmChannel = "D2"
		wantFieldError(t, e.submit(CallbackReject, meta, rejectValues("")), "reason", answerWrongDMText)
	})
	t.Run("run left the gate", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		meta := e.open(t)
		e.sub.run.Status = "running"
		resp := e.submit(CallbackRevise, meta, reviseValues("x", ""))
		wantFieldError(t, resp, "feedback", "This plan was already handled (the run is now running).")
	})
	t.Run("forged metadata", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		wantFieldError(t, e.submit(CallbackReject, "not json", rejectValues("")), "reason", gateNoLongerOpenText)
		other, _ := EncodeViewMetadata(ViewMetadata{Kind: viewKindAnswer, RunID: e.runID.String()})
		wantFieldError(t, e.submit(CallbackReject, other, rejectValues("")), "reason", gateNoLongerOpenText)
		if len(e.cl.claims) != 0 {
			t.Fatal("forged metadata must not claim")
		}
	})
	t.Run("another run's gate ts", func(t *testing.T) {
		e := newModalEnv(t, openGateAnchor)
		meta, _ := EncodeViewMetadata(ViewMetadata{Kind: viewKindGate, RunID: e.runID.String(), ChannelID: "D1", MessageTS: "other", GateTS: "other", RootTS: "root1"})
		wantFieldError(t, e.submit(CallbackReject, meta, rejectValues("")), "reason", gatePlanReplacedText)
	})
}

// Modal versus Approve, both past their initial reads. The modal's claim wins and the Approve is
// told a decision is being sent; with the Approve first, the modal gets the same text. After the
// first landed, the later one is told a decision was already sent.
func TestGateModalVersusApprove(t *testing.T) {
	t.Run("modal claims first", func(t *testing.T) {
		e := newModalEnv(t, revisionAt(2))
		meta := e.open(t)
		e.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) {
			e.cl.beforeSubmit = nil
			e.press(ActionGateApprove)
		}
		resp := e.submit(CallbackRevise, meta, reviseValues("change it", ""))
		if !resp.isEmpty() || len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimRevise {
			t.Fatalf("only the modal's revise lands: resp=%+v submits=%+v", resp, e.cl.submits)
		}
		if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSendingText {
			t.Fatalf("the Approve loser is told a decision is being sent: %+v", e.fp.ephemerals)
		}
	})
	t.Run("approve claims first", func(t *testing.T) {
		e := newModalEnv(t, revisionAt(2))
		meta := e.open(t)
		var resp ViewResponse
		e.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) {
			e.cl.beforeSubmit = nil
			resp = e.submit(CallbackRevise, meta, reviseValues("change it", ""))
		}
		e.press(ActionGateApprove)
		wantFieldError(t, resp, "feedback", gateSendingText)
		if len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimApprove {
			t.Fatalf("only the Approve lands: %+v", e.cl.submits)
		}
	})
	t.Run("modal after approve landed", func(t *testing.T) {
		e := newModalEnv(t, revisionAt(2))
		meta := e.open(t)
		e.press(ActionGateApprove)
		resp := e.submit(CallbackRevise, meta, reviseValues("change it", ""))
		wantFieldError(t, resp, "feedback", gateDecidedText)
		if len(e.cl.submits) != 1 {
			t.Fatalf("a decided revision is never submitted twice: %+v", e.cl.submits)
		}
	})
}

// The revision cap releases the claim and edits the card with the exact existing copy; the
// modal shows the limit as the field error.
func TestGateModalCapReached(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	e.cl.submitErr = notWritten(ErrReviseCapReached)
	resp := e.submit(CallbackRevise, e.open(t), reviseValues("once more", ""))
	wantFieldError(t, resp, "feedback", "You've hit the plan-revision limit for this run — approve or reject the current plan instead.")
	if a := e.cl.Anchor(); a.GateState.String != gateStateOpen || e.cl.restored != 1 {
		t.Fatalf("the cap restores the claim: %+v", a)
	}
	if len(e.fp.updateBlocks) != 1 || e.fp.updateBlocks[0].sectionText != "🔁 Revision limit reached — approve or reject this plan in uzi." {
		t.Fatalf("the card carries the exact cap copy: %+v", e.fp.updateBlocks)
	}
}

// The cap refusal's restore found the claim already gone (reconciliation restored it, or another
// actor did, before this writer's own restore ran), so the restore wrote nothing. The card is
// then edited by nobody here: a writer whose restore did not write must not touch a card another
// actor now owns, even when the fresh anchor would still pass the still-open edit check. The
// field error is the same one a restore that wrote shows.
func TestGateModalCapRestoreNotWrittenMakesNoEdit(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	e.cl.submitErr = notWritten(ErrReviseCapReached)
	e.cl.afterSubmit = func(c *fakeClaimer, _ GateSubmitRequest) {
		// Before this writer reached its own restore, the claim was released by someone else:
		// the anchor is back at the same gate, open and holding no claim. c.mutate leaves the
		// restore counter alone, so a restore that writes can only be this writer's.
		c.mutate(func(a *store.SlackRunMessage) {
			a.GateState = pgtype.Text{String: gateStateOpen, Valid: true}
			a.GateClaimKind, a.GateClaimPriorState = pgtype.Text{}, pgtype.Text{}
			a.GateClaimedAt, a.GateClaimID = pgtype.Timestamptz{}, pgtype.UUID{}
		})
	}
	resp := e.submit(CallbackRevise, e.open(t), reviseValues("once more", ""))
	wantFieldError(t, resp, "feedback", "You've hit the plan-revision limit for this run — approve or reject the current plan instead.")
	if e.cl.restored != 0 {
		t.Fatalf("the writer's restore must not have written (the claim was already gone): restored=%d", e.cl.restored)
	}
	if a := e.cl.Anchor(); a.GateTs.String != "gts" || a.GateState.String != gateStateOpen || a.GateClaimID.Valid {
		t.Fatalf("the anchor must be left open and unclaimed at the same gate: %+v", a)
	}
	if len(e.fp.updateBlocks) != 0 {
		t.Fatalf("a restore that did not write must edit nothing: %+v", e.fp.updateBlocks)
	}
}

// A definite failure restores to open and shows a field error; a retry then succeeds.
func TestGateModalDefiniteFailureRestores(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	e.cl.submitErr = notWritten(errors.New("lock timeout"))
	meta := e.open(t)
	resp := e.submit(CallbackRevise, meta, reviseValues("x", ""))
	wantFieldError(t, resp, "feedback", "Couldn't record your feedback — press Request changes again, or open the run in uzi.")
	if e.cl.Anchor().GateState.String != gateStateOpen {
		t.Fatal("a definite failure returns the gate to open")
	}
	e.cl.submitErr = nil
	if resp := e.submit(CallbackRevise, meta, reviseValues("x", "")); !resp.isEmpty() || len(e.cl.submits) != 2 {
		t.Fatalf("the retry lands: %+v", resp)
	}
}

// An uncertain commit closes the modal, keeps the claim and posts the notice (after verifying
// again); a reconciliation then settles it once the input is found.
func TestGateModalUncertainThenReconcileSettles(t *testing.T) {
	e := newModalEnv(t, revisionAt(2))
	e.cl.submitErr = fmt.Errorf("%w: %w", ErrGateCommitUncertain, pgx.ErrTxCommitRollback)
	e.cl.landedAfterErr = true
	resp := e.submit(CallbackRevise, e.open(t), reviseValues("feedback", ""))
	if !resp.isEmpty() {
		t.Fatalf("an uncertain outcome closes the modal: %+v", resp)
	}
	if e.cl.Anchor().GateState.String != gateStateSubmitting || len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateUncertainText {
		t.Fatalf("the claim stays and the notice is posted: %+v %+v", e.cl.Anchor(), e.fp.ephemerals)
	}
	if len(e.fp.updateBlocks) != 0 {
		t.Fatalf("no card edit before reconciliation: %+v", e.fp.updateBlocks)
	}
	// The claim is old enough: the next gate event reconciles it and finds the input.
	e.cl.mutate(func(a *store.SlackRunMessage) {
		a.GateClaimedAt = pgtype.Timestamptz{Time: a.GateClaimedAt.Time.Add(-2 * gateClaimStaleAfter), Valid: true}
	})
	e.g.decider.now = e.m.decider.now
	e.g.decider.reconcile(context.Background(), e.user.ID, e.cl.Anchor())
	if e.cl.settled != 1 || e.cl.Anchor().GateTs.Valid || len(e.fp.updateBlocks) != 1 || !strings.Contains(e.fp.updateBlocks[0].sectionText, "Revising") {
		t.Fatalf("reconciliation settles by the input found: settled=%d edits=%+v", e.cl.settled, e.fp.updateBlocks)
	}
}

func TestGateModalUncertainNoticeNeedsSameUserAndDM(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	e.cl.submitErr = ErrGateCommitUncertain
	e.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) { e.fp.dmChannel = "D9" }
	if resp := e.submit(CallbackReject, e.open(t), rejectValues("")); !resp.isEmpty() || len(e.fp.ephemerals) != 0 {
		t.Fatalf("no notice into a DM that is not the anchor's: resp=%+v eph=%+v", resp, e.fp.ephemerals)
	}
}

// The transport calls NotifyLateRefusal when a refusal lost the race with the guard ACK.
func TestGateModalLateRefusalNotice(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	v := ViewSubmission{SlackUserID: "Uauth", CallbackID: CallbackRevise, PrivateMetadata: e.open(t)}
	router := ViewRouter{CallbackRevise: e.m, CallbackReject: e.m}
	lost := ViewErrors("feedback", "Write what should change.")
	router.NotifyLateRefusal(context.Background(), v, lost)
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != "Your form wasn't sent: Write what should change." || e.fp.ephemerals[0].channel != "D1" {
		t.Fatalf("a late definite refusal says the form wasn't sent and why, never that it may be recorded: %+v", e.fp.ephemerals)
	}
	// A user that no longer resolves gets nothing.
	e.fp.ephemerals = nil
	e.gs.userErr = pgx.ErrNoRows
	router.NotifyLateRefusal(context.Background(), v, lost)
	if len(e.fp.ephemerals) != 0 {
		t.Fatalf("an unresolved actor gets no notice: %+v", e.fp.ephemerals)
	}
	// A foreign callback id is ignored.
	e.gs.userErr = nil
	e.m.NotifyLateRefusal(context.Background(), ViewSubmission{SlackUserID: "Uauth", CallbackID: "uzi_answer"}, lost)
	if len(e.fp.ephemerals) != 0 {
		t.Fatal("a foreign callback must be ignored")
	}
}

// B4: the late notice goes only to the actor bound to the submission: a user who does not own the
// run, a missing anchor or a DM that is not the anchor's channel gets nothing.
func TestGateModalLateRefusalIdentityBinding(t *testing.T) {
	lost := ViewErrors("feedback", "Write what should change.")
	for name, setup := range map[string]func(*modalEnv){
		"not the run's owner": func(e *modalEnv) { e.sub.runErr = pgx.ErrNoRows },
		"no anchor":           func(e *modalEnv) { e.gs.anchorErr = pgx.ErrNoRows },
		"anchor no channel":   func(e *modalEnv) { e.cl.mutate(func(a *store.SlackRunMessage) { a.ChannelID = "" }) },
		"DM moved off":        func(e *modalEnv) { e.fp.dmChannel = "D9" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newModalEnv(t, openGateAnchor)
			v := ViewSubmission{SlackUserID: "Uauth", CallbackID: CallbackRevise, PrivateMetadata: e.open(t)}
			setup(e)
			e.m.NotifyLateRefusal(context.Background(), v, lost)
			if len(e.fp.ephemerals) != 0 {
				t.Fatalf("no notice may go out: %+v", e.fp.ephemerals)
			}
		})
	}
}

// A legacy anchor (NULL revision, read as revision 0) revised and settled leaves a decided
// revision 0; the next real card at revision 1 is claimable, while a duplicate card at revision 0
// stays fenced.
func TestGateModalLegacyRevisionZeroLeadsToClaimableNextCard(t *testing.T) {
	e := newModalEnv(t, openGateAnchor)
	if resp := e.submit(CallbackRevise, e.open(t), reviseValues("change", "")); !resp.isEmpty() {
		t.Fatalf("revise on a legacy card lands: %+v", resp)
	}
	if a := e.cl.Anchor(); !a.GateDecidedRevision.Valid || a.GateDecidedRevision.Int64 != 0 || a.GateRevision.Valid {
		t.Fatalf("a legacy revise decides revision 0: %+v", a)
	}
	e.cl.mutate(func(a *store.SlackRunMessage) { // a duplicate card at revision 0
		a.GateTs, a.GateState = pgtype.Text{String: "gts-dup", Valid: true}, pgtype.Text{String: gateStateOpen, Valid: true}
	})
	e.fp.ephemerals = nil
	e.g.HandleBlockAction(context.Background(), pressOn("gts-dup", ActionGateApprove, e.runID))
	if len(e.cl.submits) != 1 || len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateDecidedText {
		t.Fatalf("a duplicate revision-0 card is fenced: submits=%d eph=%+v", len(e.cl.submits), e.fp.ephemerals)
	}
	e.cl.mutate(func(a *store.SlackRunMessage) { // the notifier's re-card at the first real revision
		a.GateTs, a.GateRevision = pgtype.Text{String: "gts2", Valid: true}, pgtype.Int8{Int64: 1, Valid: true}
	})
	e.sub.currentGateRevision = 1
	e.g.HandleBlockAction(context.Background(), pressOn("gts2", ActionGateApprove, e.runID))
	if len(e.cl.submits) != 2 || e.cl.submits[1].Kind != GateClaimApprove || e.cl.submits[1].GateRevision != 1 {
		t.Fatalf("the next card at revision 1 must be claimable: %+v", e.cl.submits)
	}
}

// The unified-path check: every Slack gate verdict reaches the service through SubmitClaimedGate
// with a non-zero claim id, and none through SubmitInput or SubmitApproval.
func TestEveryGateVerdictUsesClaimedWrite(t *testing.T) {
	type step func(e *modalEnv, meta string)
	steps := map[string]step{
		"approve":      func(e *modalEnv, _ string) { e.press(ActionGateApprove) },
		"approve repo": func(e *modalEnv, _ string) { e.press(ActionGateApproveRepo) },
		"approve own":  func(e *modalEnv, _ string) { e.press(ActionGateApproveOwn) },
		"revise modal": func(e *modalEnv, meta string) { e.submit(CallbackRevise, meta, reviseValues("x", "")) },
		"reject modal": func(e *modalEnv, meta string) { e.submit(CallbackReject, meta, rejectValues("x")) },
	}
	for name, run := range steps {
		t.Run(name, func(t *testing.T) {
			e := newModalEnv(t, openGateAnchor)
			run(e, e.open(t))
			if len(e.cl.submits) != 1 || e.cl.submits[0].ClaimID == uuid.Nil {
				t.Fatalf("exactly one claimed write with a claim id: %+v", e.cl.submits)
			}
			assertNoLegacyGateVerdict(t, e.sub)
		})
	}
}
