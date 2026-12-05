package slacksvc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// The App Home view (PRD #4848): a pure projection of one HomeData onto Block Kit. Nothing here
// reads a store or a clock; the same data and base give the same blocks. Untrusted strings (titles,
// repo paths, failure reasons) are emitted only as plain_text through cardText; mrkdwn carries only
// app-authored text, date tokens, and links built from the operator's base URL or from
// safeHTTPSURL-checked forge URLs.

// ActionHomeOpen is the action id of every URL button on the Home. Slack opens the link in the
// client and also reports the press as a block action: the transport acknowledges it and no
// handler of the production mux acts on it (home_inert_action_test.go pins both).
const ActionHomeOpen = "slack_home_open"

const (
	// homeSectionCap is the most rows a section shows; the rest is "…and N more".
	homeSectionCap = 10
	// homeFinishedWindow is how long after finishing a run stays in Finished.
	homeFinishedWindow = 24 * time.Hour
	// homeTitleMax and homeReasonMax bound the untrusted strings of a row, in runes.
	homeTitleMax  = 120
	homeReasonMax = 120
	// homeListWindow is the Runs list's own row limit, which the footer discloses.
	homeListWindow = 200
	// homeButtonURLMax is Slack's limit on a button url.
	homeButtonURLMax = 3000
)

// Block ids of the blocks a reader of the view addresses by name. Every other block id is
// positional. The nonce stamp replaces the first block's id at send time, and the fingerprint
// ignores block ids, so none of them affects it; homeUpdatedID is the one block it drops whole.
const (
	homeHeaderID  = "home_header"
	homeStatID    = "home_stat"
	homeUpdatedID = "home_updated"
)

const homeHeaderText = "Your uzi"

// homeView carries what a render needs besides the data: the operator's base URL, trimmed, and the
// verified thread links by run.
type homeView struct {
	base  string
	links map[uuid.UUID]string
}

// homeBlocks renders the populated Home for d: the header, the 7-day stat, the Updated stamp, then
// Waiting on you, Running and Finished in the last 24 h, then the footer. threadLinks maps a run to
// its verified DM-thread permalink (nil: every row links to the web, see home_permalinks.go); a run
// with an entry gets an "Open thread" button, every other row "Open in uzi" to its web page. The first block is
// the header: the poster stamps its nonce there.
//
// At most 75 blocks: 4 up front, 23 per section (title, 10 rows of 2 blocks, one overflow line, a
// divider) and 2 in the footer.
func homeBlocks(d HomeData, base string, threadLinks map[uuid.UUID]string) []slack.Block {
	h := homeView{base: strings.TrimRight(strings.TrimSpace(base), "/"), links: threadLinks}

	blocks := []slack.Block{
		homeHeader(),
		slack.NewContextBlock(homeStatID, cardPlainText(homeStatLine(d.Usage))),
	}
	if !d.ReadAt.IsZero() {
		blocks = append(blocks, slack.NewContextBlock(homeUpdatedID, mrkdwnText("Updated "+dateToken(d.ReadAt))))
	}
	blocks = append(blocks, homeDivider("home_div_top"))

	waiting := homeDecisions(reconcileDecisions(d.Decisions, d.Runs))
	shown := waiting[:min(len(waiting), homeSectionCap)]
	more := d.MoreDecisions || len(waiting) > homeSectionCap || homeHasUndisplayedDecision(d.Runs, shown)
	blocks = append(blocks, h.section("waiting", "Waiting on you", "Nothing is waiting on you.", len(shown),
		func(i int) []slack.Block { return h.waitingRow(i, shown[i]) },
		more, "More decisions waiting in uzi")...)

	running := homeRunning(d.Runs)
	blocks = append(blocks, h.section("running", "Running", "Nothing is running.", min(len(running), homeSectionCap),
		func(i int) []slack.Block { return h.runningRow(i, running[i]) },
		len(running) > homeSectionCap, fmt.Sprintf("…and %d more", len(running)-homeSectionCap))...)

	finished := homeFinished(d.Runs, d.ReadAt)
	blocks = append(blocks, h.section("finished", "Finished in the last 24 h", "Nothing finished in the last 24 hours.", min(len(finished), homeSectionCap),
		func(i int) []slack.Block { return h.finishedRow(i, finished[i]) },
		len(finished) > homeSectionCap, fmt.Sprintf("…and %d more", len(finished)-homeSectionCap))...)

	blocks = append(blocks, slack.NewContextBlock("home_footer",
		cardPlainText(fmt.Sprintf("Running and finished show your newest %d runs.", homeListWindow))))
	if u := webURL(h.path("/runs")); u != "" {
		blocks = append(blocks, slack.NewActionBlock("home_footer_actions", homeOpenButton("Open uzi", u)))
	}
	return blocks
}

