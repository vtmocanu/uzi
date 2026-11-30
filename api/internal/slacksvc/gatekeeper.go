package slacksvc

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// GateStore is the slice of generated queries the gatekeeper reads/writes.
// *store.Queries satisfies it.
type GateStore interface {
	// GetConfirmedUserBySlackID resolves the Slack-authenticated actor to their
	// EXACTLY-ONE confirmed uzi user (the unique partial index makes it at most one;
	// the confirmed filter is what makes it an authz join). pgx.ErrNoRows = the
	// account is not linked, and the action is refused rather than guessed.
	GetConfirmedUserBySlackID(ctx context.Context, slackResolvedID pgtype.Text) (store.User, error)
	// GetSlackRunMessage reads the run's DM anchor so a gate click can be verified
	// against the LIVE gate_ts (PRD #41 Decision 10b): a click whose message ts no
	// longer matches the anchor is superseded and refused server-side, independent of
	// the best-effort message edit.
	GetSlackRunMessage(ctx context.Context, runID uuid.UUID) (store.SlackRunMessage, error)
	// GetSlackDeliveryForUser feeds the delivery verifier the card edits go through (PRD #4845).
	GetSlackDeliveryForUser(ctx context.Context, id uuid.UUID) (pgtype.Text, error)
}

// PlanGateSubmitter is the slice of the run service the gatekeeper drives: read a
// run (ownership-scoped, for the stale-click status check), submit a reject
// steering input, and submit an approve carrying the agent SOURCE. *workersvc.Service
// satisfies it through a thin adapter in main, keeping slacksvc free of a workersvc
// import — SubmitApproval takes the source as a plain string, and the adapter builds
// the workersvc.AgentSelection.
type PlanGateSubmitter interface {
	// GateClaimer is the claim seam every gate verdict goes through (PRD #4847 module 3): the
	// handlers claim the anchor, write the verdict with SubmitClaimedGate and settle or restore
	// the claim. SubmitInput below carries non-verdict inputs; SubmitApproval has no Slack
	// caller left. No Slack gate verdict uses either.
	GateClaimer
	GetRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error)
	// SubmitInput enqueues a steering input. expectedGateRevision (PRD #1795 M5) is the plan-gate
	// revision of the card a verdict (reject_plan / revise_plan) came from; nil sends none (a
	// legacy card, or a non-verdict kind). A run no longer at that revision is refused with the
	// ErrGateRevisionMismatch sentinel and nothing is written.
	SubmitInput(ctx context.Context, userID, runID uuid.UUID, kind, body string, expectedGateRevision *int64) error
	// SubmitApproval enqueues an approve_plan for `source` ("repo"|"own"); the server
	// validates the source against the run's real roster and rejects with the
	// ErrSelectionRejected sentinel when it no longer holds. expectedGateRevision is the
	// card's revision, as for SubmitInput (ErrGateRevisionMismatch on a changed gate).
	SubmitApproval(ctx context.Context, userID, runID uuid.UUID, source string, expectedGateRevision *int64) error
	// SubmitAnswers records answers to the clarification question named by questionID
	// together with its receipt, in one transaction (PRD #88 M3, PRD #4847 module 2).
	//
	// It takes plain strings for the same reason SubmitApproval takes a source string: the
	// JSON body is workersvc's own AnswerBody, built behind the adapter in main, so the wire
	// shape is declared EXACTLY ONCE and Slack cannot drift into being a second contract.
	// The server re-validates questionID against the run's open_question_id and re-encodes
	// from its own scrubbed values, so what is passed here is a request, never a trusted
	// record. opts carries the anchor coordinates the submit re-checks under the anchor row
	// lock, the receipt mode and the receipt label.
	//
	// A run that has moved off that question is rejected with ErrAnswerStale /
	// ErrNotAwaitingInput; the other outcomes are ErrAnswerInvalid, ErrAnswerAlreadySubmitted,
	// ErrAnswerCardReplaced and ErrAnswerUncertain (COMMIT failed: the answer may or may not
	// be recorded).
	SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts AnswerOptions) error

	// LiveChatForUser reports the user's newest non-terminal chat run, if any (PRD
	// #191 M2, Decision 3). The Slack opener refuses a second top-level DM while a
	// chat is live rather than minting a second run.
	LiveChatForUser(ctx context.Context, userID uuid.UUID) (store.Run, bool, error)
	// HasOnlineWorker reports whether the user has a worker online (PRD #191 M6): the
	// opener names "no worker connected" as the reason a fresh chat sits queued.
	HasOnlineWorker(ctx context.Context, userID uuid.UUID) (bool, error)
	// MaintenanceNotice returns the "queued by maintenance mode" notice (PRD #3454) when the
	// instance intake pause is active, else "". It is read uncached AFTER a run is created, so
	// the opener can tell the user why the new chat sits queued; the busy refusal also uses it
	// to say maintenance is why an earlier chat has not started. Read errors yield "".
	MaintenanceNotice(ctx context.Context) string
	// CreateChatRun queues a new chat run seeded with the opening message, returning
	// the run (its id anchors the DM). It rides the same ownership-scoped service the
	// web Chat page uses; the Slack path draws from the shared per-user chat spend
	// budget BEFORE calling it (Decision 9).
	CreateChatRun(ctx context.Context, userID uuid.UUID, message string) (store.Run, error)
	// SubmitChatMessage records a thread reply as the next chat turn (Decision 5),
	// enforcing the turn cap and the terminal 409 at the service boundary. It
	// translates the two user-facing sentinels so the replier can say which happened:
	// ErrChatTurnCapReached (the cap) and ErrChatEnded (a terminal conversation).
	SubmitChatMessage(ctx context.Context, userID, runID uuid.UUID, message string) error

	// SteerRunFromCard submits a Slack steer reply as a follow_up to the TARGET issue run
	// of an armed pending steer (PRD #322 M4), via the owner-only SubmitInput(follow_up).
	// The target run_id came from an untrusted card value → SubmitInput re-resolves
	// ownership, terminality, and the chat-vs-issue kind server-side. On refusal it
	// returns an error whose MESSAGE is user-safe (built from the run sentinels in main,
	// mirroring StartRunFromCard/CancelRunFromCard), so the replier surfaces a helpful
	// line without importing workersvc.
	SteerRunFromCard(ctx context.Context, userID, runID uuid.UUID, message string) error
}

