package slacksvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type fakeNotifStore struct {
	receipt       store.AnswerSubmissionReceipt
	receiptErr    error
	receiptAsked  []store.GetAnswerSubmissionReceiptParams
	codexCurrent  bool
	codexErr      error
	codexAsked    []store.IsCodexEarlyResetCurrentParams
	weeklyAsked   []store.IsCodexWeeklyWarningCurrentParams
	rc            store.GetSlackRunContextRow
	crossCheckRun store.Run
	// Gated plan cross-check summary (PRD #3708): nil + nil error models no row.
	ccSummary      *store.GetLatestPlanCrossCheckSummaryRow
	ccSummaryErr   error
	ccSummaryAsked []store.GetLatestPlanCrossCheckSummaryParams
	// Code cross-check summary (issue #3813): nil + nil error models no row.
	codeCC      *store.CrossCheck
	codeCCErr   error
	codeCCAsked []store.GetCodeCrossCheckForOwnerParams
	pubSide     *store.RunPublicationResume
	pubSideErr  error
	runErr      error
	rcErr       error
	delivery    pgtype.Text
	deliveryErr error
	msg         store.SlackRunMessage
	msgErr      error
	upserted    []store.InsertSlackRunAnchorParams
	// gateSet records every gate CLEAR (ClearSlackRunGateIf, ClearSlackRunGateUnclaimed and
	// ClearSlackRunGateObserved) as the NULL gate write it makes, so the older assertions about
	// "the gate was cleared" read unchanged; gateCleared keeps the bound ClearSlackRunGateIf was
	// made with (PRD #4845).
	gateSet     []gateClearRec
	gateCleared []store.ClearSlackRunGateIfParams
	insertErr   error
	invalidated []store.InvalidateSlackRunDeliveryParams
	swapped     []store.SwapSlackRunAnchorParams
	gateSetGen  []store.SetSlackRunGateGenUnclaimedParams
	// gateGenErr / gateClearErr fail the unclaimed re-card CAS and clear (pgx.ErrNoRows models a
	// refused fence: a newer card won, or a claim holds the anchor).
	gateGenErr   error
	gateClearErr error
	// onGateClear runs at the start of ClearSlackRunGateObserved (before the fence is checked).
	onGateClear func()
	// onGateGen runs when the re-card write is attempted, before it answers: a hook for
	// asserting what had already been edited at that point.
	onGateGen    func()
	planCount    int64
	planCountErr error
	// PRD #88 M3: the latest kind='question' payload and the anchor write recording
	// which question the thread already carries. A nil question with no error models
	// "no row" the way the generated :one query surfaces it.
	question        []byte
	questionErr     error
	questionSet     []store.SetSlackRunQuestionParams
	questionCleared []store.ClearSlackRunQuestionIfParams
	// PRD #122 M4: the milestone thread-line dedup writes. Each SetSlackRunMilestoneNotified
	// call is captured so a test can assert the advanced count was recorded (or that a
	// deduped/no-milestone report recorded nothing).
	milestoneSet []store.SetSlackRunMilestoneNotifiedParams
	// PRD #1116: the usage-limit park anchor writes. Each set/clear is captured so a
	// later milestone's test can assert the park marker was stamped/consumed. The fake
	// is STATEFUL for this column (unlike the other static setters): SetSlackRunLimitPause
	// writes msg.LimitPausedAt and ClearSlackRunLimitPause NULLs it only on a matching
	// value, mirroring the live compare-and-swap — this is what lets a park→running
	// sequence flow through handle across events (criteria 2 and 3 can't be driven by a
	// static row). clearErr injects a non-ErrNoRows failure to exercise the log path.
	limitPauseSet []store.SetSlackRunLimitPauseParams
	limitPauseClr []store.ClearSlackRunLimitPauseParams
	clearErr      error
	// PRD #191 M2b: the repo-less chat context the notifier falls back to. chatCtxErr
	// defaults to pgx.ErrNoRows via the method below when no row is staged, modelling a
	// non-chat run.
	chatCtx    store.GetSlackChatContextRow
	chatCtxSet bool
	chatCtxErr error
	// PRD #1247 M9 (D14): the credential-switch evidence for the resume DM. A nil payload with no
	// error models "no switch this cycle" (pgx.ErrNoRows), the same way `question` does. credSwitchArgs
	// captures each call so a test can assert the park-cycle `since` anchor was passed.
	credSwitch     []byte
	credSwitchErr  error
	credSwitchArgs []store.GetLatestCredentialSwitchSinceParams
	// PRD #1732 D13: the dispatch-time credential re-check. A nil secret with no error
	// models "no row" (deleted, or another owner's); secretAsked captures the scoped read.
	secret      *store.GetSecretEnablementRow
	secretErr   error
	secretAsked []store.GetSecretEnablementParams
	// Issue #1675: MarkNotificationSlackDelivered calls, in order; markErr fails each.
	pruned          []store.PruneNotificationsForUserParams
	pruneErr        error
	settlementOrder []string
	marked          []uuid.UUID
	markErr         error
	// Spies for the judge run-label lookup: the ctx each settle write received, every
	// GetSlackRunContext call, an optional hook that answers it, and the one run id it answers
	// (any other id is pgx.ErrNoRows) when rcID is set. All zero for every older test.
	markCtxs  []context.Context
	pruneCtxs []context.Context
	rcAsked   []rcAsk
	rcHook    func(ctx context.Context, id uuid.UUID) (store.GetSlackRunContextRow, error)
	rcID      uuid.UUID
}

// rcAsk is one GetSlackRunContext call the fake saw.
type rcAsk struct {
	ctx context.Context
	id  uuid.UUID
}

func (f *fakeNotifStore) MarkNotificationSlackDelivered(ctx context.Context, id uuid.UUID) error {
	f.markCtxs = append(f.markCtxs, ctx)
	f.settlementOrder = append(f.settlementOrder, "stamp")
	f.marked = append(f.marked, id)
	return f.markErr
}

func (f *fakeNotifStore) PruneNotificationsForUser(ctx context.Context, a store.PruneNotificationsForUserParams) (int64, error) {
	f.pruneCtxs = append(f.pruneCtxs, ctx)
	f.settlementOrder = append(f.settlementOrder, "prune")
	f.pruned = append(f.pruned, a)
	return 0, f.pruneErr
}

func (f *fakeNotifStore) GetSecretEnablement(_ context.Context, arg store.GetSecretEnablementParams) (store.GetSecretEnablementRow, error) {
	f.secretAsked = append(f.secretAsked, arg)
	if f.secretErr != nil {
		return store.GetSecretEnablementRow{}, f.secretErr
	}
	if f.secret == nil {
		return store.GetSecretEnablementRow{}, pgx.ErrNoRows
	}
	return *f.secret, nil
}

func (f *fakeNotifStore) GetRunByID(context.Context, uuid.UUID) (store.Run, error) {
	if f.runErr != nil {
		return store.Run{}, f.runErr
	}
	return f.crossCheckRun, nil
}

// GetLatestPlanCrossCheckSummary models the :one query: with no staged row it
// returns pgx.ErrNoRows (never checked). ccSummaryAsked captures the scoped read.
func (f *fakeNotifStore) GetLatestPlanCrossCheckSummary(_ context.Context, arg store.GetLatestPlanCrossCheckSummaryParams) (store.GetLatestPlanCrossCheckSummaryRow, error) {
	f.ccSummaryAsked = append(f.ccSummaryAsked, arg)
	if f.ccSummaryErr != nil {
		return store.GetLatestPlanCrossCheckSummaryRow{}, f.ccSummaryErr
	}
	if f.ccSummary == nil {
		return store.GetLatestPlanCrossCheckSummaryRow{}, pgx.ErrNoRows
	}
	return *f.ccSummary, nil
}

// GetCodeCrossCheckForOwner models the :one owner-bound read: with no staged row it
// returns pgx.ErrNoRows (not recorded). codeCCAsked captures the scoped read.
func (f *fakeNotifStore) GetCodeCrossCheckForOwner(_ context.Context, arg store.GetCodeCrossCheckForOwnerParams) (store.CrossCheck, error) {
	f.codeCCAsked = append(f.codeCCAsked, arg)
	if f.codeCCErr != nil {
		return store.CrossCheck{}, f.codeCCErr
	}
	if f.codeCC == nil {
		return store.CrossCheck{}, pgx.ErrNoRows
	}
	return *f.codeCC, nil
}

// GetActivePublicationResume models the run's active publication intent (issue #1324): a nil
// pubSide with no error is "no active intent" (pgx.ErrNoRows).
func (f *fakeNotifStore) GetActivePublicationResume(context.Context, uuid.UUID) (store.RunPublicationResume, error) {
	if f.pubSideErr != nil {
		return store.RunPublicationResume{}, f.pubSideErr
	}
	if f.pubSide == nil {
		return store.RunPublicationResume{}, pgx.ErrNoRows
	}
	return *f.pubSide, nil
}

