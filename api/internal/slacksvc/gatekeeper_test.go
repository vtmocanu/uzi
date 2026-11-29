package slacksvc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// fakeGateStore records the gatekeeper's confirmed-user lookups and gate writes.
type fakeGateStore struct {
	user      store.User
	userErr   error
	anchor    store.SlackRunMessage
	anchorErr error
	// gateSet records every gate CLEAR (ClearSlackRunGateIf) as the NULL gate write it makes, so
	// the older assertions about "the gate was cleared" read unchanged; gateCleared keeps the
	// bound the clear was made with (PRD #4845).
	gateSet     []gateClearRec
	gateCleared []store.ClearSlackRunGateIfParams
	gateSetIf   []store.SetSlackRunGateIfParams
	// delivery/noDelivery model the owner's current DM target (GetSlackDeliveryForUser); the
	// default is a linked owner whose DM is the fakePoster default "D1".
	delivery   pgtype.Text
	noDelivery bool
	deliveryFn func() (pgtype.Text, error)
	// casFail simulates a concurrent cross-surface re-gate advancing the anchor between
	// the supersede read and the CAS write (PRD #41 Decision 10d), so SetSlackRunGateIf
	// finds no matching row and the stale click loses instead of reverting the anchor.
	casFail bool
}

func (f *fakeGateStore) GetConfirmedUserBySlackID(context.Context, pgtype.Text) (store.User, error) {
	return f.user, f.userErr
}
func (f *fakeGateStore) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	return f.anchor, f.anchorErr
}
func (f *fakeGateStore) ClearSlackRunGateIf(_ context.Context, arg store.ClearSlackRunGateIfParams) (store.SlackRunMessage, error) {
	f.gateCleared = append(f.gateCleared, arg)
	f.gateSet = append(f.gateSet, gateClearRec{RunID: arg.RunID, ChannelID: arg.ChannelID, RootTs: arg.RootTs})
	return store.SlackRunMessage{}, nil
}
func (f *fakeGateStore) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	if f.deliveryFn != nil {
		return f.deliveryFn()
	}
	if f.noDelivery {
		return pgtype.Text{}, pgx.ErrNoRows
	}
	if f.delivery.Valid {
		return f.delivery, nil
	}
	return pgtype.Text{String: "Uowner", Valid: true}, nil
}
func (f *fakeGateStore) SetSlackRunGateIf(_ context.Context, arg store.SetSlackRunGateIfParams) (store.SlackRunMessage, error) {
	f.gateSetIf = append(f.gateSetIf, arg)
	if f.casFail {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	return store.SlackRunMessage{}, nil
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
	submitted  []submittedInput
	approvals  []submittedApproval
	answers    []submittedAnswer
	submitErr  error
	approveErr error
	answerErr  error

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

	// onSubmit runs inside SubmitApproval/SubmitInput, to model another writer acting while
	// the press is in flight.
	onSubmit func()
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
	text          string
}

func (f *fakeSubmitter) GetRun(context.Context, uuid.UUID, uuid.UUID) (store.Run, error) {
	return f.run, f.runErr
}
func (f *fakeSubmitter) SubmitInput(_ context.Context, userID, runID uuid.UUID, kind, body string, expected *int64) error {
	f.submitted = append(f.submitted, submittedInput{userID, runID, kind, body, expected})
	if f.onSubmit != nil {
		f.onSubmit()
	}
	if f.revisionRefused(expected) {
		return ErrGateRevisionMismatch
	}
	return f.submitErr
}
func (f *fakeSubmitter) SubmitApproval(_ context.Context, userID, runID uuid.UUID, source string, expected *int64) error {
	f.approvals = append(f.approvals, submittedApproval{userID, runID, source, expected})
	if f.onSubmit != nil {
		f.onSubmit()
	}
	if f.revisionRefused(expected) {
		return ErrGateRevisionMismatch
	}
	return f.approveErr
}
func (f *fakeSubmitter) SubmitAnswer(_ context.Context, userID, runID uuid.UUID, questionID, text string) error {
	f.answers = append(f.answers, submittedAnswer{userID, runID, questionID, text})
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

// The approve id encodes the agent source (PRD #37 M7), from a closed set: repo,
// own, and the legacy/no-roster id → own. Each resolves the gate on success.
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
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
			sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
			fp := &fakePoster{}
			g := NewGatekeeper(gs, sub, fp, nil)

			g.HandleBlockAction(context.Background(), gateAction(tc.actionID, runID))

			if len(sub.approvals) != 1 || sub.approvals[0].source != tc.want ||
				sub.approvals[0].userID != user.ID || sub.approvals[0].runID != runID {
				t.Fatalf("approve must submit source %q for the resolved user+run: %+v", tc.want, sub.approvals)
			}
			if len(sub.submitted) != 0 {
				t.Fatalf("approve goes through SubmitApproval, not SubmitInput: %+v", sub.submitted)
			}
			if len(gs.gateSet) != 1 || gs.gateSet[0].GateTs.Valid || gs.gateSet[0].GateState.Valid {
				t.Fatalf("approve must clear the gate anchor: %+v", gs.gateSet)
			}
			if len(fp.updateBlocks) != 1 || len(fp.updateBlocks[0].actionIDs) != 0 ||
				!strings.Contains(strings.ToLower(fp.updateBlocks[0].sectionText), "approved") {
				t.Fatalf("gate message must be edited button-free to an approved state: %+v", fp.updateBlocks)
			}
		})
	}
}

