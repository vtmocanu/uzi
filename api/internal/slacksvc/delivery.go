package slacksvc

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// The delivery verifier (PRD #4845 M2): every outbound Slack call about a run re-resolves
// where the run's OWNER can be reached right now, immediately before the call, and compares
// it with the anchor the call is about to write to. A stored anchor is never sufficient on its
// own: the owner can relink to another Slack account, opt out, or be deactivated between the
// anchor being written and the call being made.

// Verdict is the outcome of resolving or checking a delivery target.
type Verdict int

const (
	// VerdictMatch: for VerifiedDM, the owner has a verified DM; for Check/sendRun, the
	// verified DM is the anchor's and the anchor is live.
	VerdictMatch Verdict = iota
	// VerdictMismatch: the owner has a verified DM but it is not the anchor's, or the anchor
	// is invalidated. The caller must not write to the anchor; it replaces it.
	VerdictMismatch
	// VerdictUndeliverable: the owner has no deliverable DM (unlinked, opted out, deactivated,
	// unconfirmed). Nothing may be sent; nothing is invalidated, because the owner may relink.
	VerdictUndeliverable
	// VerdictUnknown: a transient failure (store or Slack) left the target unproven. Nothing
	// is sent and nothing is concluded; the event stays retryable.
	VerdictUnknown
)

// deliveryCacheMax bounds the Slack-id -> DM-channel cache (and the owner index with it).
const deliveryCacheMax = 1024

// DeliveryStore is the one read the verifier makes. *store.Queries satisfies it.
type DeliveryStore interface {
	GetSlackDeliveryForUser(ctx context.Context, id uuid.UUID) (pgtype.Text, error)
}

// DeliveryPoster is the one Slack call the verifier makes.
type DeliveryPoster interface {
	OpenDM(ctx context.Context, slackUserID string) (string, error)
}

// DeliveryVerifier resolves an owner's verified DM and gates run writes on it. The DM channel
// for a Slack id is cached (bounded) so the per-call check costs one indexed read, not a Slack
// round trip; the owner's Slack id itself is re-read from the store on every call.
type DeliveryVerifier struct {
	store  DeliveryStore
	poster DeliveryPoster
	logger *slog.Logger

	mu    sync.Mutex
	dm    map[string]string    // Slack user id -> DM channel
	owner map[uuid.UUID]string // owner -> the Slack id last resolved for them
	gen   uint64               // bumped by Reset; an OpenDM started under an older gen is discarded
}

// NewDeliveryVerifier builds the verifier shared by the notifier, the gatekeeper, the gate
// modals, the card actions and the Home publisher.
func NewDeliveryVerifier(s DeliveryStore, p DeliveryPoster, logger *slog.Logger) *DeliveryVerifier {
	if logger == nil {
		logger = slog.Default()
	}
	return &DeliveryVerifier{store: s, poster: p, logger: logger,
		dm: make(map[string]string), owner: make(map[uuid.UUID]string)}
}

func (v *DeliveryVerifier) logf(what string, err error) {
	v.logger.Warn("slack delivery: "+what+" failed (best-effort)", "error", Redact(err.Error()))
}

// VerifiedDM resolves where ownerID can be reached right now. v is VerdictMatch with the DM
// channel and Slack id on success, VerdictUndeliverable when the owner has no deliverable link
// (no row or an empty id), and VerdictUnknown on a store or Slack failure, so a transient error
// is never mistaken for an opt-out.
func (v *DeliveryVerifier) VerifiedDM(ctx context.Context, ownerID uuid.UUID) (channel, slackID string, verdict Verdict) {
	target, err := v.store.GetSlackDeliveryForUser(ctx, ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", VerdictUndeliverable
	}
	if err != nil {
		v.logf("resolve delivery target", err)
		return "", "", VerdictUnknown
	}
	if !target.Valid || target.String == "" {
		return "", "", VerdictUndeliverable
	}
	slackID = target.String

	v.mu.Lock()
	gen := v.gen
	if prev, ok := v.owner[ownerID]; ok && prev != slackID {
		delete(v.dm, prev) // the owner relinked: drop the account they no longer use
		delete(v.owner, ownerID)
	}
	ch, cached := v.dm[slackID]
	if cached {
		v.owner[ownerID] = slackID
	}
	v.mu.Unlock()
	if cached {
		return ch, slackID, VerdictMatch
	}

	ch, err = v.poster.OpenDM(ctx, slackID)
	if err != nil {
		v.logf("open dm", err)
		return "", "", VerdictUnknown
	}
	if ch == "" {
		return "", "", VerdictUnknown
	}
	v.mu.Lock()
	if v.gen != gen {
		// Reset ran while OpenDM was in flight: the channel may belong to the previous
		// installation, so it is neither cached nor returned; the caller retries later.
		v.mu.Unlock()
		return "", "", VerdictUnknown
	}
	if len(v.dm) >= deliveryCacheMax {
		v.evictOneLocked()
	}
	v.dm[slackID] = ch
	v.owner[ownerID] = slackID
	v.mu.Unlock()
	return ch, slackID, VerdictMatch
}

