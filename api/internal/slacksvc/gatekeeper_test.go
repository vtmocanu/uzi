package slacksvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeGateStore records the gatekeeper's confirmed-user lookups and gate writes.
type fakeGateStore struct {
	user      store.User
	userErr   error
	anchor    store.SlackRunMessage
	anchorErr error
	// cl, when set, owns the live anchor: reads serve its row, so a claim one handler makes is
	// what the next read sees.
	cl *fakeClaimer
}

func (f *fakeGateStore) GetConfirmedUserBySlackID(context.Context, pgtype.Text) (store.User, error) {
	return f.user, f.userErr
}
func (f *fakeGateStore) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	if f.cl != nil && f.anchorErr == nil {
		return f.cl.Anchor(), nil
	}
	return f.anchor, f.anchorErr
}

// wireClaims gives the gate store and the submitter one claimer over the store's anchor.
func (f *fakeGateStore) wireClaims(sub *fakeSubmitter) *fakeClaimer {
	f.cl = newFakeClaimer(f.anchor)
	sub.cl = f.cl
	return f.cl
}

// openGateAnchor is the live anchor for a run whose gate message ts matches the
// gateAction default MessageTS ("gts"), so the server-enforced supersede check (PRD
// #41 Decision 10b) passes for a click on the current gate.
func openGateAnchor(runID uuid.UUID) store.SlackRunMessage {
	return store.SlackRunMessage{
		RunID: runID, ChannelID: "D1", RootTs: "root1",
		GateTs: pgtype.Text{String: "gts", Valid: true}, GateState: pgtype.Text{String: gateStateOpen, Valid: true},
	}
}

type submittedInput struct {
	userID, runID uuid.UUID
	kind, body    string
	// expected is the PRD #1795 M5 expected gate revision the verdict carried (nil = none).
	expected *int64
}

type submittedApproval struct {
	userID, runID uuid.UUID
	source        string
	expected      *int64
}

// fakeSubmitter stands in for workersvc: it serves one run (for the stale check)
// and records the steering inputs + approvals the gatekeeper submits.
type fakeSubmitter struct {
	run        store.Run
	runErr     error
	cl         *fakeClaimer // the claim seam; tests wire it with wireClaims
	submitted  []submittedInput
	approvals  []submittedApproval
	answers    []submittedAnswer
	submitErr  error
	approveErr error
	answerErr  error
	// onSubmit runs inside SubmitClaimedGate, SubmitApproval and SubmitInput, to model another
	// writer acting while the press is in flight (PRD #4845).
	onSubmit func()

	// PRD #191 M2 chat verbs.
	liveChat        store.Run
	liveChatOK      bool
	liveChatErr     error
	createdChat     store.Run
	createChatErr   error
	createdChats    []createdChat
	chatTurns       []submittedChatTurn
	chatTurnErr     error
	workerOnline    bool // PRD #191 M6: HasOnlineWorker (default false)
	workerOnlineErr error
	maintenance     string // PRD #3454: the MaintenanceNotice text ("" = not paused)

	// PRD #322 M4 steer.
	steers   []submittedSteer
	steerErr error

	// currentGateRevision models the server's PRD #1795 expected-revision check: when > 0, a
	// verdict whose expected revision is set and differs from it is refused with
	// ErrGateRevisionMismatch (the call is still recorded, like any refused submit).
	currentGateRevision int64
}

func (f *fakeSubmitter) revisionRefused(expected *int64) bool {
	return f.currentGateRevision > 0 && expected != nil && *expected != f.currentGateRevision
}

// submittedSteer records a PRD #322 M4 steer follow_up submitted for a TARGET run.
type submittedSteer struct {
	userID, runID uuid.UUID
	message       string
}

type createdChat struct {
	userID  uuid.UUID
	message string
}

type submittedChatTurn struct {
	userID, runID uuid.UUID
	message       string
}

// submittedAnswer records a PRD #88 M3 clarification answer. The question id is the
// interesting field: it is DERIVED server-side from the thread, so a test asserting on
// it is asserting on the derivation, which is the whole risk.
type submittedAnswer struct {
	userID, runID uuid.UUID
	questionID    string
	text          string // the single answer, for the replier's one-element submit
	answers       []string
	opts          AnswerOptions
}

func (f *fakeSubmitter) GetRun(context.Context, uuid.UUID, uuid.UUID) (store.Run, error) {
	return f.run, f.runErr
}
func (f *fakeSubmitter) SubmitInput(_ context.Context, userID, runID uuid.UUID, kind, body string, expected *int64) error {
	if f.onSubmit != nil {
		f.onSubmit()
	}
	f.submitted = append(f.submitted, submittedInput{userID, runID, kind, body, expected})
	if f.revisionRefused(expected) {
		return ErrGateRevisionMismatch
	}
	return f.submitErr
}
func (f *fakeSubmitter) SubmitApproval(_ context.Context, userID, runID uuid.UUID, source string, expected *int64) error {
	if f.onSubmit != nil {
		f.onSubmit()
	}
	f.approvals = append(f.approvals, submittedApproval{userID, runID, source, expected})
	if f.revisionRefused(expected) {
		return ErrGateRevisionMismatch
	}
	return f.approveErr
}
func (f *fakeSubmitter) SubmitAnswers(_ context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts AnswerOptions) error {
	text := ""
	if len(answers) == 1 {
		text = answers[0]
	}
	f.answers = append(f.answers, submittedAnswer{userID, runID, questionID, text, answers, opts})
	return f.answerErr
}