// A source the server rejects (ErrSelectionRejected — the roster changed under the
// button, e.g. a requeue re-detected an empty roster) leaves the gate OPEN with an
// ephemeral: no clear, no resolve edit, and the presser can retry from uzi.
func TestGatekeeperApproveRejectedLeavesGateOpen(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
	sub := &fakeSubmitter{run: awaitingRun(runID, user.ID), approveErr: ErrSelectionRejected}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateApproveRepo, runID))

	if len(sub.approvals) != 1 || sub.approvals[0].source != "repo" {
		t.Fatalf("the approve must have been attempted: %+v", sub.approvals)
	}
	if len(gs.gateSet) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a rejected selection must leave the gate OPEN (no clear, no resolve): gate=%v edits=%v", gs.gateSet, fp.updateBlocks)
	}
	if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "no longer valid") {
		t.Fatalf("a rejected selection must get a retry ephemeral: %+v", fp.ephemerals)
	}
}

func TestGatekeeperApprovePlanRevisionPendingLeavesGateOpen(t *testing.T) {
	for _, actionID := range []string{ActionGateApprove, ActionGateApproveOwn, ActionGateApproveRepo} {
		t.Run(actionID, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
			sub := &fakeSubmitter{
				run:        awaitingRun(runID, user.ID),
				approveErr: fmt.Errorf("submit: %w", ErrPlanRevisionPending),
			}
			fp := &fakePoster{}
			g := NewGatekeeper(gs, sub, fp, nil)

			g.HandleBlockAction(context.Background(), gateAction(actionID, runID))

			if len(sub.approvals) != 1 || sub.approvals[0].runID != runID || sub.approvals[0].userID != user.ID {
				t.Fatalf("approval was not attempted for the owner/run: %+v", sub.approvals)
			}
			if len(gs.gateSet) != 0 || len(gs.gateSetIf) != 0 || len(fp.updateBlocks) != 0 {
				t.Fatalf("pending feedback must preserve the gate: clears=%v transitions=%v edits=%v", gs.gateSet, gs.gateSetIf, fp.updateBlocks)
			}
			if len(fp.ephemerals) != 1 {
				t.Fatalf("want one owner notice: %+v", fp.ephemerals)
			}
			for _, hint := range []string{"feedback must finish or be replaced", "cancel", "reject", "revision limit", "Approval cannot resume an expired revision"} {
				if !strings.Contains(fp.ephemerals[0].text, hint) {
					t.Errorf("notice %q missing %q", fp.ephemerals[0].text, hint)
				}
			}
		})
	}
}

