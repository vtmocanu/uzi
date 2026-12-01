package slacksvc

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// RunCardSource reads the run detail the live run card renders (PRD #4845 module 2). The
// adapter lives in main.go and calls the handler's RunDetail with OwnerOnly and ForCard, so an
// admin owner cannot widen the read. readAt is the instant the read was taken (the handler's
// RunDetailMeta.ReadAt): every "now" in the DTO (budget used) is as of that instant.
type RunCardSource interface {
	RunCard(ctx context.Context, ownerID, runID uuid.UUID) (dto apitypes.RunDTO, readAt time.Time, err error)
}

// cardSourceBox lets the notifier hold the source in an atomic pointer.
type cardSourceBox struct{ src RunCardSource }

// SetRunCardSource installs the run card source. A nil source (the default) keeps today's root
// rendering; a non-nil one (with a store that has the card queries) turns the card writer on.
// Call it before Run.
func (n *Notifier) SetRunCardSource(src RunCardSource) {
	if src == nil {
		n.cardSource.Store(nil)
		return
	}
	n.cardSource.Store(&cardSourceBox{src: src})
}

// runCardSource returns the installed source, or nil.
func (n *Notifier) runCardSource() RunCardSource {
	if b := n.cardSource.Load(); b != nil {
		return b.src
	}
	return nil
}

// cardView is the allowlisted projection the card renderer reads: identity, status and park
// labels from the notifier's own classifiers over the run context row, everything else from
// ProjectCardDTO. Nothing outside it reaches Slack. Strings that came from a forge, worker or
// model are raw here (Repo, Title, FailureReason, the DTO's note, activity, milestone titles and
// model) and are scrubbed, bounded and emitted as literal text by cardBlocks.
type cardView struct {
	CardDTOView

	RunID    uuid.UUID
	Repo     string
	IssueIID int64
	HasIssue bool
	Title    string
	Status   string
	Terminal bool

	// Emoji and Label are the status line's glyph and word.
	Emoji, Label string
	// HealthLabel is the fixed health flag word (healthContextLabel), or "".
	HealthLabel string

	// Lines are app-authored mrkdwn body lines (waiting, park, queue). Details are app-authored
	// mrkdwn hold paragraphs (iteration, provider, spend limit), each its own context element.
	Lines   []string
	Details []string
	// QueueWhy is the reason word for a queued run, mapped from the API's fixed vocabulary
	// (an unknown value is carried raw; the renderer cleans it and emits plain text only).
	QueueWhy string
	// FailureReason is the worker's failure reason (untrusted), shown on a failed final card.
	FailureReason string

	MRURL   string
	MRLabel string

	MsDone, MsTotal int

	// BudgetUsedMin and BudgetTotalMin are whole minutes; nil drops the segment.
	BudgetUsedMin, BudgetTotalMin *int
	// ShowDeadline names the deadline in the budget segment (a near-timeout run).
	ShowDeadline bool
	// Duration is the final active time of a terminal run (budget used, frozen at finish).
	Duration    time.Duration
	HasDuration bool

	// Updated is the newest data timestamp (never the render time), so an unchanged run
	// re-renders byte-identically. Zero drops the footer's Updated token.
	Updated time.Time

	// CancelValue is the encoded value of the Cancel run button (encodeCardCancelValue); empty
	// means the card carries no action row. Set for a non-terminal run whose kind the owner can
	// cancel from Slack (PRD #4846).
	CancelValue string

	// planFallback renders the plan as a rich_text bullet list instead of a plan block (the
	// writer sets it after Slack answered invalid_blocks for a plan).
	planFallback bool
}

// budgetBucket is the granularity the displayed budget used is aged to while a run sits idle:
// the card shows the budget as of max(Updated, floor(readAt, budgetBucket)), so two reads within
// one bucket of an unchanged run render identically.
const budgetBucket = 10 * time.Minute