func (f *fakeNotifStore) GetSlackRunContext(ctx context.Context, id uuid.UUID) (store.GetSlackRunContextRow, error) {
	f.rcAsked = append(f.rcAsked, rcAsk{ctx, id})
	if f.rcHook != nil {
		return f.rcHook(ctx, id)
	}
	if f.rcID != uuid.Nil && id != f.rcID {
		return store.GetSlackRunContextRow{}, pgx.ErrNoRows
	}
	return f.rc, f.rcErr
}
func (f *fakeNotifStore) GetSlackChatContext(context.Context, uuid.UUID) (store.GetSlackChatContextRow, error) {
	if f.chatCtxErr != nil {
		return store.GetSlackChatContextRow{}, f.chatCtxErr
	}
	if !f.chatCtxSet {
		return store.GetSlackChatContextRow{}, pgx.ErrNoRows // not a chat run
	}
	return f.chatCtx, nil
}
func (f *fakeNotifStore) GetSlackDeliveryForUser(context.Context, uuid.UUID) (pgtype.Text, error) {
	return f.delivery, f.deliveryErr
}
func (f *fakeNotifStore) GetAnswerSubmissionReceipt(_ context.Context, arg store.GetAnswerSubmissionReceiptParams) (store.AnswerSubmissionReceipt, error) {
	f.receiptAsked = append(f.receiptAsked, arg)
	if f.receiptErr == nil && f.receipt.QuestionID == "" {
		return store.AnswerSubmissionReceipt{}, pgx.ErrNoRows // no receipt staged: not submitted
	}
	return f.receipt, f.receiptErr
}
func (f *fakeNotifStore) GetSlackRunMessage(context.Context, uuid.UUID) (store.SlackRunMessage, error) {
	return f.msg, f.msgErr
}
func (f *fakeNotifStore) InsertSlackRunAnchor(_ context.Context, arg store.InsertSlackRunAnchorParams) (store.SlackRunMessage, error) {
	f.upserted = append(f.upserted, arg)
	if f.insertErr != nil {
		return store.SlackRunMessage{}, f.insertErr
	}
	return store.SlackRunMessage{RunID: arg.RunID, ChannelID: arg.ChannelID, RootTs: arg.RootTs}, nil
}
func (f *fakeNotifStore) ClearSlackRunGateIf(_ context.Context, arg store.ClearSlackRunGateIfParams) (store.SlackRunMessage, error) {
	f.gateCleared = append(f.gateCleared, arg)
	f.gateSet = append(f.gateSet, gateClearRec{RunID: arg.RunID, ChannelID: arg.ChannelID, RootTs: arg.RootTs})
	return store.SlackRunMessage{RunID: arg.RunID}, nil
}
func (f *fakeNotifStore) InvalidateSlackRunDelivery(_ context.Context, arg store.InvalidateSlackRunDeliveryParams) (store.SlackRunMessage, error) {
	f.invalidated = append(f.invalidated, arg)
	f.msg.DeliveryInvalidatedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	return f.msg, nil
}
func (f *fakeNotifStore) SwapSlackRunAnchor(_ context.Context, arg store.SwapSlackRunAnchorParams) (store.SlackRunMessage, error) {
	f.swapped = append(f.swapped, arg)
	// The SQL refuses an anchor a claim holds ('submitting') and keeps the decided revision.
	if f.msg.GateState.String == gateStateSubmitting {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	f.msg = store.SlackRunMessage{RunID: arg.RunID, ChannelID: arg.NewChannelID, RootTs: arg.NewRootTs, GateDecidedRevision: f.msg.GateDecidedRevision}
	return f.msg, nil
}
func (f *fakeNotifStore) ClearSlackRunGateUnclaimed(_ context.Context, runID uuid.UUID) (store.SlackRunMessage, error) {
	f.gateSet = append(f.gateSet, gateClearRec{RunID: runID})
	if f.gateClearErr != nil {
		return store.SlackRunMessage{}, f.gateClearErr
	}
	return store.SlackRunMessage{RunID: runID}, nil
}
func (f *fakeNotifStore) ClearSlackRunGateObserved(_ context.Context, arg store.ClearSlackRunGateObservedParams) (store.SlackRunMessage, error) {
	if f.onGateClear != nil {
		f.onGateClear() // a concurrent writer lands between the anchor read and the clear
	}
	if f.gateClearErr != nil {
		return store.SlackRunMessage{}, f.gateClearErr
	}
	// The SQL fence: the clear writes only while the anchor still holds the observed gate_ts and
	// gate_state, else no row.
	if f.msg.GateTs != arg.GateTs || f.msg.GateState != arg.GateState {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	f.gateSet = append(f.gateSet, gateClearRec{RunID: arg.RunID, ChannelID: arg.ChannelID, RootTs: arg.RootTs})
	f.msg.GateTs, f.msg.GateState = pgtype.Text{}, pgtype.Text{}
	return store.SlackRunMessage{RunID: arg.RunID}, nil
}
func (f *fakeNotifStore) SetSlackRunGateGenUnclaimed(_ context.Context, arg store.SetSlackRunGateGenUnclaimedParams) (store.SlackRunMessage, error) {
	if f.onGateGen != nil {
		f.onGateGen()
	}
	f.gateSetGen = append(f.gateSetGen, arg)
	if f.gateGenErr != nil {
		return store.SlackRunMessage{}, f.gateGenErr
	}
	// A landed write moves the stored anchor, so the delivery re-read the retire edits make sees
	// the new card (PRD #4845 M2).
	f.msg.GateTs, f.msg.GateState, f.msg.GateGeneration, f.msg.GateRevision = arg.GateTs, arg.GateState, arg.GateGeneration, arg.GateRevision
	return store.SlackRunMessage{RunID: arg.RunID, GateTs: arg.GateTs, GateState: arg.GateState, GateGeneration: arg.GateGeneration}, nil
}
func (f *fakeNotifStore) CountRunPlanMessages(context.Context, uuid.UUID) (int64, error) {
	return f.planCount, f.planCountErr
}
func (f *fakeNotifStore) GetLatestRunQuestion(context.Context, uuid.UUID) ([]byte, error) {
	if f.questionErr != nil {
		return nil, f.questionErr
	}
	if f.question == nil {
		return nil, pgx.ErrNoRows
	}
	return f.question, nil
}
func (f *fakeNotifStore) SetSlackRunQuestion(_ context.Context, arg store.SetSlackRunQuestionParams) (store.SlackRunMessage, error) {
	f.questionSet = append(f.questionSet, arg)
	f.msg.QuestionID, f.msg.QuestionTs, f.msg.QuestionDigest = arg.QuestionID, arg.QuestionTs, arg.QuestionDigest
	return store.SlackRunMessage{RunID: arg.RunID, QuestionID: arg.QuestionID, QuestionTs: arg.QuestionTs, QuestionDigest: arg.QuestionDigest}, nil
}
func (f *fakeNotifStore) ClearSlackRunQuestionIf(_ context.Context, arg store.ClearSlackRunQuestionIfParams) (store.SlackRunMessage, error) {
	f.questionCleared = append(f.questionCleared, arg)
	m := f.msg
	if m.ChannelID != arg.ChannelID || m.RootTs != arg.RootTs || m.DeliveryInvalidatedAt.Valid ||
		!m.QuestionID.Valid || m.QuestionID.String != arg.QuestionID || !m.QuestionTs.Valid || m.QuestionTs.String != arg.QuestionTs {
		return store.SlackRunMessage{}, pgx.ErrNoRows
	}
	f.msg.QuestionID, f.msg.QuestionTs, f.msg.QuestionDigest = pgtype.Text{}, pgtype.Text{}, pgtype.Text{}
	return f.msg, nil
}
func (f *fakeNotifStore) SetSlackRunMilestoneNotified(_ context.Context, arg store.SetSlackRunMilestoneNotifiedParams) (store.SlackRunMessage, error) {
	f.milestoneSet = append(f.milestoneSet, arg)
	return store.SlackRunMessage{RunID: arg.RunID, MilestonesNotifiedCompleted: arg.Count}, nil
}
func (f *fakeNotifStore) SetSlackRunLimitPause(_ context.Context, arg store.SetSlackRunLimitPauseParams) (store.SlackRunMessage, error) {
	f.limitPauseSet = append(f.limitPauseSet, arg)
	f.msg.LimitPausedAt = arg.At  // stateful: the next GetSlackRunMessage sees the marker
	f.msg.ParkKind = arg.ParkKind // stateful: the resume reads which park set it (PRD #1190)
	return f.msg, nil
}
func (f *fakeNotifStore) GetLatestCredentialSwitchSince(_ context.Context, arg store.GetLatestCredentialSwitchSinceParams) ([]byte, error) {
	f.credSwitchArgs = append(f.credSwitchArgs, arg)
	if f.credSwitchErr != nil {
		return nil, f.credSwitchErr
	}
	if f.credSwitch == nil {
		return nil, pgx.ErrNoRows
	}
	return f.credSwitch, nil
}
func (f *fakeNotifStore) ClearSlackRunLimitPause(_ context.Context, arg store.ClearSlackRunLimitPauseParams) (store.SlackRunMessage, error) {
	f.limitPauseClr = append(f.limitPauseClr, arg)
	if f.clearErr != nil { // allow injecting a non-ErrNoRows failure
		return store.SlackRunMessage{}, f.clearErr
	}
	// Compare-and-swap: clear ONLY when the stored marker matches @at, else refuse with
	// pgx.ErrNoRows — the same semantics the live ClearSlackRunLimitPause query enforces
	// (proven in TestClearSlackRunLimitPauseLiveDB). Value-based match, not just Valid.
	if f.msg.LimitPausedAt.Valid && arg.At.Valid && f.msg.LimitPausedAt.Time.Equal(arg.At.Time) {
		f.msg.LimitPausedAt = pgtype.Timestamptz{} // NULL
		return f.msg, nil
	}
	return store.SlackRunMessage{}, pgx.ErrNoRows
}

type postCall struct{ channel, thread, text string }
type updateCall struct{ channel, ts, text string }
type blockCall struct {
	channel, thread, fallback string
	sectionText               string
	contextText               string
	actionIDs                 []string
	broadcast                 bool
}
type updateBlockCall struct {
	channel, ts, fallback string
	sectionText           string
	contextText           string
	actionIDs             []string
}
type ephemeralCall struct{ channel, user, text string }
type reactionCall struct{ channel, ts, emoji string }
type deleteCall struct{ channel, ts string }

type fakePoster struct {
	dmChannel string
	// updateRaw holds each UpdateBlocks call's blocks, for tests that read button values.
	updateRaw [][]slack.Block
	// blocksRaw holds each PostBlocks call's blocks, for tests that must inspect what was posted.
	blocksRaw [][]slack.Block
	// blocksCtxs holds the ctx of each PostBlocks call, for tests that assert which context posted.
	blocksCtxs   []context.Context
	posts        []postCall
	updates      []updateCall
	blocks       []blockCall
	updateBlocks []updateBlockCall
	ephemerals   []ephemeralCall
	reactions    []reactionCall
	deletes      []deleteCall
	deleteErr    error
	// updateErr fails only UpdateBlocks (after recording it), unlike postErr which fails every call.
	updateErr error
	// dmFor maps a Slack user id to its DM channel; an id with no entry opens dmChannel.
	dmFor     map[string]string
	openCalls int
	// blocksErr, when set, decides per PostBlocks call whether it fails (after being
	// recorded, like postErr).
	blocksErr func(c blockCall) error
	openErr   error
	postErr   error
	tsSeq     int
	// emailToID maps an email to a Slack id for LookupUserByEmail; a miss returns
	// lookupErr (defaulting to a not-found-style error).
	emailToID map[string]string
	lookupErr error
}

// blockSummary flattens a Block Kit slice to (button action ids, concatenated
// section text) so tests can assert what a message carries without deep matching.
func blockSummary(blks []slack.Block) ([]string, string) {
	ids := []string{}
	section := ""
	for _, b := range blks {
		switch bl := b.(type) {
		case *slack.ActionBlock:
			if bl.Elements != nil {
				for _, el := range bl.Elements.ElementSet {
					if btn, ok := el.(*slack.ButtonBlockElement); ok {
						ids = append(ids, btn.ActionID)
					}
				}
			}
		case *slack.SectionBlock:
			if bl.Text != nil {
				section += bl.Text.Text
			}
		}
	}
	return ids, section
}

// findUpdateBlock returns the first UpdateBlocks call recorded at ts. Since PRD #268
// M2 the run-status root is edited via UpdateBlocks, so the root edit shares
// fp.updateBlocks with the gate edits — a test that wants a specific edit locates it
// by ts rather than by position.
func findUpdateBlock(calls []updateBlockCall, ts string) (updateBlockCall, bool) {
	for _, c := range calls {
		if c.ts == ts {
			return c, true
		}
	}
	return updateBlockCall{}, false
}

func (p *fakePoster) OpenDM(_ context.Context, slackUserID string) (string, error) {
	p.openCalls++
	if ch, ok := p.dmFor[slackUserID]; ok {
		return ch, p.openErr
	}
	if p.dmChannel == "" {
		p.dmChannel = "D1"
	}
	return p.dmChannel, p.openErr
}
func (p *fakePoster) DeleteMessage(_ context.Context, ch, ts string) error {
	p.deletes = append(p.deletes, deleteCall{ch, ts})
	return p.deleteErr
}
func (p *fakePoster) Post(_ context.Context, ch, thread, text string) (string, error) {
	p.posts = append(p.posts, postCall{ch, thread, text})
	p.tsSeq++
	return fmt.Sprintf("ts%d", p.tsSeq), p.postErr
}
func (p *fakePoster) Update(_ context.Context, ch, ts, text string) error {
	p.updates = append(p.updates, updateCall{ch, ts, text})
	return nil
}
func (p *fakePoster) PostBlocks(ctx context.Context, ch, thread, fallback string, blks []slack.Block) (string, error) {
	p.blocksCtxs = append(p.blocksCtxs, ctx)
	return p.recordBlocks(ch, thread, fallback, blks, false)
}

// PostThreadBroadcast records in the same log and kind as PostBlocks, with the broadcast flag set.
func (p *fakePoster) PostThreadBroadcast(_ context.Context, ch, thread, fallback string, blks []slack.Block) (string, error) {
	return p.recordBlocks(ch, thread, fallback, blks, true)
}

func (p *fakePoster) recordBlocks(ch, thread, fallback string, blks []slack.Block, broadcast bool) (string, error) {
	ids, sectionText := blockSummary(blks)
	call := blockCall{channel: ch, thread: thread, fallback: fallback, sectionText: sectionText, contextText: contextText(blks), actionIDs: ids, broadcast: broadcast}
	p.blocks = append(p.blocks, call)
	p.blocksRaw = append(p.blocksRaw, blks)
	p.tsSeq++
	if p.blocksErr != nil {
		if err := p.blocksErr(call); err != nil {
			return fmt.Sprintf("ts%d", p.tsSeq), err
		}
	}
	return fmt.Sprintf("ts%d", p.tsSeq), p.postErr
}
func (p *fakePoster) UpdateBlocks(_ context.Context, ch, ts, fallback string, blks []slack.Block) error {
	ids, sectionText := blockSummary(blks)
	p.updateBlocks = append(p.updateBlocks, updateBlockCall{channel: ch, ts: ts, fallback: fallback, sectionText: sectionText, contextText: contextText(blks), actionIDs: ids})
	p.updateRaw = append(p.updateRaw, blks)
	if p.updateErr != nil {
		return p.updateErr
	}
	return p.postErr
}
func (p *fakePoster) PostEphemeral(_ context.Context, ch, user, text string) error {
	p.ephemerals = append(p.ephemerals, ephemeralCall{channel: ch, user: user, text: text})
	return p.postErr
}
func (p *fakePoster) AddReaction(_ context.Context, ch, ts, emoji string) error {
	p.reactions = append(p.reactions, reactionCall{channel: ch, ts: ts, emoji: emoji})
	return p.postErr
}
func (p *fakePoster) LookupUserByEmail(_ context.Context, email string) (string, error) {
	if id, ok := p.emailToID[email]; ok {
		return id, nil
	}
	if p.lookupErr != nil {
		return "", p.lookupErr
	}
	return "", errors.New("users_not_found")
}

func fixedBase(context.Context) (string, error) { return "https://uzi.example", nil }

func text8(v int64) pgtype.Int8 { return pgtype.Int8{Int64: v, Valid: true} }
func txt(s string) pgtype.Text  { return pgtype.Text{String: s, Valid: true} }

func baseRun(status string) store.GetSlackRunContextRow {
	return store.GetSlackRunContextRow{
		ID: uuid.New(), UserID: uuid.New(), Status: status,
		IssueIid: text8(42), IssueTitle: "Add the feature",
		PathWithNamespace: "grp/repo", WebUrl: "https://gitlab.example/grp/repo",
	}
}

func TestNotifierFirstTransitionPostsRoot(t *testing.T) {
	fs := &fakeNotifStore{rc: baseRun("running"), delivery: txt("U123"), msgErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: fs.rc.ID, status: "running"})

	if len(fp.blocks) != 1 || fp.blocks[0].thread != "" {
		t.Fatalf("want 1 top-level Block Kit post, got %+v", fp.blocks)
	}
	root := fp.blocks[0]
	// The section carries the glyph label + repo#iid + title; the deep link rides the
	// context block, not a trailing text line.
	for _, want := range []string{"Running", "grp/repo#42", "Add the feature"} {
		if !strings.Contains(root.sectionText, want) {
			t.Errorf("root section missing %q in %q", want, root.sectionText)
		}
	}
	for _, want := range []string{"/runs/" + fs.rc.ID.String(), "Open in uzi"} {
		if !strings.Contains(root.contextText, want) {
			t.Errorf("root context missing %q in %q", want, root.contextText)
		}
	}
	if want := "Running · grp/repo#42 — Add the feature"; root.fallback != want {
		t.Errorf("root fallback = %q, want %q", root.fallback, want)
	}
	if len(fs.upserted) != 1 || fs.upserted[0].ChannelID != "D1" || fs.upserted[0].RootTs != "ts1" {
		t.Errorf("anchor not recorded: %+v", fs.upserted)
	}
}

func TestNotifierEditsRootAndThreadsCompleted(t *testing.T) {
	rc := baseRun("completed")
	rc.MrIid = text8(7)
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U123"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "completed"})

	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || !strings.Contains(root.sectionText, "Completed") {
		t.Fatalf("root not edited to Completed: %+v", fp.updateBlocks)
	}
	if !strings.Contains(root.contextText, "MR !7") {
		t.Fatalf("root context missing the MR link: %q", root.contextText)
	}
	// PRD #268 M3: the terminal thread event is now a Block Kit post (family B).
	if len(fp.blocks) != 1 || fp.blocks[0].thread != "ts1" {
		t.Fatalf("want 1 threaded Block Kit event under ts1, got %+v", fp.blocks)
	}
	if !strings.Contains(fp.blocks[0].sectionText, "Completed") {
		t.Errorf("thread event section not Completed: %q", fp.blocks[0].sectionText)
	}
	if !strings.Contains(fp.blocks[0].contextText, "/-/merge_requests/7") {
		t.Errorf("thread event missing MR link: %q", fp.blocks[0].contextText)
	}
}

func TestNotifierForgejoRunSaysPullRequestAndUsesPersistedURL(t *testing.T) {
	// PRD #65 D2/D8: a Forgejo run's DM must read in Forgejo's vocabulary ("PR #7",
	// not "MR !7") and link the worker-persisted mr_web_url directly — the GitLab
	// `/-/merge_requests/` reconstruction is wrong for Forgejo.
	rc := baseRun("completed")
	rc.MrIid = text8(7)
	rc.ForgeType = "forgejo"
	rc.MrWebUrl = txt("https://forge.example/grp/repo/pulls/7")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U123"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "completed"})

	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || !strings.Contains(root.contextText, "PR #7") {
		t.Fatalf("root not edited to Forgejo completed: %+v", fp.updateBlocks)
	}
	if strings.Contains(root.contextText, "MR !7") {
		t.Errorf("Forgejo DM must not use GitLab's MR !N form: %q", root.contextText)
	}
	if len(fp.blocks) != 1 || !strings.Contains(fp.blocks[0].contextText, "/pulls/7") {
		t.Fatalf("thread event must link the persisted mr_web_url: %+v", fp.blocks)
	}
	if strings.Contains(fp.blocks[0].contextText, "/-/merge_requests/") {
		t.Errorf("Forgejo DM must not reconstruct a GitLab MR URL: %q", fp.blocks[0].contextText)
	}
}

// A worker-supplied mr_web_url that is not https must never become a rendered link
// (Go twin of the web's isHttpsUrl guard, PRD #65 D8).
func TestNotifierRejectsNonHTTPSMrWebURL(t *testing.T) {
	rc := baseRun("completed")
	rc.MrIid = text8(7)
	rc.ForgeType = "gitlab"
	rc.MrWebUrl = txt("javascript:alert(1)")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U123"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "completed"})

	if len(fp.blocks) != 1 {
		t.Fatalf("want 1 threaded event, got %+v", fp.blocks)
	}
	if strings.Contains(fp.blocks[0].contextText, "javascript:") {
		t.Errorf("a non-https mr_web_url must not be rendered: %q", fp.blocks[0].contextText)
	}
	// It falls back to the GitLab reconstruction (this row's forge is gitlab).
	if !strings.Contains(fp.blocks[0].contextText, "/-/merge_requests/7") {
		t.Errorf("want the GitLab reconstruction fallback: %q", fp.blocks[0].contextText)
	}
}

func TestNotifierDropsUnlinkedOwner(t *testing.T) {
	fs := &fakeNotifStore{rc: baseRun("running"), deliveryErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: fs.rc.ID, status: "running"})
	if len(fp.posts) != 0 || len(fp.updates) != 0 {
		t.Fatalf("unlinked owner must not receive any Slack call: posts=%v updates=%v", fp.posts, fp.updates)
	}
}

// TestNotifierSuppressesSelfImproveRunState: a self_improve run is repo-ful, so
// GetSlackRunContext returns a row (unlike a repo-less judge run, dropped as
// ErrNoRows) — its OWN state transition must still be suppressed from the run-state
// DM path (PRD #46 Decision 6). The owner is linked, so the only reason nothing posts
// is the kind skip.
func TestNotifierSuppressesSelfImproveRunState(t *testing.T) {
	rc := baseRun("completed")
	rc.Kind = "self_improve"
	fs := &fakeNotifStore{rc: rc, delivery: txt("U123")}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "completed"})
	if len(fp.posts) != 0 || len(fp.updates) != 0 {
		t.Fatalf("a self_improve run's own state must not post to the run-state DM path: posts=%v updates=%v", fp.posts, fp.updates)
	}
}

// crossCheckSuppressionCase stages one run of the given kind with a linked owner, so the
// only reason a cross_check child sends nothing is the kind skip (#3628). anchored
// stages an existing root DM, as for a child whose root was posted before the fix.
func crossCheckSuppressionCase(kind, status, health string, anchored bool) (*fakeNotifStore, *fakePoster) {
	rc := baseRun(status)
	rc.Kind = kind
	rc.Health = health
	fs := &fakeNotifStore{rc: rc, delivery: txt("U123")}
	if anchored {
		fs.msg = store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}
	} else {
		fs.msgErr = pgx.ErrNoRows
	}
	return fs, &fakePoster{dmChannel: "D1"}
}

func assertNoCrossCheckDM(t *testing.T, fs *fakeNotifStore, fp *fakePoster) {
	t.Helper()
	if len(fp.posts) != 0 || len(fp.updates) != 0 || len(fp.blocks) != 0 || len(fp.updateBlocks) != 0 {
		t.Fatalf("a cross_check child must send no DM: posts=%v updates=%v blocks=%+v updateBlocks=%+v",
			fp.posts, fp.updates, fp.blocks, fp.updateBlocks)
	}
	if len(fs.upserted) != 0 {
		t.Fatalf("a cross_check child must record no root anchor: %+v", fs.upserted)
	}
}

// TestNotifierSuppressesCrossCheckChildRunState: a cross_check child is repo-ful, so
// GetSlackRunContext returns a row; its own state transitions must still never post or
// edit a run-state DM (#3628, PRD #2149 D10: the parent's gate card carries it). The
// issue-kind control runs the same fixture with only the kind changed.
func TestNotifierSuppressesCrossCheckChildRunState(t *testing.T) {
	for _, status := range []string{"queued", "running", "failed", "completed"} {
		for _, anchored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/anchored=%v", status, anchored), func(t *testing.T) {
				fs, fp := crossCheckSuppressionCase("cross_check", status, "", anchored)
				n := NewNotifier(fs, fp, fixedBase, nil)
				n.handle(context.Background(), stateEvent{runID: fs.rc.ID, status: status})
				assertNoCrossCheckDM(t, fs, fp)
			})
			t.Run(fmt.Sprintf("issue-control/%s/anchored=%v", status, anchored), func(t *testing.T) {
				fs, fp := crossCheckSuppressionCase("issue", status, "", anchored)
				n := NewNotifier(fs, fp, fixedBase, nil)
				n.handle(context.Background(), stateEvent{runID: fs.rc.ID, status: status})
				if anchored {
					if _, ok := findUpdateBlock(fp.updateBlocks, "ts1"); !ok {
						t.Fatalf("an issue run's existing root must be edited: %+v", fp.updateBlocks)
					}
					return
				}
				if len(fp.blocks) == 0 || fp.blocks[0].thread != "" || len(fs.upserted) != 1 {
					t.Fatalf("an issue run must post its root: blocks=%+v upserted=%+v", fp.blocks, fs.upserted)
				}
			})
		}
	}
}

