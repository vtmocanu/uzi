package slacksvc

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The daily digest message (PRD #4850 module 5), a pure projection of one digestInput onto Block
// Kit: the same input gives the same blocks, and nothing here reads a store or a clock. Untrusted
// text (run titles, repository paths, schedule labels, notification titles, skip reasons) is
// escaped and scrubbed through summaryText; every link is app-authored, built from the operator's
// base URL, or is a forge URL that passed safeHTTPSURL, and all links are omitted without a base URL.

const (
	// digestSectionCap is the most lines a section lists; the rest is "N more in uzi".
	digestSectionCap = 10
	// digestLineRunes bounds one rendered line, after escaping. A longer line loses its links first,
	// then its text is cut at an entity boundary.
	digestLineRunes = 2500
	// digestChunkRunes keeps one section block's text under Slack's 3000 character limit.
	digestChunkRunes = 2500
	// digestMaxBlocks is Slack's cap on the blocks of a message.
	digestMaxBlocks = 50
	// digestLinkMaxBytes bounds one serialized link URL; a longer one is dropped, not shortened.
	digestLinkMaxBytes = 2000
	// digestReasonRunes bounds a schedule skip reason before it is escaped.
	digestReasonRunes = 40
)

// digestFinished is a run that finished in the data window and its run context (nil when the run has
// none: a chat, or a run whose repository is gone), which supplies the merge request facts.
type digestFinished struct {
	row store.ListSlackDigestFinishedRunsRow
	rc  *store.GetSlackRunContextRow
}

// digestNotice is the line of one owned digest-route notification (already escaped, no link) and the
// run it belongs to (uuid.Nil = none).
type digestNotice struct {
	text string
	run  uuid.UUID
}

// digestInput is everything the render needs. date is the owner's local date of the slot; now is the
// instant the waiting ages are measured to.
type digestInput struct {
	date civilDate
	base string
	now  time.Time

	decisions     []apitypes.RunListItemDTO
	moreDecisions bool

	finished      []digestFinished
	finishedTotal int

	fires   []store.ListSlackDigestScheduleFiresRow
	notices []digestNotice
	// moreNotices counts owned notices that were not read because the Scheduled section had no line
	// left for them: they are part of its "N more in uzi" count, as the lines past the cap are.
	moreNotices int
	// counter is the notifications folded into the digest overflow counter (what is not listed).
	counter int32

	usage apitypes.SelfUsageDTO
}

// waiting is the open decisions, once each, oldest wait first.
func (in digestInput) waiting() []apitypes.RunListItemDTO { return homeDecisions(in.decisions) }

// shownDecisions is the Waiting lines: at most digestSectionCap.
func (in digestInput) shownDecisions() []apitypes.RunListItemDTO {
	w := in.waiting()
	return w[:min(len(w), digestSectionCap)]
}

// waitingCount is the Waiting header's count: the lines shown, with a "+" when more wait than that.
func (in digestInput) waitingCount() string {
	n := fmt.Sprint(len(in.shownDecisions()))
	if in.moreDecisions || len(in.waiting()) > digestSectionCap {
		n += "+"
	}
	return n
}

// finishedTotalCount is how many runs finished in the window: the count query's, which is capped at
// 1000 (exactly 1000 means "1000 or more").
func (in digestInput) finishedTotalCount() int { return max(in.finishedTotal, len(in.finished)) }

func (in digestInput) finishedCapped() bool { return in.finishedTotalCount() >= 1000 }

func (in digestInput) finishedCount() string {
	n := fmt.Sprint(in.finishedTotalCount())
	if in.finishedCapped() {
		n += "+"
	}
	return n
}

// digestLink is a mrkdwn link to base+path, or "" without a usable base. The serialized URL is
// bounded (digestLinkMaxBytes) and must not carry a character that could end the link early; a link
// that fails either test is dropped.
func digestLink(base, path, label string) string {
	if base == "" {
		return ""
	}
	u := webURL(base + path)
	if u == "" {
		return ""
	}
	esc := EscapeMrkdwn(u)
	if len(esc) > digestLinkMaxBytes || strings.ContainsAny(u, "|\"\\") {
		return ""
	}
	return fmt.Sprintf("<%s|%s>", esc, label)
}

func digestRunLink(base string, id uuid.UUID) string {
	return digestLink(base, "/runs/"+id.String(), "Open in uzi")
}

// lineSeg is one part of a digest line. A link part is dropped before any text is cut.
type lineSeg struct {
	s    string
	link bool
}

func textSeg(s string) lineSeg { return lineSeg{s: s} }

func linkSeg(s string) lineSeg { return lineSeg{s: s, link: true} }

// fitLine joins the non-empty parts with " · " and keeps the result within digestLineRunes: while it
// is too long the last link part is dropped, and if the text alone is still too long it is cut at an
// entity boundary.
func fitLine(segs []lineSeg) string {
	keep := make([]lineSeg, 0, len(segs))
	for _, sg := range segs {
		if sg.s != "" {
			keep = append(keep, sg)
		}
	}
	join := func() string {
		parts := make([]string, len(keep))
		for i, sg := range keep {
			parts[i] = sg.s
		}
		return strings.Join(parts, " · ")
	}
	line := join()
	for utf8.RuneCountInString(line) > digestLineRunes {
		last := -1
		for i, sg := range keep {
			if sg.link {
				last = i
			}
		}
		if last < 0 {
			return cutEntities(line, digestLineRunes)
		}
		keep = append(keep[:last], keep[last+1:]...)
		line = join()
	}
	return line
}

// cutEntities cuts s to at most max runes, ending in an ellipsis, without splitting an escaped
// entity (&amp; &lt; &gt;).
func cutEntities(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	r = r[:max-1]
	for _, ent := range []string{"&amp;", "&lt;", "&gt;"} {
		for k := 1; k < len(ent); k++ {
			if len(r) >= k && string(r[len(r)-k:]) == ent[:k] {
				r = r[:len(r)-k]
			}
		}
	}
	return string(r) + "…"
}

// digestAge is how long something has waited, rounded down: "7 min", "9 h", "3 d".
func digestAge(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d min", max(int(d/time.Minute), 0))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d/time.Hour))
	}
	return fmt.Sprintf("%d d", int(d/(24*time.Hour)))
}

