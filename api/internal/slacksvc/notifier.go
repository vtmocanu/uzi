package slacksvc

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// NotifierStore is the slice of generated queries the notifier reads/writes.
// *store.Queries satisfies it.
type NotifierStore interface {
	IsCodexEarlyResetCurrent(context.Context, store.IsCodexEarlyResetCurrentParams) (bool, error)
	IsCodexWeeklyWarningCurrent(context.Context, store.IsCodexWeeklyWarningCurrentParams) (bool, error)
	PruneNotificationsForUser(ctx context.Context, arg store.PruneNotificationsForUserParams) (int64, error)
	GetSlackRunContext(ctx context.Context, runID uuid.UUID) (store.GetSlackRunContextRow, error)
	GetRunByID(ctx context.Context, runID uuid.UUID) (store.Run, error)
	// GetLatestPlanCrossCheckSummary backs the one-line gated plan cross-check outcome
	// on the gate card (PRD #3708). No row = not checked.
	GetLatestPlanCrossCheckSummary(ctx context.Context, arg store.GetLatestPlanCrossCheckSummaryParams) (store.GetLatestPlanCrossCheckSummaryRow, error)
	// GetCodeCrossCheckForOwner backs the completed parent's incomplete Code cross-check
	// advisory (issue #3813). Owner-bound, no lock. No row = not recorded.
	GetCodeCrossCheckForOwner(ctx context.Context, arg store.GetCodeCrossCheckForOwnerParams) (store.CrossCheck, error)
	// GetActivePublicationResume reads the run's active publication intent (issue #1324): the
	// notifier takes a publication park's hold reason from it. No row (pgx.ErrNoRows) = none.
	GetActivePublicationResume(ctx context.Context, runID uuid.UUID) (store.RunPublicationResume, error)
	// GetSlackChatContext is the repo-less context for a CHAT run (PRD #191 M2b): the
	// notifier falls back to it on the run-context ErrNoRows so a Slack-anchored chat's
	// terminal transitions reach the DM. A non-chat id returns ErrNoRows.
	GetSlackChatContext(ctx context.Context, runID uuid.UUID) (store.GetSlackChatContextRow, error)
	GetSlackDeliveryForUser(ctx context.Context, id uuid.UUID) (pgtype.Text, error)
	// MarkNotificationSlackDelivered settles a durable notification's Slack delivery
	// (issue #1675): called once the DM is posted, or when the owner has no Slack link.
	MarkNotificationSlackDelivered(ctx context.Context, id uuid.UUID) error
	GetSlackRunMessage(ctx context.Context, runID uuid.UUID) (store.SlackRunMessage, error)
	InsertSlackRunAnchor(ctx context.Context, arg store.InsertSlackRunAnchorParams) (store.SlackRunMessage, error)
	// ClearSlackRunGateIf closes the gate anchor only while it still shows the gate the caller
	// closed (PRD #4845): gate_ts and gate_generation must match, fenced to the caller's anchor.
	// pgx.ErrNoRows = the gate moved on, the anchor moved, or delivery is invalidated.
	ClearSlackRunGateIf(ctx context.Context, arg store.ClearSlackRunGateIfParams) (store.SlackRunMessage, error)
	// InvalidateSlackRunDelivery marks the run's anchor undeliverable (PRD #4845), idempotently;
	// pgx.ErrNoRows = the anchor is no longer at the caller's coordinates.
	InvalidateSlackRunDelivery(ctx context.Context, arg store.InvalidateSlackRunDeliveryParams) (store.SlackRunMessage, error)
	// SwapSlackRunAnchor installs a replacement root over an INVALIDATED anchor (PRD #4845), a
	// compare-and-swap on the old coordinates; pgx.ErrNoRows = another writer got there first.
	SwapSlackRunAnchor(ctx context.Context, arg store.SwapSlackRunAnchorParams) (store.SlackRunMessage, error)
	// GetAnswerSubmissionReceipt backs PublishQuestionCard's receipt read (PRD #4847).
	GetAnswerSubmissionReceipt(ctx context.Context, arg store.GetAnswerSubmissionReceiptParams) (store.AnswerSubmissionReceipt, error)
	// ClearSlackRunGateUnclaimed clears the open-gate anchor when the run is resolved from EITHER
	// surface (PRD #25 M4, cross-surface idempotency). It is refused (no row) while a claim holds
	// the anchor (PRD #4847): a claimed decision is reconciled first, never overwritten.
	ClearSlackRunGateUnclaimed(ctx context.Context, runID uuid.UUID) (store.SlackRunMessage, error)
	// ClearSlackRunGateObserved is ClearSlackRunGateUnclaimed fenced on the observed gate_ts and
	// gate_state and on the caller's anchor (PRD #4845): no row = the anchor moved (re-carded,
	// re-claimed, state changed, delivery invalidated) and nothing was cleared. Never touches
	// gate_decided_revision.
	ClearSlackRunGateObserved(ctx context.Context, arg store.ClearSlackRunGateObservedParams) (store.SlackRunMessage, error)
	// SetSlackRunGateGenUnclaimed records a FRESH gate anchor together with its plan generation
	// (PRD #41 Decision 10d), generation-guarded so a slow drain can't clobber a newer gate,
	// fenced to the caller's anchor (PRD #4845), and refused while a claim holds the anchor. No
	// row = the write was refused.
	SetSlackRunGateGenUnclaimed(ctx context.Context, arg store.SetSlackRunGateGenUnclaimedParams) (store.SlackRunMessage, error)
	// CountRunPlanMessages returns the number of kind='plan' run_messages for a run —
	// the monotonic plan generation the notifier uses to tell a new plan version from a
	// redundant awaiting_approval re-broadcast (PRD #41 Decision 10a/e).
	CountRunPlanMessages(ctx context.Context, runID uuid.UUID) (int64, error)
	// GetLatestRunQuestion returns the newest kind='question' run_message payload —
	// the clarification question a parked run is waiting on (PRD #88 M3). No row = the
	// question is not flushed yet; the notifier waits rather than posting a park it
	// cannot explain.
	GetLatestRunQuestion(ctx context.Context, runID uuid.UUID) ([]byte, error)
	// SetSlackRunQuestion records which question the run's thread already carries, so a
	// re-park on the SAME question after a worker death does not post it twice.
	SetSlackRunQuestion(ctx context.Context, arg store.SetSlackRunQuestionParams) (store.SlackRunMessage, error)
	// ClearSlackRunQuestionIf retires the recorded question card (issue #4869): a compare-and-swap
	// on the shown card (question_id + question_ts), fenced to the anchor. No row = it moved on.
	ClearSlackRunQuestionIf(ctx context.Context, arg store.ClearSlackRunQuestionIfParams) (store.SlackRunMessage, error)
	// SetSlackRunMilestoneNotified records the last completed-milestone COUNT the notifier
	// posted a `🧩 N/M` thread line for (PRD #122 M4), generation-guarded so a redelivered
	// `running` report cannot re-post a line the thread already carries. Distinct from
	// gate_generation (the plan gate's own counter).
	SetSlackRunMilestoneNotified(ctx context.Context, arg store.SetSlackRunMilestoneNotifiedParams) (store.SlackRunMessage, error)
	// SetSlackRunLimitPause stamps the pending usage-limit park's start (the run's
	// status_since) on the anchor (PRD #1116). It is its own column, so a park can
	// never clear a gate/question and vice versa; overwrite is correct because a
	// re-park always follows a consumed resume.
	SetSlackRunLimitPause(ctx context.Context, arg store.SetSlackRunLimitPauseParams) (store.SlackRunMessage, error)
	// ClearSlackRunLimitPause consumes the park marker on the next transition via a
	// compare-and-swap on @at (PRD #1116): no row = a newer park or an already-cleared
	// marker did not match, so a stale clear can never wipe a newer park's marker.
	ClearSlackRunLimitPause(ctx context.Context, arg store.ClearSlackRunLimitPauseParams) (store.SlackRunMessage, error)
	// GetLatestCredentialSwitchSince returns the newest 'credential_switch' run_message payload
	// minted after @since — the durable evidence that a token switch was applied during this
	// park cycle (PRD #1247 M9, D14). handleLimitResume uses it to name the new token in the
	// ▶️ Resumed DM; no row (pgx.ErrNoRows) = no switch this cycle, so the DM is unchanged.
	GetLatestCredentialSwitchSince(ctx context.Context, arg store.GetLatestCredentialSwitchSinceParams) ([]byte, error)
	// GetSecretEnablement re-reads a fenced notification's credential immediately before
	// its DM is posted (PRD #1732 D13), so an alert queued before a disable is dropped at
	// dispatch. Owner-scoped: another user's id reads as no row.
	GetSecretEnablement(ctx context.Context, arg store.GetSecretEnablementParams) (store.GetSecretEnablementRow, error)
}