// TestNotifierHealthSuppressesCrossCheckChild: a health-flagged cross_check child is
// swept like any non-chat run, but handleHealth must neither create nor edit its root nor
// thread a nudge (#3628). The issue-kind control keeps the root + nudge.
func TestNotifierHealthSuppressesCrossCheckChild(t *testing.T) {
	ev := func(id uuid.UUID) healthEvent {
		return healthEvent{runID: id, health: "stalled", reason: "the agent stopped sending updates", nudge: true}
	}
	for _, anchored := range []bool{false, true} {
		t.Run(fmt.Sprintf("anchored=%v", anchored), func(t *testing.T) {
			fs, fp := crossCheckSuppressionCase("cross_check", "running", "stalled", anchored)
			n := NewNotifier(fs, fp, fixedBase, nil)
			n.handleHealth(context.Background(), ev(fs.rc.ID))
			assertNoCrossCheckDM(t, fs, fp)
		})
		t.Run(fmt.Sprintf("issue-control/anchored=%v", anchored), func(t *testing.T) {
			fs, fp := crossCheckSuppressionCase("issue", "running", "stalled", anchored)
			n := NewNotifier(fs, fp, fixedBase, nil)
			n.handleHealth(context.Background(), ev(fs.rc.ID))
			if anchored {
				if _, ok := findUpdateBlock(fp.updateBlocks, "ts1"); !ok {
					t.Fatalf("an issue run's root must be re-rendered: %+v", fp.updateBlocks)
				}
				if len(fp.blocks) != 1 || fp.blocks[0].thread != "ts1" {
					t.Fatalf("nudge not threaded under the root: %+v", fp.blocks)
				}
				return
			}
			if len(fp.blocks) != 2 || fp.blocks[0].thread != "" || fp.blocks[1].thread != "ts1" || len(fs.upserted) != 1 {
				t.Fatalf("an issue run must get its root + a threaded nudge: blocks=%+v upserted=%+v", fp.blocks, fs.upserted)
			}
		})
	}
}

func TestNotifierPublishStateNeverBlocks(t *testing.T) {
	// No drain goroutine: the queue fills and further calls must drop, not block.
	n := NewNotifier(&fakeNotifStore{}, &fakePoster{}, fixedBase, nil)
	done := make(chan struct{})
	go func() {
		for i := 0; i < notifierQueue+50; i++ {
			n.PublishState(uuid.New(), "running")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("PublishState blocked when the queue was full")
	}
}

// A forge-controlled issue title (and repo path) must not be able to smuggle a
// clickable spoofed link or a mention into the trusted bot DM: the dynamic fields
// are mrkdwn-escaped, while the real Open-in-uzi deep link stays raw.
func TestNotifierEscapesHostileTitleAndPath(t *testing.T) {
	rc := baseRun("running")
	rc.IssueTitle = "Fix bug <https://phishing.example|Open in uzi> ping <@U123>"
	rc.PathWithNamespace = "grp/<@channel>"
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msgErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.blocks) != 1 {
		t.Fatalf("want a Block Kit post, got %+v", fp.blocks)
	}
	// The hostile forge/model fields live in the section; they must appear only escaped.
	body := fp.blocks[0].sectionText
	if strings.Contains(body, "<https://phishing.example|Open in uzi>") {
		t.Errorf("raw spoofed link survived into the DM: %q", body)
	}
	if strings.Contains(body, "<@U123>") || strings.Contains(body, "<@channel>") {
		t.Errorf("raw mention survived into the DM: %q", body)
	}
	if !strings.Contains(body, "&lt;https://phishing.example|Open in uzi&gt;") || !strings.Contains(body, "&lt;@U123&gt;") {
		t.Errorf("hostile fields were not mrkdwn-escaped: %q", body)
	}
	// The genuine deep link (trusted base + uuid) must stay raw and clickable in context.
	if !strings.Contains(fp.blocks[0].contextText, "<https://uzi.example/runs/"+rc.ID.String()+"|Open in uzi>") {
		t.Errorf("legit deep link was broken by over-escaping: %q", fp.blocks[0].contextText)
	}
	// The fallback must never carry a raw hostile field either (it is parsed for mrkdwn).
	if strings.Contains(fp.blocks[0].fallback, "<@U123>") || strings.Contains(fp.blocks[0].fallback, "<https://phishing.example|Open in uzi>") {
		t.Errorf("fallback carried a raw hostile field: %q", fp.blocks[0].fallback)
	}
}

// The worker-originated failure reason is untrusted free text with no source-side
// length bound: the notifier escapes it AND caps its length.
func TestNotifierEscapesAndBoundsFailureReason(t *testing.T) {
	rc := baseRun("failed")
	rc.FailureReason = txt("boom <@U9> " + strings.Repeat("x", 600))
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "failed"})

	if len(fp.blocks) != 1 {
		t.Fatalf("want one threaded failure event, got %+v", fp.blocks)
	}
	// The reason rides its own FULL section (never a context element).
	evt := fp.blocks[0].sectionText
	if !strings.Contains(evt, "Failed") {
		t.Errorf("failure event missing the Failed head: %q", evt)
	}
	if strings.Contains(evt, "<@U9>") {
		t.Errorf("raw mention survived in the failure event: %q", evt)
	}
	if !strings.Contains(evt, "&lt;@U9&gt;") {
		t.Errorf("failure reason was not escaped: %q", evt)
	}
	if !strings.Contains(evt, "…") || strings.Contains(evt, strings.Repeat("x", 501)) {
		t.Errorf("failure reason was not length-bounded: %q", evt)
	}
	// The fallback also carries the escaped, bounded reason — never a raw model field.
	if strings.Contains(fp.blocks[0].fallback, "<@U9>") {
		t.Errorf("fallback carried a raw mention: %q", fp.blocks[0].fallback)
	}
}

// Entering awaiting_approval posts the gate message (Approve / Reject / Open)
// in-thread under the root and records gate_ts/gate_state='open' (PRD #25 M4).
func TestNotifierPostsGateOnAwaitingApproval(t *testing.T) {
	rc := baseRun("awaiting_approval")
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
		planCount: 1, // one plan version so far → generation 1
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	// No plan_md on the row → no plan-in-thread post, just the gate.
	if len(fp.blocks) != 1 || fp.blocks[0].thread != "ts1" {
		t.Fatalf("gate must post one Block Kit message in-thread under the root: %+v", fp.blocks)
	}
	ids := fp.blocks[0].actionIDs
	if len(ids) != 4 || ids[0] != ActionGateApprove || ids[1] != ActionGateRequestChanges || ids[2] != ActionGateReject || ids[3] != ActionGateOpen {
		t.Fatalf("gate buttons = %v, want [approve request_changes reject open]", ids)
	}
	if len(fs.gateSetGen) != 1 || fs.gateSetGen[0].GateState.String != gateStateOpen ||
		!fs.gateSetGen[0].GateTs.Valid || fs.gateSetGen[0].GateGeneration.Int32 != 1 {
		t.Fatalf("gate anchor not recorded open at generation 1: %+v", fs.gateSetGen)
	}
}

// A transient plan-count error must NOT fabricate a generation (PRD #41): the old
// storedGen+1 fallback would post the current (possibly pre-revision) plan and record a
// generation that later SWALLOWS the genuine re-gate. Skip this event instead — post
// nothing, advance nothing — and let a subsequent state event re-drive with a working
// count. The run is unaffected (Slack is best-effort; the web gate is canonical).
func TestNotifierSkipsGateOnCountError(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan\n1. do a thing")
	fs := &fakeNotifStore{
		rc:           rc,
		delivery:     txt("U1"),
		msg:          store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}, // gate closed
		planCountErr: fmt.Errorf("db hiccup"),
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(fp.blocks) != 0 {
		t.Fatalf("a count error must post no gate/plan Block Kit message: %+v", fp.blocks)
	}
	if len(fs.gateSetGen) != 0 {
		t.Fatalf("a count error must NOT advance/record a generation (no burn): %+v", fs.gateSetGen)
	}
}

// The gate depends on the worker flushing the `plan` run_message BEFORE it re-reports
// awaiting_approval (§343): a correctly-ordered gate always has currentGen>=1. A
// currentGen of 0 means the plan isn't flushed yet, so the notifier waits (posts no gate)
// rather than posting a gate with no plan — a no-op, not a drop.
func TestNotifierWaitsForPlanFlushWhenCountZero(t *testing.T) {
	rc := baseRun("awaiting_approval")
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}, // fresh anchor, gen 0
		planCount: 0,                                                                   // plan run_message not flushed yet → currentGen 0
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(fp.blocks) != 0 {
		t.Fatalf("currentGen==0 must not post a gate (wait for the plan flush): %+v", fp.blocks)
	}
	if len(fs.gateSetGen) != 0 {
		t.Fatalf("currentGen==0 must not record a generation: %+v", fs.gateSetGen)
	}
}

// The plan itself is posted into the thread at the gate (PRD #41 Decision 10 — Slack
// gate parity), keyed to the fresh-gate post, alongside the gate buttons.
func TestNotifierCrossCheckGateReason(t *testing.T) {
	for _, tc := range []struct {
		name, harness, want string
		required            bool
		reason              pgtype.Text
	}{
		{"actual claude", "claude", "model timeout", true, txt("model_timeout")},
		{"actual codex", "codex", "revise", true, txt("revise")},
		{"nil revision", "claude", "", true, pgtype.Text{}},
		{"cleared revision", "codex", "", true, txt("")},
		{"ordinary", "claude", "", false, txt("block")},
		{"required keeps worker unsupported text", "claude", "worker unsupported", true, txt("worker_unsupported")},
		{"unknown hostile", "codex", "future reason&lt;!channel&gt;", true, txt("future_reason\u202e\x1b\n<!channel>")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			fs := &fakeNotifStore{
				rc:            rc,
				crossCheckRun: store.Run{ID: rc.ID, PlanCrossCheckRequired: tc.required, Harness: tc.harness, PlanCrossCheckGateReason: tc.reason},
				delivery:      txt("U1"),
				msg:           store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
				planCount:     1,
			}
			fp := &fakePoster{dmChannel: "D1"}
			NewNotifier(fs, fp, fixedBase, nil).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if len(fp.blocks) != 1 {
				t.Fatalf("gate blocks = %+v", fp.blocks)
			}
			section := fp.blocks[0].sectionText
			if tc.want == "" {
				if strings.Contains(section, "Plan cross-check:") {
					t.Fatalf("invented gate reason: %q", section)
				}
			} else if !strings.Contains(section, "Plan cross-check: "+tc.want) {
				t.Fatalf("gate blocks = %+v, want cross-check reason %q", fp.blocks, tc.want)
			}
			if strings.ContainsAny(section, "\x1b\u202e") || strings.Contains(section, "<!channel>") || strings.Contains(section, "findings") {
				t.Fatalf("unsafe or excessive cross-check detail: %q", section)
			}
		})
	}
}

// A gated run (PRD #3708) shows the same one-line reason as a required run, under the
// shared rule: only a persisted reason is stated, never findings or lead responses, and
// an ordinary run still shows nothing.
func TestNotifierGatedCrossCheckGateLine(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		gated      bool
		reason     pgtype.Text
	}{
		{"gated block", "blocked", true, txt("blocked")},
		{"gated worker unsupported", "unavailable, not supported on this worker", true, txt("worker_unsupported")},
		{"gated no reason, never checked", "not checked", true, pgtype.Text{}},
		{"neither mode", "", false, txt("blocked")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			fs := &fakeNotifStore{
				rc:            rc,
				crossCheckRun: store.Run{ID: rc.ID, PlanCrossCheckGated: tc.gated, Harness: "claude", PlanCrossCheckGateReason: tc.reason},
				delivery:      txt("U1"),
				msg:           store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
				planCount:     1,
			}
			fp := &fakePoster{dmChannel: "D1"}
			NewNotifier(fs, fp, fixedBase, nil).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if len(fp.blocks) != 1 {
				t.Fatalf("gate blocks = %+v", fp.blocks)
			}
			section := fp.blocks[0].sectionText
			if tc.want == "" {
				if strings.Contains(section, "Plan cross-check:") {
					t.Fatalf("invented gate line: %q", section)
				}
			} else if !strings.Contains(section, "Plan cross-check: "+tc.want) {
				t.Fatalf("section %q, want cross-check line %q", section, tc.want)
			}
		})
	}
}

// A gated run with no gate reason states its outcome in one fixed line from the latest
// summary row: passed (approve, not historical), earlier version (historical), not
// checked (no row). A reason wins without a lookup; a lookup error posts no line and
// still posts the gate; a required run never looks up.
func TestNotifierGatedCrossCheckSummaryLine(t *testing.T) {
	row := func(verdict string, round int32, hist bool) *store.GetLatestPlanCrossCheckSummaryRow {
		return &store.GetLatestPlanCrossCheckSummaryRow{Verdict: verdict, Round: round, Historical: hist}
	}
	for _, tc := range []struct {
		name, want string
		gated      bool
		reason     pgtype.Text
		sum        *store.GetLatestPlanCrossCheckSummaryRow
		sumErr     error
		lookup     bool
	}{
		{"passed after 2 rounds", "Plan cross-check: passed after 2 rounds", true, pgtype.Text{}, row("approve", 2, false), nil, true},
		{"passed after 1 round", "Plan cross-check: passed after 1 round", true, txt(""), row("approve", 1, false), nil, true},
		{"historical approve", "Plan cross-check: checked an earlier version of this plan", true, pgtype.Text{}, row("approve", 2, true), nil, true},
		{"no rows", "Plan cross-check: not checked", true, pgtype.Text{}, nil, nil, true},
		{"non-approve verdict", "", true, pgtype.Text{}, row("revise", 1, false), nil, true},
		{"lookup error", "", true, pgtype.Text{}, nil, errors.New("db down"), true},
		{"reason wins, no lookup", "Plan cross-check: blocked", true, txt("blocked"), row("approve", 1, false), nil, false},
		{"not gated, no lookup", "", false, pgtype.Text{}, row("approve", 1, false), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			owner := uuid.New()
			fs := &fakeNotifStore{
				rc:            rc,
				crossCheckRun: store.Run{ID: rc.ID, UserID: owner, PlanCrossCheckGated: tc.gated, Harness: "claude", PlanCrossCheckGateReason: tc.reason},
				ccSummary:     tc.sum, ccSummaryErr: tc.sumErr,
				delivery:  txt("U1"),
				msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
				planCount: 1,
			}
			fp := &fakePoster{dmChannel: "D1"}
			NewNotifier(fs, fp, fixedBase, nil).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if len(fp.blocks) != 1 {
				t.Fatalf("gate must post exactly once: %+v", fp.blocks)
			}
			section := fp.blocks[0].sectionText
			if tc.want == "" && strings.Contains(section, "Plan cross-check:") {
				t.Fatalf("invented line: %q", section)
			}
			if tc.want != "" && !strings.Contains(section, tc.want) {
				t.Fatalf("section %q, want %q", section, tc.want)
			}
			if n := strings.Count(section, "Plan cross-check:"); n > 1 {
				t.Fatalf("want one line, got %d: %q", n, section)
			}
			if got := len(fs.ccSummaryAsked) > 0; got != tc.lookup {
				t.Fatalf("lookup = %v, want %v", got, tc.lookup)
			}
			if tc.lookup && (fs.ccSummaryAsked[0].LeadRunID != rc.ID || fs.ccSummaryAsked[0].UserID != owner) {
				t.Fatalf("lookup not scoped to run and owner: %+v", fs.ccSummaryAsked[0])
			}
		})
	}
}