// PRD #191 M2 chat verbs.
func (f *fakeSubmitter) LiveChatForUser(context.Context, uuid.UUID) (store.Run, bool, error) {
	return f.liveChat, f.liveChatOK, f.liveChatErr
}
func (f *fakeSubmitter) HasOnlineWorker(context.Context, uuid.UUID) (bool, error) {
	return f.workerOnline, f.workerOnlineErr
}
func (f *fakeSubmitter) MaintenanceNotice(context.Context) string { return f.maintenance }
func (f *fakeSubmitter) CreateChatRun(_ context.Context, userID uuid.UUID, message string) (store.Run, error) {
	f.createdChats = append(f.createdChats, createdChat{userID, message})
	return f.createdChat, f.createChatErr
}
func (f *fakeSubmitter) SubmitChatMessage(_ context.Context, userID, runID uuid.UUID, message string) error {
	f.chatTurns = append(f.chatTurns, submittedChatTurn{userID, runID, message})
	return f.chatTurnErr
}

// SteerRunFromCard records the steer follow_up and returns a configurable error (PRD
// #322 M4): the adapter in main builds a user-safe message, so a test stages steerErr as
// the already-translated string.
func (f *fakeSubmitter) SteerRunFromCard(_ context.Context, userID, runID uuid.UUID, message string) error {
	f.steers = append(f.steers, submittedSteer{userID, runID, message})
	return f.steerErr
}

func gateAction(actionID string, runID uuid.UUID) BlockAction {
	return BlockAction{SlackUserID: "Uauth", ActionID: actionID, Value: runID.String(), ChannelID: "D1", MessageTS: "gts"}
}

func awaitingRun(runID, userID uuid.UUID) store.Run {
	return store.Run{ID: runID, UserID: userID, Status: "awaiting_approval"}
}

// gateEnv is a Gatekeeper over one claimer: the store the handlers read and the service they
// submit through serve the same anchor, so a claim one press makes is what the next press reads.
type gateEnv struct {
	runID  uuid.UUID
	user   store.User
	gs     *fakeGateStore
	sub    *fakeSubmitter
	fp     *fakePoster
	cl     *fakeClaimer
	opener *fakeOpener
	g      *Gatekeeper
}

func newGateEnv(t *testing.T, anchor func(uuid.UUID) store.SlackRunMessage) *gateEnv {
	t.Helper()
	e := &gateEnv{runID: uuid.New(), user: store.User{ID: uuid.New()}, fp: &fakePoster{}, opener: &fakeOpener{}}
	e.gs = &fakeGateStore{user: e.user, anchor: anchor(e.runID)}
	e.sub = &fakeSubmitter{run: awaitingRun(e.runID, e.user.ID)}
	e.cl = e.gs.wireClaims(e.sub)
	e.g = NewGatekeeper(e.gs, e.sub, e.fp, nil)
	e.g.SetModalOpener(e.opener)
	return e
}

func (e *gateEnv) press(actionID string) {
	e.g.HandleBlockAction(context.Background(), gateAction(actionID, e.runID))
}

// notWritten builds the error the adapter in main returns for a typed pre-COMMIT failure.
func notWritten(specific error) error { return errors.Join(ErrGateNotWritten, specific) }

// The approve id encodes the agent source (PRD #37 M7), from a closed set: repo,
// own, and the legacy/no-roster id → own. Each claims the gate, submits the claimed verdict and
// resolves the gate.
func TestGatekeeperApproveRoutesSourceAndResolves(t *testing.T) {
	cases := []struct {
		name     string
		actionID string
		want     string
	}{
		{"legacy id maps to own", ActionGateApprove, "own"},
		{"own picker button", ActionGateApproveOwn, "own"},
		{"repo picker button", ActionGateApproveRepo, "repo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.press(tc.actionID)

			if len(e.cl.claims) != 1 || e.cl.claims[0].Kind != GateClaimApprove || strings.Join(e.cl.claims[0].Allowed, ",") != gateStateOpen {
				t.Fatalf("approve must claim kind approve from {open}: %+v", e.cl.claims)
			}
			if len(e.cl.submits) != 1 || e.cl.submits[0].Source != tc.want || e.cl.submits[0].Kind != GateClaimApprove ||
				e.cl.submits[0].UserID != e.user.ID || e.cl.submits[0].RunID != e.runID {
				t.Fatalf("approve must submit source %q for the resolved user+run: %+v", tc.want, e.cl.submits)
			}
			if e.cl.submits[0].ClaimID != e.cl.claims[0].ClaimID || e.cl.submits[0].ClaimID == uuid.Nil {
				t.Fatalf("the write must carry the claim's id: claim=%v submit=%v", e.cl.claims[0].ClaimID, e.cl.submits[0].ClaimID)
			}
			assertNoLegacyGateVerdict(t, e.sub)
			if a := e.cl.Anchor(); a.GateTs.Valid || a.GateState.Valid || a.GateClaimID.Valid {
				t.Fatalf("approve must settle: clear the gate anchor and the claim: %+v", a)
			}
			if len(e.fp.updateBlocks) != 1 || len(e.fp.updateBlocks[0].actionIDs) != 0 ||
				!strings.Contains(strings.ToLower(e.fp.updateBlocks[0].sectionText), "approved") {
				t.Fatalf("gate message must be edited button-free to an approved state: %+v", e.fp.updateBlocks)
			}
		})
	}
}