// Gatekeeper handles the Slack approval-gate buttons (PRD #25 M4): Approve, Reject,
// Request changes and Reject-without-reason. It is an InboundHandler wired into the Manager
// alongside the Linker (via InboundMux); it ignores non-gate actions. It is best-effort on the
// Slack side (edits/ephemerals are logged, not fatal) but the run-affecting submit rides the
// ownership-checked claim flow (gate_decision.go), so no button can act on a run whose owner
// isn't the confirmed-linked presser.
//
// Approve and Reject-without-reason claim the gate and submit. Request changes and Reject open
// a modal (gate_modals.go) and change no anchor state; the modal's submission claims the gate.
type Gatekeeper struct {
	store   GateStore
	svc     PlanGateSubmitter
	poster  Poster
	logger  *slog.Logger
	decider *gateDecider

	limiter *Limiter
	opener  ModalOpener

	// onDecision is told, without blocking, when a press landed a gate verdict (PRD #4845: the
	// card writer refreshes the root). Nil = nobody listens.
	onDecision func(runID uuid.UUID)
}

// SetOnDecision registers the listener told after a gate press landed a verdict. Call once at
// startup; the listener must not block.
func (g *Gatekeeper) SetOnDecision(fn func(runID uuid.UUID)) { g.onDecision = fn }

// NewGatekeeper builds a Gatekeeper. poster is the shared bot-token Slack surface.
func NewGatekeeper(s GateStore, svc PlanGateSubmitter, poster Poster, logger *slog.Logger) *Gatekeeper {
	if logger == nil {
		logger = slog.Default()
	}
	return &Gatekeeper{store: s, svc: svc, poster: poster, logger: logger, decider: newGateDecider(svc, s, poster, nil, logger)}
}

// SetDeliveryVerifier shares the process's delivery verifier, so the card edits a press makes
// re-resolve the owner's DM through the one cache the notifier uses. Call once at startup.
func (g *Gatekeeper) SetDeliveryVerifier(v *DeliveryVerifier) {
	if v != nil {
		g.decider.verifier = v
	}
}

// SetLimiter wires the per-user flood window shared with the interactive path; the two buttons
// that open a modal draw on it. Call once at startup.
func (g *Gatekeeper) SetLimiter(l *Limiter) { g.limiter = l }