// Issue #5146: a revisions_exhausted gate reads the latest summary row and, when it is current
// (not historical, revise, round > 0), says how many rounds ran and the final check's counts of
// the known severities. Anything else keeps exactly "revisions exhausted".
func TestNotifierRevisionsExhaustedCrossCheckLine(t *testing.T) {
	const exhausted = "Plan cross-check: revisions exhausted"
	const tail = "; review the findings and the lead's responses in uzi"
	findings := func(sevs ...string) []byte {
		items := make([]map[string]string, 0, len(sevs))
		for _, s := range sevs {
			items = append(items, map[string]string{"file": "a.go", "severity": s, "summary": "s", "rationale": "r"})
		}
		b, err := json.Marshal(map[string]any{"summary": "x", "items": items})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	row := func(verdict string, round int32, hist bool, f []byte) *store.GetLatestPlanCrossCheckSummaryRow {
		return &store.GetLatestPlanCrossCheckSummaryRow{Verdict: verdict, Round: round, Historical: hist, Findings: f}
	}
	for _, tc := range []struct {
		name, want string
		sum        *store.GetLatestPlanCrossCheckSummaryRow
		sumErr     error
	}{
		{"counts", "Plan cross-check: checker still requests changes after 5 rounds (2 error, 1 warning findings in the final check)" + tail, row("revise", 5, false, findings("error", "warning", "error")), nil},
		{"all three severities", "Plan cross-check: checker still requests changes after 4 rounds (1 error, 1 warning, 2 info findings in the final check)" + tail, row("revise", 4, false, findings("info", "warning", "error", "info")), nil},
		{"empty items", "Plan cross-check: checker still requests changes after 5 rounds" + tail, row("revise", 5, false, findings()), nil},
		{"no findings", "Plan cross-check: checker still requests changes after 5 rounds" + tail, row("revise", 5, false, nil), nil},
		{"invalid json", "Plan cross-check: checker still requests changes after 5 rounds" + tail, row("revise", 5, false, []byte("{not json")), nil},
		{"unknown severity only", "Plan cross-check: checker still requests changes after 5 rounds" + tail, row("revise", 5, false, findings("critical", "ERROR")), nil},
		{"unknown severity not counted", "Plan cross-check: checker still requests changes after 2 rounds (1 warning findings in the final check)" + tail, row("revise", 2, false, findings("critical", "warning")), nil},
		{"historical", exhausted, row("revise", 5, true, findings("error")), nil},
		{"approve verdict", exhausted, row("approve", 5, false, findings("error")), nil},
		{"failed verdict", exhausted, row("failed", 5, false, findings("error")), nil},
		{"round zero", exhausted, row("revise", 0, false, findings("error")), nil},
		{"no row", exhausted, nil, nil},
		{"lookup error", exhausted, nil, errors.New("db down")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			owner := uuid.New()
			fs := &fakeNotifStore{
				rc:            rc,
				crossCheckRun: store.Run{ID: rc.ID, UserID: owner, PlanCrossCheckGated: true, Harness: "claude", PlanCrossCheckGateReason: txt("revisions_exhausted")},
				ccSummary:     tc.sum, ccSummaryErr: tc.sumErr,
				delivery:  txt("U1"),
				msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
				planCount: 1,
			}
			fp := &fakePoster{dmChannel: "D1"}
			var logs bytes.Buffer
			NewNotifier(fs, fp, fixedBase, slog.New(slog.NewTextHandler(&logs, nil))).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if logged := strings.Contains(logs.String(), "load gate cross-check findings failed"); logged != (tc.sumErr != nil) {
				t.Fatalf("lookup-failure log = %v, want %v: %s", logged, tc.sumErr != nil, logs.String())
			}
			if len(fp.blocks) != 1 {
				t.Fatalf("gate must post exactly once: %+v", fp.blocks)
			}
			section := fp.blocks[0].sectionText
			i := strings.Index(section, "Plan cross-check:")
			if i < 0 {
				t.Fatalf("no cross-check line: %q", section)
			}
			if got, _, _ := strings.Cut(section[i:], "\n"); got != tc.want {
				t.Fatalf("line %q, want %q", got, tc.want)
			}
			if n := strings.Count(section, "Plan cross-check:"); n != 1 {
				t.Fatalf("want one line, got %d: %q", n, section)
			}
			if len(fs.ccSummaryAsked) != 1 || fs.ccSummaryAsked[0].LeadRunID != rc.ID || fs.ccSummaryAsked[0].UserID != owner {
				t.Fatalf("lookup not scoped to run and owner: %+v", fs.ccSummaryAsked)
			}
		})
	}
}

// Issue #5146: only the round and severity counts reach Slack. Finding summaries, files,
// rationales, token-shaped strings and mrkdwn never appear in any block field.
func TestNotifierRevisionsExhaustedKeepsFindingsOutOfSlack(t *testing.T) {
	token := "xoxb-" + "1234567890" + "-" + "abcdefghijklmnopqrstuvwx"
	items := []map[string]string{
		{"file": "qzxfilemarker.go " + token, "severity": "error", "summary": "QZXSUMMARYMARKER *bold* <!here> " + token, "rationale": "QZXRATIONALEMARKER `code`"},
		{"file": "qzxfilemarker.go", "severity": "info", "summary": "QZXSUMMARYMARKER <https://example.com|link>", "rationale": "QZXRATIONALEMARKER"},
	}
	raw, err := json.Marshal(map[string]any{"summary": "QZXSUMMARYMARKER top", "items": items})
	if err != nil {
		t.Fatal(err)
	}
	rc := baseRun("awaiting_approval")
	owner := uuid.New()
	fs := &fakeNotifStore{
		rc:            rc,
		crossCheckRun: store.Run{ID: rc.ID, UserID: owner, PlanCrossCheckGated: true, Harness: "claude", PlanCrossCheckGateReason: txt("revisions_exhausted")},
		ccSummary:     &store.GetLatestPlanCrossCheckSummaryRow{Verdict: "revise", Round: 3, Findings: raw},
		delivery:      txt("U1"),
		msg:           store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
		planCount:     1,
	}
	const want = "Plan cross-check: checker still requests changes after 3 rounds (1 error, 1 info findings in the final check); review the findings and the lead's responses in uzi"
	forbidden := []string{"QZXSUMMARYMARKER", "qzxfilemarker", "QZXRATIONALEMARKER", "1234567890-abcdefghijklmnopqrstuvwx", "*bold*", "!here", "example.com", "`code`"}

	n := NewNotifier(fs, &fakePoster{dmChannel: "D1"}, fixedBase, nil)
	serialized, err := json.Marshal(n.openGateBlocks(context.Background(), rc, "https://uzi.example"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serialized), want) {
		t.Fatalf("blocks lack the count line %q: %s", want, serialized)
	}
	bareMention := regexp.MustCompile(`(?i)\bhere\b`)
	for _, f := range forbidden {
		if strings.Contains(string(serialized), f) {
			t.Fatalf("finding text %q reached the gate blocks: %s", f, serialized)
		}
	}
	if bareMention.Match(serialized) {
		t.Fatalf("bare mention text \"here\" reached the gate blocks: %s", serialized)
	}

	fp := &fakePoster{dmChannel: "D1"}
	NewNotifier(fs, fp, fixedBase, nil).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if len(fp.blocks) != 1 || !strings.Contains(fp.blocks[0].sectionText, want) {
		t.Fatalf("posted gate lacks %q: %+v", want, fp.blocks)
	}
	for _, f := range forbidden {
		for _, field := range []string{fp.blocks[0].sectionText, fp.blocks[0].contextText, fp.blocks[0].fallback} {
			if strings.Contains(field, f) {
				t.Fatalf("finding text %q reached the posted gate: %q", f, field)
			}
		}
	}
	for _, field := range []string{fp.blocks[0].sectionText, fp.blocks[0].contextText, fp.blocks[0].fallback} {
		if bareMention.MatchString(field) {
			t.Fatalf("bare mention text \"here\" reached the posted gate: %q", field)
		}
	}
}

func TestNotifierPostsPlanInThreadAtGate(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan\n1. do a thing\n2. do another")
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
		planCount: 1,
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	// Two block posts under the root: the plan render + the gate.
	if len(fp.blocks) != 2 {
		t.Fatalf("want a plan-in-thread post AND a gate post: %+v", fp.blocks)
	}
	if !strings.Contains(fp.blocks[0].sectionText, "do a thing") {
		t.Fatalf("plan-in-thread must carry the plan body: %q", fp.blocks[0].sectionText)
	}
	if len(fp.blocks[0].actionIDs) != 0 {
		t.Fatalf("the plan post carries no buttons: %+v", fp.blocks[0].actionIDs)
	}
	if len(fp.blocks[1].actionIDs) == 0 {
		t.Fatalf("the second post must be the gate (with buttons): %+v", fp.blocks[1])
	}
}

// When the run detected a repo roster, the gate offers TWO approve buttons — repo
// and own — before Reject/Open (PRD #37 M7). A run with no roster (the test above)
// keeps the single-approve shape.
func TestNotifierGateOffersRepoAndOwnWhenRosterDetected(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.RepoAgentNames = []string{"coder", "reviewer", "tester"}
	rc.RepoAgentFolder = ".codex/agents"
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
		planCount: 1,
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(fp.blocks) != 1 {
		t.Fatalf("gate must post one Block Kit message: %+v", fp.blocks)
	}
	ids := fp.blocks[0].actionIDs
	want := []string{ActionGateApproveRepo, ActionGateApproveOwn, ActionGateRequestChanges, ActionGateReject, ActionGateOpen}
	if len(ids) != len(want) {
		t.Fatalf("gate buttons = %v, want %v", ids, want)
	}
	for i, w := range want {
		if ids[i] != w {
			t.Fatalf("gate button %d = %q, want %q (all: %v)", i, ids[i], w, ids)
		}
	}
	if !strings.Contains(fp.blocks[0].sectionText, "`.codex/agents/`") ||
		strings.Contains(fp.blocks[0].sectionText, ".claude/agents/") {
		t.Fatalf("gate post must forward the detected Codex folder: %q", fp.blocks[0].sectionText)
	}
	// The names ride the body; descriptions never do (there are none in the row).
	if !strings.Contains(fp.blocks[0].sectionText, "coder") {
		t.Fatalf("gate body must list the repo agent names: %q", fp.blocks[0].sectionText)
	}
}

func TestNotifierGateFollowsRunRequestedSource(t *testing.T) {
	repoFirst := []string{ActionGateApproveRepo, ActionGateApproveOwn, ActionGateRequestChanges, ActionGateReject, ActionGateOpen}
	ownFirst := []string{ActionGateApproveOwn, ActionGateApproveRepo, ActionGateRequestChanges, ActionGateReject, ActionGateOpen}
	for _, tc := range []struct {
		name      string
		requested pgtype.Text
		runErr    error
		want      []string
	}{
		{"unset", pgtype.Text{}, nil, repoFirst},
		{"repo", txt("repo"), nil, repoFirst},
		{"own", txt("own"), nil, ownFirst},
		{"run lookup fails", txt("own"), errors.New("boom"), repoFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			rc.RepoAgentNames = []string{"coder", "reviewer"}
			fs := &fakeNotifStore{
				rc:            rc,
				delivery:      txt("U1"),
				msg:           store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
				planCount:     1,
				crossCheckRun: store.Run{ID: rc.ID, AgentSourceRequested: tc.requested},
				runErr:        tc.runErr,
			}
			fp := &fakePoster{dmChannel: "D1"}
			NewNotifier(fs, fp, fixedBase, nil).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if len(fp.blocks) != 1 {
				t.Fatalf("gate must post one Block Kit message: %+v", fp.blocks)
			}
			if got := strings.Join(fp.blocks[0].actionIDs, ","); got != strings.Join(tc.want, ",") {
				t.Fatalf("gate buttons = %s, want %v", got, tc.want)
			}
		})
	}
}

// A redundant awaiting_approval re-broadcast of the SAME plan generation must not get
// a second gate message or re-post the plan (PRD #41 Decision 10e).
func TestNotifierDoesNotDoublePostGate(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan\ndo the thing")
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-ts"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: 1, Valid: true}},
		planCount: 1, // same generation as the stored anchor → redundant
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(fp.blocks) != 0 {
		t.Fatalf("a same-generation re-broadcast must not re-post the gate or plan: %+v", fp.blocks)
	}
	if len(fs.gateSet) != 0 || len(fs.gateSetGen) != 0 {
		t.Fatalf("no gate write expected on a redundant broadcast: gate=%+v gen=%+v", fs.gateSet, fs.gateSetGen)
	}
}

// A NEW plan version (higher generation) while a gate is still open re-parks: it
// supersedes the prior gate button-free, posts a FRESH gate + the new plan, and a
// click on the SUPERSEDED message is refused server-side (see gatekeeper test). PRD
// #41 Decision 10a.
func TestNotifierRepostsGateOnNewPlanGeneration(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan v2\nthe revised approach")
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-v1"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: 1, Valid: true}},
		planCount: 2, // a second plan version arrived → generation 2 > stored 1
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	// The prior gate (gate-v1) is edited button-free to a superseded state. (The root
	// itself is also edited via UpdateBlocks now, so locate the gate edit by ts.)
	superseded, ok := findUpdateBlock(fp.updateBlocks, "gate-v1")
	if !ok || len(superseded.actionIDs) != 0 ||
		!strings.Contains(strings.ToLower(superseded.sectionText), "superseded") {
		t.Fatalf("prior gate must be edited button-free to 'superseded': %+v", fp.updateBlocks)
	}
	// A fresh plan-in-thread + a fresh gate are posted.
	if len(fp.blocks) != 2 || !strings.Contains(fp.blocks[0].sectionText, "revised approach") || len(fp.blocks[1].actionIDs) == 0 {
		t.Fatalf("want a fresh plan post + fresh gate for the new version: %+v", fp.blocks)
	}
	// The anchor advances to generation 2 at the new gate ts.
	if len(fs.gateSetGen) != 1 || fs.gateSetGen[0].GateGeneration.Int32 != 2 || !fs.gateSetGen[0].GateTs.Valid {
		t.Fatalf("anchor must advance to generation 2 at the fresh gate: %+v", fs.gateSetGen)
	}
}

// Cross-surface idempotency: when a run leaves awaiting_approval with a gate still
// open (resolved from the web UI / a timeout / the sweeper), the notifier closes
// the Slack gate message and clears the anchor.
func TestNotifierClosesGateWhenResolvedElsewhere(t *testing.T) {
	rc := baseRun("running")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-ts"), GateState: txt(gateStateOpen)},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	// The root is edited via UpdateBlocks too now, so locate the gate close by ts.
	closed, ok := findUpdateBlock(fp.updateBlocks, "gate-ts")
	if !ok || len(closed.actionIDs) != 0 {
		t.Fatalf("gate message must be edited button-free at its gate_ts: %+v", fp.updateBlocks)
	}
	if len(fs.gateSet) != 1 || fs.gateSet[0].GateTs.Valid || fs.gateSet[0].GateState.Valid {
		t.Fatalf("gate anchor must be cleared (both NULL): %+v", fs.gateSet)
	}
}

// The close edit follows a successful fenced clear only: when a claim lands between the anchor
// read and the clear, the clear is refused and the card is not overwritten.
func TestNotifierCloseEditOnlyWhenObservedClearWrites(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interfer bool
		wantEdit bool
		wantClr  int
	}{
		{"clear writes then the card is closed", false, true, 1},
		{"refused clear leaves the card alone", true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("running")
			fs := &fakeNotifStore{
				rc:       rc,
				delivery: txt("U1"),
				msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-ts"), GateState: txt(gateStateOpen)},
			}
			if tc.interfer {
				fs.onGateClear = func() { fs.msg.GateState = txt(gateStateSubmitting) }
			}
			fp := &fakePoster{dmChannel: "D1"}
			n := NewNotifier(fs, fp, fixedBase, nil)
			n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
			closed, ok := findUpdateBlock(fp.updateBlocks, "gate-ts")
			if ok != tc.wantEdit {
				t.Fatalf("close edit present=%v want %v: %+v", ok, tc.wantEdit, fp.updateBlocks)
			}
			if ok && !strings.Contains(strings.ToLower(closed.sectionText), "already handled") {
				t.Fatalf("close edit text: %q", closed.sectionText)
			}
			if len(fs.gateSet) != tc.wantClr {
				t.Fatalf("clears = %d want %d", len(fs.gateSet), tc.wantClr)
			}
		})
	}
}

func TestNotifierScrubsSecretsOutbound(t *testing.T) {
	rc := baseRun("running")
	rc.IssueTitle = "oops xoxb-leak-token embedded"
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msgErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	if len(fp.blocks) != 1 {
		t.Fatalf("want a Block Kit post")
	}
	if strings.Contains(fp.blocks[0].sectionText, "xoxb-leak-token") {
		t.Errorf("outbound section leaked a token: %q", fp.blocks[0].sectionText)
	}
	if strings.Contains(fp.blocks[0].fallback, "xoxb-leak-token") {
		t.Errorf("fallback leaked a token: %q", fp.blocks[0].fallback)
	}
}

// ── Run-health nudges (PRD #47 M4) ───────────────────────────────────────────

// healthRun is baseRun with a health flag set, for the handleHealth tests.
func healthRun(status, health string) store.GetSlackRunContextRow {
	rc := baseRun(status)
	rc.Health = health
	return rc
}

func TestNotifierHealthFlipsRootNoNudge(t *testing.T) {
	rc := healthRun("running", "stalled")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "stalled", reason: "the agent stopped sending updates", nudge: false})

	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || !strings.Contains(root.contextText, "⚠️ stalled") {
		t.Fatalf("root not flipped to ⚠️ stalled context flag: %+v", fp.updateBlocks)
	}
	if len(fp.posts) != 0 {
		t.Fatalf("a non-nudge event must not thread a DM: %+v", fp.posts)
	}
}

func TestNotifierHealthClearEditsRootBack(t *testing.T) {
	rc := healthRun("running", "ok")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "ok", reason: "", nudge: false})

	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || strings.Contains(root.contextText, "⚠️") || strings.Contains(root.sectionText, "⚠️") {
		t.Fatalf("root should be edited back without ⚠️: %+v", fp.updateBlocks)
	}
	if len(fp.posts) != 0 {
		t.Fatalf("a clear must not thread a DM: %+v", fp.posts)
	}
}