func TestGatekeeperRejectEntersRejectPending(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
	sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateReject, runID))

	if len(sub.submitted) != 0 {
		t.Fatalf("plain Reject must NOT submit yet (it awaits a reason): %+v", sub.submitted)
	}
	// The transition is a generation-guarded compare-and-swap (PRD #41 Decision 10d),
	// expecting the anchor to still show THIS open gate.
	if len(gs.gateSetIf) != 1 || gs.gateSetIf[0].GateState.String != gateStateRejectPending ||
		gs.gateSetIf[0].ExpectedGateTs.String != "gts" || gs.gateSetIf[0].ExpectedGateState.String != gateStateOpen {
		t.Fatalf("Reject must CAS to reject_pending expecting the open gate: %+v", gs.gateSetIf)
	}
	if len(gs.gateSet) != 0 {
		t.Fatalf("Reject transition must not use the unconditional gate clear: %+v", gs.gateSet)
	}
	if len(fp.updateBlocks) != 1 || !containsID(fp.updateBlocks[0].actionIDs, ActionGateRejectNoReason) {
		t.Fatalf("Reject must edit the gate to offer 'Reject without reason': %+v", fp.updateBlocks)
	}
}

func TestGatekeeperRejectNoReasonSubmitsAndResolves(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
	sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateRejectNoReason, runID))

	if len(sub.submitted) != 1 || sub.submitted[0].kind != "reject_plan" || sub.submitted[0].body != "" {
		t.Fatalf("reject-without-reason must submit reject_plan with an empty body: %+v", sub.submitted)
	}
	if len(gs.gateSet) != 1 || gs.gateSet[0].GateTs.Valid {
		t.Fatalf("reject-without-reason must clear the gate anchor: %+v", gs.gateSet)
	}
	if len(fp.updateBlocks) != 1 || len(fp.updateBlocks[0].actionIDs) != 0 ||
		!strings.Contains(strings.ToLower(fp.updateBlocks[0].sectionText), "rejected") {
		t.Fatalf("gate message must be edited button-free to a rejected state: %+v", fp.updateBlocks)
	}
}

// Request changes parks the run in revise_pending (keeping gate_ts) and swaps the
// gate buttons for the "reply with what should change" affordance; nothing is
// submitted yet — the threaded reply carries the feedback (PRD #41 Decision 10).
func TestGatekeeperRequestChangesEntersRevisePending(t *testing.T) {
	runID, user := uuid.New(), store.User{ID: uuid.New()}
	gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
	sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	g.HandleBlockAction(context.Background(), gateAction(ActionGateRequestChanges, runID))

	if len(sub.submitted) != 0 {
		t.Fatalf("Request changes must NOT submit yet (it awaits the feedback reply): %+v", sub.submitted)
	}
	if len(gs.gateSetIf) != 1 || gs.gateSetIf[0].GateState.String != gateStateRevisePending ||
		gs.gateSetIf[0].ExpectedGateTs.String != "gts" || gs.gateSetIf[0].ExpectedGateState.String != gateStateOpen {
		t.Fatalf("Request changes must CAS to revise_pending expecting the open gate: %+v", gs.gateSetIf)
	}
	if len(gs.gateSet) != 0 {
		t.Fatalf("Request changes transition must not use the unconditional gate clear: %+v", gs.gateSet)
	}
	if len(fp.updateBlocks) != 1 || len(fp.updateBlocks[0].actionIDs) != 0 ||
		!strings.Contains(strings.ToLower(fp.updateBlocks[0].sectionText), "what should change") {
		t.Fatalf("Request changes must edit the gate to the revise-pending prompt: %+v", fp.updateBlocks)
	}
}