// projectCard builds the card view. dto is the run detail read at readAt; rc is the notifier's
// run context row; pp is the publication park of rc (publicationParkOf), or nil.
func projectCard(dto apitypes.RunDTO, rc store.GetSlackRunContextRow, pp *publicationPark, readAt time.Time) cardView {
	v := cardView{
		CardDTOView: ProjectCardDTO(dto),
		RunID:       rc.ID,
		Repo:        rc.PathWithNamespace,
		IssueIID:    iid(rc.IssueIid),
		HasIssue:    rc.IssueIid.Valid,
		Title:       rc.IssueTitle,
		Status:      rc.Status,
		Terminal:    apitypes.IsTerminalRunStatus(rc.Status),
		HealthLabel: healthContextLabel(rc),
	}
	// Cancel run (PRD #4846): every non-terminal card, except an eval trial, which its eval owns.
	// The run context row carries the kind.
	if !v.Terminal && rc.Kind != runkind.EvalTrial {
		v.CancelValue = encodeCardCancelValue(rc.ID)
	}
	running := rc.Status == "claimed" || rc.Status == "running"
	progressState := ""
	if v.Progress != nil {
		progressState = v.Progress.State
	}
	// The DTO marks a revise re-plan as progress state planning while the status stays
	// awaiting_approval (runprogress.Derive).
	revising := rc.Status == "awaiting_approval" && progressState == "planning"

	v.Emoji, v.Label = statusGlyph(rc)
	switch {
	case pp != nil && pp.hold:
		v.Emoji, v.Label = "⚠️", "Needs your attention · publishing held"
	case rc.Status == "paused" && v.Emoji == "":
		v.Emoji, v.Label = "⏸️", "Paused"
	case running && progressState == "planning":
		v.Emoji, v.Label = "🧭", "Planning"
	case revising:
		// A revise leaves the run at awaiting_approval while the lead re-plans: it is not waiting on
		// the owner, so the card says so (the thread's old gate no longer calls for a decision).
		v.Emoji, v.Label = "🧭", "Revising the plan"
	case running && progressState == "stalled":
		v.Emoji, v.Label = "💤", "Running · stalled"
	case running && rc.Health == healthSlow:
		v.Emoji = "⏰"
		v.ShowDeadline = true
	}
	if progressState == "stalled" && v.HealthLabel == healthRootLabel(healthStalled) {
		v.HealthLabel = "" // the status line already says stalled
	}

	// The milestone counts come from the same read as the plan block; the run context row's own
	// classifier backs them when the DTO carries no frozen list.
	if ids := v.Milestones.IDs; len(ids) > 0 {
		for _, id := range ids {
			if v.Milestones.Completed[id] {
				v.MsDone++
			}
		}
		v.MsTotal = len(ids)
	} else if done, total, ok := milestoneCounts(rc); ok {
		v.MsDone, v.MsTotal = done, total
	} else if v.Progress != nil {
		v.MsDone, v.MsTotal = v.Progress.MilestoneDone, v.Progress.MilestoneTotal
	}

	v.MRURL, v.MRLabel = cardMRLink(rc)
	if rc.Status == "failed" && rc.FailureReason.Valid {
		v.FailureReason = rc.FailureReason.String
	}

	// Waiting and park lines.
	switch rc.Status {
	case "queued":
		if rc.StatusSince.Valid {
			v.Lines = append(v.Lines, "Waiting for a free worker · queued since "+dateToken(rc.StatusSince.Time))
		} else {
			v.Lines = append(v.Lines, "Waiting for a free worker")
		}
		v.QueueWhy = queueReasonWords(v.QueueReason)
	case "awaiting_approval":
		if revising {
			v.Lines = append(v.Lines, "Re-planning after your feedback")
			break
		}
		line := "Plan waiting"
		if rc.GateRevision > 0 {
			line = fmt.Sprintf("Revision %d", rc.GateRevision)
		}
		if rc.StatusSince.Valid {
			line += " · waiting since " + dateToken(rc.StatusSince.Time)
		}
		v.Lines = append(v.Lines, line+" · review it in the thread ↓")
	case "awaiting_input":
		line := "A question"
		switch {
		case rc.LatestQuestionItems == 1:
			line = "1 question"
		case rc.LatestQuestionItems > 1:
			line = fmt.Sprintf("%d questions", rc.LatestQuestionItems)
		}
		if rc.StatusSince.Valid {
			line += " · asked " + dateToken(rc.StatusSince.Time)
		}
		v.Lines = append(v.Lines, line+" · answer in the thread ↓")
	case "limit_wait":
		v.Lines = append(v.Lines, limitWaitLine(rc, v.Engine.Harness))
	case "recovery_wait":
		if line := recoveryLine(rc, pp); line != "" {
			v.Lines = append(v.Lines, line)
		}
	}
	for _, d := range []string{iterationStateDetail(rc), providerStateDetail(rc), spendLimitStateDetail(rc)} {
		if d != "" {
			v.Details = append(v.Details, d)
		}
	}
	if rc.Status == "recovery_wait" && pp != nil && pp.hold {
		v.Details = append(v.Details, "Resume starts a new publication-only attempt (no model work), or Cancel from the run page.")
	}

	// Budget used (O11): while the DTO's budget end is "now", age the figure to the newest data
	// timestamp (or the start of the readAt's 10-minute bucket), so an idle run renders the same
	// text across reads. A paused or finished run's figure is already frozen.
	v.Updated = cardUpdated(dto, rc)
	used := v.Timing.BudgetUsedSeconds
	if used != nil {
		secs := *used
		// The DTO's own status decides the freeze: its budget figure was computed against it.
		frozen := dto.Status == "paused" || (apitypes.IsTerminalRunStatus(dto.Status) && dto.FinishedAt != nil)
		if !frozen && !readAt.IsZero() {
			asOf := v.Updated
			if b := readAt.Truncate(budgetBucket); b.After(asOf) {
				asOf = b
			}
			if asOf.After(readAt) {
				asOf = readAt
			}
			secs = max(secs-int(readAt.Sub(asOf)/time.Second), 0)
		}
		m := secs / 60
		v.BudgetUsedMin = &m
		if v.Timing.BudgetTotalSeconds != nil {
			t := *v.Timing.BudgetTotalSeconds / 60
			v.BudgetTotalMin = &t
		}
		if v.Terminal {
			v.Duration, v.HasDuration = time.Duration(secs)*time.Second, true
		}
	}
	return v
}