func TestNotifierHealthNudgeThreadsUnderRoot(t *testing.T) {
	rc := healthRun("running", "stalled")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "stalled", reason: "the agent stopped sending updates", nudge: true})

	if _, ok := findUpdateBlock(fp.updateBlocks, "ts1"); !ok {
		t.Fatalf("root should also be re-rendered: %+v", fp.updateBlocks)
	}
	// PRD #268 M3: the nudge is now a Block Kit post (family E) threaded under the root.
	if len(fp.blocks) != 1 || fp.blocks[0].thread != "ts1" {
		t.Fatalf("nudge not threaded under the root ts1: %+v", fp.blocks)
	}
	if !strings.Contains(fp.blocks[0].sectionText, "quiet") {
		t.Errorf("nudge missing its enum-keyed framing: %q", fp.blocks[0].sectionText)
	}
}

func TestNotifierHealthApprovalIdleThreadsUnderGate(t *testing.T) {
	rc := healthRun("awaiting_approval", "approval_idle")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate1")},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "approval_idle", reason: "waiting for the plan to be approved", nudge: true})

	if len(fp.blocks) != 1 || fp.blocks[0].thread != "gate1" {
		t.Fatalf("approval_idle nudge should thread under the gate ts: %+v", fp.blocks)
	}
}

func TestNotifierHealthDropsOptedOutMidRun(t *testing.T) {
	rc := healthRun("running", "stalled")
	fs := &fakeNotifStore{rc: rc, deliveryErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "stalled", reason: "x", nudge: true})

	if len(fp.posts) != 0 || len(fp.updates) != 0 {
		t.Fatalf("an opted-out owner must get nothing: posts=%+v updates=%+v", fp.posts, fp.updates)
	}
}

// UUID-sensitive delivery prevents the shared fake's constant target from masking owner leaks.
type m2OwnerStore struct {
	*fakeNotifStore
	targets   map[uuid.UUID]string
	requested []uuid.UUID
}

func (s *m2OwnerStore) GetSlackDeliveryForUser(_ context.Context, uid uuid.UUID) (pgtype.Text, error) {
	s.requested = append(s.requested, uid)
	target, ok := s.targets[uid]
	if !ok {
		return pgtype.Text{}, pgx.ErrNoRows
	}
	return txt(target), nil
}

type m2OwnerPoster struct {
	*fakePoster
	recipients []string
	channels   map[string]string
}

func (p *m2OwnerPoster) OpenDM(_ context.Context, recipient string) (string, error) {
	p.recipients = append(p.recipients, recipient)
	ch, ok := p.channels[recipient]
	if !ok {
		return "", errors.New("unexpected Slack recipient")
	}
	return ch, nil
}
func TestNotifierHealthM2WaitingWorkerOwnerRouting(t *testing.T) {
	testNotifierHealthM2OwnerRouting(t, "no online worker can run this — it needs a capability none of your workers has; provision a capable worker")
}

func TestNotifierHealthM2NoWorkerOwnerRouting(t *testing.T) {
	testNotifierHealthM2OwnerRouting(t, "no worker is online to pick up this run")
}

// This matrix complements TestEpisodeNoticeM2RealNotifyAddressing's health ListAdmins test.
// handleHealth has no admin dependency: both owners have Slack targets for every admin membership.
func testNotifierHealthM2OwnerRouting(t *testing.T, reason string) {
	t.Helper()
	a, b := uuid.New(), uuid.New()
	for _, membership := range []string{"none", "A", "B", "both"} {
		for _, owner := range []struct {
			name               string
			id                 uuid.UUID
			recipient, channel string
		}{{"A", a, "UA", "DA"}, {"B", b, "UB", "DB"}} {
			t.Run(membership+"/owner"+owner.name, func(t *testing.T) {
				targets := map[uuid.UUID]string{a: "UA", b: "UB"}
				rc := healthRun("queued", "waiting_worker")
				rc.UserID = owner.id
				fs := &m2OwnerStore{fakeNotifStore: &fakeNotifStore{rc: rc, msgErr: pgx.ErrNoRows}, targets: targets}
				fp := &m2OwnerPoster{fakePoster: &fakePoster{}, channels: map[string]string{"UA": "DA", "UB": "DB"}}
				n := NewNotifier(fs, fp, fixedBase, nil)
				n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "waiting_worker", reason: reason, nudge: true})
				// The delivery target is re-read before each outbound call (PRD #4845), so there is
				// more than one lookup; every one of them is for the run's owner.
				if len(fs.requested) == 0 {
					t.Fatal("no delivery lookup")
				}
				for _, got := range fs.requested {
					if got != owner.id {
						t.Fatalf("lookup UUIDs=%v want only %s", fs.requested, owner.id)
					}
				}
				if len(fp.recipients) != 1 || fp.recipients[0] != owner.recipient {
					t.Fatalf("OpenDM recipients=%v", fp.recipients)
				}
				if len(fp.blocks) != 2 {
					t.Fatalf("posts=%+v want root and nudge", fp.blocks)
				}
				for _, post := range fp.blocks {
					if post.channel != owner.channel {
						t.Fatalf("posted to %s want %s", post.channel, owner.channel)
					}
				}
				if fp.blocks[0].thread != "" || fp.blocks[1].thread == "" || !strings.Contains(fp.blocks[1].sectionText, reason) {
					t.Fatalf("rendered nudge=%+v", fp.blocks[1])
				}
				if len(fs.upserted) != 1 || fs.upserted[0].ChannelID != owner.channel {
					t.Fatalf("anchor=%+v", fs.upserted)
				}
			})
		}
	}
}

func TestNotifierHealthCreatesRootWhenAbsent(t *testing.T) {
	rc := healthRun("queued", "waiting_worker")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msgErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "waiting_worker", reason: "no worker is online to pick up this run", nudge: true})

	// PRD #268 M3: both the new top-level root AND the threaded nudge are Block Kit posts
	// now, so fp.blocks carries two — the root (thread "") first, then the nudge under it.
	if len(fp.blocks) != 2 {
		t.Fatalf("want the root + the nudge as two Block Kit posts: %+v", fp.blocks)
	}
	root := fp.blocks[0]
	if root.thread != "" || !strings.Contains(root.contextText, "⚠️ waiting for a worker") {
		t.Fatalf("root not created with the flag: %+v", root)
	}
	nudge := fp.blocks[1]
	if nudge.thread != "ts1" {
		t.Fatalf("nudge not threaded under the new root: %+v", nudge)
	}
	if len(fs.upserted) != 1 {
		t.Fatalf("anchor not recorded for the new root: %+v", fs.upserted)
	}
}

func TestNotifierHealthNudgeScrubsSecrets(t *testing.T) {
	rc := healthRun("running", "stalled")
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	// A hostile reason carrying a token must never reach Slack.
	n.handleHealth(context.Background(), healthEvent{runID: rc.ID, health: "stalled", reason: "leaked xoxb-abc123DEF token", nudge: true})

	if len(fp.blocks) != 1 {
		t.Fatalf("want a nudge post: %+v", fp.blocks)
	}
	if strings.Contains(fp.blocks[0].sectionText, "xoxb-abc123DEF") {
		t.Errorf("nudge leaked a token: %q", fp.blocks[0].sectionText)
	}
	if !strings.Contains(fp.blocks[0].sectionText, "[redacted]") {
		t.Errorf("token not scrubbed in nudge: %q", fp.blocks[0].sectionText)
	}
}

func TestNotifierHealthNeverBlocks(t *testing.T) {
	fs := &fakeNotifStore{}
	n := NewNotifier(fs, &fakePoster{}, fixedBase, nil)
	// Overfill the queue well past capacity: PublishHealth must drop, never block.
	for i := 0; i < notifierQueue*2; i++ {
		n.PublishHealth(uuid.New(), "stalled", "x", true)
	}
}

// --- PRD #35: the usage-limit park -----------------------------------------------

func parkedCtx(rateLimitType string, resumesIn time.Duration, count int32) store.GetSlackRunContextRow {
	rc := baseRun("limit_wait")
	if rateLimitType != "" {
		rc.RateLimitType = pgtype.Text{String: rateLimitType, Valid: true}
	}
	if resumesIn != 0 {
		rc.RetryNotBefore = pgtype.Timestamptz{Time: time.Now().Add(resumesIn), Valid: true}
	}
	rc.LimitWaitCount = count
	return rc
}

// TestParkedRunRendersAsPausedNotAsARawStatus is the gap PRD #35 closed and PRD #268
// M2 preserves under Block Kit: the notifier has NO status filter, so a parked run must
// not reach the default arm and leak the literal database string "limit_wait" into a
// user's DM. The root section reads "⏸️ Paused · usage limit"; the window/resume detail
// now rides the terminal thread event's context (limitWaitDetail), asserted below.
func TestParkedRunRendersAsPausedNotAsARawStatus(t *testing.T) {
	blocks, fallback := rootBlocks(parkedCtx("five_hour", 4*time.Hour, 1), "https://uzi.example")
	_, section := blockSummary(blocks)
	all := section + contextText(blocks) + fallback
	if strings.Contains(all, "limit_wait") {
		t.Fatalf("root = %q — the raw status string leaked to a user's DM", all)
	}
	if !strings.Contains(section, "Paused · usage limit") {
		t.Fatalf("root section = %q, want it to name the pause", section)
	}
	if !strings.Contains(fallback, "Paused · usage limit") {
		t.Fatalf("root fallback = %q, want it to name the pause", fallback)
	}
}

// A park threads an event; queued does NOT — and the reason queued does not is exactly
// why the resume line lives elsewhere. The park threads because the root line is EDITED
// and a Slack edit raises no notification, so without this a user is never told their run
// paused. The resume, since PRD #1116, DOES post — but it is ANCHOR-DRIVEN
// (handleLimitResume, keyed on the row's limit_paused_at marker), NOT a renderThreadBlocks
// status arm. That is precisely WHY renderThreadBlocks still returns ok=false for
// queued/running here: a status arm would fire on EVERY running broadcast (heartbeat,
// milestone progress, summary re-emit), producing a stream. The resume is posted once per
// park by the marker, not by this function; this test pins that renderThreadBlocks stays
// out of the resume business.
func TestRenderThreadBlocksThreadsParkNotQueued(t *testing.T) {
	if _, _, ok := renderThreadBlocks(parkedCtx("seven_day", time.Hour, 1), "https://uzi.example", nil); !ok {
		t.Fatal("a park threaded nothing; the edited root raises no Slack notification, so " +
			"the user would never learn the run paused")
	}
	// The promotion back to queued must NOT thread here — the resume is anchor-driven, not
	// a renderThreadBlocks status arm, so this function stays ok=false for queued.
	if _, _, ok := renderThreadBlocks(baseRun("queued"), "https://uzi.example", nil); ok {
		t.Fatal("renderThreadBlocks threaded a queued event; the resume is anchor-driven, " +
			"not a status arm here")
	}
}

// TestRecoveryWaitRendersAsRecoveringNotARawStatus is the recovery_wait sibling of the
// limit_wait raw-enum gap (issue #1197): the notifier has NO status filter, so a
// recovery-parked run must not reach statusGlyph's default arm and leak the literal
// database string "recovery_wait" into a user's DM. The root line reads "🔄 Recovering".
// Reddening mutation: remove the recovery_wait case from statusGlyph → the default arm
// returns the raw status, so the leak assertion fires and "Recovering" is absent.
func TestRecoveryWaitRendersAsRecoveringNotARawStatus(t *testing.T) {
	blocks, fallback := rootBlocks(baseRun("recovery_wait"), "https://uzi.example")
	_, section := blockSummary(blocks)
	all := section + contextText(blocks) + fallback
	if strings.Contains(all, "recovery_wait") {
		t.Fatalf("root = %q — the raw status string leaked to a user's DM", all)
	}
	if !strings.Contains(section, "Recovering") {
		t.Fatalf("root section = %q, want it to name the transient-recovery park", section)
	}
	if !strings.Contains(fallback, "Recovering") {
		t.Fatalf("root fallback = %q, want it to name the transient-recovery park", fallback)
	}
}

// A recovery_wait park must NOT thread a per-park event, unlike limit_wait. The widening
// that let limit_wait thread is bounded by construction — RUN_LIMIT_MAX_WAITS caps parks
// per run (renderThreadBlocks' doc comment, property 1). Legacy empty/untyped recovery
// has no lifetime cap; cause-specific caps and owner holds (#3509) do not change this
// shared no-per-park-thread policy. Threading uncapped retries could spam the thread.
// recovery_wait therefore falls to the default (ok=false) exactly like pool_wait;
// the edited root line still carries
// "Recovering". Reddening mutation: add a recovery_wait arm to renderThreadBlocks → ok
// becomes true and this fails.
func TestRenderThreadBlocksDoesNotThreadRecoveryWait(t *testing.T) {
	if _, _, ok := renderThreadBlocks(baseRun("recovery_wait"), "https://uzi.example", nil); ok {
		t.Fatal("renderThreadBlocks threaded a recovery_wait event; an unbounded auto-resuming " +
			"park must not thread per-park (it would violate the bounded-by-construction property)")
	}
}

// TestProviderGatewayParkRendersAsGatewayWaitNotUsageLimit pins the Slack reading of a provider
// gateway-limit park (PRD #4320 module 5): it names the gateway, not a usage limit or a reset, shows
// the retry time when there is one and the owner resume path when there is not, and its resume line
// no longer says a usage limit was cleared.
func TestProviderGatewayParkRendersAsGatewayWaitNotUsageLimit(t *testing.T) {
	rc := parkedCtx("provider_gateway_limit", 5*time.Minute, 2)
	blocks, fallback, ok := renderThreadBlocks(rc, "https://uzi.example", nil)
	if !ok {
		t.Fatal("a gateway park must thread like any park")
	}
	_, section := blockSummary(blocks)
	all := section + contextText(blocks) + fallback
	// The block heading and the notification fallback carry the same verb.
	if !strings.Contains(fallback, "Waiting · provider gateway rate limit · ") || strings.Contains(fallback, "Paused") {
		t.Errorf("fallback = %q, want the same Waiting heading as the blocks", fallback)
	}
	for _, want := range []string{"Waiting · provider gateway rate limit", "retrying <!date^", "(pause 2)"} {
		if !strings.Contains(all, want) {
			t.Errorf("thread = %q, want %q", all, want)
		}
	}
	if strings.Contains(all, "usage limit") || strings.Contains(all, "resumes <!date^") {
		t.Errorf("thread = %q must not read as a usage-limit park", all)
	}
	root, rootFallback := rootBlocks(rc, "https://uzi.example")
	_, rootSection := blockSummary(root)
	if !strings.Contains(rootSection+rootFallback, "provider gateway rate limit") || strings.Contains(rootSection+rootFallback, "usage limit") {
		t.Errorf("root = %q / %q, want the gateway wording", rootSection, rootFallback)
	}
	owner := parkedCtx("provider_gateway_limit", 0, 4)
	d := limitWaitDetail(owner, nil)
	if !strings.Contains(d, "waiting for you to resume") || !strings.Contains(d, "uzi run resume") || strings.Contains(d, "<!date^") {
		t.Errorf("owner-wait detail = %q, want the resume path and no retry time", d)
	}
	resumed, _ := resumeThreadBlocks(rc, time.Minute, true, "https://uzi.example", "limit_wait", "")
	if _, sec := blockSummary(resumed); !strings.Contains(sec, "provider gateway limit cleared") || strings.Contains(sec, "usage limit") {
		t.Errorf("resume header = %q, want the gateway wording", sec)
	}
}

// Every part is omitted rather than defaulted when unknown, matching the server's own
// failure-reason composition: the detail must never claim a fact uzi does not have. The
// park head is the section (⏸️ Paused · usage limit); the detail suffix is the context.
func TestLimitWaitDetailOmitsWhatItDoesNotKnow(t *testing.T) {
	// A park with no window and no stamp on the first pause has no detail at all: the
	// section carries the head, and the context is just the deep link.
	if bare := limitWaitDetail(parkedCtx("", 0, 1), nil); bare != "" {
		t.Fatalf("a park with no window and no stamp had detail %q; it must be empty rather "+
			"than inventing a window or a time", bare)
	}
	blocks, _, ok := renderThreadBlocks(parkedCtx("", 0, 1), "https://uzi.example", nil)
	if !ok {
		t.Fatal("a bare park must still thread the head + link")
	}
	_, section := blockSummary(blocks)
	if !strings.Contains(section, "Paused · usage limit") {
		t.Fatalf("park section = %q, want the pause head", section)
	}
	if strings.Contains(limitWaitDetail(parkedCtx("five_hour", time.Hour, 1), nil), "(pause") {
		t.Fatal("a pause counter on the FIRST park is noise — the counter is the signal that a run is burning its retry budget")
	}
	if repeat := limitWaitDetail(parkedCtx("five_hour", time.Hour, 3), nil); !strings.Contains(repeat, "(pause 3)") {
		t.Fatalf("%q — from the second park on, the rising count is the warning that this "+
			"run may be about to fail for good", repeat)
	}
	// The reader-local resume token is preserved verbatim.
	if d := limitWaitDetail(parkedCtx("five_hour", time.Hour, 1), nil); !strings.Contains(d, "resumes <!date^") {
		t.Fatalf("detail = %q, want the <!date^…> reader-local resume token preserved", d)
	}
}