// Poster is the outbound Slack surface the notifier drives: open a DM channel and
// post / edit messages with the bot token. The production implementation
// (slackPoster) reads the current bot token from settings per call so a hot
// token rotation is picked up; tests inject a recording fake.
type Poster interface {
	// OpenDM returns the DM channel id for a Slack user id.
	OpenDM(ctx context.Context, slackUserID string) (string, error)
	// Post posts text to a channel (threadTS "" = top level) and returns its ts.
	Post(ctx context.Context, channelID, threadTS, text string) (string, error)
	// Update edits a message in place.
	Update(ctx context.Context, channelID, ts, text string) error
	// PostBlocks posts a Block Kit message (threadTS "" = top level); fallbackText
	// is the notification/plain-text fallback. Used for the link-confirmation DM
	// (Confirm / Not me) and the approval gate (Approve / Reject).
	PostBlocks(ctx context.Context, channelID, threadTS, fallbackText string, blocks []slack.Block) (string, error)
	// PostThreadBroadcast posts a Block Kit thread reply that Slack also shows in the
	// conversation (reply_broadcast), through the same single send as PostBlocks. threadTS is
	// required: an empty one is refused before any request. Used only for a run's terminal reply
	// (#5022).
	PostThreadBroadcast(ctx context.Context, channelID, threadTS, fallbackText string, blocks []slack.Block) (string, error)
	// UpdateBlocks edits a message in place to a new Block Kit body (fallbackText is
	// the plain-text fallback). The gate flow swaps its buttons for a resolved or
	// superseded state, which a text-only Update could not do.
	UpdateBlocks(ctx context.Context, channelID, ts, fallbackText string, blocks []slack.Block) error
	// PostEphemeral sends a message only the given user sees in the channel (a
	// stale-click or unlinked-user notice), so those transient replies don't persist
	// in the DM history.
	PostEphemeral(ctx context.Context, channelID, userID, text string) error
	// AddReaction adds an emoji reaction to a message — the ✅ ack on an accepted
	// inbound thread reply (PRD #25 M5). Best-effort.
	AddReaction(ctx context.Context, channelID, ts, emoji string) error
	// DeleteMessage deletes a message the bot posted (chat.delete). Used only to retire a root
	// the notifier posted and then lost the right to keep (a lost anchor insert or swap race);
	// best-effort, the caller logs a failure.
	DeleteMessage(ctx context.Context, channelID, ts string) error
	// LookupUserByEmail resolves a workspace member's email to their Slack user id
	// (users.lookupByEmail), for the email auto-match pass. A not-found or any other
	// Slack error is returned to the caller, which treats it as "no match".
	LookupUserByEmail(ctx context.Context, email string) (string, error)
}

