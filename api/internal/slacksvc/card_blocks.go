package slacksvc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/termsafe"
)

// Rune bounds of the untrusted strings the card shows (PRD #4845 module 3).
const (
	cardNoteMax    = 120
	cardDetailMax  = 200
	cardTitleMax   = 150
	cardModelMax   = 60
	cardReasonMax  = maxFailureReason
	cardShortMax   = 60
	cardPlanWindow = 49
	cardBarCells   = 12
)

// dateToken is a Slack date token: it renders in each viewer's timezone and never changes while
// nothing happens, so an idle card needs no edits. The fallback (shown where Slack cannot
// render the token) is a fixed UTC format.
func dateToken(t time.Time) string {
	return fmt.Sprintf("<!date^%d^{date_short_pretty} {time}|%s>", t.Unix(), t.UTC().Format("2006-01-02 15:04 UTC"))
}

// cardText makes an untrusted string safe to show: invalid UTF-8 is dropped, whitespace runs
// collapse to one space, control and format runes are removed, secrets are scrubbed, and the
// result is cut to max runes (an ellipsis counts toward the bound) without splitting a rune.
// The result is only ever emitted as literal rich_text text or plain_text, never as mrkdwn.
func cardText(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	pendingSpace := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			pendingSpace = true
		case termsafe.Unsafe(r):
			// dropped: a zero-width rune must not hide a token from the scrub below
		default:
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
		}
	}
	rs := []rune(ScrubSecrets(b.String()))
	if len(rs) > max {
		return strings.TrimRightFunc(string(rs[:max-1]), unicode.IsSpace) + "…"
	}
	return string(rs)
}

// safeHTTPSURL accepts a worker- or forge-supplied URL only when url.Parse gives an https scheme
// and a host, with no userinfo, and the re-serialized form carries no character that could end
// a Slack <url|label> link early. It returns the re-serialized URL.
func safeHTTPSURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2000 {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", false
	}
	out := u.String()
	if strings.ContainsAny(out, "<>|\"\\") || strings.IndexFunc(out, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		return "", false
	}
	return out, true
}

// planBlock is Slack's plan block, marshalled by a local type so the JSON is exactly the
// documented shape ({"type":"plan","block_id","title","tasks":[{task_id,title,status}]}).
type planBlock struct {
	blockID string
	title   string
	tasks   []planTask
}