// A source the server rejects (ErrSelectionRejected: the roster changed under the button)
// releases the claim, so the gate is OPEN again with an ephemeral and the card keeps its buttons.
func TestGatekeeperApproveRejectedLeavesGateOpen(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.cl.submitErr = notWritten(ErrSelectionRejected)

	e.press(ActionGateApproveRepo)

	if len(e.cl.submits) != 1 || e.cl.submits[0].Source != "repo" {
		t.Fatalf("the approve must have been attempted: %+v", e.cl.submits)
	}
	if a := e.cl.Anchor(); a.GateState.String != gateStateOpen || a.GateClaimID.Valid || !a.GateTs.Valid || e.cl.restored != 1 {
		t.Fatalf("a rejected selection must restore the claim to open: %+v restored=%d", a, e.cl.restored)
	}
	if len(e.fp.updateBlocks) != 0 {
		t.Fatalf("a rejected selection must not edit the card: %v", e.fp.updateBlocks)
	}
	if len(e.fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(e.fp.ephemerals[0].text), "no longer valid") {
		t.Fatalf("a rejected selection must get a retry ephemeral: %+v", e.fp.ephemerals)
	}
}

func TestGatekeeperApprovePlanRevisionPendingLeavesGateOpen(t *testing.T) {
	for _, actionID := range []string{ActionGateApprove, ActionGateApproveOwn, ActionGateApproveRepo} {
		t.Run(actionID, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.cl.submitErr = notWritten(fmt.Errorf("submit: %w", ErrPlanRevisionPending))

			e.press(actionID)

			if len(e.cl.submits) != 1 || e.cl.submits[0].RunID != e.runID || e.cl.submits[0].UserID != e.user.ID {
				t.Fatalf("approval was not attempted for the owner/run: %+v", e.cl.submits)
			}
			if e.cl.Anchor().GateState.String != gateStateOpen || len(e.fp.updateBlocks) != 0 {
				t.Fatalf("pending feedback must preserve the gate: %+v edits=%v", e.cl.Anchor(), e.fp.updateBlocks)
			}
			if len(e.fp.ephemerals) != 1 {
				t.Fatalf("want one owner notice: %+v", e.fp.ephemerals)
			}
			for _, hint := range []string{"feedback must finish or be replaced", "cancel", "reject", "revision limit", "Approval cannot resume an expired revision"} {
				if !strings.Contains(e.fp.ephemerals[0].text, hint) {
					t.Errorf("notice %q missing %q", e.fp.ephemerals[0].text, hint)
				}
			}
		})
	}
}

// Reject and Request changes open a modal and change NO anchor state: the anchor stays open with
// no claim, nothing is submitted, the card is untouched (PRD #4847 module 3).
func TestGatekeeperRejectAndRequestChangesOpenModals(t *testing.T) {
	for _, tc := range []struct {
		action, callback string
	}{
		{ActionGateReject, CallbackReject},
		{ActionGateRequestChanges, CallbackRevise},
	} {
		t.Run(tc.action, func(t *testing.T) {
			e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), gateRev7) })
			before := e.cl.Anchor()
			e.press(tc.action)

			if len(e.opener.views) != 1 || e.opener.views[0].CallbackID != tc.callback {
				t.Fatalf("want one %s modal, got %+v", tc.callback, e.opener.views)
			}
			meta, err := DecodeViewMetadata(e.opener.views[0].PrivateMetadata)
			if err != nil || meta.Kind != "gate" || meta.RunID != e.runID.String() || meta.ChannelID != "D1" ||
				meta.GateTS != "gts" || meta.MessageTS != "gts" || meta.RootTS != "root1" || meta.GateRevision == nil || *meta.GateRevision != gateRev7 {
				t.Fatalf("metadata must bind the exact live gate card: %+v err=%v", meta, err)
			}
			if got := e.cl.Anchor(); got != before {
				t.Fatalf("opening a modal must change no anchor state:\n got %+v\nwant %+v", got, before)
			}
			if len(e.cl.claims) != 0 || len(e.sub.submitted) != 0 || len(e.fp.updateBlocks) != 0 || len(e.fp.ephemerals) != 0 {
				t.Fatalf("opening must claim, submit and edit nothing: claims=%v submitted=%v edits=%v eph=%v",
					e.cl.claims, e.sub.submitted, e.fp.updateBlocks, e.fp.ephemerals)
			}
		})
	}
}

