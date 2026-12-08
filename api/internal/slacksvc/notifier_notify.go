package slacksvc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The generic notification DM seam (PRD #46): handleNotify delivers a
// notifysvc-published notification to a user's DM and its Block Kit render.

// handleNotify delivers one generic notification to the user's DM (PRD #46
// M2). It reuses the run-state path's delivery resolution + per-user opt-in gating
// (DeliveryVerifier.VerifiedDM) but NOT its rendering: there is no run/repo card context.
// The one run read it makes is a judge review's reviewed-run label (judgeRunLabel), taken only
// once every routing decision before the post says the DM goes out. Unlinked / opted-out /
// unconfirmed users drop silently; every failure logs redacted and returns (a Slack problem never
// affects the caller — the notification row is already persisted).
//
// An automation notification's preferences are read before the final VerifiedDM, and the Off
// decision is applied after that check's verdict (an owner with no link settles a durable
// notification as delivered whatever Off says). A revocation (unlink, opt-out, deactivation) that
// commits before the query of the last VerifiedDM ahead of the post starts (the judge re-check, for
// a judge_review with a run; otherwise the final VerifiedDM) is seen by that query, so the DM is not
// posted. One that commits later is seen only if it commits before that query's snapshot is taken;
// nothing between that query and the post re-reads the link.
//
// A durable notification (ev.deliveryID set, issue #1675) is marked delivered after the
// DM posts, and also on the terminal no-link outcomes (the user has no confirmed Slack
// link, so redelivery could never succeed). Every other failure (resolve, open DM, post,
// credential fence) leaves it pending for the Redeliverer's next claim.
func (n *Notifier) handleNotify(ctx context.Context, ev notifyEvent) {
	// The first resolve (which may open the DM) settles an undeliverable owner before any preference
	// or fence read.
	if !n.verifiedForNotify(ctx, ev) {
		return
	}

	// Only automation kinds read the preferences: every other kind is account, which no preference or
	// quiet window holds back. The read is a store round trip, so it is forced here, ahead of the
	// final destination check below, instead of running lazily after it: an owner who unlinks while it
	// runs is seen by that check. The view is memoized, so the Off and deferral decisions below reuse
	// this one read.
	class := classOfKind(ev.kind)
	view := n.viewFor(ctx, ev.userID)
	if class == classAutomation {
		_ = view()
	}

	blocks, fallback := notificationBlocks(ev)
	// The DM is resolved again, after the preference read, and that resolve can itself be a Slack
	// round trip (a relinked owner's DM is opened). The codex and credential fences after it (PRD
	// #4845) re-check the event's run authority, not the owner's Slack link. An owner whose
	// revocation (unlink, opt-out, deactivation) committed before this query started gets nothing:
	// no link settles a durable notification, as above, and a transient failure leaves it pending
	// for the Redeliverer. A revocation that commits later is seen only if it commits before this query's snapshot is taken;
	// for a judge_review with a run the re-check below can still see it, otherwise nothing before the
	// post re-reads the link.
	channel, _, verdict := n.verifier.VerifiedDM(ctx, ev.userID)
	if verdict != VerdictMatch {
		if verdict == VerdictUndeliverable {
			n.markDelivered(ctx, ev)
		}
		return
	}
	// An automation notification the owner turned Off posts nothing. The preference was read before
	// the verdict above but is applied after it, so an owner with no Slack link or no opt-in settles
	// exactly as before (a durable notification as delivered, never as suppressed), and before the
	// fences, which only guard a post that is about to go out.
	if class == classAutomation && view().prefs.holdsBack(classAutomation, false) {
		n.settleSuppressed(ctx, ev)
		return
	}
	if !n.notifyCodexCurrent(ctx, ev) || !n.notifyCredentialCurrent(ctx, ev) {
		return
	}
	// Digest only, or Ping me inside a quiet window: the notification waits for the digest or the
	// summary instead of posting (PRD #4850). It sits after the fences because a deferral row exists
	// only where the post would have gone out.
	if n.deferNotification(ctx, view, ev, class) {
		return
	}
	// A judge review names the run it reviewed. The lookup is a store round trip bounded by
	// judgeLabelTimeout, so everything it could have outlived is decided again after it: the
	// routing, from a deliberate second (fresh) read of the owner's view instead of the memoized one
	// above, and then the destination (a relink or unlink while the lookup or that read ran), which is
	// re-checked after the read, not before it. A revocation that committed before the re-check's
	// query started stops the post; one that commits later is seen only if it commits before that
	// query's snapshot is taken. judge_review carries no codex or credential fence, so no fence pass is re-run. The post,
	// settle and prune below use the drain's ctx, never the lookup's.
	if label, looked := n.judgeRunLabel(ctx, ev); looked {
		// judge_review is an automation kind, so the fresh read is forced here, ahead of the re-check.
		fresh := n.viewFor(ctx, ev.userID)
		_ = fresh()
		ch, _, v := n.verifier.VerifiedDM(ctx, ev.userID)
		if v != VerdictMatch {
			if v == VerdictUndeliverable {
				n.markDelivered(ctx, ev)
			}
			return
		}
		channel = ch
		if class == classAutomation && fresh().prefs.holdsBack(classAutomation, false) {
			n.settleSuppressed(ctx, ev)
			return
		}
		if n.deferNotification(ctx, fresh, ev, class) {
			return
		}
		if label != "" {
			ev.runLabel = label
			blocks, fallback = notificationBlocks(ev)
		}
	}
	if _, err := n.poster.PostBlocks(ctx, channel, "", fallback, blocks); err != nil {
		n.logf("post notification", err)
		return
	}
	n.markDelivered(ctx, ev)
}

// deferNotification is the deferral gate of one notification DM (PRD #4850): it reports whether the
// DM must not be posted because it waits for the owner's digest or quiet-hours summary. Precedence
// is the caller's: Off settled it already, so only Ping me, Digest only and an unknown value reach
// here. The account class is never deferred.
//
// One policy decides the route. An automation notification under Digest only goes to route digest
// whatever the quiet window (window_end NULL, reason preference_digest); the read that failed gives
// the defaults, which never say Digest only and carry no quiet window, so such a notice posts at once
// (a failed read never holds a post). Any other notification waits only inside a quiet window, on
// route quiet (reason preference_quiet), and posts outside one.
//
// The row (key notif:<id>, class automation, the kind and run the render carried, never the
// notifications row, which may be pruned before the drain) is written by DeferSlackItem for a
// non-durable notification. A durable one goes through DeferSlackNotificationDurable, whose one
// statement first settles the notification (the route's reason, first writer wins) and
// inserts the row when that settle matched or the notifications row is gone (the redeliverer
// prunes before it publishes a last attempt, so a missing row is deferred, not held). Zero rows
// means the row exists and someone else settled it (or it is another owner's), which holds.
// What a failed statement means is classifyDeferError's table. A notification with no id cannot be
// keyed, so it posts as today.
func (n *Notifier) deferNotification(ctx context.Context, view viewFn, ev notifyEvent, class notifyClass) (hold bool) {
	if class == classAccount {
		return false
	}
	qs, ok := n.quietStore()
	if !ok {
		return false
	}
	vw := view()
	route, reason := routeDigest, notifysvc.SlackSuppressedReasonDigest
	var end time.Time // zero = window_end NULL, the digest route's
	if !vw.prefs.routesToDigest(class) {
		in, e := vw.defers(class, n.now())
		if !in {
			return false
		}
		route, reason, end = routeQuiet, notifysvc.SlackSuppressedReasonQuiet, e
	}
	id := ev.notificationID
	if id == uuid.Nil {
		id = ev.deliveryID
	}
	if id == uuid.Nil {
		return false
	}
	it := deferItem{class, keyNotification(id), ev.kind}
	if ev.deliveryID == uuid.Nil {
		return n.deferRunItem(ctx, qs, ev.userID, ev.runID, it, route, end).holds()
	}
	rows, err := qs.DeferSlackNotificationDurable(ctx, store.DeferSlackNotificationDurableParams{
		Reason:         reason,
		NotificationID: ev.deliveryID,
		UserID:         ev.userID,
		RunID:          pgtype.UUID{Bytes: ev.runID, Valid: ev.runID != uuid.Nil},
		Class:          it.class.String(),
		ItemKey:        it.key,
		Route:          route,
		Kind:           it.kind,
		WindowEnd:      windowEndOf(end),
	})
	v := classifyDeferError(err)
	if err == nil && len(rows) == 0 {
		v = deferHeld
	}
	n.logDeferVerdict(v, err)
	if v == deferWritten {
		n.pruneSettled(ctx, ev)
	}
	return v.holds()
}

// judgeRunLabel names the run a judge review reviewed: "repo#iid title", each part bounded and
// scrubbed by cardText. looked reports whether a lookup was made (a judge_review with a run), which is
// what makes handleNotify re-resolve the destination and routing; an empty label with looked true means
// the review posts as it always has: the read failed or timed out, the row is another owner's, or the
// run has no issue. The lookup runs under its own deadline; the deadline only signals cancellation, so
// the drain waits for the lookup to return.
func (n *Notifier) judgeRunLabel(ctx context.Context, ev notifyEvent) (label string, looked bool) {
	if ev.kind != "judge_review" || ev.runID == uuid.Nil {
		return "", false
	}
	lctx, cancel := context.WithTimeout(ctx, n.judgeLabelTimeout)
	defer cancel()
	rc, err := n.store.GetSlackRunContext(lctx, ev.runID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			n.logf("read judge run label", err)
		}
		return "", true
	}
	if lctx.Err() != nil {
		return "", true
	}
	if rc.UserID != ev.userID || !rc.IssueIid.Valid {
		return "", true
	}
	return strings.TrimSpace(fmt.Sprintf("%s#%d %s",
		cardText(rc.PathWithNamespace, cardTitleMax), rc.IssueIid.Int64, cardText(rc.IssueTitle, cardTitleMax))), true
}