// SetModalOpener wires the modal opener (the *Interactive built from the InboundMux this
// handler belongs to, so it cannot be a constructor argument). Call once at startup.
func (g *Gatekeeper) SetModalOpener(o ModalOpener) { g.opener = o }

// HandleBlockAction routes a gate button press. It ACK-relies on the socket loop
// (the envelope was ACKed before this ran) and uses the Slack-authenticated actor
// id ONLY — never the value blob, which carries just the run id. The run id is
// authorized through the ownership-scoped GetRun, so a forged id can only ever
// act on a run the presser owns. Non-gate actions (the linker's, the Open-in-uzi
// url button) are ignored.
func (g *Gatekeeper) HandleBlockAction(ctx context.Context, a BlockAction) {
	if !isGateAction(a.ActionID) {
		return
	}
	slackID := strings.TrimSpace(a.SlackUserID)
	if slackID == "" {
		return // no authenticated actor
	}
	opensModal := a.ActionID == ActionGateReject || a.ActionID == ActionGateRequestChanges
	// The shared flood limiter runs first for the presses that open a form; over the window
	// the press is dropped silently. Approve and Reject-without-reason are single decisions
	// the claim already makes idempotent.
	if opensModal && g.limiter != nil && !g.limiter.Allow(slackID) {
		return
	}

	// Resolve the actor to their exactly-one confirmed uzi user. Unlinked → refuse
	// with an ephemeral notice, never guess.
	user, err := g.store.GetConfirmedUserBySlackID(ctx, pgconv.Text(slackID))
	if errors.Is(err, pgx.ErrNoRows) {
		g.ephemeral(ctx, a, "This Slack account isn't linked to uzi — open uzi → Settings → Notifications to link it.")
		return
	}
	if err != nil {
		g.logf("resolve confirmed user", err)
		return
	}

	runID, err := uuid.Parse(strings.TrimSpace(a.Value))
	if err != nil {
		g.logf("parse run id", err)
		return
	}

	// Ownership-scoped read: a run the presser doesn't own resolves to no row.
	run, err := g.svc.GetRun(ctx, user.ID, runID)
	if err != nil {
		g.ephemeral(ctx, a, "That run isn't yours, or it no longer exists.")
		return
	}

	// The anchor is read before the status check: a press on a run that already left the gate is
	// where a claim stranded by a crashed writer is recovered, and only the anchor says whether
	// one is held. The claim is fenced on the same gate_ts and revision, so this read only
	// chooses the message and the claim to reconcile.
	anchor, anchorErr := g.store.GetSlackRunMessage(ctx, runID)

	// Stale-click: the gatekeeper checks awaiting_approval itself. Anything else means the
	// gate was resolved from another surface (web UI, timeout, sweeper) already.
	if run.Status != "awaiting_approval" {
		if anchorErr == nil && anchor.GateState.String == gateStateSubmitting {
			g.decider.reconcile(ctx, user.ID, anchor)
		}
		g.ephemeral(ctx, a, "This plan was already handled (the run is now "+EscapeMrkdwn(run.Status)+").")
		return
	}

	// Server-enforced supersede (PRD #41 Decision 10b): the run can be parked at
	// awaiting_approval across MULTIPLE plan generations (a revision re-gates without
	// leaving the status), so the status guard alone can't tell a live gate from a
	// stale one. Refuse any click whose message ts no longer matches the anchor's live
	// gate_ts — the plan it was showing has been superseded by a newer one — and any click
	// whose container is not the anchor's channel: a coordinate pair, never a ts alone.
	if anchorErr != nil || !anchor.GateTs.Valid || anchor.GateTs.String != a.MessageTS || a.ChannelID != anchor.ChannelID {
		g.ephemeral(ctx, a, gateSupersededText)
		return
	}
	// PRD #4845: an anchor whose delivery was invalidated is superseded whatever its ts says.
	if anchor.DeliveryInvalidatedAt.Valid {
		g.ephemeral(ctx, a, gateSupersededText)
		return
	}

	// Every gate press must come from the presser's own DM with uzi.
	if !g.inOwnDM(ctx, a, slackID, anchor) {
		return
	}

	switch a.ActionID {
	// The approve id encodes the agent source (PRD #37 M7), from a CLOSED set — the
	// server never receives a client-supplied source string. The legacy/no-roster
	// id maps to "own".
	case ActionGateApprove, ActionGateApproveOwn:
		g.decide(ctx, a, slackID, user.ID, anchor, gateDecision{Kind: GateClaimApprove, Source: "own", Allowed: []string{gateStateOpen}})
	case ActionGateApproveRepo:
		g.decide(ctx, a, slackID, user.ID, anchor, gateDecision{Kind: GateClaimApprove, Source: "repo", Allowed: []string{gateStateOpen}})
	case ActionGateRejectNoReason:
		// Also valid on a legacy reject_pending card, whose only button this is.
		g.decide(ctx, a, slackID, user.ID, anchor, gateDecision{Kind: GateClaimReject, Allowed: []string{gateStateOpen, gateStateRejectPending}})
	case ActionGateReject, ActionGateRequestChanges:
		g.openGateModal(ctx, a, run, anchor)
	}
}

