package slacksvc

import (
	"context"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Notification preferences at the notifier (PRD #4849). notifyclass.go decides which class a post
// belongs to; this file reads the owner's choice for that class and turns it into "post it" or
// "hold it back". Holding a thread post back is never skipping its handler: the post's own op
// becomes a no-op and everything around it (the verifier and relink handling in sendAnchored, and
// the markers that follow a delivered post) runs exactly as it would after a delivery, so
// switching back to Ping me never replays a held-back milestone, pause or resume line (PRD D4).
// Terminal replies and health nudges carry no marker: one independently redelivered after the
// switch follows the current preference (PRD D9). A post that quiet hours defer (PRD #4850,
// quiet.go) is skipped the same way, so its markers advance too.

// NotifyPrefsStore is the slice of the store the notification preferences need. It is not part of
// NotifierStore: a notifier built without it (WithNotifyPrefs unset) behaves as every owner on
// the defaults. *store.Queries satisfies it.
type NotifyPrefsStore interface {
	GetSlackNotifyPrefs(ctx context.Context, userID uuid.UUID) (store.SlackNotifyPref, error)
	MarkNotificationSlackSuppressed(ctx context.Context, arg store.MarkNotificationSlackSuppressedParams) error
	SetSlackRunLimitPauseSuppressed(ctx context.Context, arg store.SetSlackRunLimitPauseSuppressedParams) (store.SlackRunMessage, error)
}

// WithNotifyPrefs wires the preferences store. Without it every owner is on the defaults, which
// post everything, as the notifier did before preferences existed.
func WithNotifyPrefs(s NotifyPrefsStore) NotifierOption {
	return func(n *Notifier) { n.prefs = s }
}

// The owner's preferences are read once per drained event, through the lazy getter quiet.go builds
// at each drain entry point (viewFor / readView). The one exception is a judge_review DM with a run:
// handleNotify takes a deliberate second, fresh viewFor read after its run lookup. The defaults rule (no store, no saved row and a
// failed read all give the defaults) is documented there.

// cardOnlyEligible reports whether a run's Card only choice can take effect: the live card is on,
// so the card carries the state the held-back reply would have, and the run's kind gets a card at
// all. Without either, a configurable run class behaves as Ping me (PRD D-m).
func (n *Notifier) cardOnlyEligible(rc store.GetSlackRunContextRow) bool {
	return n.cardActive() && !cardExcludedKind(rc.Kind)
}

// holdsBack reports whether the owner's choice for class c holds a post of that class back.
// cardOK is cardOnlyEligible for a run-thread post. The outcome, progress and health classes are
// held back by Card only (when a card carries them); automation notifications by Off. The
// classes no preference holds back (decision, attention, account) never are here; whether quiet
// hours defer one is the quiet policy's call (quiet.go), and account never waits.
func (p notifyPrefs) holdsBack(c notifyClass, cardOK bool) bool {
	switch c {
	case classOutcome:
		return p.outcome == apitypes.SlackNotifyCardOnly && cardOK
	case classProgress:
		return p.progress == apitypes.SlackNotifyCardOnly && cardOK
	case classHealth:
		return p.health == apitypes.SlackNotifyCardOnly && cardOK
	case classAutomation:
		return p.automation == apitypes.SlackNotifyOff
	}
	return false
}

// routesToDigest reports whether the owner's choice for class c sends a notice into the daily digest
// instead of posting it (PRD #4850 M2): an automation notification under Digest only. It is decided
// by the preference alone, whatever the quiet window, and Off wins over it because the choice is one
// value (holdsBack is asked first). A failed preferences read never says digest_only (the defaults
// are Ping me), so it posts.
func (p notifyPrefs) routesToDigest(c notifyClass) bool {
	return c == classAutomation && p.automation == apitypes.SlackNotifyDigestOnly
}

// holdsBackRun is holdsBack for a post in a run's thread.
func (n *Notifier) holdsBackRun(p notifyPrefs, c notifyClass, rc store.GetSlackRunContextRow) bool {
	return p.holdsBack(c, n.cardOnlyEligible(rc))
}

// settleSuppressed settles a durable notification whose class the owner turned Off: the row is
// stamped delivered with the preference reason, so the claim query stops selecting it and the
// record says why no DM went out, then pruned as a delivery would. A stamp failure logs and leaves
// the row pending, which the redelivery pass settles the same way.
func (n *Notifier) settleSuppressed(ctx context.Context, ev notifyEvent) {
	if n.prefs == nil {
		return
	}
	n.settle(ctx, ev, "mark notification suppressed", func() error {
		return n.prefs.MarkNotificationSlackSuppressed(ctx, store.MarkNotificationSlackSuppressedParams{
			ID: ev.deliveryID, Reason: notifysvc.SlackSuppressedReasonPreference,
		})
	})
}