// The enum is allowlisted server-side and 00091's CHECK backstops it, so this can
// only fire for a writer that bypassed both — a backfill, an admin tool, a later
// refactor. That is exactly the population the CHECK exists for, so the renderer
// escapes rather than trusting.
func TestLimitWaitDetailEscapesTheWindowField(t *testing.T) {
	got := limitWaitDetail(parkedCtx("five_hour<https://evil|click>", time.Hour, 1), nil)
	if strings.Contains(got, "<https://evil|click>") {
		t.Fatalf("unescaped mrkdwn reached the DM: %q", got)
	}
}

// --- PRD #1116: the ▶️ Resumed line, driven end-to-end through handle -------------

// resumeBlocks returns the ▶️ Resumed thread posts recorded on the poster (matched by
// the section text), so a case can assert exactly one landed and read its context.
func resumeBlocks(blocks []blockCall) []blockCall {
	var out []blockCall
	for _, b := range blocks {
		if strings.Contains(b.sectionText, "Resumed") {
			out = append(out, b)
		}
	}
	return out
}

// countSection counts recorded block posts whose section carries substr.
func countSection(blocks []blockCall, substr string) int {
	n := 0
	for _, b := range blocks {
		if strings.Contains(b.sectionText, substr) {
			n++
		}
	}
	return n
}

// Criterion 1: a park then a running report posts exactly ONE ▶️ Resumed reply, after
// the ⏸️ Paused reply, carrying the waited duration (no pause count on the first park)
// and the in-progress milestone title. The run ID is stable across the two events and
// the parked rc carries a real status_since (the pause start), so the marker written on
// the park is what the resume reads back through the stateful fake.
// Reddening mutation: delete handleLimitResume's `running` arm → this case fails.
func TestNotifierResumePostsOnceOnRunning(t *testing.T) {
	rc := milestoneRun(t, 1, 3, "m2") // in-progress "Milestone 2" for the working suffix
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-2*time.Hour - 13*time.Minute), Valid: true}
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	// Park: threads ⏸️ Paused and stamps the marker.
	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})
	if got := countSection(fp.blocks, "Paused · usage limit"); got != 1 {
		t.Fatalf("the park must thread exactly one ⏸️ Paused block, got %d: %+v", got, fp.blocks)
	}
	if len(fs.limitPauseSet) != 1 {
		t.Fatalf("the park must stamp the limit-pause marker: %+v", fs.limitPauseSet)
	}
	if len(resumeBlocks(fp.blocks)) != 0 {
		t.Fatalf("a park must not post a resume line: %+v", fp.blocks)
	}

	// Resume: one ▶️ Resumed reply with the waited duration + working title, no pause count.
	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	rb := resumeBlocks(fp.blocks)
	if len(rb) != 1 {
		t.Fatalf("a resume must post exactly one ▶️ Resumed reply: %+v", fp.blocks)
	}
	if !strings.Contains(rb[0].contextText, "waited 2h 13m") {
		t.Fatalf("resume context = %q, want it to carry `waited 2h 13m`", rb[0].contextText)
	}
	if strings.Contains(rb[0].contextText, "(pause") {
		t.Fatalf("a FIRST-park resume must carry no pause count: %q", rb[0].contextText)
	}
	if !strings.Contains(rb[0].contextText, "working Milestone 2") {
		t.Fatalf("resume context = %q, want the in-progress `working Milestone 2`", rb[0].contextText)
	}
}

// Criterion 2: a redelivered `running` after the resume posts nothing more — the marker
// was consumed by the compare-and-swap clear.
// Reddening mutation: delete the CAS clear after the post → the second running re-posts.
func TestNotifierRedeliveredRunningPostsNoResume(t *testing.T) {
	rc := baseRun("limit_wait")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})

	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if got := len(resumeBlocks(fp.blocks)); got != 1 {
		t.Fatalf("a redelivered running must not re-post the resume: got %d resume blocks in %+v", got, fp.blocks)
	}
	if len(fs.limitPauseClr) == 0 {
		t.Fatalf("the resume must have cleared the marker via the CAS: %+v", fs.limitPauseClr)
	}
}

// Criterion 4: `queued` after a park posts nothing (the resume waits for `running`) and
// leaves the marker set — a later `running` still resumes.
func TestNotifierQueuedAfterParkPostsNoResume(t *testing.T) {
	rc := baseRun("limit_wait")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})

	fs.rc.Status = "queued"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "queued"})
	if len(resumeBlocks(fp.blocks)) != 0 {
		t.Fatalf("queued after a park must post no resume line: %+v", fp.blocks)
	}
	if !fs.msg.LimitPausedAt.Valid {
		t.Fatalf("queued must LEAVE the marker set for the eventual running: %+v", fs.msg.LimitPausedAt)
	}

	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	if len(resumeBlocks(fp.blocks)) != 1 {
		t.Fatalf("the running after queued must finally resume: %+v", fp.blocks)
	}
}

// Criterion 3: a resume that lands straight in a gate posts NO resume line (the gate's
// own post carries the news) but clears the marker; a LATER park+resume on the same run
// posts again, now with `(pause 2)`. planCount=0 keeps handleGate silent so the only
// blocks in play are the pause/resume ones.
// Reddening mutation: delete the silent-clear arm → the marker sticks and the later
// running re-reads the FIRST park's marker, so the `(pause 2)` resume reads the wrong
// waited/marker; more directly, the intermediate awaiting_approval never clears it.
func TestNotifierResumeIntoGateClearsMarkerSilently(t *testing.T) {
	rc := baseRun("limit_wait")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
		planCount: 0, // no plan flushed → handleGate posts nothing
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	// Park 1.
	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})

	// Resume straight into a gate: no resume line, marker cleared silently.
	fs.rc.Status = "awaiting_approval"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if len(resumeBlocks(fp.blocks)) != 0 {
		t.Fatalf("a resume into a gate must post NO ▶️ Resumed line: %+v", fp.blocks)
	}
	if fs.msg.LimitPausedAt.Valid {
		t.Fatalf("awaiting_approval must clear the marker silently: %+v", fs.msg.LimitPausedAt)
	}

	// Park 2, then running: the next cycle resumes normally with `(pause 2)`.
	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 2
	fs.rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-30 * time.Minute), Valid: true}
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})

	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	rb := resumeBlocks(fp.blocks)
	if len(rb) != 1 {
		t.Fatalf("the second cycle must post exactly one ▶️ Resumed line: %+v", fp.blocks)
	}
	if !strings.Contains(rb[0].contextText, "(pause 2)") {
		t.Fatalf("the second resume must carry `(pause 2)`: %q", rb[0].contextText)
	}
}

// Criterion 5: a run whose park is its FIRST-ever Slack event (root created on the park)
// still resumes — recordLimitPause stamps the marker in the no-anchor branch, so it
// survives to the running event once the anchor exists.
func TestNotifierParkAsFirstEventStillResumes(t *testing.T) {
	rc := baseRun("limit_wait")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-90 * time.Minute), Valid: true}
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msgErr:   pgx.ErrNoRows, // no anchor yet: the park IS the first Slack event
	}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)

	// Park as the first event: posts the root, stamps the marker in the no-anchor branch.
	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})
	if len(fs.limitPauseSet) != 1 {
		t.Fatalf("a first-event park must still stamp the marker: %+v", fs.limitPauseSet)
	}

	// The anchor now exists; recordLimitPause already wrote fs.msg.LimitPausedAt, leave it.
	fs.msgErr = nil
	fs.msg.RunID = rc.ID
	fs.msg.ChannelID = "D1"
	fs.msg.RootTs = "ts1"

	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	if len(resumeBlocks(fp.blocks)) != 1 {
		t.Fatalf("a first-event park must still resume on the first running: %+v", fp.blocks)
	}
}

// Criterion 6: an implausible waited value (park start > maxPlausibleWait ago) OMITS the
// `waited` fragment but the resume line still posts.
func TestNotifierImplausibleWaitOmitsFragment(t *testing.T) {
	rc := baseRun("limit_wait")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-9 * 24 * time.Hour), Valid: true} // > 8d bound
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})

	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	rb := resumeBlocks(fp.blocks)
	if len(rb) != 1 {
		t.Fatalf("an implausible wait must still post the resume line: %+v", fp.blocks)
	}
	if strings.Contains(rb[0].contextText, "waited") {
		t.Fatalf("an implausible wait must OMIT the waited fragment: %q", rb[0].contextText)
	}
}

// humanWait renders a park duration compactly, with the day rollover and the sub-minute
// floor. The boundaries (exactly 1m, exactly 1h) pin the arm transitions.
func TestHumanWait(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "<1m"},
		{time.Minute, "1m"}, // boundary: exactly 1m is no longer "<1m"
		{45 * time.Minute, "45m"},
		{time.Hour, "1h 0m"}, // boundary: exactly 1h rolls to the h/m form
		{2*time.Hour + 13*time.Minute, "2h 13m"},
		{3*24*time.Hour + 2*time.Hour, "3d 2h"},
	} {
		if got := humanWait(tc.d); got != tc.want {
			t.Errorf("humanWait(%s) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

// resumeThreadBlocks with hasWait=false (a negative or implausible duration) omits the
// waited fragment yet still renders the ▶️ Resumed section and the repo#iid fallback. A
// limit_wait park kind keeps the "· usage limit cleared" clause (#1116).
func TestResumeThreadBlocksOmitsFragmentWhenNoWait(t *testing.T) {
	rc := baseRun("running")
	blocks, fallback := resumeThreadBlocks(rc, -5*time.Minute, false, "https://uzi.example", "limit_wait", "")
	_, section := blockSummary(blocks)
	if !strings.Contains(section, "Resumed · usage limit cleared") {
		t.Fatalf("resume section = %q, want the resume head", section)
	}
	if strings.Contains(contextText(blocks), "waited") {
		t.Fatalf("hasWait=false must omit the waited fragment: %q", contextText(blocks))
	}
	if fallback != "Resumed · grp/repo#42" {
		t.Fatalf("resume fallback = %q, want `Resumed · grp/repo#42`", fallback)
	}
}

// resumeThreadBlocks words the section header from the anchor's park kind (PRD #1190): an
// owner pause reads a plain "▶️ *Resumed*", while a usage-limit park — and a legacy row whose
// park_kind is "" (NULL, written before the column existed) — keeps the exact #1116
// "▶️ *Resumed · usage limit cleared*" wording. The waited/working detail is unchanged.
// Reddening mutation: drop the parkKind branch → the `paused` case reads the usage-limit
// clause and fails.
func TestResumeThreadBlocksHeaderPerParkKind(t *testing.T) {
	rc := baseRun("running")
	for _, tc := range []struct {
		parkKind string
		want     string
		notWant  string
	}{
		{"paused", "▶️ *Resumed*", "usage limit cleared"},
		{"limit_wait", "▶️ *Resumed · usage limit cleared*", ""},
		{"", "▶️ *Resumed · usage limit cleared*", ""}, // legacy row: NULL park_kind, pre-column
	} {
		blocks, _ := resumeThreadBlocks(rc, time.Hour, true, "https://uzi.example", tc.parkKind, "")
		_, section := blockSummary(blocks)
		if !strings.Contains(section, tc.want) {
			t.Errorf("parkKind %q: section = %q, want it to contain %q", tc.parkKind, section, tc.want)
		}
		if tc.notWant != "" && strings.Contains(section, tc.notWant) {
			t.Errorf("parkKind %q: section = %q, must NOT contain %q", tc.parkKind, section, tc.notWant)
		}
	}
}

// PRD #1190 end-to-end through handle: an owner PAUSE that later runs posts exactly one
// plain "▶️ *Resumed*" reply — never the usage-limit clause — because recordLimitPause
// stamped park_kind='paused' on the anchor and handleLimitResume words the reply from it.
// The park_kind round-trips through the stateful fake, so this proves the wiring, not just
// resumeThreadBlocks in isolation.
func TestNotifierPausedResumeReadsPlainResumed(t *testing.T) {
	rc := baseRun("paused")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-30 * time.Minute), Valid: true}
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	// Owner pause: stamps the marker with park_kind='paused'.
	fs.rc.Status = "paused"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "paused"})
	if len(fs.limitPauseSet) != 1 || fs.limitPauseSet[0].ParkKind.String != "paused" {
		t.Fatalf("an owner pause must stamp park_kind='paused': %+v", fs.limitPauseSet)
	}

	// Resume: exactly one ▶️ Resumed reply, worded WITHOUT the usage-limit clause.
	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	rb := resumeBlocks(fp.blocks)
	if len(rb) != 1 {
		t.Fatalf("a paused resume must post exactly one ▶️ Resumed reply: %+v", fp.blocks)
	}
	if strings.Contains(rb[0].sectionText, "usage limit cleared") {
		t.Fatalf("an owner-pause resume must NOT say `usage limit cleared`: %q", rb[0].sectionText)
	}
	if !strings.Contains(rb[0].sectionText, "▶️ *Resumed*") {
		t.Fatalf("an owner-pause resume section = %q, want plain `▶️ *Resumed*`", rb[0].sectionText)
	}
}

// PRD #1116 stays exact under the #1190 generalisation: a usage-limit park that later runs
// keeps the "· usage limit cleared" wording (park_kind='limit_wait'), driven end-to-end.
func TestNotifierLimitWaitResumeKeepsUsageLimitClause(t *testing.T) {
	rc := baseRun("limit_wait")
	rc.StatusSince = pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	fs.rc.Status = "limit_wait"
	fs.rc.LimitWaitCount = 1
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "limit_wait"})
	if len(fs.limitPauseSet) != 1 || fs.limitPauseSet[0].ParkKind.String != "limit_wait" {
		t.Fatalf("a usage-limit park must stamp park_kind='limit_wait': %+v", fs.limitPauseSet)
	}

	fs.rc.Status = "running"
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})
	rb := resumeBlocks(fp.blocks)
	if len(rb) != 1 {
		t.Fatalf("a usage-limit resume must post exactly one ▶️ Resumed reply: %+v", fp.blocks)
	}
	if !strings.Contains(rb[0].sectionText, "Resumed · usage limit cleared") {
		t.Fatalf("a usage-limit resume must keep `· usage limit cleared`: %q", rb[0].sectionText)
	}
}

// --- PRD #268 M3: the Block Kit terminal thread events (family B) -----------------

// Each terminal transition renders its canonical glyph + label section, the deep link,
// and a fallback built from fixed labels + the escaped repo#iid — never a raw field.
func TestRenderThreadBlocksShapesPerEvent(t *testing.T) {
	failedCancelled := baseRun("failed")
	failedCancelled.StopKind = txt("cancelled")

	failedReason := baseRun("failed")
	failedReason.FailureReason = txt("the agent crashed")

	completedMR := baseRun("completed")
	completedMR.MrIid = text8(7)

	for _, tc := range []struct {
		name         string
		rc           store.GetSlackRunContextRow
		wantSection  string
		wantFallback string
	}{
		{"completed", completedMR, "✅ *Completed*", "Completed · grp/repo#42"},
		{"failed", failedReason, "❌ *Failed*", "Failed · grp/repo#42 — the agent crashed"},
		{"failed-run-cancelled", failedCancelled, "🚫 *Cancelled*", "Cancelled · grp/repo#42"},
		{"cancelled", baseRun("cancelled"), "🚫 *Cancelled*", "Cancelled · grp/repo#42"},
		{"limit_wait", parkedCtx("five_hour", time.Hour, 1), "⏸️ *Paused · usage limit*", "Paused · usage limit · grp/repo#42"},
	} {
		blocks, fallback, ok := renderThreadBlocks(tc.rc, "https://uzi.example", nil)
		if !ok {
			t.Errorf("%s: ok=false, want a threaded event", tc.name)
			continue
		}
		_, section := blockSummary(blocks)
		if !strings.Contains(section, tc.wantSection) {
			t.Errorf("%s: section = %q, want it to contain %q", tc.name, section, tc.wantSection)
		}
		if fallback != tc.wantFallback {
			t.Errorf("%s: fallback = %q, want %q", tc.name, fallback, tc.wantFallback)
		}
		// Every event carries the run deep link in a context element.
		if !strings.Contains(contextText(blocks), "Open in uzi") {
			t.Errorf("%s: context missing the deep link: %q", tc.name, contextText(blocks))
		}
	}
}