// notifierQueue bounds the in-memory event backlog. PublishState drops when full
// rather than block the request path (Slack is strictly best-effort).
const notifierQueue = 256

// judgeRunLabelTimeout is how long a judge review DM waits for the reviewed run's label before it
// posts without one. The deadline only signals cancellation: the drain still waits for the lookup to
// return, so a store that ignores its context can hold the drain past it.
const judgeRunLabelTimeout = 2 * time.Second

// notifierMsgQueue bounds the chat message-frame backlog (PRD #191 M3). Larger than
// notifierQueue because a chat turn emits many text frames; still bounded and
// drop-when-full (Slack streaming is best-effort — a dropped frame at worst strands a
// placeholder the deep link and the terminal status line still cover).
const notifierMsgQueue = 1024

// Notifier turns run state transitions into per-owner Slack DMs (PRD #25 M3). It
// implements workersvc.Broadcaster: PublishState enqueues and returns
// immediately (never blocks the run lifecycle), and a drain goroutine does the
// run/owner loads and the Slack calls. A Slack failure is logged (redacted) and
// never affects the run. Messages are content-minimized: status + issue title +
// links only, never plan/diff content, and every outbound string is scrubbed of
// secrets.
type Notifier struct {
	store   NotifierStore
	poster  Poster
	baseURL func(context.Context) (string, error)
	logger  *slog.Logger
	ch      chan stateEvent
	// notifyCh carries generic notifications (PRD #46 M2): judge reviews, halts,
	// override decisions, anything the notifysvc seam publishes. It is a SEPARATE
	// queue from ch on purpose: these events are not run-state transitions, so they share none of
	// the state path's run/repo rendering. The one run read they make is the judge review's
	// reviewed-run label (judgeRunLabel), a single bounded GetSlackRunContext lookup.
	notifyCh chan notifyEvent
	healthCh chan healthEvent
	// rootRenders is owned by the serial drain, like chatConvos; bounded by rememberRoot.
	rootRenders map[uuid.UUID]rootRender
	// msgCh carries chat run message frames for turn streaming (PRD #191 M3). A
	// SEPARATE queue from ch: message frames are higher-volume than state transitions
	// and their consumer is a parallel path (chatpost.go) that never touches the
	// repo-ful renderer.
	msgCh chan chatMsgEvent
	// qcardCh carries PublishQuestionCard requests (PRD #4847): a run's open question was
	// just answered by a surface that is not the question card itself.
	qcardCh chan QuestionCardRequest
	// qcards remembers what each run's question card was last edited to, so a redundant state
	// event edits nothing. Owned by the serial drain like rootRenders; entries are dropped on a
	// terminal event, so it tracks only live runs. A miss (restart) re-renders the card's current state once.
	qcards map[uuid.UUID]qcardMemo
	// siGates is the per-process dedupe of self_improve gate DMs (selfimprove_gate.go): the gate
	// revision of the last DM delivered for each run. Owned by the serial drain goroutine (the Run
	// loop) like qcards, so it takes no lock; entries are dropped on a terminal event. A restart
	// forgets it and can send a gate's DM again.
	siGates map[uuid.UUID]int64
	// chatConvos holds per-chat-run turn-coalescing state, OWNED BY the drain goroutine
	// (single-threaded, no lock). A present-but-nil value is the "known non-chat / no
	// anchor — skip" marker, set once so later frames for that run drop in O(1).
	chatConvos map[uuid.UUID]*chatConvo
	// chatDecided mirrors the skip decision for PublishMessage's hot path (called from
	// worker request goroutines), so a busy issue run stops enqueuing message frames
	// after the drain has classified it. sync.Map because it is written by the drain and
	// read by many publishers.
	chatDecided sync.Map
	// runTimeout is the instance-global RUN_TIMEOUT (config.RunTimeout): the wall-clock
	// fallback RunDeadline uses for a run with no frozen budget_wall_seconds (PRD #1189).
	// It lets the near-timeout DM name the same deadline the sweep and the run page use.
	// Zero until wired via WithRunTimeout; a zero value only affects the rare null-budget
	// run's deadline line, never the extension logic.
	runTimeout time.Duration
	// extensionCap reads the PER-REQUEST extension maximum (settings.RunExtensionCapSeconds)
	// so the near-timeout DM offers the `uzi run extend` command with a duration that fits
	// it and the run's remaining total-time room (PRD #1189 D9: never suggest a command that
	// would 409). nil until wired via WithExtensionCap; nil or a read error is treated as 0
	// (command omitted).
	extensionCap func(context.Context) (int, error)
	// runWallCeiling is the instance RUN_WALL_CEILING; with runTimeout it sizes the room the
	// extend bound reserves for a run's wall to scale up (workersvc.ExtensionRoomSeconds).
	// Zero until wired via WithRunWallCeiling; zero falls back to runTimeout in the room math.
	runWallCeiling      time.Duration
	notificationUserCap int32
	// judgeLabelTimeout bounds the reviewed-run lookup of a judge review DM (judgeRunLabel). Unexported
	// and without an option: NewNotifier sets judgeRunLabelTimeout, a test sets it directly.
	judgeLabelTimeout time.Duration
	// weeklyLimit returns the weekly-limit block of a run (PRD #4123), nil when it has none. nil
	// until wired via WithWeeklyLimit; unwired parks render exactly as before.
	weeklyLimit func(ctx context.Context, runID uuid.UUID) *apitypes.WeeklyLimitDTO
	// verifier gates every outbound run call on the owner's current verified DM (PRD #4845).
	verifier *DeliveryVerifier
	// prefs reads the owner's notification preferences and records what they held back (PRD #4849).
	// When it is also a QuietStore it carries the quiet window and the deferral writes (PRD #4850).
	// nil until wired via WithNotifyPrefs; unwired, every owner is on the defaults.
	prefs NotifyPrefsStore
	// cardDetails reads the owner's show_run_details preference (issue #4952). nil until wired via
	// WithCardDetails; unwired, every active card renders compact.
	cardDetails CardDetailsStore
	// anchorMoved are the OnAnchorMoved listeners, called from the writer or drain goroutine after a swap.
	anchorMoved []func(runID uuid.UUID, old, replacement store.SlackRunMessage)
	// homeMarker is the App Home change signal (SetHomeMarker); nil = off. Read by every goroutine
	// that marks a run, so it is an atomic pointer even though it is set before Run.
	homeMarker atomic.Pointer[func(runID uuid.UUID)]
	// cardSource is the run card source (SetRunCardSource); nil keeps today's root rendering.
	cardSource atomic.Pointer[cardSourceBox]
	// cardStore is the card bookkeeping slice of the store, discovered from the NotifierStore
	// (*store.Queries has it). Without it the card writer stays off, whatever the source.
	cardStore CardStore
	// cards is the single card writer (PRD #4845 module 4): the only code that posts or edits a
	// run's root once the card is active.
	cards *cardWriter
	// reconcileQueued holds the runs with a threadReconcile event already queued, so a burst of
	// writer passes enqueues one.
	reconcileQueued sync.Map
	// pendingNudges holds, per run, the health nudge a relink kept from posting (card mode: the
	// drain may not replace the root); the reconcile after the card writer's root move replays it (see replayHeldNudge).
	nudgeMu       sync.Mutex
	pendingNudges map[uuid.UUID]healthEvent

	// claimer reconciles a stuck Slack gate claim before the notifier re-cards or closes the
	// gate (PRD #4847). Nil (tests, or a deployment that never wires it) skips reconciliation.
	claimer GateClaimer

	// bootID is this process's id for scheduled sends (WithBootID, PRD #4850): the owner_instance of
	// every claim it makes. Zero keeps the scheduler off.
	bootID uuid.UUID
	// sched is the scheduler Run builds when it is on; the drain reads it for scheduled events.
	sched *scheduler
	// schedProgress counts what the scheduler and its drain have done (ScheduledQuiesced). It lives on
	// the notifier, not the scheduler, because Run assigns sched on its own goroutine.
	schedProgress schedProgress
	// lazyTZ holds the owners with a background zone fetch running (lazyTZRefresh).
	lazyTZ sync.Map
	// digestSource reads the data the daily digest renders besides its own tables (WithDigestSource,
	// digest.go). nil keeps the scheduler from selecting digests.
	digestSource DigestSource
}