// The Request-changes modal offers the run's candidate milestones (at most 50), and none when it
// has none.
func TestGatekeeperRequestChangesModalMilestones(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	var ms []map[string]string
	for i := 0; i < 60; i++ {
		ms = append(ms, map[string]string{"id": fmt.Sprintf("M%d", i+1), "title": fmt.Sprintf("Milestone title %d", i+1)})
	}
	raw, _ := json.Marshal(ms)
	e.sub.run.MilestonesCandidate = raw
	e.press(ActionGateRequestChanges)
	if len(e.opener.views) != 1 {
		t.Fatalf("no modal: %+v", e.opener.views)
	}
	var sel *slack.SelectBlockElement
	for _, b := range e.opener.views[0].Blocks.BlockSet {
		if in, ok := b.(*slack.InputBlock); ok && in.BlockID == "milestone" {
			sel, _ = in.Element.(*slack.SelectBlockElement)
			if !in.Optional {
				t.Error("the milestone select must be optional")
			}
		}
	}
	if sel == nil || len(sel.Options) != 50 {
		t.Fatalf("want a milestone select capped at 50 options, got %+v", sel)
	}

	e2 := newGateEnv(t, openGateAnchor)
	e2.press(ActionGateRequestChanges)
	for _, b := range e2.opener.views[0].Blocks.BlockSet {
		if in, ok := b.(*slack.InputBlock); ok && in.BlockID == "milestone" {
			t.Error("a run without candidate milestones must omit the milestone block")
		}
	}
}

// When views.open fails the presser is told how to recover, and the anchor is untouched: a fresh
// Reject or Request-changes press never writes reject_pending or revise_pending, whatever happens
// to the modal.
func TestGatekeeperModalOpenFailureFallsBack(t *testing.T) {
	for _, action := range []string{ActionGateReject, ActionGateRequestChanges} {
		t.Run(action, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.g.SetModalOpener(&Interactive{
				Notices: e.fp,
				Opener: openerFunc(func(context.Context, string, slack.ModalViewRequest) error {
					return errors.New("views.open: expired_trigger_id")
				}),
			})
			before := e.cl.Anchor()
			a := gateAction(action, e.runID)
			a.TriggerID, a.ReceivedAt = "T1", time.Now()
			e.g.HandleBlockAction(context.Background(), a)

			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != openFailedText {
				t.Fatalf("want the open-failure fallback text, got %+v", e.fp.ephemerals)
			}
			if got := e.cl.Anchor(); got != before || len(e.cl.claims) != 0 || len(e.fp.updateBlocks) != 0 {
				t.Fatalf("a failed open must leave the anchor and card alone: %+v claims=%v edits=%v", got, e.cl.claims, e.fp.updateBlocks)
			}
		})
	}
	// No opener wired at all: same text, same inertness.
	e := newGateEnv(t, openGateAnchor)
	e.g.SetModalOpener(nil)
	e.press(ActionGateReject)
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != openFailedText || e.cl.Anchor().GateState.String != gateStateOpen {
		t.Fatalf("no opener: %+v %+v", e.fp.ephemerals, e.cl.Anchor())
	}
}

// The two modal buttons draw on the shared flood limiter; over the window the press is dropped
// silently. Approve is not limited: the claim already makes it idempotent.
func TestGatekeeperModalPressesAreRateLimited(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	lim := NewLimiter()
	e.g.SetLimiter(lim)
	for i := 0; i < inboundMax; i++ {
		lim.Allow("Uauth")
	}
	e.press(ActionGateReject)
	e.press(ActionGateRequestChanges)
	if len(e.opener.views) != 0 || len(e.fp.ephemerals) != 0 {
		t.Fatalf("an over-limit press must be dropped silently: views=%d eph=%+v", len(e.opener.views), e.fp.ephemerals)
	}
	e.press(ActionGateApprove)
	if len(e.cl.claims) != 1 {
		t.Fatalf("Approve must not be rate limited: %+v", e.cl.claims)
	}
}

// A press from anywhere but the presser's own DM with uzi opens nothing.
func TestGatekeeperModalPressNeedsTheAnchorDM(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.fp.dmChannel = "D2"
	e.press(ActionGateReject)
	if len(e.opener.views) != 0 || len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != answerWrongDMText {
		t.Fatalf("a press outside the anchor DM must be refused: views=%d eph=%+v", len(e.opener.views), e.fp.ephemerals)
	}
}