// decide runs the shared claim flow for a button decision and presents the result as an
// ephemeral. The card edit on success is the flow's (it happens only when the settle wrote).
func (g *Gatekeeper) decide(ctx context.Context, a BlockAction, slackID string, userID uuid.UUID, anchor store.SlackRunMessage, dec gateDecision) {
	dec.UserID, dec.Anchor = userID, anchor
	res := g.decider.decide(ctx, dec)
	switch res.Outcome {
	case gateLanded:
		if g.onDecision != nil {
			g.onDecision(anchor.RunID)
		}
		if res.Fallback != "" {
			// The card edit did not reach Slack (a denied budget, an undeliverable owner, a moved
			// anchor): the presser is told on the interaction's own channel.
			g.ephemeral(ctx, a, res.Fallback)
		}
	case gateUncertain:
		// wctx may be dead when the commit failed on its deadline: the notice gets its own.
		nctx, cancel := writeContext(ctx)
		defer cancel()
		if err := postVerifiedNotice(nctx, g.store, g.svc, g.poster, slackID, userID, anchor.RunID, anchor.ChannelID, res.Notice); err != nil {
			g.logf("post uncertain notice", err)
		}
	default:
		g.ephemeral(ctx, a, res.Notice)
	}
}

// openGateModal opens the Request-changes or Reject modal for a verified press. It changes no
// anchor state. The caller has verified the press (the presser's own DM, the live card's
// coordinates), and the modal is bound to the exact live gate card (gate_ts and revision)
// through its private_metadata.
func (g *Gatekeeper) openGateModal(ctx context.Context, a BlockAction, run store.Run, anchor store.SlackRunMessage) {
	meta, err := gateModalMetadata(run.ID, anchor)
	if err != nil {
		g.logf("encode view metadata", err)
		g.ephemeral(ctx, a, openFailedText)
		return
	}
	view := rejectModalView(meta)
	if a.ActionID == ActionGateRequestChanges {
		view = reviseModalView(meta, gateModalMilestones(run))
	}
	if g.opener == nil {
		g.logf("open gate modal", errors.New("no modal opener wired"))
		g.ephemeral(ctx, a, openFailedText)
		return
	}
	// The opener posts its own "Couldn't open the form" notice when views.open fails.
	_ = g.opener.OpenModal(ctx, a, view)
}

// inOwnDM reports whether the presser's own DM with uzi is the anchor's channel, telling them
// why when it is not.
func (g *Gatekeeper) inOwnDM(ctx context.Context, a BlockAction, slackID string, anchor store.SlackRunMessage) bool {
	dm, err := g.poster.OpenDM(ctx, slackID)
	if err != nil {
		g.logf("open dm", err)
		g.ephemeral(ctx, a, answerTempText)
		return false
	}
	if dm == "" || dm != anchor.ChannelID {
		g.ephemeral(ctx, a, answerWrongDMText)
		return false
	}
	return true
}

// ephemeral posts a notice only the presser sees, for stale clicks and unlinked
// actors. Best-effort and secret-scrubbed.
func (g *Gatekeeper) ephemeral(ctx context.Context, a BlockAction, text string) {
	if a.ChannelID == "" || a.SlackUserID == "" {
		return
	}
	if err := g.poster.PostEphemeral(ctx, a.ChannelID, a.SlackUserID, ScrubSecrets(text)); err != nil {
		g.logf("post ephemeral", err)
	}
}

func (g *Gatekeeper) logf(what string, err error) {
	g.logger.Warn("slack gatekeeper: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// ensure *Gatekeeper satisfies InboundHandler at compile time.
var _ InboundHandler = (*Gatekeeper)(nil)