type planTask struct {
	ID     string `json:"task_id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

func (planBlock) BlockType() slack.MessageBlockType { return "plan" }
func (b planBlock) ID() string                      { return b.blockID }

func (b planBlock) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type    string     `json:"type"`
		BlockID string     `json:"block_id"`
		Title   string     `json:"title"`
		Tasks   []planTask `json:"tasks"`
	}{"plan", b.blockID, b.title, b.tasks})
}

func mrkdwnText(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, s, false, false)
}

func cardPlainText(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.PlainTextType, s, true, false)
}

func textElem(s string) *slack.RichTextSectionTextElement {
	return slack.NewRichTextSectionTextElement(s, nil)
}

// richSection is a rich_text block holding one literal-text section.
func richSection(blockID, text string) *slack.RichTextBlock {
	return slack.NewRichTextBlock(blockID, slack.NewRichTextSection(textElem(text)))
}

// fmtTokens is the compact token count: 1.24M, 84k, 950.
func fmtTokens(n int64) string {
	switch {
	case n >= 999_500:
		s := fmt.Sprintf("%.2f", float64(n)/1e6)
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		return s + "M"
	case n >= 1000:
		return fmt.Sprintf("%dk", int64(math.Round(float64(n)/1000)))
	}
	return fmt.Sprintf("%d", n)
}

// bar is the 12-cell progress bar for a percent.
func bar(pct int) string {
	pct = min(max(pct, 0), 100)
	filled := int(math.Round(float64(pct) / 100 * cardBarCells))
	return strings.Repeat("█", filled) + strings.Repeat("░", cardBarCells-filled)
}

// cardBlocks renders the card (PRD #4845 module 3). It is pure: the same view, base and nonce
// give the same blocks. nonce supplies the per-write plan block id suffix; goldens inject a
// fixed one. Untrusted text is emitted only as literal rich_text text or plain_text.
func cardBlocks(v cardView, base string, nonce func() string) (blocks []slack.Block, fallback string) {
	repo := cardText(v.Repo, cardTitleMax)
	ref := repo
	if v.HasIssue {
		ref += fmt.Sprintf("#%d", v.IssueIID)
	}
	label := cardText(v.Label, cardShortMax)
	head := strings.Join(nonEmpty(label, ref, cardText(v.Title, cardTitleMax)), " · ")
	if v.Emoji != "" {
		head = v.Emoji + " " + head
	}
	blocks = append(blocks, slack.NewSectionBlock(cardPlainText(head), nil, nil, slack.SectionBlockOptionBlockID("card_status")))

	if v.Terminal {
		blocks = append(blocks, terminalBlocks(v)...)
	} else {
		blocks = append(blocks, liveBlocks(v, nonce)...)
	}
	if foot := cardFooter(v, base); foot != "" {
		blocks = append(blocks, slack.NewContextBlock("card_footer", mrkdwnText(foot)))
	}
	// The fallback is the message text, which Slack reads as mrkdwn; the status line above is plain_text.
	return blocks, cardFallback(v, label, EscapeMrkdwn(ref))
}

func nonEmpty(parts ...string) []string {
	out := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// liveBlocks is everything between the status line and the footer for a non-terminal run.
func liveBlocks(v cardView, nonce func() string) []slack.Block {
	var blocks []slack.Block
	if len(v.Lines) > 0 {
		blocks = append(blocks, slack.NewSectionBlock(mrkdwnText(strings.Join(v.Lines, "\n")), nil, nil,
			slack.SectionBlockOptionBlockID("card_body")))
	}
	if len(v.Details) > 0 {
		elems := make([]slack.MixedElement, 0, len(v.Details))
		for _, d := range v.Details {
			elems = append(elems, mrkdwnText(ScrubSecrets(d)))
		}
		blocks = append(blocks, slack.NewContextBlock("card_hold", elems...))
	}
	if v.QueueWhy != "" {
		if why := cardText(v.QueueWhy, cardShortMax); why != "" {
			blocks = append(blocks, slack.NewContextBlock("card_queue", cardPlainText("Reason: "+why)))
		}
	}

	running := v.Status == "claimed" || v.Status == "running"
	state := ""
	if v.Progress != nil {
		state = v.Progress.State
	}
	if running && state == "percent" && v.Progress.Pct != nil {
		text := fmt.Sprintf("%d%%", min(max(*v.Progress.Pct, 0), 100))
		if seg := milestoneSegment(v); seg != "" {
			text += " · " + seg
		}
		if t := cardText(v.Progress.ActiveMilestoneTitle, cardTitleMax); t != "" {
			text += " · " + t
		}
		if p := cardText(v.Progress.Phase, cardShortMax); p != "" {
			text += " · " + p
		}
		blocks = append(blocks, slack.NewRichTextBlock("card_progress",
			&slack.RichTextPreformatted{Type: slack.RTEPreformatted, Elements: []slack.RichTextSectionElement{textElem(bar(*v.Progress.Pct))}},
			slack.NewRichTextSection(textElem(text))))
	} else if running && state == "stalled" {
		if seg := milestoneSegment(v); seg != "" {
			blocks = append(blocks, richSection("card_progress", seg))
		}
	}
	if running && state == "percent" && v.Progress != nil && !v.Compact {
		if note := cardText(v.Progress.NowNote, cardNoteMax); note != "" {
			blocks = append(blocks, slack.NewRichTextBlock("card_note",
				&slack.RichTextQuote{Type: slack.RTEQuote, Elements: []slack.RichTextSectionElement{textElem(note)}}))
		}
	}

	if !v.Compact && v.Status != "queued" && v.Activity != nil && !v.Activity.At.IsZero() {
		elems := []slack.MixedElement{mrkdwnText("Last activity " + dateToken(v.Activity.At))}
		agent := v.Activity.Agent
		if agent == "" {
			agent = v.Activity.AgentLabel
		}
		var parts []string
		for _, p := range []string{cardText(agent, cardShortMax), cardText(v.Activity.Tool, cardShortMax), cardText(v.Activity.Detail, cardDetailMax)} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			elems = append(elems, cardPlainText(strings.Join(parts, " · ")))
		}
		blocks = append(blocks, slack.NewContextBlock("card_activity", elems...))
	}

	if v.Compact {
		blocks = append(blocks, compactBlocks(v)...)
	} else if elems := detailElements(v); len(elems) > 0 {
		blocks = append(blocks, slack.NewContextBlock("card_details", elems...))
	}

	if showPlan(v) {
		blocks = append(blocks, planBlocks(v, nonce)...)
	}
	// The action row is the last block before the footer (PRD #4846).
	if v.CancelValue != "" || v.ExtendValue != "" {
		blocks = append(blocks, cardActionsBlock(v.CancelValue, v.ExtendValue, v.ExtendLabel))
	}
	return blocks
}

// compactBlocks replaces card_details on a compact live card (issue #4952): a card_health
// context line with the health flag and the shown deadline, then a card_pr context line with the
// merge/pull request link. Health and deadline are kept because they are state, not detail (the
// Health = Card only contract relies on the card showing the flag); this is a deliberate
// narrowing of the issue's drop list. Start, budget, engine, usage and cost are dropped.
func compactBlocks(v cardView) []slack.Block {
	var blocks []slack.Block
	var elems []slack.MixedElement
	if v.HealthLabel != "" {
		elems = append(elems, mrkdwnText("⚠️ "+ScrubSecrets(v.HealthLabel)))
	}
	if v.ShowDeadline && v.Timing.DeadlineAt != nil {
		elems = append(elems, mrkdwnText("deadline "+dateToken(*v.Timing.DeadlineAt)))
	}
	if len(elems) > 0 {
		blocks = append(blocks, slack.NewContextBlock("card_health", elems...))
	}
	if v.MRURL != "" {
		blocks = append(blocks, slack.NewContextBlock("card_pr", mrkdwnText(mrElem(v))))
	}
	return blocks
}

// showPlan reports whether the plan belongs on this state of the card: any non-terminal state
// with frozen milestones except queued, planning, stalled and the two decision waits.
func showPlan(v cardView) bool {
	if len(v.Milestones.IDs) == 0 {
		return false
	}
	switch v.Status {
	case "queued", "awaiting_approval", "awaiting_input":
		return false
	}
	if v.Progress != nil && (v.Progress.State == "planning" || v.Progress.State == "stalled") {
		return false
	}
	return true
}

// milestoneSegment is "Milestone k of n" (k is the milestone being worked, n the frozen total).
func milestoneSegment(v cardView) string {
	if v.MsTotal <= 0 {
		return ""
	}
	return fmt.Sprintf("Milestone %d of %d", min(v.MsDone+1, v.MsTotal), v.MsTotal)
}

// detailElements is the card's second context line (non-terminal): start and budget, health,
// engine, usage and cost, merge request. A segment without data is dropped.
func detailElements(v cardView) []slack.MixedElement {
	var elems []slack.MixedElement
	var timing []string
	if v.Timing.FirstStartedAt != nil {
		timing = append(timing, "⏱ Started "+dateToken(*v.Timing.FirstStartedAt))
	}
	if b := budgetText(v); b != "" {
		timing = append(timing, b)
	}
	if v.ShowDeadline && v.Timing.DeadlineAt != nil {
		timing = append(timing, "deadline "+dateToken(*v.Timing.DeadlineAt))
	}
	if len(timing) > 0 {
		elems = append(elems, mrkdwnText(strings.Join(timing, " · ")))
	}
	if v.HealthLabel != "" {
		elems = append(elems, mrkdwnText("⚠️ "+ScrubSecrets(v.HealthLabel)))
	}
	if e := engineText(v); e != "" {
		elems = append(elems, cardPlainText(e))
	}
	elems = append(elems, usageElements(v)...)
	if v.MRURL != "" {
		elems = append(elems, mrkdwnText(mrElem(v)))
	}
	return elems
}

func budgetText(v cardView) string {
	switch {
	case v.BudgetUsedMin != nil && v.BudgetTotalMin != nil:
		return fmt.Sprintf("%s of %s budget used", budgetMinutes(*v.BudgetUsedMin), budgetMinutes(*v.BudgetTotalMin))
	case v.BudgetUsedMin != nil:
		return budgetMinutes(*v.BudgetUsedMin) + " used"
	}
	return ""
}

func budgetMinutes(m int) string { return budgetDuration(time.Duration(m) * time.Minute) }

// budgetDuration renders a budget span in the web's budget vocabulary
// (web/src/lib/budget.ts formatBudgetDuration): at most two units, a space between them, a zero
// lower unit dropped, floored to the minute: "45m", "1h", "10h 28m", "1d", "2d 4h". Below one
// minute, and for a negative span, it is "0m".
func budgetDuration(d time.Duration) string {
	m := max(int64(d/time.Minute), 0)
	days, hours, mins := m/(24*60), m%(24*60)/60, m%60
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && mins > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dm", mins)
}

// engineText is "Claude · model", "Claude · model (configured)", the harness alone, or the model
// alone for an unknown harness. The model is untrusted and only ever lands in plain_text.
func engineText(v cardView) string {
	h := harnessWord(v.Engine.Harness)
	if h == "" {
		h = cardText(v.Engine.Harness, cardShortMax)
	}
	m := cardText(v.Engine.Model, cardModelMax)
	if m != "" && v.Engine.ModelConfigured {
		m += " (configured)"
	}
	s := strings.Join(nonEmpty(h, m), " · ")
	if s == "" {
		return ""
	}
	return "🤖 " + s
}

// usageElements are the token and cost segments. Dollars only for cost_status=metered;
// subscription and unreported say so; a run with no usage rows shows nothing, never $0.
func usageElements(v cardView) []slack.MixedElement {
	u := v.Usage
	if u == nil || (u.TotalInput == 0 && u.Output == 0 && u.CostUSD == 0) {
		return nil
	}
	elems := []slack.MixedElement{mrkdwnText(fmt.Sprintf("🔢 %s in · %s out", fmtTokens(u.TotalInput), fmtTokens(u.Output)))}
	switch u.CostStatus {
	case "metered":
		elems = append(elems, mrkdwnText(fmt.Sprintf("💲 $%.2f est.", u.CostUSD)))
	case "subscription":
		elems = append(elems, mrkdwnText("💲 subscription"))
	case "unreported":
		elems = append(elems, mrkdwnText("💲 cost unavailable"))
	}
	return elems
}

// mrElem is the PR link element. The URL is forge-supplied: one whose path or query carries a
// credential-shaped value is not linked at all (the label alone), rather than sent with a partly
// redacted target.
func mrElem(v cardView) string {
	return mrMrkdwnOf(v.MRURL, v.MRLabel)
}

// mrMrkdwnOf is the PR link element for a url and label from mrLinkOf, shared by the card and the
// App Home.
func mrMrkdwnOf(url, label string) string {
	if ScrubSecrets(url) != url {
		return "🔀 " + ScrubSecrets(label)
	}
	return fmt.Sprintf("🔀 <%s|%s>", EscapeMrkdwn(url), ScrubSecrets(label))
}

// terminalBlocks is the compact final card (O12): the failure reason for a failed run, then one
// context line with milestones, duration, final usage and the PR link. No plan, bar or note.
func terminalBlocks(v cardView) []slack.Block {
	var blocks []slack.Block
	if r := cardText(v.FailureReason, cardReasonMax); r != "" {
		blocks = append(blocks, richSection("card_failure", r))
	}
	var elems []slack.MixedElement
	if v.MsTotal > 0 {
		elems = append(elems, mrkdwnText(fmt.Sprintf("🧩 %d/%d milestones", v.MsDone, v.MsTotal)))
	}
	if v.HasDuration {
		elems = append(elems, mrkdwnText("⏱ "+humanWait(v.Duration)))
	}
	elems = append(elems, usageElements(v)...)
	if v.MRURL != "" {
		elems = append(elems, mrkdwnText(mrElem(v)))
	}
	if len(elems) > 0 {
		blocks = append(blocks, slack.NewContextBlock("card_final", elems...))
	}
	return blocks
}

// cardFooter is "Updated <date token> · <Open in uzi link>". The token is the newest data
// timestamp, never the render time.
func cardFooter(v cardView, base string) string {
	var parts []string
	if !v.Updated.IsZero() {
		parts = append(parts, "Updated "+dateToken(v.Updated))
	}
	if u := runURL(base, v.RunID); u != "" {
		parts = append(parts, ScrubSecrets(fmt.Sprintf("<%s|Open in uzi>", u)))
	}
	return strings.Join(parts, " · ")
}

// cardFallback is the one-line notification text.
func cardFallback(v cardView, label, ref string) string {
	parts := nonEmpty(label, ref)
	switch {
	case v.Terminal:
		if v.MsTotal > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d milestones", v.MsDone, v.MsTotal))
		}
		if v.HasDuration {
			parts = append(parts, humanWait(v.Duration))
		}
	case v.Progress != nil && (v.Status == "claimed" || v.Status == "running"):
		if v.Progress.State == "percent" && v.Progress.Pct != nil {
			parts = append(parts, fmt.Sprintf("%d%%", min(max(*v.Progress.Pct, 0), 100)))
		}
		if v.Progress.State == "percent" || v.Progress.State == "stalled" {
			if seg := milestoneSegment(v); seg != "" {
				parts = append(parts, strings.ToLower(seg[:1])+seg[1:])
			}
		}
	}
	return strings.Join(parts, " · ")
}

// planBlocks renders the plan: a plan block of at most cardPlanWindow tasks in a window that
// always contains the active milestone, then a context line for what the window left out. With
// planFallback the plan is a rich_text bullet list instead.
func planBlocks(v cardView, nonce func() string) []slack.Block {
	ids := v.Milestones.IDs
	total := len(ids)
	done := 0
	active := -1
	firstOpen := -1
	for i, id := range ids {
		switch {
		case v.Milestones.Completed[id]:
			done++
		case v.Milestones.InProgress[id] && active < 0:
			active = i
		}
		if !v.Milestones.Completed[id] && firstOpen < 0 {
			firstOpen = i
		}
	}
	if active < 0 {
		active = firstOpen
	}
	if active < 0 {
		active = total - 1
	}
	start, end := 0, total
	if total > cardPlanWindow {
		start = min(max(active-cardPlanWindow/2, 0), total-cardPlanWindow)
		end = start + cardPlanWindow
	}
	title := fmt.Sprintf("Milestones %d/%d", done, total)

	tasks := make([]planTask, 0, end-start)
	seenIDs := make(map[string]bool, end-start)
	for i := start; i < end; i++ {
		id := ids[i]
		status := "pending"
		switch {
		case v.Milestones.Completed[id]:
			status = "complete"
		case v.Milestones.InProgress[id]:
			status = "in_progress"
		}
		tid := cardText(id, cardShortMax)
		if tid == "" {
			tid = fmt.Sprintf("M%d", i+1)
		}
		// Slack wants unique task ids: an empty-id fallback, truncation or scrubbing can collide.
		for seenIDs[tid] {
			tid += fmt.Sprintf("-%d", i+1)
		}
		seenIDs[tid] = true
		tasks = append(tasks, planTask{ID: tid, Title: cardText(v.Milestones.Titles[id], cardTitleMax), Status: status})
	}

	var blocks []slack.Block
	if v.planFallback {
		blocks = append(blocks, planList(title, tasks))
	} else {
		nonceVal := ""
		if nonce != nil {
			nonceVal = nonce()
		}
		blocks = append(blocks, planBlock{blockID: "plan-" + nonceVal, title: title, tasks: tasks})
	}
	if hidden := total - len(tasks); hidden > 0 {
		blocks = append(blocks, slack.NewContextBlock("card_plan_more", mrkdwnText(fmt.Sprintf("…and %d more", hidden))))
	}
	return blocks
}

// planList is the plan as a rich_text bullet list (the fallback when Slack rejects a plan block).
func planList(title string, tasks []planTask) slack.Block {
	bold := &slack.RichTextSectionTextStyle{Bold: true}
	items := make([]slack.RichTextElement, 0, len(tasks))
	for _, t := range tasks {
		glyph := "⬜"
		switch t.Status {
		case "complete":
			glyph = "✅"
		case "in_progress":
			glyph = "▶️"
		}
		items = append(items, slack.NewRichTextSection(textElem(glyph+" "+t.ID+" · "+t.Title)))
	}
	return slack.NewRichTextBlock("card_plan_list",
		slack.NewRichTextSection(slack.NewRichTextSectionTextElement(title, bold)),
		slack.NewRichTextList(slack.RTEListBullet, 0, items...))
}

// cardFingerprint is sha256 over the fallback and the blocks JSON with every block_id removed
// (recursively), so a per-write plan nonce never changes it and an equal fingerprint means an
// identical card.
func cardFingerprint(fallback string, blocks []slack.Block) string {
	raw, err := json.Marshal(blocks)
	if err != nil {
		return ""
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return ""
	}
	stripBlockIDs(tree)
	stripped, err := json.Marshal(tree) // map keys marshal sorted: deterministic
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(fallback))
	h.Write([]byte{0})
	h.Write(stripped)
	return hex.EncodeToString(h.Sum(nil))
}

func stripBlockIDs(n any) {
	switch t := n.(type) {
	case map[string]any:
		delete(t, "block_id")
		for _, c := range t {
			stripBlockIDs(c)
		}
	case []any:
		for _, c := range t {
			stripBlockIDs(c)
		}
	}
}