func TestGatekeeperRejectNoReasonSubmitsAndResolves(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.press(ActionGateRejectNoReason)

	if len(e.cl.claims) != 1 || e.cl.claims[0].Kind != GateClaimReject ||
		strings.Join(e.cl.claims[0].Allowed, ",") != gateStateOpen+","+gateStateRejectPending {
		t.Fatalf("reject-without-reason must claim a reject from {open, reject_pending}: %+v", e.cl.claims)
	}
	if len(e.cl.submits) != 1 || e.cl.submits[0].Kind != GateClaimReject || e.cl.submits[0].Body != "" {
		t.Fatalf("reject-without-reason must submit a reject with an empty body: %+v", e.cl.submits)
	}
	assertNoLegacyGateVerdict(t, e.sub)
	if a := e.cl.Anchor(); a.GateTs.Valid || a.GateClaimID.Valid {
		t.Fatalf("reject-without-reason must settle and clear the gate anchor: %+v", a)
	}
	if len(e.fp.updateBlocks) != 1 || len(e.fp.updateBlocks[0].actionIDs) != 0 ||
		!strings.Contains(strings.ToLower(e.fp.updateBlocks[0].sectionText), "rejected") {
		t.Fatalf("gate message must be edited button-free to a rejected state: %+v", e.fp.updateBlocks)
	}
}

// The legacy reject-pending card still carries "Reject without reason"; its press claims from
// reject_pending.
func TestGatekeeperRejectNoReasonOnLegacyRejectPendingCard(t *testing.T) {
	e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage {
		a := openGateAnchor(id)
		a.GateState = pgtype.Text{String: gateStateRejectPending, Valid: true}
		return a
	})
	e.press(ActionGateRejectNoReason)
	if len(e.cl.submits) != 1 || len(e.fp.ephemerals) != 0 || e.cl.Anchor().GateTs.Valid {
		t.Fatalf("the legacy card's button must still reject: submits=%v eph=%v", e.cl.submits, e.fp.ephemerals)
	}
}

// Approve is refused while another decision is being sent, with the in-flight text; nothing else
// is written and the card is not edited.
func TestGatekeeperApproveWhileSubmitting(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.cl.mutate(func(a *store.SlackRunMessage) {
		a.GateState = pgtype.Text{String: gateStateSubmitting, Valid: true}
		a.GateClaimKind = pgtype.Text{String: GateClaimRevise, Valid: true}
		a.GateClaimPriorState = pgtype.Text{String: gateStateOpen, Valid: true}
		a.GateClaimID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
		a.GateClaimedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	})
	e.press(ActionGateApprove)
	if len(e.cl.submits) != 0 || len(e.fp.updateBlocks) != 0 || len(e.cl.reconciled) != 0 {
		t.Fatalf("a loser must do nothing: submits=%v edits=%v reconciled=%v", e.cl.submits, e.fp.updateBlocks, e.cl.reconciled)
	}
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != "A decision is being sent" {
		t.Fatalf("want the in-flight text: %+v", e.fp.ephemerals)
	}
}

// After a verdict landed, a second press on the same card is told a decision was already sent
// (the decided-revision fence), not "superseded" and not "being sent".
func TestGatekeeperPressAfterDecisionSaysAlreadySent(t *testing.T) {
	e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), gateRev7) })
	e.press(ActionGateApprove)
	// The notifier re-cards the same revision's gate (a duplicate card): the anchor names the
	// card again but the decided fence still blocks it.
	e.cl.mutate(func(a *store.SlackRunMessage) {
		a.GateTs, a.GateState = pgtype.Text{String: "gts", Valid: true}, pgtype.Text{String: gateStateOpen, Valid: true}
	})
	e.fp.ephemerals = nil
	e.press(ActionGateApprove)
	if len(e.cl.submits) != 1 {
		t.Fatalf("a decided revision must not be submitted twice: %+v", e.cl.submits)
	}
	if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != "A decision was already sent for this plan. Wait for the revised plan." {
		t.Fatalf("want the decided text: %+v", e.fp.ephemerals)
	}
}

// A press on a stale card after the anchor was settled (gate_ts cleared) is superseded by the
// pre-claim read, and a decided one-click after a revise is told the same way.
func TestGatekeeperPressAfterSettleRefused(t *testing.T) {
	e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), gateRev7) })
	e.press(ActionGateApprove)
	e.fp.ephemerals = nil
	e.press(ActionGateRejectNoReason)
	if len(e.cl.submits) != 1 || len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSupersededText {
		t.Fatalf("a press after the settle must be refused: submits=%v eph=%v", e.cl.submits, e.fp.ephemerals)
	}
}

// A definite pre-commit refusal restores the claim, so the next press can still decide.
func TestGatekeeperDefiniteFailureRestoresAndRetrySucceeds(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.cl.submitErr = notWritten(errors.New("lock timeout"))
	e.press(ActionGateApprove)
	if e.cl.restored != 1 || e.cl.Anchor().GateState.String != gateStateOpen {
		t.Fatalf("a definite failure must restore the claim: restored=%d %+v", e.cl.restored, e.cl.Anchor())
	}
	if len(e.fp.ephemerals) != 1 || !strings.Contains(e.fp.ephemerals[0].text, "Couldn't record the approval") || len(e.fp.updateBlocks) != 0 {
		t.Fatalf("want the failure notice and no card edit: eph=%v edits=%v", e.fp.ephemerals, e.fp.updateBlocks)
	}
	e.cl.submitErr = nil
	e.press(ActionGateApprove)
	if len(e.cl.submits) != 2 || e.cl.Anchor().GateTs.Valid || len(e.fp.updateBlocks) != 1 {
		t.Fatalf("the retry must land: submits=%d %+v edits=%v", len(e.cl.submits), e.cl.Anchor(), e.fp.updateBlocks)
	}
}