// homeLinkPrompt is the whole message of the unlinked view.
const homeLinkPrompt = "Link your uzi account in uzi → Settings → Notifications to see your runs here."

// homeLinkBlocks is the view of a Slack identity with no current confirmed link: a fixed prompt
// and no run data. base is the operator's base URL.
func homeLinkBlocks(base string) []slack.Block {
	h := homeView{base: strings.TrimRight(strings.TrimSpace(base), "/")}
	blocks := []slack.Block{
		homeHeader(),
		slack.NewSectionBlock(cardPlainText(homeLinkPrompt), nil, nil, slack.SectionBlockOptionBlockID("home_link_prompt")),
	}
	if u := webURL(h.path("/settings")); u != "" {
		blocks = append(blocks, slack.NewActionBlock("home_link_actions", homeOpenButton("Open uzi settings", u)))
	}
	return blocks
}

// homeBlankBlocks is the neutral view a Slack id that is currently linked is cleared to: a fixed
// line and no run data. The next open or change publishes the populated view over it.
func homeBlankBlocks(base string) []slack.Block {
	h := homeView{base: strings.TrimRight(strings.TrimSpace(base), "/")}
	blocks := []slack.Block{
		homeHeader(),
		slack.NewSectionBlock(cardPlainText("Your uzi Home is updating."), nil, nil, slack.SectionBlockOptionBlockID("home_blank_note")),
	}
	if u := webURL(h.path("/runs")); u != "" {
		blocks = append(blocks, slack.NewActionBlock("home_blank_actions", homeOpenButton("Open uzi", u)))
	}
	return blocks
}

// homeFingerprint is sha256 over the blocks JSON with every block_id removed (recursively) and the
// Updated stamp's block dropped, so a nonce stamp, the render time and the read time never change
// it: an equal fingerprint means the same visible content. It is "" when the blocks do not marshal.
func homeFingerprint(blocks []slack.Block) string {
	raw, err := json.Marshal(blocks)
	if err != nil {
		return ""
	}
	var tree []any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return ""
	}
	kept := make([]any, 0, len(tree))
	for _, b := range tree {
		if m, ok := b.(map[string]any); ok && m["block_id"] == homeUpdatedID {
			continue
		}
		kept = append(kept, b)
	}
	stripBlockIDs(kept)
	stripped, err := json.Marshal(kept) // map keys marshal sorted: deterministic
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(stripped)
	return hex.EncodeToString(sum[:])
}

// homeStatLine is the 7-day usage line. Tokens are summed as the web's usage breakdown does (fresh
// input + cache creation + cache reads + output). The dollar figure is the window's aggregate
// cost, which can include partial amounts of runs without a metered cost, so it carries the
// incomplete label whenever such runs exist; a zero aggregate has no dollar segment, never a fake $0.
func homeStatLine(u apitypes.SelfUsageDTO) string {
	w := u.Last7Days
	tokens := max(w.InputTokens+w.CacheCreationTokens+w.CacheReadTokens+w.OutputTokens, 0)
	line := "Last 7 days: " + fmtTokens(tokens) + " tokens"
	cost := fmt.Sprintf("%.2f", w.CostUSD)
	if w.CostUSD > 0 && !math.IsInf(w.CostUSD, 1) && cost != "0.00" {
		line += " · $" + cost + " est."
		var parts []string
		if n := u.Last7SubscriptionRunCount; n > 0 {
			parts = append(parts, fmt.Sprintf("%d subscription", n))
		}
		if n := u.Last7UnreportedRunCount; n > 0 {
			parts = append(parts, fmt.Sprintf("%d unreported", n))
		}
		if len(parts) > 0 {
			line += " (incomplete: " + strings.Join(parts, ", ") + " runs)"
		}
	}
	return line
}