// verifiedForNotify resolves (and opens) the owner's DM before anything else. No deliverable
// link settles a durable notification; a transient failure leaves it pending.
func (n *Notifier) verifiedForNotify(ctx context.Context, ev notifyEvent) bool {
	_, _, verdict := n.verifier.VerifiedDM(ctx, ev.userID)
	if verdict == VerdictUndeliverable {
		n.markDelivered(ctx, ev)
	}
	return verdict == VerdictMatch
}

// markDelivered settles a durable notification (issue #1675); a zero deliveryID is a
// no-op. A stamp failure logs and leaves an unexhausted row eligible for redelivery,
// which can repeat the DM (at-least-once). After a successful stamp, per-user pruning
// is best-effort (issue #2076): a cleanup error logs without undoing settlement or
// causing redelivery. Successful pruning removes eligible older rows without a later
// Notify, subject to pending durable exemptions and timestamp ties.
func (n *Notifier) markDelivered(ctx context.Context, ev notifyEvent) {
	n.settle(ctx, ev, "mark notification delivered", func() error {
		return n.store.MarkNotificationSlackDelivered(ctx, ev.deliveryID)
	})
}

// settle runs stamp, the write that settles a durable notification, then prunes best-effort. A
// non-durable notification (zero deliveryID) has nothing to settle.
func (n *Notifier) settle(ctx context.Context, ev notifyEvent, what string, stamp func() error) {
	if ev.deliveryID == uuid.Nil {
		return
	}
	if err := stamp(); err != nil {
		n.logf(what, err)
		return
	}
	n.pruneSettled(ctx, ev)
}