// SetGateClaimer wires the claim seam the notifier reconciles a 'submitting' gate through. Call
// once at startup.
func (n *Notifier) SetGateClaimer(c GateClaimer) { n.claimer = c }

// NotifierOption configures retention and optional near-timeout health DM
// collaborators at construction without changing existing NewNotifier calls.
type NotifierOption func(*Notifier)

// WithNotificationUserCap sets the per-user retention cap after durable delivery.
// Non-positive values fall back to notifysvc.DefaultUserCap, matching notifysvc.New.
func WithNotificationUserCap(cap int) NotifierOption {
	c := int32(cap) //nolint:gosec // G115: small per-user retention cap, matching notifysvc.New
	if c <= 0 {
		c = notifysvc.DefaultUserCap
	}
	return func(n *Notifier) { n.notificationUserCap = c }
}

// WithRunTimeout sets the instance-global RUN_TIMEOUT used as the wall-clock fallback for
// a run with no frozen budget_wall_seconds when the notifier computes a run's deadline.
func WithRunTimeout(d time.Duration) NotifierOption {
	return func(n *Notifier) { n.runTimeout = d }
}

// WithRunWallCeiling sets the instance RUN_WALL_CEILING used, with the run timeout, to size
// the remaining total-time room in the near-timeout DM's suggested extend duration.
func WithRunWallCeiling(d time.Duration) NotifierOption {
	return func(n *Notifier) { n.runWallCeiling = d }
}