func homeHeader() slack.Block {
	return slack.NewHeaderBlock(cardPlainText(homeHeaderText), slack.HeaderBlockOptionBlockID(homeHeaderID))
}

func homeDivider(id string) slack.Block {
	d := slack.NewDividerBlock()
	d.BlockID = id
	return d
}

// homeOpenButton is a URL button; every one of them carries ActionHomeOpen and no value.
func homeOpenButton(label, url string) *slack.ButtonBlockElement {
	return slack.NewButtonBlockElement(ActionHomeOpen, "", cardPlainText(label)).WithURL(url)
}

// path is base + p, or "" without a base.
func (h homeView) path(p string) string {
	if h.base == "" {
		return ""
	}
	return h.base + p
}

// webURL accepts a URL for a button or a link only when it parses as http(s) with a host, fits
// Slack's button limit and carries no whitespace or control rune. The operator's base may be http
// (a local install), so this is not safeHTTPSURL.
func webURL(raw string) string {
	if raw == "" || len(raw) > homeButtonURLMax {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		return ""
	}
	return raw
}

// section renders one section: its title, then n rows (or the empty-state line when there is
// neither a row nor an overflow line), then the overflow line when there is one, then a divider. The overflow line links to the Runs page when the base
// is usable and is plain text otherwise.
func (h homeView) section(id, title, empty string, n int, row func(i int) []slack.Block, overflow bool, overflowText string) []slack.Block {
	blocks := []slack.Block{slack.NewSectionBlock(mrkdwnText("*"+title+"*"), nil, nil, slack.SectionBlockOptionBlockID("home_"+id+"_title"))}
	for i := 0; i < n; i++ {
		blocks = append(blocks, row(i)...)
	}
	if n == 0 && !overflow { // an overflow line with no rows says more are waiting: not "nothing"
		blocks = append(blocks, slack.NewContextBlock("home_"+id+"_empty", cardPlainText(empty)))
	}
	if overflow {
		el := slack.MixedElement(cardPlainText(overflowText))
		if u := webURL(h.path("/runs")); u != "" && !strings.Contains(u, "|") {
			el = mrkdwnText(fmt.Sprintf("<%s|%s>", EscapeMrkdwn(u), overflowText))
		}
		blocks = append(blocks, slack.NewContextBlock("home_"+id+"_more", el))
	}
	return append(blocks, homeDivider("home_div_"+id))
}

// row builds one row: a section with the line and the button, then a context block with the
// elements when there are any.
func (h homeView) row(id string, d apitypes.RunListItemDTO, line string, ctx ...slack.MixedElement) []slack.Block {
	if line == "" {
		line = "Run"
	}
	var accessory *slack.Accessory
	if btn := h.button(d); btn != nil {
		accessory = slack.NewAccessory(btn)
	}
	blocks := []slack.Block{slack.NewSectionBlock(cardPlainText(line), nil, accessory, slack.SectionBlockOptionBlockID("home_row_"+id))}
	if len(ctx) > 0 {
		blocks = append(blocks, slack.NewContextBlock("home_ctx_"+id, ctx...))
	}
	return blocks
}

// button is the row's URL button: the verified thread link when it passes safeHTTPSURL and carries
// nothing the secret scrub would change, else the run's page in uzi, else none (a run id that is
// not a uuid, or no usable base).
func (h homeView) button(d apitypes.RunListItemDTO) *slack.ButtonBlockElement {
	id, err := uuid.Parse(d.ID)
	if err != nil {
		return nil
	}
	if t, ok := h.links[id]; ok {
		if u, safe := safeHTTPSURL(t); safe && ScrubSecrets(u) == u {
			if u = webURL(u); u != "" {
				return homeOpenButton("Open thread", u)
			}
		}
	}
	if u := webURL(runURL(h.base, id)); u != "" {
		return homeOpenButton("Open in uzi", u)
	}
	return nil
}