// The re-gate race (PRD #41 Decision 10d): a concurrent cross-surface re-gate advances
// the anchor between the supersede read and the transition write. The compare-and-swap
// then finds no matching row, so a stale Request-changes/Reject click LOSES — it must not
// edit the gate to a pending affordance (which would orphan the live gate) and instead
// tells the presser the gate was superseded. Without the CAS, the unconditional write
// reverted gate_ts to the stale message and bricked the Slack surface.
func TestGatekeeperTransitionLosesCASWhenSuperseded(t *testing.T) {
	for _, actionID := range []string{ActionGateReject, ActionGateRequestChanges} {
		t.Run(actionID, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			// Read still shows the clicked gate (supersede read passes), but the CAS loses.
			gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID), casFail: true}
			sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
			fp := &fakePoster{}
			g := NewGatekeeper(gs, sub, fp, nil)

			g.HandleBlockAction(context.Background(), gateAction(actionID, runID))

			if len(gs.gateSetIf) != 1 {
				t.Fatalf("the transition must attempt exactly one CAS: %+v", gs.gateSetIf)
			}
			if len(sub.submitted) != 0 || len(gs.gateSet) != 0 {
				t.Fatalf("a lost CAS must not submit or clobber the anchor: submitted=%+v gateSet=%+v", sub.submitted, gs.gateSet)
			}
			if len(fp.updateBlocks) != 0 {
				t.Fatalf("a lost CAS must not edit the gate to a pending affordance: %+v", fp.updateBlocks)
			}
			if len(fp.ephemerals) != 1 || !strings.Contains(strings.ToLower(fp.ephemerals[0].text), "superseded") {
				t.Fatalf("a lost CAS must tell the presser the gate was superseded: %+v", fp.ephemerals)
			}
		})
	}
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
	fp := &fakePoster{}
	g := NewGatekeeper(gs, sub, fp, nil)

	// Reject on the stale (superseded) card.
	g.HandleBlockAction(context.Background(), gateAction(ActionGateReject, runID))

	if len(sub.submitted) != 0 || len(gs.gateSet) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a superseded click must not submit, edit, or write the gate: submitted=%v gate=%v edits=%v",
			sub.submitted, gs.gateSet, fp.updateBlocks)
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

	if len(sub.submitted) != 0 || len(gs.gateSet) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a stale click must not submit, edit, or write the gate: submitted=%v gate=%v edits=%v",
			sub.submitted, gs.gateSet, fp.updateBlocks)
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

	if len(sub.submitted) != 0 || len(gs.gateSet) != 0 || len(fp.ephemerals) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("non-gate actions / empty actor must be inert: submitted=%v gate=%v eph=%v edits=%v",
			sub.submitted, gs.gateSet, fp.ephemerals, fp.updateBlocks)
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

func containsID(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// revisionAnchor is openGateAnchor stamped with the PRD #1795 M5 card revision.
func revisionAnchor(runID uuid.UUID, rev int64) store.SlackRunMessage {
	a := openGateAnchor(runID)
	a.GateRevision = pgtype.Int8{Int64: rev, Valid: true}
	return a
}

// A click on the live card carries the revision the card was stamped with (PRD #1795 M5),
// for every verdict the click itself submits: each approve source and reject-without-reason.
func TestGatekeeperClickPassesCardRevision(t *testing.T) {
	for _, actionID := range []string{ActionGateApprove, ActionGateApproveOwn, ActionGateApproveRepo, ActionGateRejectNoReason} {
		t.Run(actionID, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			gs := &fakeGateStore{user: user, anchor: revisionAnchor(runID, 7)}
			sub := &fakeSubmitter{run: awaitingRun(runID, user.ID), currentGateRevision: 7}
			fp := &fakePoster{}
			g := NewGatekeeper(gs, sub, fp, nil)

			g.HandleBlockAction(context.Background(), gateAction(actionID, runID))

			if len(fp.ephemerals) != 0 || len(gs.gateSet) != 1 {
				t.Fatalf("a matching revision must be accepted and resolve the gate: eph=%+v set=%+v", fp.ephemerals, gs.gateSet)
			}
			var got []*int64
			for _, a := range sub.approvals {
				got = append(got, a.expected)
			}
			for _, s := range sub.submitted {
				got = append(got, s.expected)
			}
			if len(got) != 1 || got[0] == nil || *got[0] != 7 {
				t.Fatalf("the click must submit exactly one verdict carrying the card's revision 7: approvals=%+v submitted=%+v", sub.approvals, sub.submitted)
			}
		})
	}
}