// WithExtensionCap sets the reader for the per-request extension maximum
// (settings.RunExtensionCapSeconds), so the near-timeout DM omits the extend command
// when extending is disabled or the run has no total-time room left, and otherwise
// suggests a duration within the maximum.
func WithExtensionCap(fn func(context.Context) (int, error)) NotifierOption {
	return func(n *Notifier) { n.extensionCap = fn }
}

// WithDeliveryVerifier injects the verifier shared with the gatekeeper, the gate modals, the card
// actions and the Home publisher, so they all use one DM cache. Without it the notifier builds
// one from its own store and poster.
func WithDeliveryVerifier(v *DeliveryVerifier) NotifierOption {
	return func(n *Notifier) { n.verifier = v }
}

// OnAnchorMoved registers a listener called, from the goroutine that made the swap (the card writer once a card source is set, else the drain), after a run's anchor was
// swapped to a replacement root (PRD #4845): old is the invalidated anchor, replacement the
// installed one. Register before Run; listeners must not block.
func (n *Notifier) OnAnchorMoved(fn func(runID uuid.UUID, old, replacement store.SlackRunMessage)) {
	n.anchorMoved = append(n.anchorMoved, fn)
}

// SetHomeMarker registers the App Home publisher's change signal (HomePublisher.MarkRun, PRD #4848):
// fn is called with a run id for every markCard above Telemetry (state, health, gate/question and
// decision marks), for the card sweep's status, terminal and invalidated marks, and when a run's
// anchor is invalidated, whether or not the live card is on. It is not called for a retry, wake or
// link-confirm mark (markCardAfter, WakeAt, OnLinkConfirmed). Set it before Run; nil turns it off.
// fn must not block (MarkRun only enqueues).
func (n *Notifier) SetHomeMarker(fn func(runID uuid.UUID)) {
	if fn == nil {
		n.homeMarker.Store(nil)
		return
	}
	n.homeMarker.Store(&fn)
}