// homeRef is "repo#iid" (or the repo, or "#iid") from the row's repo path and issue number.
func homeRef(d apitypes.RunListItemDTO) string {
	ref := cardText(d.RepoPath, homeTitleMax)
	if d.IssueIID != nil {
		ref += fmt.Sprintf("#%d", *d.IssueIID)
	}
	return ref
}

// homeTitleOf is the run's title: the issue title, or a chat's own title.
func homeTitleOf(d apitypes.RunListItemDTO) string {
	t := d.IssueTitle
	if t == "" && d.Title != nil {
		t = *d.Title
	}
	return cardText(t, homeTitleMax)
}

// homeLine is "head · repo#iid · title".
func homeLine(head string, d apitypes.RunListItemDTO) string {
	return strings.Join(nonEmpty(head, homeRef(d), homeTitleOf(d)), " · ")
}

// homeSince is when the run entered its status: status_since, else updated_at (the DTO's own
// fallback), else zero.
func homeSince(d apitypes.RunListItemDTO) time.Time {
	if d.StatusSince != nil {
		return *d.StatusSince
	}
	return d.UpdatedAt
}

// waitingRow is a decision: a plan gate or a question, with how long it has waited.
func (h homeView) waitingRow(i int, d apitypes.RunListItemDTO) []slack.Block {
	id := fmt.Sprintf("waiting_%d", i)
	since := homeSince(d)
	var head, ctx string
	if d.Status == "awaiting_input" {
		head, ctx = "❓ Question", "Asked "
	} else {
		head, ctx = "⏸️ Plan ready", "waiting since "
		if d.GateRevision > 0 {
			head += fmt.Sprintf(" · revision %d", d.GateRevision)
		}
	}
	if since.IsZero() {
		return h.row(id, d, homeLine(head, d))
	}
	return h.row(id, d, homeLine(head, d), mrkdwnText(ctx+dateToken(since)))
}

// runningRow is a live run: the status line, then the progress bar and milestone, or why it waits.
func (h homeView) runningRow(i int, d apitypes.RunListItemDTO) []slack.Block {
	id := fmt.Sprintf("running_%d", i)
	emoji, label, _ := liveGlyphOf(liveFactsOfDTO(d.RunDTO))
	head := strings.TrimSpace(emoji + " " + cardText(label, cardShortMax))
	if text := homeProgressLine(d.RunDTO); text != "" {
		return h.row(id, d, homeLine(head, d), mrkdwnText(text))
	}
	if line := ScrubSecrets(heldLineOf(parkFactsOfDTO(d.RunDTO))); line != "" {
		return h.row(id, d, homeLine(head, d), mrkdwnText(line))
	}
	return h.row(id, d, homeLine(head, d))
}

// finishedRow is a run that ended in the window: the outcome, then the PR link, the failure
// reason (plain text) and when it finished.
func (h homeView) finishedRow(i int, d apitypes.RunListItemDTO) []slack.Block {
	id := fmt.Sprintf("finished_%d", i)
	emoji, label := statusGlyphOf(glyphFactsOfDTO(d.RunDTO))
	head := strings.TrimSpace(emoji + " " + cardText(label, cardShortMax))

	var ctx []slack.MixedElement
	if u, l := mrLinkOf(mrFactsOfDTO(d.RunDTO)); u != "" {
		ctx = append(ctx, mrkdwnText(mrMrkdwnOf(u, l)))
	}
	if d.Status == "failed" && d.FailureReason != nil {
		if r := cardText(*d.FailureReason, homeReasonMax); r != "" {
			ctx = append(ctx, cardPlainText(r))
		}
	}
	if d.FinishedAt != nil {
		ctx = append(ctx, mrkdwnText("finished "+dateToken(*d.FinishedAt)))
	}
	return h.row(id, d, homeLine(head, d), ctx...)
}