// Reset forgets every cached DM channel and every owner's last-resolved Slack id. The cache is
// keyed by Slack user id alone, so it is only valid for the installation (workspace and app) it was
// filled under; the App Home publisher calls Reset when the installation changes (a different bot
// token), so a DM channel resolved under the old one is never reused. An OpenDM already in flight
// when Reset runs is fenced by the generation: its result is dropped (VerdictUnknown), not cached.
// The next VerifiedDM per owner costs one OpenDM again.
func (v *DeliveryVerifier) Reset() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.gen++
	clear(v.dm)
	clear(v.owner)
}

// evictOneLocked drops one arbitrary cached DM and every owner index entry that points at it,
// keeping both maps within deliveryCacheMax. Eviction only costs a later OpenDM. Caller holds mu.
func (v *DeliveryVerifier) evictOneLocked() {
	for id := range v.dm {
		delete(v.dm, id)
		for o, s := range v.owner {
			if s == id {
				delete(v.owner, o)
			}
		}
		return
	}
}

// Check compares a verified DM channel with an anchor: Match only when the channel is the
// anchor's AND the anchor is not invalidated. An invalidated anchor is a Mismatch even when the
// owner is back on the same DM, because everything bound to it was reset by the invalidation.
func (v *DeliveryVerifier) Check(channel string, anchor store.SlackRunMessage) Verdict {
	if anchor.DeliveryInvalidatedAt.Valid || anchor.ChannelID != channel {
		return VerdictMismatch
	}
	return VerdictMatch
}

// dmRef is a verified DM as an earlier VerifiedDM returned it.
type dmRef struct{ channel, slackID string }

// Destination is what a send expects to write to.
type Destination struct {
	anchor *store.SlackRunMessage
	dm     *dmRef
}

// ToAnchor expects the run's existing anchor: the verified DM must be its channel and it must
// not be invalidated.
func ToAnchor(a store.SlackRunMessage) Destination { return Destination{anchor: &a} }

// ToDM expects the DM an earlier VerifiedDM returned, for a first root or a replacement: if the
// owner's verified DM (channel or Slack id) is no longer that one by the time of the call, the
// send is a Mismatch and makes no call.
func ToDM(channel, slackID string) Destination { return Destination{dm: &dmRef{channel, slackID}} }

// SendResult is what sendRun observed. Channel and SlackID are set whenever the owner resolved
// (Match or Mismatch); Err is op's own error and is only ever set with VerdictMatch.
type SendResult struct {
	Channel, SlackID string
	Verdict          Verdict
	Err              error
}

// sendRun runs the verification immediately before op and calls op only on a Match, with the
// verified DM channel. Undeliverable and Unknown never call op; Mismatch never calls op either
// and leaves the replacement to the caller.
func (v *DeliveryVerifier) sendRun(ctx context.Context, ownerID uuid.UUID, expected Destination, op func(channel string) error) SendResult {
	ch, slackID, verdict := v.VerifiedDM(ctx, ownerID)
	if verdict != VerdictMatch {
		return SendResult{Verdict: verdict}
	}
	if expected.anchor != nil {
		if cv := v.Check(ch, *expected.anchor); cv != VerdictMatch {
			return SendResult{Channel: ch, SlackID: slackID, Verdict: cv}
		}
	}
	if expected.dm != nil && (expected.dm.channel != ch || expected.dm.slackID != slackID) {
		return SendResult{Channel: ch, SlackID: slackID, Verdict: VerdictMismatch}
	}
	return SendResult{Channel: ch, SlackID: slackID, Verdict: VerdictMatch, Err: op(ch)}
}