// An error returned from COMMIT (wrapped rollback included) or an unclassified error leaves the
// claim: the verdict may exist. The presser gets the uncertain notice (after the actor and DM are
// verified again), the card is not edited, and the next press on the gate says a decision is being
// sent until reconciliation settles or restores it.
func TestGatekeeperUncertainOutcomeKeepsClaim(t *testing.T) {
	for name, cause := range map[string]error{
		"commit uncertain":      fmt.Errorf("%w: %w", ErrGateCommitUncertain, errors.New("commit: tx is closed")),
		"commit rollback":       fmt.Errorf("%w: %w", ErrGateCommitUncertain, pgx.ErrTxCommitRollback),
		"unclassified deadline": context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.cl.submitErr = cause
			e.press(ActionGateApprove)

			if a := e.cl.Anchor(); a.GateState.String != gateStateSubmitting || !a.GateClaimID.Valid || e.cl.restored != 0 || e.cl.settled != 0 {
				t.Fatalf("an uncertain outcome must keep the claim untouched: %+v", a)
			}
			if len(e.fp.updateBlocks) != 0 {
				t.Fatalf("no card edit on an uncertain outcome: %v", e.fp.updateBlocks)
			}
			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateUncertainText || e.fp.ephemerals[0].channel != "D1" {
				t.Fatalf("want the uncertain notice in the DM: %+v", e.fp.ephemerals)
			}
			e.fp.ephemerals = nil
			e.press(ActionGateApprove)
			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSendingText || len(e.cl.submits) != 1 {
				t.Fatalf("a young claim means a decision is being sent: %+v submits=%d", e.fp.ephemerals, len(e.cl.submits))
			}
		})
	}
}

// The uncertain notice is posted only when the actor still resolves to the same user and their DM
// is still the anchor's channel.
func TestGatekeeperUncertainNoticeIsReverified(t *testing.T) {
	e := newGateEnv(t, openGateAnchor)
	e.cl.submitErr = ErrGateCommitUncertain
	e.cl.beforeSubmit = func(*fakeClaimer, GateSubmitRequest) { e.fp.dmChannel = "D9" } // the user's DM moved
	e.press(ActionGateApprove)
	if len(e.fp.ephemerals) != 0 {
		t.Fatalf("the notice must not go to a DM that is not the anchor's channel: %+v", e.fp.ephemerals)
	}
	if e.cl.Anchor().GateState.String != gateStateSubmitting {
		t.Fatal("the claim must stay")
	}
}

// A stuck claim older than 30 s is reconciled by the next press: with no input it is restored and
// the press then decides; with the input found it is settled, the card is edited by its kind and
// the press is told a decision was already sent.
func TestGatekeeperPressReconcilesStuckClaim(t *testing.T) {
	t.Run("restored", func(t *testing.T) {
		e := newGateEnv(t, openGateAnchor)
		e.cl.submitErr = ErrGateCommitUncertain
		e.press(ActionGateApprove)
		e.cl.submitErr = nil
		e.fp.ephemerals = nil
		e.g.decider.now = func() time.Time { return time.Now().Add(gateClaimStaleAfter + time.Second) }
		e.cl.now = e.g.decider.now // reconcile reads the same clock
		e.cl.mutate(func(a *store.SlackRunMessage) {
			a.GateClaimedAt = pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true}
		})
		e.press(ActionGateApprove)
		if len(e.cl.reconciled) != 1 || e.cl.restored != 1 || len(e.cl.submits) != 2 || e.cl.Anchor().GateTs.Valid {
			t.Fatalf("a stale claim must be reconciled (restored) and the press must then land: reconciled=%d restored=%d submits=%d %+v",
				len(e.cl.reconciled), e.cl.restored, len(e.cl.submits), e.cl.Anchor())
		}
	})
	t.Run("settled", func(t *testing.T) {
		e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage { return withRevision(openGateAnchor(id), gateRev7) })
		e.cl.submitErr, e.cl.landedAfterErr = ErrGateCommitUncertain, true // the commit landed; the reply was lost
		e.press(ActionGateRejectNoReason)
		e.fp.ephemerals = nil
		e.g.decider.now = func() time.Time { return time.Now().Add(gateClaimStaleAfter + time.Second) }
		e.cl.mutate(func(a *store.SlackRunMessage) {
			a.GateClaimedAt = pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true}
		})
		e.cl.now = func() time.Time { return time.Now() }
		e.press(ActionGateApprove)
		if len(e.cl.submits) != 1 || e.cl.settled != 1 {
			t.Fatalf("the found input must settle the claim and nothing more be submitted: submits=%d settled=%d", len(e.cl.submits), e.cl.settled)
		}
		if len(e.fp.updateBlocks) != 1 || !strings.Contains(e.fp.updateBlocks[0].sectionText, "rejected") {
			t.Fatalf("the settled card shows the kind that landed: %+v", e.fp.updateBlocks)
		}
		if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateDecidedText {
			t.Fatalf("the press is told a decision was already sent: %+v", e.fp.ephemerals)
		}
	})
}