// homeProgressLine is the bar, percent and milestone of a run that is working with a percent
// estimate, the milestone alone of a stalled one, and "" otherwise. The bar is the card's.
func homeProgressLine(d apitypes.RunDTO) string {
	if (d.Status != "claimed" && d.Status != "running") || d.Progress == nil {
		return ""
	}
	seg := homeMilestoneSegment(d)
	switch {
	case d.Progress.State == "percent" && d.Progress.Pct != nil:
		pct := min(max(*d.Progress.Pct, 0), 100)
		text := fmt.Sprintf("`%s` %d%%", bar(pct), pct)
		if seg != "" {
			text += " · " + seg
		}
		return text
	case d.Progress.State == "stalled":
		return seg
	}
	return ""
}

// homeMilestoneSegment is "Milestone k of n", counted as the card counts it: over the frozen list
// when the DTO has one, else from the progress estimate.
func homeMilestoneSegment(d apitypes.RunDTO) string {
	done, total := 0, 0
	if len(d.Milestones) > 0 {
		completed := idSet(d.MilestonesCompleted)
		for _, m := range d.Milestones {
			if completed[m.ID] {
				done++
			}
		}
		total = len(d.Milestones)
	} else if d.Progress != nil {
		done, total = d.Progress.MilestoneDone, d.Progress.MilestoneTotal
	}
	return milestoneSegment(cardView{MsDone: done, MsTotal: total})
}

// isOpenDecision reports a run waiting on its owner: a question, or a plan gate that is not being
// revised (a revise re-plan waits on the lead, not on the owner).
func isOpenDecision(d apitypes.RunListItemDTO) bool {
	switch d.Status {
	case "awaiting_input":
		return true
	case "awaiting_approval":
		return !d.IsRevising
	}
	return false
}