// WithWeeklyLimit wires the weekly-limit source: the seven_day limit_wait park and the weekly-reserve
// pause lines append the block's reason and fix command. The function is the same one the run DTO
// uses (weeklylimit.Loader.ForRunID), so Slack and the web show one computation.
func WithWeeklyLimit(fn func(ctx context.Context, runID uuid.UUID) *apitypes.WeeklyLimitDTO) NotifierOption {
	return func(n *Notifier) { n.weeklyLimit = fn }
}

type stateEvent struct {
	runID  uuid.UUID
	status string
	// reconcile marks a threadReconcile event (PRD #4845): the drain runs only the run's gate,
	// question and pending gate close, never a root edit.
	reconcile bool
}

// notifyEvent is a generic notification bound for a user's DM (PRD #46 M2).
// title is a caller-set fixed label; body is dynamic, potentially untrusted free
// text; link is an in-app deep-link URL. emoji is a caller-set leading glyph and
// facts are caller-built TRUSTED short strings carrying intentional markup, built
// from closed enums/ints (PRD #268 M3). The untrusted fields (title, body) are
// escaped/scrubbed at render; facts are scrubbed but NOT escaped (see
// notificationBlocks). runLabel is not a publisher field: handleNotify derives it.
type notifyEvent struct {
	userID uuid.UUID
	title  string
	body   string
	link   string
	// linkLabel is the caller-set fixed label for link; empty ⇒ "Open in uzi".
	linkLabel    string
	emoji        string
	facts        []string
	deliveryTag  string
	codexAccount *notifysvc.CodexAccountFence
	// credential is the PRD #1732 D13 fence of a credential-specific alert; nil for
	// every other notification. handleNotify re-checks it just before posting.
	credential *notifysvc.CredentialFence
	// deliveryID is the notifications row of a durable delivery (issue #1675); handleNotify
	// stamps it delivered on success. Zero for a non-durable notification.
	deliveryID uuid.UUID
	// kind is the notifications.kind of the notification (SlackRender.Kind); empty or unknown
	// classifies as account (classOfKind, PRD #4849).
	kind string
	// notificationID and runID are the notifications row's id and run (SlackRender.NotificationID
	// and RunID; Nil = none). A quiet-hours deferral carries them, so its row never depends on the
	// notifications row still existing when the summary is drained (PRD #4850).
	notificationID uuid.UUID
	runID          uuid.UUID
	// runLabel names the run a judge review reviewed ("repo#iid title"). Only handleNotify sets it,
	// on the judge immediate-post path, after the label lookup (judgeRunLabel); empty renders as
	// before.
	runLabel string
}

// healthEvent is a run-health flag change (PRD #47 M4). nudge is set only when the
// sweeper judged the event nudge-worthy and already stamped health_notified_at, so
// the notifier threads exactly one DM; otherwise it only re-renders the root.
type healthEvent struct {
	runID  uuid.UUID
	health string
	reason string
	nudge  bool
	// since is the run's health_since when the nudge was held for a relink: the episode identity
	// (the same health value can recur after a clear). replay marks a re-driven nudge, posted only
	// while that episode is still current.
	since  pgtype.Timestamptz
	replay bool
}