// PRD #634 (surface-only): a run that completed because an operator scope directive
// narrowed it (status='completed' + stop_kind='scope_capped') renders the narrowed-scope
// section plus an `N of M milestones` count element, while its fallback flags the cap. A
// normal completion (stop_kind unset) keeps the plain `✅ *Completed*` shape and fallback.
func TestRenderThreadBlocksScopeCappedCompletion(t *testing.T) {
	capped := milestoneRun(t, 3, 7, "")
	capped.Status = "completed"
	capped.StopKind = txt("scope_capped")

	blocks, fallback, ok := renderThreadBlocks(capped, "https://uzi.example", nil)
	if !ok {
		t.Fatal("scope-capped completion must thread an event")
	}
	_, section := blockSummary(blocks)
	if !strings.Contains(section, "✅ *Completed — narrowed by operator scope directive*") {
		t.Errorf("scope-capped section = %q, want the narrowed-scope label", section)
	}
	if !strings.Contains(contextText(blocks), "3 of 7 milestones") {
		t.Errorf("scope-capped context = %q, want `3 of 7 milestones`", contextText(blocks))
	}
	if fallback != "Completed (scope-capped) · grp/repo#42" {
		t.Errorf("scope-capped fallback = %q, want it to flag the cap", fallback)
	}

	// A normal completion is unchanged: plain label, plain fallback, no milestone count.
	normal := milestoneRun(t, 3, 7, "")
	normal.Status = "completed"
	blocks, fallback, ok = renderThreadBlocks(normal, "https://uzi.example", nil)
	if !ok {
		t.Fatal("normal completion must thread an event")
	}
	_, section = blockSummary(blocks)
	if section != "✅ *Completed*" {
		t.Errorf("normal completed section = %q, want plain `✅ *Completed*`", section)
	}
	if strings.Contains(contextText(blocks), "milestones") {
		t.Errorf("normal completed must not render a milestone count: %q", contextText(blocks))
	}
	if fallback != "Completed · grp/repo#42" {
		t.Errorf("normal completed fallback = %q, want plain `Completed · grp/repo#42`", fallback)
	}
}

// issue #1418: a failed run whose committed work is human-landable (a human-landable
// fail_origin AND a preserved_patch OR an available recovery capture) threads
// "❌ *Failed — needs landing*", mirroring the scope-capped completion suffix, and flags
// the bucket in its fallback. An unrecoverable failure (landable origin, neither patch nor
// capture) and a plain failure (non-landable origin) both keep the plain "❌ *Failed*"
// shape. A run-cancelled failure still routes to the cancelled copy, untouched.
//
// Reddening mutation: drop the needs_landing suffix from renderThreadBlocks' failed arm →
// the two needs_landing rows fail on both section and fallback.
func TestRenderThreadBlocksNeedsLanding(t *testing.T) {
	// Pin the premises: the origins these cases lean on must sit on the right side of the
	// human-landable line, so a future change to that set fails here loudly, not silently.
	if !workersvc.IsHumanLandableFailOrigin("workflow_scope_missing") ||
		!workersvc.IsHumanLandableFailOrigin("push_secret_blocked") {
		t.Fatal("test premise: workflow_scope_missing and push_secret_blocked must be human-landable")
	}
	if workersvc.IsHumanLandableFailOrigin("agent_failure") {
		t.Fatal("test premise: agent_failure must NOT be human-landable")
	}

	// needs_landing via a preserved_patch: landable origin + HasPreservedPatch.
	needsLandingPatch := baseRun("failed")
	needsLandingPatch.FailOrigin = txt("workflow_scope_missing")
	needsLandingPatch.HasPreservedPatch = true

	// needs_landing via an available capture: landable origin + HasAvailableCapture, no patch.
	needsLandingCapture := baseRun("failed")
	needsLandingCapture.FailOrigin = txt("push_secret_blocked")
	needsLandingCapture.HasAvailableCapture = true

	// unrecoverable: landable origin, but neither patch nor capture → plain Failed.
	unrecoverable := baseRun("failed")
	unrecoverable.FailOrigin = txt("workflow_scope_missing")

	// plain failure: a non-landable origin (even with a preserved_patch) → plain Failed.
	plainFailed := baseRun("failed")
	plainFailed.FailOrigin = txt("agent_failure")
	plainFailed.HasPreservedPatch = true

	// a cancelled failure still routes to the cancelled copy, needs_landing inputs or not.
	cancelledLandable := baseRun("failed")
	cancelledLandable.StopKind = txt("cancelled")
	cancelledLandable.FailOrigin = txt("workflow_scope_missing")
	cancelledLandable.HasPreservedPatch = true

	for _, tc := range []struct {
		name         string
		rc           store.GetSlackRunContextRow
		wantSection  string
		wantFallback string
	}{
		{"needs-landing-patch", needsLandingPatch, "❌ *Failed — needs landing*", "Failed (needs landing) · grp/repo#42"},
		{"needs-landing-capture", needsLandingCapture, "❌ *Failed — needs landing*", "Failed (needs landing) · grp/repo#42"},
		{"unrecoverable", unrecoverable, "❌ *Failed*", "Failed · grp/repo#42"},
		{"plain-failed-non-landable", plainFailed, "❌ *Failed*", "Failed · grp/repo#42"},
		{"cancelled-still-cancelled", cancelledLandable, "🚫 *Cancelled*", "Cancelled · grp/repo#42"},
	} {
		blocks, fallback, ok := renderThreadBlocks(tc.rc, "https://uzi.example", nil)
		if !ok {
			t.Errorf("%s: ok=false, want a threaded event", tc.name)
			continue
		}
		_, section := blockSummary(blocks)
		if section != tc.wantSection {
			t.Errorf("%s: section = %q, want %q", tc.name, section, tc.wantSection)
		}
		if fallback != tc.wantFallback {
			t.Errorf("%s: fallback = %q, want %q", tc.name, fallback, tc.wantFallback)
		}
	}
}

// PRD #1190: the ordinary pause thread event reads "‖ *Paused*" and, when the run has
// published a checkpoint, carries `checkpoint <short>` — the first 7 chars of checkpoint_tip
// — alongside the `after milestone N` clause and the resume hint. A run that never published
// a checkpoint omits the clause (the arm's "omit when absent" convention).
func TestRenderThreadBlocksPausedCarriesCheckpoint(t *testing.T) {
	rc := milestoneRun(t, 2, 5, "")
	rc.Status = "paused"
	rc.CheckpointTip = txt("abc1234def5678") // >7 chars: must be truncated

	blocks, fallback, ok := renderThreadBlocks(rc, "https://uzi.example", nil)
	if !ok {
		t.Fatal("a paused transition must thread an event")
	}
	_, section := blockSummary(blocks)
	if section != "‖ *Paused*" {
		t.Errorf("paused section = %q, want the neutral pause header", section)
	}
	if strings.Contains(section, "by you") {
		t.Errorf("paused section must not attribute the pause to its reader: %q", section)
	}
	ctx := contextText(blocks)
	if !strings.Contains(ctx, "checkpoint abc1234") {
		t.Fatalf("paused context = %q, want `checkpoint abc1234` (first 7 chars)", ctx)
	}
	if strings.Contains(ctx, "abc1234def") {
		t.Fatalf("paused context = %q, must truncate checkpoint_tip to 7 chars", ctx)
	}
	if !strings.Contains(ctx, "after milestone 2") {
		t.Fatalf("paused context = %q, want the `after milestone 2` clause", ctx)
	}
	if !strings.Contains(ctx, "uzi run resume "+rc.ID.String()) {
		t.Fatalf("paused context = %q, want the resume hint", ctx)
	}
	if fallback != "Paused · grp/repo#42" {
		t.Errorf("paused fallback = %q, want the neutral pause summary", fallback)
	}
	if strings.Contains(fallback, "by you") {
		t.Errorf("paused fallback must not attribute the pause to its reader: %q", fallback)
	}

	// A run with no published checkpoint omits the clause entirely.
	rc.CheckpointTip = pgtype.Text{}
	blocks, _, _ = renderThreadBlocks(rc, "https://uzi.example", nil)
	if strings.Contains(contextText(blocks), "checkpoint") {
		t.Fatalf("a run with no checkpoint must omit the clause: %q", contextText(blocks))
	}
}

// A non-terminal, non-park transition threads nothing (ok=false).
func TestRenderThreadBlocksSkipsRunningAndQueued(t *testing.T) {
	for _, status := range []string{"queued", "running", "claimed", "awaiting_approval"} {
		if _, _, ok := renderThreadBlocks(baseRun(status), "https://uzi.example", nil); ok {
			t.Errorf("%s must not thread a terminal event", status)
		}
	}
}

// The failed reason is untrusted free text: it rides its OWN section (never a context
// element), scrubbed and escaped, and the fallback carries the escaped reason too.
func TestRenderThreadBlocksFailedReasonIsAnEscapedSection(t *testing.T) {
	rc := baseRun("failed")
	rc.FailureReason = txt("boom <@U9> leaked sk-ant-abc123DEF")
	blocks, fallback, ok := renderThreadBlocks(rc, "https://uzi.example", nil)
	if !ok {
		t.Fatal("failed must thread an event")
	}
	_, section := blockSummary(blocks)
	if strings.Contains(section, "<@U9>") || !strings.Contains(section, "&lt;@U9&gt;") {
		t.Errorf("reason not escaped in its section: %q", section)
	}
	if strings.Contains(section, "sk-ant-abc123DEF") || strings.Contains(fallback, "sk-ant-abc123DEF") {
		t.Errorf("reason not scrubbed: section=%q fallback=%q", section, fallback)
	}
}

// Emoji-presentation across the thread events, same guard as the root.
func TestRenderThreadBlocksUseEmojiPresentation(t *testing.T) {
	completedMR := baseRun("completed")
	completedMR.MrIid = text8(7)
	for _, rc := range []store.GetSlackRunContextRow{
		completedMR,
		baseRun("cancelled"),
		parkedCtx("five_hour", time.Hour, 2),
	} {
		blocks, fallback, ok := renderThreadBlocks(rc, "https://uzi.example", nil)
		if !ok {
			t.Fatalf("%s: want a threaded event", rc.Status)
		}
		_, section := blockSummary(blocks)
		assertEmojiPresentation(t, section+contextText(blocks)+fallback)
	}
}

// --- PRD #122 M4: Slack milestone progress ---------------------------------------

func mjson(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal milestone jsonb: %v", err)
	}
	return b
}

// milestoneRun is a running run with a frozen list of `total` milestones (ids m1..mN,
// titles "Milestone N"), `done` of them completed (m1..mDone), and an optional
// in-progress id.
func milestoneRun(t *testing.T, done, total int, inProgress string) store.GetSlackRunContextRow {
	t.Helper()
	rc := baseRun("running")
	frozen := make([]apitypes.Milestone, total)
	for i := 0; i < total; i++ {
		frozen[i] = apitypes.Milestone{ID: fmt.Sprintf("m%d", i+1), Title: fmt.Sprintf("Milestone %d", i+1)}
	}
	completed := make([]string, done)
	for i := 0; i < done; i++ {
		completed[i] = fmt.Sprintf("m%d", i+1)
	}
	rc.MilestonesFrozen = mjson(t, frozen)
	rc.MilestonesCompleted = mjson(t, completed)
	if inProgress != "" {
		rc.MilestonesInProgress = mjson(t, []string{inProgress})
	}
	return rc
}

// The root status line of a milestone-structured run carries the compact `3/7` counter,
// re-rendered in place on the existing anchor like every other state edit.
func TestNotifierRootCarriesMilestoneCounter(t *testing.T) {
	rc := milestoneRun(t, 3, 7, "")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || !strings.Contains(root.sectionText, "Running") || !strings.Contains(root.contextText, "🧩 3/7 milestones") {
		t.Fatalf("root must carry Running + the `🧩 3/7 milestones` context counter: %+v", fp.updateBlocks)
	}
}

// A count-advancing `running` report posts exactly ONE thread line (with the in-progress
// title) and records the new notified count.
func TestNotifierPostsMilestoneLineOnAdvance(t *testing.T) {
	rc := milestoneRun(t, 3, 7, "m4")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg: store.SlackRunMessage{
			RunID: rc.ID, ChannelID: "D1", RootTs: "ts1",
			MilestonesNotifiedCompleted: pgtype.Int4{Int32: 2, Valid: true}, // last posted 2/7
		},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.posts) != 1 || fp.posts[0].thread != "ts1" {
		t.Fatalf("want exactly one milestone thread line under the root: %+v", fp.posts)
	}
	if !strings.Contains(fp.posts[0].text, "🧩 3/7 · working Milestone 4") {
		t.Fatalf("milestone line = %q, want `🧩 3/7 · working Milestone 4`", fp.posts[0].text)
	}
	if len(fs.milestoneSet) != 1 || fs.milestoneSet[0].Count.Int32 != 3 || !fs.milestoneSet[0].Count.Valid {
		t.Fatalf("advanced notified count not recorded as 3: %+v", fs.milestoneSet)
	}
}

// The initial root post (the ErrNoRows first-transition branch) must NEVER carry a
// milestone progress line, even when the run is already mid-progress when Slack is
// first linked. handleMilestone lives only in the existing-message branch; this pins
// that so a future edit that hoists the call above the switch is caught. Without this
// test every other milestone case (all take the existing-message branch) still passes.
func TestNotifierFirstPostCarriesNoMilestoneLine(t *testing.T) {
	rc := milestoneRun(t, 3, 7, "m4") // already 3/7 done at first link
	fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msgErr: pgx.ErrNoRows}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.blocks) != 1 || fp.blocks[0].thread != "" {
		t.Fatalf("want exactly one top-level root block, no threaded line: %+v", fp.blocks)
	}
	if len(fp.posts) != 0 {
		t.Fatalf("first post must not carry a milestone advance thread line: %+v", fp.posts)
	}
	if len(fs.milestoneSet) != 0 {
		t.Fatalf("first post must not record a notified count: %+v", fs.milestoneSet)
	}
	// The root itself still shows the compact counter — that is the context counter, not a line.
	if !strings.Contains(fp.blocks[0].contextText, "3/7") {
		t.Fatalf("root should still carry the `3/7` context counter: %q", fp.blocks[0].contextText)
	}
}

// When nothing is in progress, the thread line drops the ` · working …` suffix.
func TestNotifierMilestoneLineDropsWorkingSuffixWhenIdle(t *testing.T) {
	rc := milestoneRun(t, 1, 7, "") // no in-progress id
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"}, // NULL notified → 0
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.posts) != 1 || fp.posts[0].text != "🧩 1/7" {
		t.Fatalf("want a bare `🧩 1/7` line with no working suffix: %+v", fp.posts)
	}
}

// A repeated `running` report at the SAME completed count posts NO thread line — dedup is
// on the new notified-count column, not on status.
func TestNotifierDoesNotRepostMilestoneOnUnchangedCount(t *testing.T) {
	rc := milestoneRun(t, 3, 7, "m4")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg: store.SlackRunMessage{
			RunID: rc.ID, ChannelID: "D1", RootTs: "ts1",
			MilestonesNotifiedCompleted: pgtype.Int4{Int32: 3, Valid: true}, // already posted 3/7
		},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.posts) != 0 {
		t.Fatalf("an unchanged count must not re-post a milestone line: %+v", fp.posts)
	}
	if len(fs.milestoneSet) != 0 {
		t.Fatalf("an unchanged count must not record a new notified count: %+v", fs.milestoneSet)
	}
	// The root is still re-edited and keeps the counter.
	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || !strings.Contains(root.contextText, "3/7") {
		t.Fatalf("root should still carry the counter on a re-broadcast: %+v", fp.updateBlocks)
	}
}

// A `+2` jump in one turn (1/7 → 3/7) posts ONE line and does not lose the jump: the
// count moves straight to 3, not to 2.
func TestNotifierMilestonePlusTwoPostsOneLine(t *testing.T) {
	rc := milestoneRun(t, 3, 7, "m4")
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg: store.SlackRunMessage{
			RunID: rc.ID, ChannelID: "D1", RootTs: "ts1",
			MilestonesNotifiedCompleted: pgtype.Int4{Int32: 1, Valid: true}, // last posted 1/7
		},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.posts) != 1 || !strings.Contains(fp.posts[0].text, "🧩 3/7") {
		t.Fatalf("a +2 jump must post exactly one line at the new count 3/7: %+v", fp.posts)
	}
	if len(fs.milestoneSet) != 1 || fs.milestoneSet[0].Count.Int32 != 3 {
		t.Fatalf("the jump must record the new count 3, not lose it: %+v", fs.milestoneSet)
	}
}

// An unlinked / opted-out run (ErrNoRows on delivery) gets nothing — no milestone line,
// no notified write — and is otherwise unaffected.
func TestNotifierMilestoneUnlinkedGetsNothing(t *testing.T) {
	rc := milestoneRun(t, 3, 7, "m4")
	fs := &fakeNotifStore{rc: rc, deliveryErr: pgx.ErrNoRows}
	fp := &fakePoster{}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	if len(fp.posts) != 0 || len(fp.updates) != 0 {
		t.Fatalf("an unlinked owner must receive no Slack call: posts=%+v updates=%+v", fp.posts, fp.updates)
	}
	if len(fs.milestoneSet) != 0 {
		t.Fatalf("an unlinked owner must record no notified count: %+v", fs.milestoneSet)
	}
}

// A run with NO milestones behaves exactly as today: no counter on the root line and no
// milestone thread line.
func TestNotifierNoMilestonesBehavesAsToday(t *testing.T) {
	rc := baseRun("running") // no milestone columns set
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg:      store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "running"})

	root, ok := findUpdateBlock(fp.updateBlocks, "ts1")
	if !ok || regexp.MustCompile(`[0-9]+/[0-9]+`).MatchString(root.contextText) {
		t.Fatalf("a no-milestone run's root must carry no milestone counter: %+v", fp.updateBlocks)
	}
	if len(fp.posts) != 0 {
		t.Fatalf("a no-milestone run must post no milestone thread line: %+v", fp.posts)
	}
	if len(fs.milestoneSet) != 0 {
		t.Fatalf("a no-milestone run must record no notified count: %+v", fs.milestoneSet)
	}
}

