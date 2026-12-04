package slacksvc

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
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

	// CancelValue is the encoded value of the Cancel run button (encodeCardCancelValue), and
	// ExtendValue and ExtendLabel the Extend button's value and label; all empty means the card
	// carries no action row. projectCard leaves them empty: the writer sets them from
	// cardControlsFor, only when the run row the card was read from agrees with the run context
	// row (PRD #4846).
	CancelValue string
	ExtendValue string
	ExtendLabel string

	// Compact renders a non-terminal card without the now-note and last-activity lines, and
	// replaces the details line with only the health/deadline flag and the merge/pull request link
	// (issue #4952); the status, body, holds, progress, plan, action row and footer stay. The zero value is the full details-on card, so every existing view renders as it
	// did. The writer sets it from the owner's stored show_run_details preference; a terminal card
	// never reads it.
	Compact bool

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
	progressState := ""
	if v.Progress != nil {
		progressState = v.Progress.State
	}
	// The DTO marks a revise re-plan as progress state planning while the status stays
	// awaiting_approval (runprogress.Derive).
	revising := rc.Status == "awaiting_approval" && progressState == "planning"

	v.Emoji, v.Label, v.ShowDeadline = liveGlyphOf(liveFacts{
		glyphFacts:      glyphFactsOfRow(rc),
		ProgressState:   progressState,
		Revising:        revising,
		Health:          rc.Health,
		PublicationHold: pp != nil && pp.hold,
	})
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
	if line := heldLineOf(parkFactsOfRow(rc, pp, v.Engine.Harness, revising)); line != "" {
		v.Lines = append(v.Lines, line)
	}
	if rc.Status == "queued" {
		v.QueueWhy = queueReasonWords(v.QueueReason)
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

// liveFacts adds to glyphFacts what the status line of a non-terminal run overrides the glyph
// with. The card feeds it from its run-context row and DTO, the App Home from the list DTO.
type liveFacts struct {
	glyphFacts
	// ProgressState is the DTO's progress state ("" when absent).
	ProgressState string
	// Revising: a revise re-plan is in flight on an awaiting_approval run.
	Revising bool
	// Health is the run's health flag word.
	Health string
	// PublicationHold: the run is parked on a publication owner hold.
	PublicationHold bool
}

// liveGlyphOf is the status line (glyph and word) of a run: statusGlyphOf, overridden by the
// states only a live run has. showDeadline is set for a near-timeout run, whose budget segment
// names the deadline.
func liveGlyphOf(f liveFacts) (emoji, label string, showDeadline bool) {
	emoji, label = statusGlyphOf(f.glyphFacts)
	running := f.Status == "claimed" || f.Status == "running"
	switch {
	case f.PublicationHold:
		emoji, label = "⚠️", "Needs your attention · publishing held"
	case f.Status == "paused" && emoji == "":
		emoji, label = "⏸️", "Paused"
	case running && f.ProgressState == "planning":
		emoji, label = "🧭", "Planning"
	case f.Status == "awaiting_approval" && f.Revising:
		// A revise leaves the run at awaiting_approval while the lead re-plans: it is not waiting on
		// the owner, so the card says so (the thread's old gate no longer calls for a decision).
		emoji, label = "🧭", "Revising the plan"
	case running && f.ProgressState == "stalled":
		emoji, label = "💤", "Running · stalled"
	case running && f.Health == healthSlow:
		emoji = "⏰"
		showDeadline = true
	}
	return emoji, label, showDeadline
}

// parkFacts is what the one-line "why this run waits" reads of a run: the run-context row or the
// API's run DTO fill it, so the card and the App Home word a park alike.
type parkFacts struct {
	glyphFacts
	ID uuid.UUID
	// StatusSince is when the run entered its status (nil when unknown).
	StatusSince *time.Time
	// GateRevision is the plan gate's revision (0 when none).
	GateRevision int64
	// QuestionItems is how many questions the latest ask holds. Only the run-context row carries
	// it, so a line built from the DTO says "A question".
	QuestionItems int32
	// Revising: a revise re-plan is in flight on an awaiting_approval run.
	Revising               bool
	RetryNotBefore         *time.Time
	LimitWaitCount         int32
	RecoveryRetryNotBefore *time.Time
	// Harness is the run's harness enum ("claude" or "codex").
	Harness string
	// Park is the run's publication park, or nil.
	Park *publicationPark
}

// parkFactsOfRow reads the facts off the notifier's run-context row; revising is the caller's
// verdict (the row does not say it).
func parkFactsOfRow(rc store.GetSlackRunContextRow, pp *publicationPark, harness string, revising bool) parkFacts {
	return parkFacts{
		glyphFacts:             glyphFactsOfRow(rc),
		ID:                     rc.ID,
		StatusSince:            tsTime(rc.StatusSince),
		GateRevision:           rc.GateRevision,
		QuestionItems:          rc.LatestQuestionItems,
		Revising:               revising,
		RetryNotBefore:         tsTime(rc.RetryNotBefore),
		LimitWaitCount:         rc.LimitWaitCount,
		RecoveryRetryNotBefore: tsTime(rc.RecoveryRetryNotBefore),
		Harness:                harness,
		Park:                   pp,
	}
}

// tsTime is a nullable timestamp's time, nil when NULL.
func tsTime(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	return &t.Time
}

// heldLineOf is the app-authored mrkdwn line saying why a run waits: queued for a worker, a plan
// gate or question waiting on its owner, a re-plan in flight, a usage-limit or recovery park. It is
// "" for a state with nothing to say.
func heldLineOf(f parkFacts) string {
	switch f.Status {
	case "queued":
		if f.StatusSince != nil {
			return "Waiting for a free worker · queued since " + dateToken(*f.StatusSince)
		}
		return "Waiting for a free worker"
	case "awaiting_approval":
		if f.Revising {
			return "Re-planning after your feedback"
		}
		line := "Plan waiting"
		if f.GateRevision > 0 {
			line = fmt.Sprintf("Revision %d", f.GateRevision)
		}
		if f.StatusSince != nil {
			line += " · waiting since " + dateToken(*f.StatusSince)
		}
		return line + " · review it in the thread ↓"
	case "awaiting_input":
		line := "A question"
		switch {
		case f.QuestionItems == 1:
			line = "1 question"
		case f.QuestionItems > 1:
			line = fmt.Sprintf("%d questions", f.QuestionItems)
		}
		if f.StatusSince != nil {
			line += " · asked " + dateToken(*f.StatusSince)
		}
		return line + " · answer in the thread ↓"
	case "limit_wait":
		return limitWaitLineOf(f)
	case "recovery_wait":
		return recoveryLineOf(f)
	}
	return ""
}

// limitWaitLineOf is the body line of a usage-limit park. "Retry eligible at" is shown only for a
// timed park; a gateway park reuses its existing detail.
func limitWaitLineOf(f parkFacts) string {
	if f.providerGatewayPark() {
		return ucFirst(providerGatewayDetailOf(f))
	}
	line := "Usage limit reached"
	if w := harnessWord(f.Harness); w != "" {
		line = w + " limit reached"
	}
	if f.LimitWaitCount > 1 {
		line += fmt.Sprintf(" (pause %d)", f.LimitWaitCount)
	}
	if f.RetryNotBefore != nil {
		line += ". Retry eligible at " + dateToken(*f.RetryNotBefore)
	}
	return line
}

// recoveryLineOf is the body line of a recovery park: a publication park says so (a timed one
// names its next retry), any other timed park names its retry time.
func recoveryLineOf(f parkFacts) string {
	if pp := f.Park; pp != nil {
		if pp.hold {
			return ucFirst(publicationHoldSentence(pp.reason))
		}
		line := "Publishing paused · forge unreachable · retrying automatically"
		if f.RecoveryRetryNotBefore != nil {
			line += " · next retry " + dateToken(*f.RecoveryRetryNotBefore)
		}
		return line
	}
	if f.spendLimitHold() {
		return "" // its detail paragraph says everything and no retry is scheduled
	}
	if f.RecoveryRetryNotBefore != nil {
		return "Retry eligible at " + dateToken(*f.RecoveryRetryNotBefore)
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
	return mrLinkOf(mrFactsOfRow(rc))
}

// mrFacts is a run's merge request as the link rule reads it, from the run-context row or the
// API's run DTO.
type mrFacts struct {
	// WebURL is the persisted mr_web_url ("" when NULL).
	WebURL string
	// IID is the merge request number; HasIID says whether one is recorded.
	IID    int64
	HasIID bool
	// RepoWebURL is the repo's web url, the base of the GitLab URL rebuilt from IID ("" when the
	// source has none: the DTO carries no repo web url).
	RepoWebURL string
	ForgeType  string
}

// mrFactsOfRow reads the facts off the notifier's run-context row.
func mrFactsOfRow(rc store.GetSlackRunContextRow) mrFacts {
	return mrFacts{
		WebURL:     pgStr(rc.MrWebUrl),
		IID:        rc.MrIid.Int64,
		HasIID:     rc.MrIid.Valid,
		RepoWebURL: rc.WebUrl,
		ForgeType:  rc.ForgeType,
	}
}

// mrLinkOf is the one merge request link rule of the card and the App Home: safeHTTPSURL over the
// persisted URL, else over the GitLab URL rebuilt from the repo web url and the iid. Both a missing
// URL and an unsafe one give no link. The label is app-authored.
func mrLinkOf(f mrFacts) (url, label string) {
	var raw string
	switch {
	case f.WebURL != "":
		raw = f.WebURL
	case f.HasIID && f.RepoWebURL != "":
		raw = fmt.Sprintf("%s/-/merge_requests/%d", strings.TrimRight(f.RepoWebURL, "/"), f.IID)
	default:
		return "", ""
	}
	u, ok := safeHTTPSURL(raw)
	if !ok {
		return "", ""
	}
	if f.HasIID {
		return u, fmt.Sprintf("%s %s%d", forgeMrAbbrev(f.ForgeType), forgeMrRef(f.ForgeType), f.IID)
	}
	return u, "View " + forgeMrAbbrev(f.ForgeType)
}

// ucFirst upper-cases the first rune of an app-authored sentence.
func ucFirst(s string) string {
	for i, r := range s {
		return strings.ToUpper(string(r)) + s[i+len(string(r)):]
	}
	return s
}