// NewNotifier builds a Notifier. baseURL supplies the public base URL for deep
// links (settings.PublicBaseURL). Call Run in a goroutine.
func NewNotifier(s NotifierStore, poster Poster, baseURL func(context.Context) (string, error), logger *slog.Logger, opts ...NotifierOption) *Notifier {
	if logger == nil {
		logger = slog.Default()
	}
	n := &Notifier{
		notificationUserCap: notifysvc.DefaultUserCap,
		judgeLabelTimeout:   judgeRunLabelTimeout,
		store:               s,
		poster:              poster,
		baseURL:             baseURL,
		logger:              logger,
		ch:                  make(chan stateEvent, notifierQueue),
		notifyCh:            make(chan notifyEvent, notifierQueue),
		healthCh:            make(chan healthEvent, notifierQueue),
		msgCh:               make(chan chatMsgEvent, notifierMsgQueue),
		qcardCh:             make(chan QuestionCardRequest, notifierQueue),
		chatConvos:          make(map[uuid.UUID]*chatConvo),
		siGates:             make(map[uuid.UUID]int64),
	}
	if cs, ok := s.(CardStore); ok {
		n.cardStore = cs
	}
	n.cards = newCardWriter(n)
	for _, o := range opts {
		o(n)
	}
	if n.verifier == nil {
		n.verifier = NewDeliveryVerifier(s, poster, logger)
	}
	return n
}

// PublishNotification enqueues a generic notification for delivery to the user's
// Slack DM (PRD #46 M2). It implements notifysvc.Slacker. Like PublishState it MUST
// NOT block: it enqueues and returns, dropping the event if the queue is full (Slack
// is strictly best-effort; the notifications row, a pruned write-only event log, is
// already persisted). A drop is not final for a durable render (non-zero
// r.DeliveryID, issue #1675): its row stays undelivered and the notifysvc Redeliverer
// re-enqueues it later; handleNotify marks it delivered once the DM is posted.
func (n *Notifier) PublishNotification(userID uuid.UUID, r notifysvc.SlackRender) {
	if r.CodexAccount != nil {
		fence := *r.CodexAccount
		r.CodexAccount = &fence
	}
	if r.DeliveryTag != "" || r.CodexAccount != nil {
		r.DeliveryID = uuid.Nil
	}
	select {
	case n.notifyCh <- notifyEvent{userID: userID, title: r.Title, body: r.Body, link: r.Link, linkLabel: r.LinkLabel, emoji: r.Emoji, facts: r.Facts, deliveryTag: r.DeliveryTag, codexAccount: r.CodexAccount, credential: r.Credential, deliveryID: r.DeliveryID, kind: r.Kind, notificationID: r.NotificationID, runID: r.RunID}:
	default:
		n.logger.Warn("slack: notifier queue full, dropping notification", "user", userID.String())
	}
}

// PublishState implements workersvc.Broadcaster. It MUST NOT block: it enqueues
// and returns, dropping the event if the queue is full.
func (n *Notifier) PublishState(runID uuid.UUID, status string) {
	prio := PriorityStatus
	if isTerminalStatus(status) {
		prio = PriorityTerminal
	}
	n.markCard(runID, prio)
	select {
	case n.ch <- stateEvent{runID: runID, status: status}:
	default:
		n.logger.Warn("slack: notifier queue full, dropping transition", "run", runID.String(), "status", status)
	}
}

// PublishQuestionCard asks the notifier to refresh the run's question card after an answer
// was accepted from another surface (PRD #4847). It MUST NOT block: it enqueues and
// returns, dropping the request if the queue is full (the card is best-effort).
//
// The request carries the answer's notice slot: a request the queue cannot take resolves it as not
// delivered at once, so the person is told the card was not refreshed.
func (n *Notifier) PublishQuestionCard(req QuestionCardRequest) {
	select {
	case n.qcardCh <- req:
	default:
		n.logger.Warn("slack: notifier queue full, dropping question card refresh", "run", req.RunID.String())
		req.Slot.resolve(false)
	}
}

// PublishMessage streams a CHAT run's turns into its Slack thread (PRD #191 M3), and
// stays a no-op for every other run kind (content minimization: an issue/ci_fix run's
// message content never goes to Slack). It MUST NOT block the worker's message-append
// path: it filters to the frames a chat turn is built from, skips runs the drain has
// already classified non-chat, and enqueues (dropping if full). The drain
// (handleChatMsg) resolves runs.kind and coalesces the turn — kind here is the MESSAGE
// kind, not the run kind, so the run-kind decision cannot be made on this hot path.
func (n *Notifier) PublishMessage(runID uuid.UUID, _ int32, kind, _, _, _ string, payload []byte, _ time.Time) {
	// The live run card's telemetry mark comes first, for any run kind and before the chat
	// filters below (PRD #4845 module 4): it carries no content and never blocks.
	switch kind {
	case "tool_use", "progress_note", "result":
		n.markCard(runID, PriorityTelemetry)
	}
	if !chatRelevantKind(kind) {
		return
	}
	// A run already classified non-chat stops enqueuing here, so a busy issue run does
	// not flood the queue with frames the drain would only drop.
	if v, ok := n.chatDecided.Load(runID); ok && !v.(bool) {
		return
	}
	select {
	case n.msgCh <- chatMsgEvent{runID: runID, kind: kind, payload: payload}:
	default:
		n.logger.Warn("slack: notifier msg queue full, dropping chat frame", "run", runID.String())
	}
}

