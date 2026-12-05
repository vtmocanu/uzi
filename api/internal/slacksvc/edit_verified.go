package slacksvc

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// editVerified and the notice slot (PRD #4845 x #4847): every gate or question card EDIT goes
// through the delivery verifier against the anchor as it stands right now, at decision priority,
// and says whether it reached Slack. A caller that did not get a delivery tells the person another
// way (an ephemeral or an async notice) instead of leaving them with a card that still shows
// buttons.

// editKind names the operation an edit belongs to; each has its own predicate on the freshly
// re-read anchor, because what makes an edit still right depends on what the edit is for.
type editKind int

const (
	// editAfterClear: the gate was just settled or cleared (claim settle, reconcile, an uncarded
	// close), so gate_ts is NULL or names another card. With a claim id, the card must also not be
	// held 'submitting' under that claim.
	editAfterClear editKind = iota
	// editStillOpen: the card keeps its place on the anchor (a revision-cap refusal edits it
	// button-free while the gate stays open); it must still be the anchor's and not claimed.
	editStillOpen
	// editStray: a card just posted that the anchor refused to take; it must not be the anchor's.
	editStray
	// editPrior: the card the anchor named before a fresh gate took over; the anchor must now name
	// the new card (OtherTS).
	editPrior
	// editClose: a pending gate close or its repair; the anchor must still name this card and
	// generation with the close pending.
	editClose
	// editQuestion: a question card; the anchor must still name this question ts and id.
	editQuestion
	// editQuestionRetired: the question card the anchor named before a changed same-id payload
	// cleared it; the anchor must no longer name this ts (it is NULL or a newer card).
	editQuestionRetired
)

// editOutcome is what an edit did.
type editOutcome int

const (
	// editSkipped: nothing was sent (a mismatch, an undeliverable or unproven owner, a predicate
	// that no longer holds, or a budget denial: Err is ErrSlackBudgetDenied then).
	editSkipped editOutcome = iota
	// editDelivered: the edit reached Slack.
	editDelivered
	// editRetryable: Slack refused the edit in a way a later attempt can fix.
	editRetryable
	// editPermanent: the edit can never succeed (the message or channel is gone).
	editPermanent
)

// editOp is one verified edit. ChannelID and RootTS are the operation's anchor coordinates and TS
// is the message to edit; both come from the operation, never from the freshly read row.
type editOp struct {
	Kind      editKind
	RunID     uuid.UUID
	OwnerID   uuid.UUID
	ChannelID string
	RootTS    string
	TS        string
	Fallback  string
	Blocks    []slack.Block

	ClaimID    uuid.UUID   // editAfterClear: the claim the card was held under, when there was one
	OtherTS    string      // editPrior: the card the anchor must now name
	Generation pgtype.Int4 // editClose: the closed gate's generation
	QuestionID string      // editQuestion
}

// editResult is the outcome and, when the owner resolved, the verdict that led to it.
type editResult struct {
	Outcome editOutcome
	Verdict Verdict
	Err     error
}

// holds reports whether the fresh anchor still wants op's edit.
func (op editOp) holds(fresh store.SlackRunMessage) bool {
	switch op.Kind {
	case editAfterClear:
		if fresh.GateTs.Valid && fresh.GateTs.String == op.TS {
			return false
		}
		if id, ok := claimIDOf(fresh); ok && op.ClaimID != uuid.Nil && id == op.ClaimID && fresh.GateState.String == gateStateSubmitting {
			return false
		}
		return true
	case editStillOpen:
		return fresh.GateTs.Valid && fresh.GateTs.String == op.TS && fresh.GateState.String != gateStateSubmitting
	case editStray:
		return !fresh.GateTs.Valid || fresh.GateTs.String != op.TS
	case editPrior:
		return fresh.GateTs.Valid && fresh.GateTs.String == op.OtherTS
	case editClose:
		return fresh.GateTs.Valid && fresh.GateTs.String == op.TS && fresh.GateClosePending &&
			fresh.GateGeneration == op.Generation
	case editQuestion:
		return fresh.QuestionTs.Valid && fresh.QuestionTs.String == op.TS &&
			fresh.QuestionID.Valid && fresh.QuestionID.String == op.QuestionID
	case editQuestionRetired:
		return !fresh.QuestionTs.Valid || fresh.QuestionTs.String != op.TS
	}
	return false
}