// digestRef is "<repo>#<n> <title>" from a run's untrusted fields: bounded, scrubbed and escaped.
func digestRef(repo string, iidv *int64, title string) string {
	ref := summaryText(repo, summaryRepoRunes)
	if iidv != nil {
		ref += fmt.Sprintf("#%d", *iidv)
	}
	if t := summaryText(title, summaryTitleRunes); t != "" {
		ref += " " + t
	}
	return ref
}

// waitingLine is one open decision.
func (in digestInput) waitingLine(d apitypes.RunListItemDTO) string {
	head := "⏸️ Plan ready"
	if d.Status == "awaiting_input" {
		head = "❓ Question"
	}
	title := d.IssueTitle
	if title == "" && d.Title != nil {
		title = *d.Title
	}
	segs := []lineSeg{textSeg(head), textSeg(digestRef(d.RepoPath, d.IssueIID, title))}
	if since := homeSince(d); !since.IsZero() {
		segs = append(segs, textSeg(digestAge(in.now.Sub(since))))
	}
	if id, err := uuid.Parse(d.ID); err == nil {
		segs = append(segs, linkSeg(digestRunLink(in.base, id)))
	}
	return fitLine(segs)
}

// finishedLine is one run that finished in the data window: its outcome, the run, its merge request
// and its page in uzi.
func (in digestInput) finishedLine(f digestFinished) string {
	head := "✅ Completed"
	switch f.row.Status {
	case "failed":
		head = "❌ Failed"
	case "cancelled":
		head = "⏹️ Cancelled"
	}
	var iidv *int64
	if f.row.IssueIid.Valid {
		v := f.row.IssueIid.Int64
		iidv = &v
	}
	segs := []lineSeg{textSeg(head), textSeg(digestRef(f.row.RepoPath.String, iidv, f.row.IssueTitle))}
	if f.rc != nil {
		if u, label := mrLinkOf(mrFactsOfRow(*f.rc)); u != "" && len(EscapeMrkdwn(u)) <= digestLinkMaxBytes {
			if in.base == "" {
				segs = append(segs, textSeg("🔀 "+ScrubSecrets(label))) // no base URL, no links: the label alone
			} else {
				segs = append(segs, linkSeg(mrMrkdwnOf(u, label)))
			}
		}
	}
	segs = append(segs, linkSeg(digestRunLink(in.base, f.row.ID)))
	return fitLine(segs)
}