// Server-enforced supersede (PRD #41 Decision 10b): a click on a message whose ts no
// longer matches the anchor's live gate_ts (the plan it showed was re-parked to a
// newer version) is refused server-side — nothing submitted, no gate write — even
// though the run is still awaiting_approval. This is independent of the best-effort
// button edit, so a stale card's Reject/Request-changes can't overwrite the live gate.
func TestGatekeeperSupersededClickRefused(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	// The live anchor now points at a NEWER gate (gate-v2); the click carries "gts".
	anchor := openGateAnchor(runID)
	anchor.GateTs = pgtype.Text{String: "gate-v2", Valid: true}
	gs := &fakeGateStore{user: user, anchor: anchor}
	sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
	cl := gs.wireClaims(sub)
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)
	opener := &fakeOpener{}
	g.SetModalOpener(opener)

	// Reject on the stale (superseded) card.
	g.HandleBlockAction(context.Background(), gateAction(ActionGateReject, runID))

	if len(sub.submitted) != 0 || len(cl.claims) != 0 || len(opener.views) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a superseded click must not open, claim, submit or edit: submitted=%v claims=%v views=%d edits=%v",
			sub.submitted, cl.claims, len(opener.views), fp.updateBlocks)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "superseded") {
		t.Fatalf("a superseded click must get a 'superseded' ephemeral: %+v", fp.ephemerals)
	}
}

// A click on a run that already left awaiting_approval (resolved from another
// surface) submits nothing and gets an ephemeral "already handled" notice.
func TestGatekeeperStaleClickIsEphemeral(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	gs := &fakeGateStore{user: user}
	sub := &fakeSubmitter{run: store.Run{ID: runID, UserID: user.ID, Status: "running"}}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateApprove, runID))

	if len(sub.submitted) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a stale click must not submit or edit: submitted=%v edits=%v", sub.submitted, fp.updateBlocks)
	}
	if len(fp.ephemerals) != 1 || fp.ephemerals[0].user != "Uauth" ||
		!strings.Contains(strings.ToLower(fp.ephemerals[0].text), "already handled") {
		t.Fatalf("a stale click must get an 'already handled' ephemeral to the actor: %+v", fp.ephemerals)
	}
}

func TestGatekeeperUnlinkedUserIsEphemeral(t *testing.T) {
	runID := uuid.New()
	gs := &fakeGateStore{userErr: pgx.ErrNoRows}
	sub := &fakeSubmitter{}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateApprove, runID))

	if len(sub.submitted) != 0 {
		t.Fatalf("an unlinked actor must never submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "linked") {
		t.Fatalf("an unlinked actor must get a 'not linked' ephemeral: %+v", fp.ephemerals)
	}
}

func TestGatekeeperRunNotOwnedIsEphemeral(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	gs := &fakeGateStore{user: user}
	sub := &fakeSubmitter{runErr: pgx.ErrNoRows} // ownership-scoped GetRun found nothing
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateApprove, runID))

	if len(sub.submitted) != 0 {
		t.Fatalf("a run the actor doesn't own must never submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "isn't yours") {
		t.Fatalf("a not-owned run must get an ephemeral refusal: %+v", fp.ephemerals)
	}
}

// A deactivated (but previously confirmed) user cannot act on a gate: the guarded
// GetConfirmedUserBySlackID (AND is_active) returns no row, so the click is refused
// with an ephemeral and nothing is submitted. (The SQL filter itself is pinned by
// the live-DB TestSlackConfirmedLookupSkipsDeactivatedLiveDB; this is the handler
// half of that chokepoint.)
func TestGatekeeperDeactivatedUserRefused(t *testing.T) {
	runID := uuid.New()
	gs := &fakeGateStore{userErr: pgx.ErrNoRows} // deactivated → guarded lookup finds nothing
	sub := &fakeSubmitter{}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateApprove, runID))

	if len(sub.submitted) != 0 {
		t.Fatalf("a deactivated user must never submit: %+v", sub.submitted)
	}
	if len(fp.ephemerals) != 1 {
		t.Fatalf("a deactivated user's click must be refused with an ephemeral: %+v", fp.ephemerals)
	}
}

// The gatekeeper owns only slack_gate_* actions: link actions and the Open-in-uzi
// url button are ignored (they never even resolve a user).
func TestGatekeeperIgnoresNonGateActions(t *testing.T) {
	runID := uuid.New()
	gs := &fakeGateStore{userErr: pgx.ErrNoRows}
	sub := &fakeSubmitter{}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "Uauth", ActionID: ActionLinkConfirm, Value: runID.String()})
	g.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "Uauth", ActionID: ActionGateOpen, Value: runID.String()})
	// Empty actor on a real gate action is also a no-op.
	g.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "", ActionID: ActionGateApprove, Value: runID.String()})

	if len(sub.submitted) != 0 || len(fp.ephemerals) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("non-gate actions / empty actor must be inert: submitted=%v eph=%v edits=%v",
			sub.submitted, fp.ephemerals, fp.updateBlocks)
	}
}