// PublishInput is a deliberate no-op (PRD #95): the steer-queue delivery ack is a
// web/CLI concern (browsers re-read the owner-gated queue). Steer text never goes to
// Slack — same content-minimization reason PublishMessage no-ops.
func (n *Notifier) PublishInput(uuid.UUID) {}

// PublishHealth implements workersvc.Broadcaster for the run-health flag (PRD #47).
// Like PublishState it MUST NOT block: it enqueues and returns, dropping the event
// if the queue is full (Slack is strictly best-effort). The drain goroutine
// re-renders the run's root (⚠ flip on flag, back on clear) and, when nudge is set,
// threads one cooldown-gated DM.
func (n *Notifier) PublishHealth(runID uuid.UUID, health, reason string, nudge bool) {
	n.markCard(runID, PriorityStatus)
	select {
	case n.healthCh <- healthEvent{runID: runID, health: health, reason: reason, nudge: nudge}:
	default:
		n.logger.Warn("slack: notifier queue full, dropping health event", "run", runID.String(), "health", health)
	}
}

// Run drains the queue until ctx is cancelled. Wire it into the background
// WaitGroup alongside the socket manager.
func (n *Notifier) Run(ctx context.Context) {
	// The card writer is its own goroutine, so a card write waiting on Slack never delays a gate,
	// question or thread post; it stops with ctx and is joined here.
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		n.cards.run(ctx)
	}()
	defer writer.Wait()

	// The scheduler (PRD #4850) is a second goroutine that only selects and enqueues; the work
	// itself runs in this loop, interleaved with the events above. A nil channel never fires, so a
	// notifier without a scheduler is unchanged. Claims no live sender holds are resolved before the
	// first event is handled.
	var schedCh <-chan schedEvent
	if n.sched = n.newScheduler(); n.sched != nil {
		n.sched.recoverAtStart(ctx)
		schedCh = n.sched.ch
		var sched sync.WaitGroup
		sched.Add(1)
		go func() {
			defer sched.Done()
			n.sched.run(ctx)
		}()
		defer sched.Wait()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-schedCh:
			n.handleScheduled(ctx, ev)
		case ev := <-n.ch:
			n.handle(ctx, ev)
		case ev := <-n.notifyCh:
			n.handleNotify(ctx, ev)
		case hev := <-n.healthCh:
			n.handleHealth(ctx, hev)
		case mev := <-n.msgCh:
			n.handleChatMsg(ctx, mev)
		case req := <-n.qcardCh:
			n.handleQuestionCardUpdate(ctx, req)
		}
	}
}

func (n *Notifier) logf(what string, err error) {
	n.logger.Warn("slack notifier: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// threadSectionBlock / threadMrkdwnElem are the tiny mrkdwn constructors the thread
// event builder reuses; the text is already scrubbed/escaped by the caller.
func threadSectionBlock(text string) *slack.SectionBlock {
	return slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)
}

func threadMrkdwnElem(text string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, text, false, false)
}

// maxFailureReason bounds the worker-originated failure reason before it reaches
// Slack. Free text with no source-side limit, so cap it defensively (full
// source-side sanitization is a separate follow-up).
const maxFailureReason = 500

// boundReason truncates an over-long failure reason on a rune boundary, appending
// an ellipsis so the DM stays readable and can't be flooded.
func boundReason(s string) string {
	r := []rune(s)
	if len(r) <= maxFailureReason {
		return s
	}
	return string(r[:maxFailureReason]) + "…"
}

// runURL is the plain webui deep-link URL to the run view (empty when no base URL
// resolves). Used raw as a Block Kit button url; runLink wraps it as mrkdwn. The
// base is operator-set and http(s)-validated server-side and the id is a uuid, so
// there is nothing hostile to escape.
func runURL(base string, runID uuid.UUID) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/runs/%s", base, runID.String())
}

// runLink is the webui deep link to the run view, as a Slack mrkdwn link. Empty
// when no base URL resolves.
func runLink(base string, runID uuid.UUID) string {
	if u := runURL(base, runID); u != "" {
		return fmt.Sprintf("<%s|Open in uzi>", u)
	}
	return ""
}