// pruneSettled is the best-effort retention prune that follows a settled durable notification.
func (n *Notifier) pruneSettled(ctx context.Context, ev notifyEvent) {
	if _, err := n.store.PruneNotificationsForUser(ctx, store.PruneNotificationsForUserParams{
		UserID: ev.userID, Keep: n.notificationUserCap, MaxAttempts: notifysvc.MaxSlackAttempts,
	}); err != nil {
		n.logf("prune delivered notification", err)
	}
}

// notifyCredentialCurrent is the dispatch-time half of the PRD #1732 D13 fence: a
// credential-specific alert is posted only while its credential is still the owner's,
// of the fenced kind, enabled, and at the fenced enablement revision. It runs as the
// last step before the post and holds no lock, so a disable committing between this
// read and Slack accepting the post still delivers that one DM; the window is one
// Slack round trip, not the queue's dwell time. A read failure drops the DM (fail
// closed: a missed alert is recoverable, a DM about a disabled credential is not).
// An unfenced notification always passes.
func (n *Notifier) notifyCredentialCurrent(ctx context.Context, ev notifyEvent) bool {
	f := ev.credential
	if f == nil {
		return true
	}
	row, err := n.store.GetSecretEnablement(ctx, store.GetSecretEnablementParams{ID: f.SecretID, UserID: ev.userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		n.logf("re-check notification credential", err)
		return false
	}
	return f.Current(row)
}

// notifyFactMarkupStripper removes the intentional mrkdwn markup from a fact so it can
// go into the plain-text notification fallback (the OS-notification text, which Slack
// parses for mrkdwn). Facts carry `*bold*`, “ `code` “ chips and verdict emoji built
// from closed enums; the emoji is harmless plain text, but the *, `, _ control chars
// must go so the fallback reads cleanly and can never leave a dangling mrkdwn token.
var notifyFactMarkupStripper = strings.NewReplacer("*", "", "`", "", "_", "")

// defaultNotifyLinkLabel is the deep link's label when the render sets no LinkLabel,
// or one notifyLinkLabel rejects.
const defaultNotifyLinkLabel = "Open in uzi"

// notifyLinkLabel returns the label to render inside the deep link's <url|label>
// markup: the caller's LinkLabel, trimmed and EscapeMrkdwn'd, or defaultNotifyLinkLabel
// when it is empty or carries a character that could end or split the markup (`|`, `<`,
// `>`), a control character (a newline included), or an invisible Unicode format
// character (category Cf, e.g. U+202E, U+200B). Rejecting rather than stripping keeps a
// hostile label from rendering as a plausible-looking fragment. Today every LinkLabel is
// a fixed caller constant; this keeps a future dynamic label from breaking the link.
func notifyLinkLabel(raw string) string {
	l := strings.TrimSpace(raw)
	if l == "" {
		return defaultNotifyLinkLabel
	}
	for _, r := range l {
		if r == '|' || r == '<' || r == '>' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return defaultNotifyLinkLabel
		}
	}
	return EscapeMrkdwn(l)
}