// InboundMux delivers each action to every handler; disjoint action-id namespaces
// mean exactly one acts, but the fan-out itself must reach all of them.
func TestInboundMuxFansOutToAll(t *testing.T) {
	a, b := &recordingInbound{}, &recordingInbound{}
	mux := InboundMux{a, nil, b} // nil handlers are skipped
	mux.HandleBlockAction(context.Background(), BlockAction{SlackUserID: "U", ActionID: "x"})
	if len(a.actions) != 1 || len(b.actions) != 1 {
		t.Fatalf("mux must fan out to every non-nil handler: a=%d b=%d", len(a.actions), len(b.actions))
	}
}

// revisionAnchor is openGateAnchor stamped with the PRD #1795 M5 card revision.
func revisionAnchor(runID uuid.UUID, rev int64) store.SlackRunMessage {
	a := openGateAnchor(runID)
	a.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
	return a
}

// A click on the live card carries the revision the card was stamped with (PRD #1795 M5), for
// every verdict the click itself submits: the claim is fenced on it and the write carries it as
// the expected revision (fixture revision 7).
func TestGatekeeperClickPassesCardRevision(t *testing.T) {
	for _, actionID := range []string{ActionGateApprove, ActionGateApproveOwn, ActionGateApproveRepo, ActionGateRejectNoReason} {
		t.Run(actionID, func(t *testing.T) {
			e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage { return revisionAnchor(id, gateRev7) })
			e.sub.currentGateRevision = gateRev7
			e.press(actionID)

			if len(e.fp.ephemerals) != 0 || e.cl.Anchor().GateTs.Valid {
				t.Fatalf("a matching revision must be accepted and resolve the gate: eph=%+v %+v", e.fp.ephemerals, e.cl.Anchor())
			}
			if len(e.cl.claims) != 1 || e.cl.claims[0].GateRevision != gateRev7 {
				t.Fatalf("the claim must be fenced on revision 7: %+v", e.cl.claims)
			}
			if len(e.cl.submits) != 1 || e.cl.submits[0].ExpectedGateRevision == nil || *e.cl.submits[0].ExpectedGateRevision != gateRev7 ||
				e.cl.submits[0].GateRevision != gateRev7 || e.cl.submits[0].GateTS != "gts" {
				t.Fatalf("the click must submit exactly one verdict carrying the card's revision 7: %+v", e.cl.submits)
			}
		})
	}
}

// A legacy card (anchor gate_revision NULL: posted before revisions existed) sends NO expected
// revision (a nil pointer) and claims at revision 0, keeping the pre-#1795 unbound verdict.
func TestGatekeeperLegacyCardSendsNoRevision(t *testing.T) {
	for _, actionID := range []string{ActionGateApproveRepo, ActionGateRejectNoReason} {
		t.Run(actionID, func(t *testing.T) {
			e := newGateEnv(t, openGateAnchor)
			e.press(actionID)
			if len(e.cl.submits) != 1 || e.cl.submits[0].ExpectedGateRevision != nil || e.cl.submits[0].GateRevision != 0 || e.cl.claims[0].GateRevision != 0 {
				t.Fatalf("a legacy card must send no expected revision and claim revision 0: claims=%+v submits=%+v", e.cl.claims, e.cl.submits)
			}
		})
	}
}

// The server refusing the card's revision (a newer plan was presented before the notifier
// re-carded) answers the superseded notice: the refused call is the only submit, the claim is KEPT
// (the gate is superseded: reconciliation clears it once the gate has moved on), the card is not
// edited and no success is shown.
func TestGatekeeperRevisionMismatchAnswersSuperseded(t *testing.T) {
	for _, actionID := range []string{ActionGateApproveOwn, ActionGateRejectNoReason} {
		t.Run(actionID, func(t *testing.T) {
			e := newGateEnv(t, func(id uuid.UUID) store.SlackRunMessage { return revisionAnchor(id, 3) })
			e.sub.currentGateRevision = 4 // the server is at revision 4; the card shows 3
			e.press(actionID)

			if len(e.cl.submits) != 1 {
				t.Fatalf("only the refused call may be submitted: %+v", e.cl.submits)
			}
			if a := e.cl.Anchor(); a.GateState.String != gateStateSubmitting || e.cl.restored != 0 || e.cl.settled != 0 || len(e.fp.updateBlocks) != 0 {
				t.Fatalf("a superseded gate keeps the claim and edits nothing: %+v restored=%d edits=%v", a, e.cl.restored, e.fp.updateBlocks)
			}
			if len(e.fp.ephemerals) != 1 || e.fp.ephemerals[0].text != gateSupersededText {
				t.Fatalf("a refused verdict must answer the superseded notice: %+v", e.fp.ephemerals)
			}
		})
	}
}

func containsID(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