// cardUpdated is the newest data timestamp: max of status-since, the current activity's time, the
// now note's time and the usage rollup's update. It is never the render time.
func cardUpdated(dto apitypes.RunDTO, rc store.GetSlackRunContextRow) time.Time {
	var u time.Time
	bump := func(t time.Time) {
		if t.After(u) {
			u = t
		}
	}
	if rc.StatusSince.Valid {
		bump(rc.StatusSince.Time)
	}
	if a := dto.CurrentActivity; a != nil {
		bump(a.At)
	}
	if p := dto.Progress; p != nil && p.NowNote != nil {
		bump(p.NowNote.At)
	}
	if rc.UsageUpdatedAt.Valid {
		bump(rc.UsageUpdatedAt.Time)
	}
	return u
}

// harnessWord is the display word of a harness enum, or "" for an unknown one.
func harnessWord(h string) string {
	switch h {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	}
	return ""
}

// limitWaitLine is the body line of a usage-limit park. "Retry eligible at" is shown only for a
// timed park; a gateway park reuses its existing detail.
func limitWaitLine(rc store.GetSlackRunContextRow, harness string) string {
	if providerGatewayPark(rc) {
		return ucFirst(providerGatewayDetail(rc))
	}
	line := "Usage limit reached"
	if w := harnessWord(harness); w != "" {
		line = w + " limit reached"
	}
	if rc.LimitWaitCount > 1 {
		line += fmt.Sprintf(" (pause %d)", rc.LimitWaitCount)
	}
	if rc.RetryNotBefore.Valid {
		line += ". Retry eligible at " + dateToken(rc.RetryNotBefore.Time)
	}
	return line
}

// recoveryLine is the body line of a recovery park: a publication park says so (a timed one
// names its next retry), any other timed park names its retry time.
func recoveryLine(rc store.GetSlackRunContextRow, pp *publicationPark) string {
	if pp != nil {
		if pp.hold {
			return ucFirst(publicationHoldSentence(pp.reason))
		}
		line := "Publishing paused · forge unreachable · retrying automatically"
		if rc.RecoveryRetryNotBefore.Valid {
			line += " · next retry " + dateToken(rc.RecoveryRetryNotBefore.Time)
		}
		return line
	}
	if spendLimitHold(rc) {
		return "" // its detail paragraph says everything and no retry is scheduled
	}
	if rc.RecoveryRetryNotBefore.Valid {
		return "Retry eligible at " + dateToken(rc.RecoveryRetryNotBefore.Time)
	}
	return ""
}

// queueReasonWords maps the API's queue-reason vocabulary to words. An unknown value is carried
// as is (the renderer cleans it and emits plain text only).
func queueReasonWords(r string) string {
	switch r {
	case "":
		return ""
	case "maintenance":
		return "maintenance"
	case "weekly_reserve":
		return "weekly usage reserve"
	case "codex_rate_limit":
		return "Codex rate limit"
	case "codex_overload":
		return "Codex overloaded"
	}
	return strings.ReplaceAll(r, "_", " ")
}

// cardMRLink is the merge request link of the card: the persisted mr_web_url, else the GitLab
// URL rebuilt from the repo web url and iid, accepted only when url.Parse gives an https scheme
// and a host (safeHTTPSURL). The label is app-authored ("PR #4744", or "View PR" without an iid).
func cardMRLink(rc store.GetSlackRunContextRow) (url, label string) {
	var raw string
	switch {
	case rc.MrWebUrl.Valid && rc.MrWebUrl.String != "":
		raw = rc.MrWebUrl.String
	case rc.MrIid.Valid && rc.WebUrl != "":
		raw = fmt.Sprintf("%s/-/merge_requests/%d", strings.TrimRight(rc.WebUrl, "/"), rc.MrIid.Int64)
	default:
		return "", ""
	}
	u, ok := safeHTTPSURL(raw)
	if !ok {
		return "", ""
	}
	if rc.MrIid.Valid {
		return u, fmt.Sprintf("%s %s%d", forgeMrAbbrev(rc.ForgeType), forgeMrRef(rc.ForgeType), rc.MrIid.Int64)
	}
	return u, "View " + forgeMrAbbrev(rc.ForgeType)
}

// ucFirst upper-cases the first rune of an app-authored sentence.
func ucFirst(s string) string {
	for i, r := range s {
		return strings.ToUpper(string(r)) + s[i+len(string(r)):]
	}
	return s
}