// homeDecisions is the decisions of items, once each, oldest wait first. A row that is not an
// open decision (its status moved since the read) is dropped.
func homeDecisions(items []apitypes.RunListItemDTO) []apitypes.RunListItemDTO {
	out := dedupeRuns(items, isOpenDecision)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := homeSince(out[i]), homeSince(out[j])
		if !a.Equal(b) {
			return a.Before(b)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// reconcileDecisions is decisions with every row whose run is also in runs replaced by that run's
// Runs row. The Runs read comes after the decision read (cmd/server/slack_home_source.go), so it is
// the newer view of the run: a run approved between the two reads is then dropped from Waiting by
// homeDecisions (its Runs row is no open decision) and shown where its Runs row belongs (Running,
// or Finished when it ended), while a run still
// at the gate stays under Waiting. A decision absent from runs is kept as read: the run list is
// capped at the newest homeListWindow runs and an older open decision must still show.
func reconcileDecisions(decisions, runs []apitypes.RunListItemDTO) []apitypes.RunListItemDTO {
	if len(decisions) == 0 || len(runs) == 0 {
		return decisions
	}
	newer := make(map[string]apitypes.RunListItemDTO, len(runs))
	for _, r := range runs {
		if _, ok := newer[r.ID]; !ok {
			newer[r.ID] = r
		}
	}
	out := make([]apitypes.RunListItemDTO, len(decisions))
	for i, d := range decisions {
		if r, ok := newer[d.ID]; ok {
			d = r
		}
		out[i] = d
	}
	return out
}

// homeHasUndisplayedDecision reports an open decision in runs that the Waiting section does not
// show, so the overflow line can say more are waiting.
func homeHasUndisplayedDecision(runs, shown []apitypes.RunListItemDTO) bool {
	on := make(map[string]bool, len(shown))
	for _, d := range shown {
		on[d.ID] = true
	}
	for _, r := range runs {
		if isOpenDecision(r) && !on[r.ID] {
			return true
		}
	}
	return false
}

// homeRunning is every non-terminal run that is not an open decision, newest first.
func homeRunning(runs []apitypes.RunListItemDTO) []apitypes.RunListItemDTO {
	out := dedupeRuns(runs, func(r apitypes.RunListItemDTO) bool {
		return !apitypes.IsTerminalRunStatus(r.Status) && !isOpenDecision(r)
	})
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// homeFinished is every terminal run that finished within 24 h of readAt (the boundary
// included), newest finish first.
func homeFinished(runs []apitypes.RunListItemDTO, readAt time.Time) []apitypes.RunListItemDTO {
	cutoff := readAt.Add(-homeFinishedWindow)
	out := dedupeRuns(runs, func(r apitypes.RunListItemDTO) bool {
		return apitypes.IsTerminalRunStatus(r.Status) && r.FinishedAt != nil && !r.FinishedAt.Before(cutoff)
	})
	sort.SliceStable(out, func(i, j int) bool {
		a, b := *out[i].FinishedAt, *out[j].FinishedAt
		if !a.Equal(b) {
			return a.After(b)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// dedupeRuns is the first row of each id that keep accepts, in input order.
func dedupeRuns(items []apitypes.RunListItemDTO, keep func(apitypes.RunListItemDTO) bool) []apitypes.RunListItemDTO {
	seen := make(map[string]bool, len(items))
	var out []apitypes.RunListItemDTO
	for _, r := range items {
		if seen[r.ID] || !keep(r) {
			continue
		}
		seen[r.ID] = true
		out = append(out, r)
	}
	return out
}

// strPtrVal is a nullable string's value, "" when nil.
func strPtrVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// glyphFactsOfDTO reads the status glyph's facts off the API's run DTO.
func glyphFactsOfDTO(d apitypes.RunDTO) glyphFacts {
	return glyphFacts{
		Status:            d.Status,
		StopKind:          strPtrVal(d.StopKind),
		HoldReason:        strPtrVal(d.HoldReason),
		RecoveryWaitCause: strPtrVal(d.RecoveryWaitCause),
		RateLimitType:     strPtrVal(d.RateLimitType),
		LandingState:      d.LandingState,
	}
}

// publicationParkOfDTO is the publication park the DTO describes, or nil: the DTO carries what
// publicationParkOf reads from the run and its publication intent.
func publicationParkOfDTO(d apitypes.RunDTO) *publicationPark {
	if d.Status != "recovery_wait" || strPtrVal(d.RecoveryWaitCause) != forgeUnreachableCause ||
		strPtrVal(d.RecoveryWaitPhase) != publicationPhaseWire {
		return nil
	}
	pp := &publicationPark{hold: d.RecoveryRetryNotBefore == nil}
	if r := strPtrVal(d.PublicationHoldReason); r != "" {
		pp.hold = true
		pp.reason = r
	}
	return pp
}

// parkFactsOfDTO reads the held-line facts off the API's run DTO. The DTO has no question count
// (parkFacts.QuestionItems stays 0).
func parkFactsOfDTO(d apitypes.RunDTO) parkFacts {
	id, _ := uuid.Parse(d.ID) // a malformed id only affects the resume command of a gateway park
	return parkFacts{
		glyphFacts:             glyphFactsOfDTO(d),
		ID:                     id,
		StatusSince:            d.StatusSince,
		GateRevision:           d.GateRevision,
		Revising:               d.IsRevising,
		RetryNotBefore:         d.RetryNotBefore,
		LimitWaitCount:         d.LimitWaitCount,
		RecoveryRetryNotBefore: d.RecoveryRetryNotBefore,
		Harness:                d.Harness,
		Park:                   publicationParkOfDTO(d),
	}
}

// liveFactsOfDTO reads the live status line's facts off the API's run DTO.
func liveFactsOfDTO(d apitypes.RunDTO) liveFacts {
	f := liveFacts{
		glyphFacts:      glyphFactsOfDTO(d),
		Revising:        d.IsRevising,
		Health:          d.Health,
		PublicationHold: false,
	}
	if d.Progress != nil {
		f.ProgressState = d.Progress.State
	}
	if pp := publicationParkOfDTO(d); pp != nil {
		f.PublicationHold = pp.hold
	}
	return f
}

// mrFactsOfDTO reads the merge request link's facts off the API's run DTO. The DTO has no repo web
// url, so a run without a persisted mr_web_url has no link (the web shows none either).
func mrFactsOfDTO(d apitypes.RunDTO) mrFacts {
	f := mrFacts{WebURL: strPtrVal(d.MrWebURL), ForgeType: d.ForgeType}
	if d.MrIID != nil {
		f.IID, f.HasIID = *d.MrIID, true
	}
	return f
}