// A legacy card (anchor gate_revision NULL: posted before revisions existed) sends NO expected
// revision, keeping the pre-#1795 unbound verdict.
func TestGatekeeperLegacyCardSendsNoRevision(t *testing.T) {
	for _, actionID := range []string{ActionGateApproveRepo, ActionGateRejectNoReason} {
		t.Run(actionID, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			gs := &fakeGateStore{user: user, anchor: openGateAnchor(runID)}
			sub := &fakeSubmitter{run: awaitingRun(runID, user.ID)}
			g := NewGatekeeper(gs, sub, &fakePoster{}, nil)

			g.HandleBlockAction(context.Background(), gateAction(actionID, runID))

			if len(sub.approvals)+len(sub.submitted) != 1 {
				t.Fatalf("the click must submit one verdict: approvals=%+v submitted=%+v", sub.approvals, sub.submitted)
			}
			for _, a := range sub.approvals {
				if a.expected != nil {
					t.Fatalf("a legacy card must send no expected revision, got %d", *a.expected)
				}
			}
			for _, s := range sub.submitted {
				if s.expected != nil {
					t.Fatalf("a legacy card must send no expected revision, got %d", *s.expected)
				}
			}
		})
	}
}

// The server refusing the card's revision (a newer plan was presented before the notifier
// re-carded) answers the superseded notice: the refused call is the only submit, the gate is
// neither cleared nor edited, and no success is shown.
func TestGatekeeperRevisionMismatchAnswersSuperseded(t *testing.T) {
	for _, actionID := range []string{ActionGateApproveOwn, ActionGateRejectNoReason} {
		t.Run(actionID, func(t *testing.T) {
			runID, user := uuid.New(), store.User{ID: uuid.New()}
			gs := &fakeGateStore{user: user, anchor: revisionAnchor(runID, 3)}
			// The server is already at revision 4; the card shows revision 3.
			sub := &fakeSubmitter{run: awaitingRun(runID, user.ID), currentGateRevision: 4}
			fp := &fakePoster{}
			g := NewGatekeeper(gs, sub, fp, nil)

			g.HandleBlockAction(context.Background(), gateAction(actionID, runID))

			if len(sub.approvals)+len(sub.submitted) != 1 {
				t.Fatalf("only the refused call may be submitted: approvals=%+v submitted=%+v", sub.approvals, sub.submitted)
			}
			if len(gs.gateSet) != 0 || len(gs.gateSetIf) != 0 || len(fp.updateBlocks) != 0 {
				t.Fatalf("a refused verdict must not resolve or edit the gate: set=%v setIf=%v edits=%v", gs.gateSet, gs.gateSetIf, fp.updateBlocks)
			}
			if len(fp.ephemerals) != 1 || fp.ephemerals[0].text != gateSupersededText {
				t.Fatalf("a refused verdict must answer the superseded notice: %+v", fp.ephemerals)
			}
		})
	}
}

// gateClearRec is the NULL gate write a ClearSlackRunGateIf makes, recorded by the fake.
type gateClearRec struct {
	RunID             uuid.UUID
	ChannelID, RootTs string
	GateTs, GateState pgtype.Text
}