// fireLabel names a schedule: its catalog slug, else its target, repository and issue number.
func fireLabel(r store.ListSlackDigestScheduleFiresRow) string {
	if r.CatalogSlug.Valid && r.CatalogSlug.String != "" {
		return summaryText(r.CatalogSlug.String, summaryRepoRunes)
	}
	label := summaryText(r.Target, summaryRepoRunes) + " " + summaryText(r.RepoPath, summaryRepoRunes)
	if r.IssueIid.Valid {
		label += fmt.Sprintf("#%d", r.IssueIid.Int64)
	}
	return strings.TrimSpace(label)
}

// fireStatus is what a schedule's latest fire did: started runs, was held by the capacity check,
// skipped every candidate (the first typed reason, a count of the rest), or matched nothing. A skip's
// title is never rendered.
func fireStatus(raw []byte) string {
	var lf apitypes.LastFire
	if err := json.Unmarshal(raw, &lf); err != nil {
		return "fired"
	}
	switch {
	case len(lf.Started) > 0:
		return fmt.Sprintf("started %d", len(lf.Started))
	case lf.Capacity != nil && lf.Capacity.Blocked:
		return "held (capacity)"
	case len(lf.Skips) > 0:
		s := "skipped (" + summaryText(lf.Skips[0].Reason, digestReasonRunes)
		if m := len(lf.Skips) - 1; m > 0 {
			s += fmt.Sprintf(", +%d more", m)
		}
		return s + ")"
	case lf.Matched == 0:
		return "nothing matched"
	}
	return "nothing started"
}

func (in digestInput) fireLine(r store.ListSlackDigestScheduleFiresRow) string {
	return fitLine([]lineSeg{textSeg(fireLabel(r)), textSeg(fireStatus(r.LastFire))})
}

func (in digestInput) noticeLine(nt digestNotice) string {
	segs := []lineSeg{textSeg(nt.text)}
	if nt.run != uuid.Nil {
		segs = append(segs, linkSeg(digestRunLink(in.base, nt.run)))
	}
	return fitLine(segs)
}

// digestUsageLine is the 7-day usage line. Tokens are summed as the web's usage breakdown does. The
// dollar figure appears only for a positive aggregate; the subscription and unreported run counts
// are named whenever either is nonzero, with or without dollars, because they make any dollar sum
// incomplete.
func digestUsageLine(u apitypes.SelfUsageDTO) string {
	w := u.Last7Days
	tokens := max(w.InputTokens+w.CacheCreationTokens+w.CacheReadTokens+w.OutputTokens, 0)
	line := "Last 7 days: " + fmtTokens(tokens) + " tokens"
	if cost := fmt.Sprintf("%.2f", w.CostUSD); w.CostUSD > 0 && !math.IsInf(w.CostUSD, 1) && cost != "0.00" {
		line += " · $" + cost + " est."
	}
	var parts []string
	if n := u.Last7SubscriptionRunCount; n > 0 {
		parts = append(parts, fmt.Sprintf("%d subscription", n))
	}
	if n := u.Last7UnreportedRunCount; n > 0 {
		parts = append(parts, fmt.Sprintf("%d unreported", n))
	}
	if len(parts) > 0 {
		line += " (" + strings.Join(parts, ", ") + " runs)"
	}
	return line
}

// digestSection is a titled list of lines and the line that says how many more are in uzi.
type digestSection struct {
	// id names the section's more line: block id "digest_more_<id>".
	id    string
	title string
	lines []string
	// more is the "N more in uzi" text ("" = none) and moreLink the page it links to.
	more     string
	moreLink string
}

// blocks renders the section: the title and lines in as few section blocks as fit digestChunkRunes
// (a line is never split), then the more line as a context block.
func (sec digestSection) blocks(base string) []slack.Block {
	var out []slack.Block
	var chunk strings.Builder
	runes := 0
	flush := func() {
		if chunk.Len() > 0 {
			out = append(out, threadSectionBlock(chunk.String()))
			chunk.Reset()
			runes = 0
		}
	}
	add := func(line string) {
		l := utf8.RuneCountInString(line) + 1
		if runes > 0 && runes+l > digestChunkRunes {
			flush()
		}
		if chunk.Len() > 0 {
			chunk.WriteByte('\n')
		}
		chunk.WriteString(line)
		runes += l
	}
	add("*" + sec.title + "*")
	for _, l := range sec.lines {
		add(l)
	}
	flush()
	if sec.more != "" {
		text := sec.more
		if l := digestLink(base, sec.moreLink, sec.more); l != "" {
			text = l
		}
		out = append(out, slack.NewContextBlock("digest_more_"+sec.id, threadMrkdwnElem(text)))
	}
	return out
}