// notificationBlocks builds the content-minimized DM for a generic notification as
// Block Kit (message family D, PRD #268 M3). Shape, in order and only for the parts
// that apply: a section with the caller emoji + bold title; a context block of the
// trusted facts; a blockquote section for the untrusted body; a context block for the
// deep link.
//
// The field-by-field trust discipline is the load-bearing part:
//
//   - title is a FIXED caller label, EscapeMrkdwn'd anyway (defense in depth) before it
//     becomes the bold head; the emoji is a fixed caller glyph rendered raw.
//   - runLabel (a judge review's reviewed run, "repo#iid title") is untrusted forge text: cardText
//     bounds and scrubs it, and it is rendered as a plain_text context element directly after the
//     title, so Slack shows it literally and none of its markup acts.
//   - facts are caller-built TRUSTED strings that INTENTIONALLY carry markup (bold, code
//     chips, verdict emoji) built from closed enums/ints, so they are ScrubSecrets'd but
//     NOT EscapeMrkdwn'd — escaping would break the intended markup.
//   - body is UNTRUSTED model/forge free text carrying no trusted markup of its own, so it
//     is whole-blob rendered by SlackMrkdwn (CommonMark→mrkdwn, PRD #292; SlackMrkdwn OWNS
//     its &<>-escaping and REPLACES EscapeMrkdwn — never nested) after ScrubSecrets, then
//     bounded to Slack's section limit. It is blockquote-prefixed line-by-line UNLESS the
//     render emitted a fenced/indented code block (reported by SlackMrkdwnBlock from the AST
//     walk, not a substring scan): a fenced body is emitted as a PLAIN section instead (PRD
//     #292 Decision 6), because a `> ` prefix injected into a fence's interior lines corrupts
//     Slack's code rendering.
//   - the deep link keeps its raw <url|label> markup, but only when notifysvc.SafeLinkURL
//     accepts it (absolute http(s), a host, no userinfo, no `<`, `>`, `|`, whitespace,
//     control or Unicode format character); anything else drops the link block, since a
//     forge-supplied URL (the ci_autofix_halted pipeline link, PRD #1650 D3) is not
//     operator-controlled. The label is a caller-set fixed string (default "Open in uzi"),
//     EscapeMrkdwn'd anyway, and falls back to the default when notifyLinkLabel rejects
//     it (a `|`, `<`, `>`, control or format character). The
//     whole line is ScrubSecrets'd as a no-op-on-clean last line of defense.
//
// The fallback is built from FIXED/escaped fields only — never a raw model summary alone:
// the escaped title, then the facts with their markup stripped (so the verdict/count still
// appear as the OS-notification text), then the escaped, length-bounded body. A run label follows the
// escaped title as " · label", escaped like it.
func notificationBlocks(ev notifyEvent) (blocks []slack.Block, fallback string) {
	title := EscapeMrkdwn(strings.TrimSpace(ev.title))
	head := "*" + title + "*"
	if ev.emoji != "" {
		head = ev.emoji + " " + head
	}
	blocks = []slack.Block{slack.NewSectionBlock(
		slack.NewTextBlockObject(slack.MarkdownType, head, false, false), nil, nil)}

	if ev.runLabel != "" {
		blocks = append(blocks, slack.NewContextBlock("slack_notify_run_ref",
			slack.NewTextBlockObject(slack.PlainTextType, ev.runLabel, false, false)))
	}

	if len(ev.facts) > 0 {
		blocks = append(blocks, slack.NewContextBlock("slack_notify_facts",
			slack.NewTextBlockObject(slack.MarkdownType, ScrubSecrets(strings.Join(ev.facts, "  ·  ")), false, false)))
	}

	if body := strings.TrimSpace(ev.body); body != "" {
		markdown, hasCodeBlock := SlackMrkdwnBlock(ScrubSecrets(body))
		rendered := truncateForSlackSection(markdown)
		text := rendered
		if !hasCodeBlock {
			// No fenced code: blockquote every line, not just the first — Slack's `>`
			// quotes only the line it leads, so lines 2+ of a multi-line body would
			// otherwise escape the blockquote. A fenced body is emitted as a plain
			// section instead (PRD #292 Decision 6) — the `> ` prefix would corrupt the
			// fence's interior lines and break Slack's code rendering. hasCodeBlock comes
			// from the AST walk, so a literal ``` in PROSE (a Text node, not a fence) is
			// correctly still blockquoted.
			text = "> " + strings.ReplaceAll(rendered, "\n", "\n> ")
		}
		blocks = append(blocks, slack.NewSectionBlock(
			slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil))
	}

	if url := notifysvc.SafeLinkURL(ev.link); url != "" {
		label := notifyLinkLabel(ev.linkLabel)
		blocks = append(blocks, slack.NewContextBlock("slack_notify_link",
			slack.NewTextBlockObject(slack.MarkdownType, ScrubSecrets(fmt.Sprintf("🔗 <%s|%s>", url, label)), false, false)))
	}

	return blocks, notificationFallback(ev)
}

// notificationFallback is the OS-notification text for a generic notification, built
// from fixed/escaped fields ONLY (never a raw model summary alone): the escaped title,
// the run label when there is one, the facts with their trusted markup stripped, and the escaped,
// length-bounded body.
func notificationFallback(ev notifyEvent) string {
	s := EscapeMrkdwn(strings.TrimSpace(ev.title))
	if ev.runLabel != "" {
		s += " · " + EscapeMrkdwn(ev.runLabel)
	}
	if len(ev.facts) > 0 {
		s += " — " + EscapeMrkdwn(notifyFactMarkupStripper.Replace(strings.Join(ev.facts, ", ")))
	}
	if body := strings.TrimSpace(ev.body); body != "" {
		// ev.body can now be MULTI-LINE (the judge summary preserves newlines for the
		// Slack blockquote). Collapse its whitespace/newlines to single spaces so the
		// OS-notification preview stays a clean one-liner, then bound + escape it exactly
		// as before (still escaped, still from the same field — just flattened).
		s += " — " + EscapeMrkdwn(boundReason(strings.Join(strings.Fields(body), " ")))
	}
	return ScrubSecrets(s)
}