// TestForgeMrVocabulary pins the Go twins of web/src/lib/forgeNoun.ts (PRD #65 D2,
// #238 D2): a Forgejo or GitHub run's DM reads "PR #N", a GitLab (or unknown/absent)
// run "MR !N". Both PR-forges must be named explicitly so a missing github arm never
// silently renders GitLab's form.
func TestForgeMrVocabulary(t *testing.T) {
	for _, tc := range []struct {
		forge        string
		abbrev, sref string
	}{
		{"github", "PR", "#"},
		{"forgejo", "PR", "#"},
		{"gitlab", "MR", "!"},
		{"", "MR", "!"},
		{"something_else", "MR", "!"},
	} {
		if got := forgeMrAbbrev(tc.forge); got != tc.abbrev {
			t.Errorf("forgeMrAbbrev(%q) = %q, want %q", tc.forge, got, tc.abbrev)
		}
		if got := forgeMrRef(tc.forge); got != tc.sref {
			t.Errorf("forgeMrRef(%q) = %q, want %q", tc.forge, got, tc.sref)
		}
	}
}

// --- PRD #268 M2: the Block Kit root glyphs -------------------------------------

// statusGlyph is the canonical (emoji, label) per status on the root line. This pins
// the exact pair for every arm, including the `failed` cancellation stamp that
// reads as Cancelled, so a later edit that swaps a glyph or reword is caught.
func TestStatusGlyph(t *testing.T) {
	failedCancelled := baseRun("failed")
	failedCancelled.StopKind = txt("cancelled")

	for _, tc := range []struct {
		name         string
		rc           store.GetSlackRunContextRow
		emoji, label string
	}{
		{"queued", baseRun("queued"), "⏳", "Queued"},
		{"claimed", baseRun("claimed"), "▶️", "Running"},
		{"running", baseRun("running"), "▶️", "Running"},
		{"awaiting_approval", baseRun("awaiting_approval"), "⏸️", "Needs your approval"},
		{"awaiting_input", baseRun("awaiting_input"), "❓", "Needs your answer"},
		// PRD #517: an interactive task parked awaiting the user's next follow-up. Reddening
		// mutation: remove the awaiting_followup case from statusGlyph → the default arm
		// returns ("", "awaiting_followup"), the raw enum with no emoji, so this row fails.
		// Distinct emoji + label from awaiting_input's ❓ "Needs your answer".
		{"awaiting_followup", baseRun("awaiting_followup"), "💬", "Awaiting your follow-up"},
		{"limit_wait", baseRun("limit_wait"), "⏸️", "Paused · usage limit"},
		{"completed", baseRun("completed"), "✅", "Completed"},
		{"failed", baseRun("failed"), "❌", "Failed"},
		{"cancelled", baseRun("cancelled"), "🚫", "Cancelled"},
		{"failed-run-cancelled", failedCancelled, "🚫", "Cancelled"},
	} {
		emoji, label := statusGlyph(tc.rc)
		if emoji != tc.emoji || label != tc.label {
			t.Errorf("statusGlyph(%s) = (%q, %q), want (%q, %q)", tc.name, emoji, label, tc.emoji, tc.label)
		}
	}
}

// issue #1418: the root/DM status line names the "needs landing" bucket for a failed run
// whose committed work is human-landable, keeping the ❌ glyph. An unrecoverable failure
// (landable origin, no patch/capture) and a plain failure (non-landable origin) both read
// plain "Failed"; a run-cancelled failure still reads "Cancelled".
//
// Reddening mutation: drop the needs_landing arm from statusGlyph → the two needs_landing
// rows fall through to plain "Failed" and fail.
func TestStatusGlyphNeedsLanding(t *testing.T) {
	needsLandingPatch := baseRun("failed")
	needsLandingPatch.FailOrigin = txt("workflow_scope_missing")
	needsLandingPatch.HasPreservedPatch = true

	needsLandingCapture := baseRun("failed")
	needsLandingCapture.FailOrigin = txt("push_secret_blocked")
	needsLandingCapture.HasAvailableCapture = true

	unrecoverable := baseRun("failed")
	unrecoverable.FailOrigin = txt("workflow_scope_missing")

	plainFailed := baseRun("failed")
	plainFailed.FailOrigin = txt("agent_failure")
	plainFailed.HasPreservedPatch = true

	cancelledLandable := baseRun("failed")
	cancelledLandable.StopKind = txt("cancelled")
	cancelledLandable.FailOrigin = txt("workflow_scope_missing")
	cancelledLandable.HasPreservedPatch = true

	for _, tc := range []struct {
		name         string
		rc           store.GetSlackRunContextRow
		emoji, label string
	}{
		{"needs-landing-patch", needsLandingPatch, "❌", "Failed — needs landing"},
		{"needs-landing-capture", needsLandingCapture, "❌", "Failed — needs landing"},
		{"unrecoverable", unrecoverable, "❌", "Failed"},
		{"plain-failed-non-landable", plainFailed, "❌", "Failed"},
		{"cancelled-still-cancelled", cancelledLandable, "🚫", "Cancelled"},
	} {
		emoji, label := statusGlyph(tc.rc)
		if emoji != tc.emoji || label != tc.label {
			t.Errorf("statusGlyph(%s) = (%q, %q), want (%q, %q)", tc.name, emoji, label, tc.emoji, tc.label)
		}
	}
}

// A run with no context elements (no milestones, no MR, non-flagged health, no deep
// link because base is empty) omits the context block entirely — Slack rejects an
// empty one — so rootBlocks returns exactly the single section block.
func TestRootBlocksOmitsEmptyContext(t *testing.T) {
	blocks, _ := rootBlocks(baseRun("running"), "")
	if len(blocks) != 1 {
		t.Fatalf("want exactly one block (context omitted when empty), got %d: %+v", len(blocks), blocks)
	}
	if _, ok := blocks[0].(*slack.SectionBlock); !ok {
		t.Fatalf("the single block must be a *slack.SectionBlock, got %T", blocks[0])
	}
}

// assertEmojiPresentation fails if s carries a bare monochrome glyph: the retired
// ✓ (U+2713, now fully replaced by 🧩), or a ▶ / ⏸ / ⚠ rune not immediately followed
// by the emoji-presentation variation selector U+FE0F. A strings.Contains check
// cannot express this — emoji presentation is a base rune + U+FE0F, so the scan must
// look at the NEXT rune, not the substring.
func assertEmojiPresentation(t *testing.T, s string) {
	t.Helper()
	runes := []rune(s)
	for i, r := range runes {
		if r == '✓' {
			t.Errorf("found bare U+2713 ✓ (should be fully replaced by 🧩): %q", s)
			continue
		}
		if r == '▶' || r == '⏸' || r == '⚠' {
			if i+1 >= len(runes) || runes[i+1] != '️' {
				t.Errorf("found monochrome %q not followed by U+FE0F variation selector: %q", string(r), s)
			}
		}
	}
}

// Every glyph the root emits is emoji-presentation (base rune + U+FE0F), never a bare
// monochrome codepoint, so the DM reads consistently beside the full-color ✅ ❌ 🚫.
// Exercises a running run (▶️), a completed run WITH an MR (✅ + 🔀), and a
// health-flagged run (⚠️) across the section, context and fallback strings.
func TestRootBlocksUseEmojiPresentation(t *testing.T) {
	completedMR := baseRun("completed")
	completedMR.MrIid = text8(7)

	for _, rc := range []store.GetSlackRunContextRow{
		baseRun("running"),
		completedMR,
		healthRun("running", "stalled"),
	} {
		blocks, fallback := rootBlocks(rc, "https://uzi.example")
		_, section := blockSummary(blocks)
		assertEmojiPresentation(t, section+contextText(blocks)+fallback)
	}
}

// A freshly posted gate card is stamped with the run's current plan-gate revision (PRD #1795
// M5), in the same generation-guarded write as its ts, and a re-card for a new plan version
// stamps the new revision. A run with no allocated revision (0) stamps NULL (a legacy card).
func TestNotifierGateCardStampsGateRevision(t *testing.T) {
	cases := []struct {
		name     string
		rev      int64
		stored   pgtype.Int4
		count    int64
		wantNull bool
	}{
		{"first card", 4, pgtype.Int4{}, 1, false},
		{"re-card for a new plan version", 9, pgtype.Int4{Int32: 1, Valid: true}, 2, false},
		{"no allocated revision", 0, pgtype.Int4{}, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			rc.GateRevision = tc.rev
			msg := store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateGeneration: tc.stored}
			if tc.stored.Valid {
				msg.GateTs, msg.GateState = txt("gate-old"), txt(gateStateOpen)
			}
			fs := &fakeNotifStore{rc: rc, delivery: txt("U1"), msg: msg, planCount: tc.count}
			n := NewNotifier(fs, &fakePoster{dmChannel: "D1"}, fixedBase, nil)
			n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

			if len(fs.gateSetGen) != 1 {
				t.Fatalf("want one fresh-gate anchor write: %+v", fs.gateSetGen)
			}
			got := fs.gateSetGen[0].GateRevision
			if tc.wantNull {
				if got.Valid {
					t.Fatalf("a run with no allocated revision must stamp NULL, got %d", got.Int64)
				}
				return
			}
			if !got.Valid || got.Int64 != tc.rev {
				t.Fatalf("the card must be stamped with revision %d, got %+v", tc.rev, got)
			}
		})
	}
}

// applyGateGen folds a recorded fresh-gate anchor write back into the fake's anchor row, so a
// multi-event sequence sees what the live guarded UPDATE would have stored.
func (f *fakeNotifStore) applyGateGen(t *testing.T) {
	t.Helper()
	if len(f.gateSetGen) == 0 {
		t.Fatal("no fresh-gate anchor write to apply")
	}
	w := f.gateSetGen[len(f.gateSetGen)-1]
	f.msg.GateTs, f.msg.GateState = w.GateTs, w.GateState
	f.msg.GateGeneration, f.msg.GateRevision = w.GateGeneration, w.GateRevision
}

// The revise window race (PRD #1795 M5 review): the worker saves plan N+1's run_message BEFORE
// it reports the N+1 gate, so a state event inside that window reads the run row at plan N /
// gate_revision N while CountRunPlanMessages already says N+1. It posts a card for plan N,
// stamped revision N, at generation N+1. When the real N+1 gate arrives the plan-message count
// is unchanged, so the generation guard alone would swallow it and every click on the stale card
// would answer "superseded" with no newer card to scroll to. A run revision above the anchor's
// stamped revision must re-card, superseding the stale card.
func TestNotifierRecardsWhenRevisionAdvancesAtSameGeneration(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan v1\nthe first approach")
	rc.GateRevision = 1
	fs := &fakeNotifStore{
		rc:       rc,
		delivery: txt("U1"),
		msg: store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1",
			GateGeneration: pgtype.Int4{Int32: 1, Valid: true}, GateRevision: pgtype.Int8{Int64: 1, Valid: true}},
		planCount: 2, // plan v2's message is saved; the run row still shows v1 at revision 1
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)

	// Event 1, inside the window: a card for plan v1, stamped revision 1, generation 2.
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if len(fs.gateSetGen) != 1 || fs.gateSetGen[0].GateGeneration.Int32 != 2 || fs.gateSetGen[0].GateRevision.Int64 != 1 {
		t.Fatalf("window event: want a card at generation 2 stamped revision 1: %+v", fs.gateSetGen)
	}
	fs.applyGateGen(t)
	staleTs := fs.msg.GateTs.String

	// Event 2, the real v2 gate: same plan-message count, revision 2.
	fs.rc.PlanMd = txt("## Plan v2\nthe revised approach")
	fs.rc.GateRevision = 2
	postsBefore := len(fp.blocks)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})

	if len(fs.gateSetGen) != 2 {
		t.Fatalf("the revision-2 gate must re-card even at an unchanged plan-message count: %+v", fs.gateSetGen)
	}
	w := fs.gateSetGen[1]
	if !w.GateRevision.Valid || w.GateRevision.Int64 != 2 || w.GateGeneration.Int32 != 2 {
		t.Fatalf("the re-card must be stamped revision 2 and keep generation 2: %+v", w)
	}
	fresh := fp.blocks[postsBefore:]
	if len(fresh) != 2 || !strings.Contains(fresh[0].sectionText, "revised approach") || len(fresh[1].actionIDs) == 0 {
		t.Fatalf("want the v2 plan in the thread plus a fresh gate card: %+v", fresh)
	}
	superseded, ok := findUpdateBlock(fp.updateBlocks, staleTs)
	if !ok || len(superseded.actionIDs) != 0 || !strings.Contains(superseded.sectionText, gateRecardSupersededText) {
		t.Fatalf("the stale revision-1 card must be superseded button-free: %+v", fp.updateBlocks)
	}

	// Event 3, a redundant re-broadcast of the revision-2 gate: no spam.
	fs.applyGateGen(t)
	postsBefore = len(fp.blocks)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if len(fp.blocks) != postsBefore || len(fs.gateSetGen) != 2 {
		t.Fatalf("a same-revision re-broadcast must not re-card: blocks=%+v gen=%+v", fp.blocks[postsBefore:], fs.gateSetGen)
	}
}

// A legacy anchor (NULL stamped revision) reads as revision 0: the run's first real revision at
// the same generation re-cards it once, the card is stamped with that revision, and a repeat
// event for the same revision stays silent.
func TestNotifierLegacyAnchorRecardsOnceAtFirstRevision(t *testing.T) {
	rc := baseRun("awaiting_approval")
	rc.PlanMd = txt("## Plan\ndo the thing")
	rc.GateRevision = 1
	fs := &fakeNotifStore{
		rc:        rc,
		delivery:  txt("U1"),
		msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1", GateTs: txt("gate-ts"), GateState: txt(gateStateOpen), GateGeneration: pgtype.Int4{Int32: 1, Valid: true}},
		planCount: 1,
	}
	fp := &fakePoster{dmChannel: "D1"}
	n := NewNotifier(fs, fp, fixedBase, nil)
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if len(fs.gateSetGen) != 1 {
		t.Fatalf("a legacy anchor must be re-carded once at the first revision: gen writes=%+v", fs.gateSetGen)
	}
	w := fs.gateSetGen[0]
	if w.GateGeneration.Int32 != 1 || !w.GateRevision.Valid || w.GateRevision.Int64 != 1 {
		t.Fatalf("re-card must stay at generation 1 stamped revision 1, got %+v", w)
	}
	cards := len(fp.blocks)

	// The store applied the write: the anchor is now stamped with revision 1.
	fs.msg.GateTs, fs.msg.GateState, fs.msg.GateGeneration, fs.msg.GateRevision = w.GateTs, w.GateState, w.GateGeneration, w.GateRevision
	n.handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
	if len(fs.gateSetGen) != 1 || len(fp.blocks) != cards {
		t.Fatalf("a repeat event for the same revision must not re-card: gen writes=%d blocks %d->%d", len(fs.gateSetGen), cards, len(fp.blocks))
	}
}

func TestNotifierCrossCheckGateReasonDiffRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, want  string
		reason, sub pgtype.Text
	}{
		{"shown with planning_diff_refused", "planning diff refused (unsupported entry)", txt("planning_diff_refused"), txt("unsupported_entry")},
		{"masked under another reason", "revise", txt("revise"), txt("unsupported_entry")},
		{"absent sub-code", "planning diff refused", txt("planning_diff_refused"), pgtype.Text{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := baseRun("awaiting_approval")
			fs := &fakeNotifStore{
				rc: rc,
				crossCheckRun: store.Run{ID: rc.ID, PlanCrossCheckRequired: true, Harness: "claude",
					PlanCrossCheckGateReason: tc.reason, PlanCrossCheckDiffRefusal: tc.sub},
				delivery:  txt("U1"),
				msg:       store.SlackRunMessage{RunID: rc.ID, ChannelID: "D1", RootTs: "ts1"},
				planCount: 1,
			}
			fp := &fakePoster{dmChannel: "D1"}
			NewNotifier(fs, fp, fixedBase, nil).handle(context.Background(), stateEvent{runID: rc.ID, status: "awaiting_approval"})
			if len(fp.blocks) != 1 {
				t.Fatalf("gate blocks = %+v", fp.blocks)
			}
			section := fp.blocks[0].sectionText
			if !strings.Contains(section, "Plan cross-check: "+tc.want) {
				t.Fatalf("section %q, want reason %q", section, tc.want)
			}
			if tc.name != "shown with planning_diff_refused" && strings.Contains(section, "unsupported") {
				t.Fatalf("sub-code leaked: %q", section)
			}
		})
	}
}

// gateClearRec is the NULL gate write a gate clear makes, recorded by the fake.
type gateClearRec struct {
	RunID             uuid.UUID
	ChannelID, RootTs string
	GateTs, GateState pgtype.Text
}