func moreInUzi(n int, capped bool) string {
	if capped {
		return fmt.Sprintf("%d+ more in uzi", n)
	}
	return fmt.Sprintf("%d more in uzi", n)
}

// sections are the digest's non-empty sections, in order.
func (in digestInput) sections() []digestSection {
	var out []digestSection

	// Waiting on you.
	waiting := in.waiting()
	shown := in.shownDecisions()
	if len(shown) > 0 {
		more := in.moreDecisions || len(waiting) > digestSectionCap
		sec := digestSection{id: "waiting", title: fmt.Sprintf("Waiting on you (%s)", in.waitingCount())}
		for _, d := range shown {
			sec.lines = append(sec.lines, in.waitingLine(d))
		}
		if more {
			sec.more, sec.moreLink = "more in uzi", "/runs"
		}
		out = append(out, sec)
	}

	// Finished since the last digest.
	total := in.finishedTotalCount()
	if total > 0 {
		capped := in.finishedCapped()
		sec := digestSection{id: "finished", title: fmt.Sprintf("Finished since the last digest (%s)", in.finishedCount())}
		for i, f := range in.finished {
			if i >= digestSectionCap {
				break
			}
			sec.lines = append(sec.lines, in.finishedLine(f))
		}
		if rest := total - len(sec.lines); rest > 0 {
			sec.more, sec.moreLink = moreInUzi(rest, capped), "/runs/history"
		}
		out = append(out, sec)
	}

	// Scheduled: the latest fire of each schedule, then the notices routed to the digest.
	var lines []string
	for _, r := range in.fires {
		lines = append(lines, in.fireLine(r))
	}
	for _, nt := range in.notices {
		lines = append(lines, in.noticeLine(nt))
	}
	if len(lines) > 0 || in.counter > 0 {
		sec := digestSection{id: "scheduled", title: "Scheduled (latest fire each)", lines: lines[:min(len(lines), digestSectionCap)]}
		if more := max(len(lines)-digestSectionCap, 0) + in.moreNotices + int(in.counter); more > 0 {
			sec.more, sec.moreLink = moreInUzi(more, false), "/schedules"
		}
		out = append(out, sec)
	}
	return out
}

// digestBlocks renders the digest message: a header, the non-empty sections, then one context block
// with the 7-day usage line and the Notification settings link. The fallback text names the date and
// the counts of the first two sections and carries no untrusted text.
func digestBlocks(in digestInput) ([]slack.Block, string) {
	title := "Your uzi digest · " + time.Date(in.date.year, in.date.month, in.date.day, 12, 0, 0, 0, time.UTC).Format("Monday 2 Jan")
	blocks := []slack.Block{slack.NewHeaderBlock(slack.NewTextBlockObject(slack.PlainTextType, title, false, false))}
	for _, sec := range in.sections() {
		blocks = append(blocks, sec.blocks(in.base)...)
	}
	elems := []slack.MixedElement{threadMrkdwnElem(digestUsageLine(in.usage))}
	if l := digestLink(in.base, "/settings", "Notification settings"); l != "" {
		elems = append(elems, threadMrkdwnElem(l))
	}
	blocks = append(blocks, slack.NewContextBlock("digest_footer", elems...))
	if len(blocks) > digestMaxBlocks {
		// Unreachable by construction (three sections of at most ten lines, one block per line at
		// worst); kept so a future change can never exceed Slack's limit.
		blocks = append(blocks[:digestMaxBlocks-1], blocks[len(blocks)-1])
	}

	fallback := title
	var counts []string
	if len(in.shownDecisions()) > 0 {
		counts = append(counts, in.waitingCount()+" waiting on you")
	}
	if in.finishedTotalCount() > 0 {
		counts = append(counts, in.finishedCount()+" finished")
	}
	if len(counts) > 0 {
		fallback += ": " + strings.Join(counts, ", ")
	}
	return blocks, fallback
}