// editVerified resolves the owner's verified DM, re-reads the anchor, requires the same channel and
// root as the operation's anchor, an anchor that is live and in the verified DM, and then the
// operation's own predicate, and only then edits, at decision priority. It never replaces an anchor.
// A nil verifier skips: an edit nobody verified is never sent.
func editVerified(ctx context.Context, v *DeliveryVerifier, anchors gateAnchorReader, poster Poster, op editOp) editResult {
	if v == nil || anchors == nil || poster == nil || op.TS == "" {
		return editResult{Outcome: editSkipped}
	}
	ch, _, verdict := v.VerifiedDM(ctx, op.OwnerID)
	if verdict != VerdictMatch {
		return editResult{Outcome: editSkipped, Verdict: verdict}
	}
	fresh, err := anchors.GetSlackRunMessage(ctx, op.RunID)
	if err != nil {
		return editResult{Outcome: editSkipped, Verdict: VerdictUnknown, Err: err}
	}
	if fresh.ChannelID != op.ChannelID || fresh.RootTs != op.RootTS {
		return editResult{Outcome: editSkipped, Verdict: VerdictMismatch}
	}
	if cv := v.Check(ch, fresh); cv != VerdictMatch {
		return editResult{Outcome: editSkipped, Verdict: cv}
	}
	if !op.holds(fresh) {
		return editResult{Outcome: editSkipped, Verdict: VerdictMatch}
	}
	err = poster.UpdateBlocks(WithSlackPriority(ctx, PriorityDecision), ch, op.TS, op.Fallback, op.Blocks)
	switch {
	case err == nil:
		return editResult{Outcome: editDelivered, Verdict: VerdictMatch}
	case errors.Is(err, ErrSlackBudgetDenied):
		return editResult{Outcome: editSkipped, Verdict: VerdictMatch, Err: err}
	case permanentEditError(err):
		return editResult{Outcome: editPermanent, Verdict: VerdictMatch, Err: err}
	}
	return editResult{Outcome: editRetryable, Verdict: VerdictMatch, Err: err}
}

// NoticeOffer queues an async notice job on the process-lifetime notice worker without blocking;
// it reports false when the job was dropped (the queue is full).
type NoticeOffer func(job func(ctx context.Context)) bool

// noticeSlot offers one notice to the worker at most once, whichever of two things happens last:
// the card edit the notice stands in for did not deliver (resolve(false)), and the ACK attempt the
// person is waiting on is over (afterResponse). The attempt counts even when the ACK write failed:
// the verdict has landed, so its notice is still owed. A notice posted before the ACK of a modal submission would be an
// ephemeral shown over a modal that is still open and about to close, so it waits for the ACK.
// Button presses and thread replies have no ACK to wait for and start with ackDone set.
type noticeSlot struct {
	mu      sync.Mutex
	ackDone bool
	offer   NoticeOffer
	job     func(ctx context.Context)
	pending bool // resolved as not delivered: the notice is wanted
	done    bool // resolve was called
	sent    bool // the notice was handed to the worker (or never wanted)
}

// newNoticeSlot builds a slot for job. offer may be nil when the ACK path supplies it later.
func newNoticeSlot(job func(ctx context.Context), ackDone bool, offer NoticeOffer) *noticeSlot {
	return &noticeSlot{job: job, ackDone: ackDone, offer: offer}
}

// resolve records whether the card edit reached Slack. A delivered edit means no notice is sent.
// Safe on a nil slot and idempotent.
func (s *noticeSlot) resolve(delivered bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	if delivered {
		s.sent = true
	} else {
		s.pending = true
	}
	offer, job := s.takeLocked()
	s.mu.Unlock()
	fireNotice(offer, job)
}

// afterResponse records that the ACK went out and supplies the worker offer when the slot has none.
func (s *noticeSlot) afterResponse(offer NoticeOffer) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.ackDone = true
	if s.offer == nil {
		s.offer = offer
	}
	offer, job := s.takeLocked()
	s.mu.Unlock()
	fireNotice(offer, job)
}

// takeLocked claims the send when it is wanted and the ACK is done; at most one caller ever gets it.
func (s *noticeSlot) takeLocked() (NoticeOffer, func(ctx context.Context)) {
	if !s.pending || !s.ackDone || s.sent {
		return nil, nil
	}
	s.sent = true
	return s.offer, s.job
}

func fireNotice(offer NoticeOffer, job func(ctx context.Context)) {
	if job == nil {
		return
	}
	if offer == nil {
		slog.Warn("slack: no notice worker wired; dropping an undelivered-edit notice")
		return
	}
	if !offer(job) {
		slog.Warn("slack: notice queue full; dropping an undelivered-edit notice")
	}
}

// slotRegistry holds the slots of modal submissions between the handler's return and the
// transport's AfterResponse call, keyed by the submission.
type slotRegistry struct{ m sync.Map }

func submissionKey(v ViewSubmission) string {
	return v.CallbackID + "|" + v.ViewID + "|" + v.ReceivedAt.UTC().Format("20060102T150405.000000000")
}

func (r *slotRegistry) put(v ViewSubmission, s *noticeSlot) { r.m.Store(submissionKey(v), s) }

// take removes and returns the slot registered for v, nil when there is none.
func (r *slotRegistry) take(v ViewSubmission) *noticeSlot {
	if x, ok := r.m.LoadAndDelete(submissionKey(v)); ok {
		s, _ := x.(*noticeSlot)
		return s
	}
	return nil
}
