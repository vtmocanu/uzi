package slacksvc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The daily digest message (PRD #4850 module 5): goldens for the mock-derived example and for each
// shape that stresses the render, and structural checks for the bounds. The goldens are
// testdata/digest_<name>.json, rewritten under -update (the flag the card goldens use); each holds
// the fallback text and one block per line.

// digestGoldenSlot is the owner's local date of every fixture: Tuesday 2026-12-01.
var digestGoldenDate = civilDate{2026, time.December, 1}

// digestGolden compares the rendered message with testdata/digest_<name>.json.
func digestGolden(t *testing.T, name string, blocks []slack.Block, fallback string) {
	t.Helper()
	var buf bytes.Buffer
	fb, err := json.Marshal(fallback)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&buf, "{\n  \"fallback\": %s,\n  \"blocks\": [\n", fb)
	for i, b := range blocks {
		var one bytes.Buffer
		enc := json.NewEncoder(&one)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(b); err != nil {
			t.Fatal(err)
		}
		buf.WriteString("    ")
		buf.Write(bytes.TrimRight(one.Bytes(), "\n"))
		if i < len(blocks)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString("  ]\n}\n")
	path := filepath.Join("testdata", "digest_"+name+".json")
	if *updateCardGoldens {
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := fs.ReadFile(os.DirFS("testdata"), "digest_"+name+".json")
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("golden %s differs (run with -update to rewrite)\n--- got\n%s\n--- want\n%s", path, buf.Bytes(), want)
	}
}

func ffRow(n int, status, title string) digestFinished {
	r := store.ListSlackDigestFinishedRunsRow{
		ID: homeUUID(n), Status: status, IssueTitle: title, IssueIid: text8(int64(4700 + n)), RepoPath: txt("acme/api"),
	}
	rc := &store.GetSlackRunContextRow{ID: homeUUID(n), ForgeType: "github", WebUrl: "https://github.com/acme/api"}
	return digestFinished{row: r, rc: rc}
}

func withPR(f digestFinished, n int) digestFinished {
	f.rc.MrIid, f.rc.MrWebUrl = text8(int64(n)), txt(fmt.Sprintf("https://github.com/acme/api/pull/%d", n))
	return f
}

func fireOf(slug, target string, iidv *int64, lf apitypes.LastFire) store.ListSlackDigestScheduleFiresRow {
	raw, err := json.Marshal(lf)
	if err != nil {
		panic(err)
	}
	r := store.ListSlackDigestScheduleFiresRow{ID: uuid.New(), Target: target, RepoPath: "acme/api", LastFire: raw}
	if slug != "" {
		r.CatalogSlug = txt(slug)
	}
	if iidv != nil {
		r.IssueIid = text8(*iidv)
	}
	return r
}

// digestExample is the mock's digest, with this PRD's data: two waiting decisions, a completed, a
// failed and a cancelled run, one schedule fire of each kind, a digest notice and the full usage line.
func digestExample() digestInput {
	now := time.Date(2026, 12, 1, 6, 30, 5, 0, time.UTC)
	plan := homeGate(1, 2)
	plan.IssueIID, plan.IssueTitle, plan.StatusSince = i64p(4830), "Rate-limit the public jobs API", tp(now.Add(-9*time.Hour))
	ask := homeAsk(2)
	ask.IssueIID, ask.IssueTitle, ask.StatusSince = i64p(4812), "Retry forge webhooks on 502", tp(now.Add(-11*time.Hour))
	fires := []store.ListSlackDigestScheduleFiresRow{
		fireOf("bug-triage", "sweep", nil, apitypes.LastFire{Matched: 2, Started: []apitypes.LastFireStarted{{RunID: homeID(3)}, {RunID: homeID(4)}}}),
		fireOf("planned-sweep", "sweep", nil, apitypes.LastFire{Matched: 1, Capacity: &apitypes.CapacityCheck{Blocked: true, InFlight: 4, Limit: 4}}),
		fireOf("", "sweep", i64p(4801), apitypes.LastFire{Matched: 3, Skips: []apitypes.LastFireSkip{{Reason: "not_eligible", Title: "never shown"}, {Reason: "open_mr"}, {Reason: "open_mr"}}}),
		fireOf("self-improve", "self_improve", nil, apitypes.LastFire{Matched: 0}),
	}
	return digestInput{
		date: digestGoldenDate, base: homeBase, now: now,
		decisions: []apitypes.RunListItemDTO{plan, ask},
		finished: []digestFinished{
			withPR(ffRow(5, "completed", "Flaky: retry test timing"), 4731),
			ffRow(6, "failed", "Bump chart defaults"),
			withPR(ffRow(7, "cancelled", "Drop the legacy exporter"), 4736),
		},
		finishedTotal: 3,
		fires:         fires,
		notices:       []digestNotice{{text: "CI autofix halted · acme/api#4812 Retry forge webhooks on 502", run: homeUUID(2)}},
		usage: apitypes.SelfUsageDTO{
			Last7Days:                 apitypes.UsageDTO{InputTokens: 15_000_000, CacheReadTokens: 6_000_000, CacheCreationTokens: 600_000, OutputTokens: 800_000, CostUSD: 212.9},
			Last7SubscriptionRunCount: 4, Last7UnreportedRunCount: 1,
		},
	}
}

func TestDigestGoldenExample(t *testing.T) {
	blocks, fallback := digestBlocks(digestExample())
	digestGolden(t, "example", blocks, fallback)
}

func TestDigestGoldenNoBaseURLHasNoLinks(t *testing.T) {
	in := digestExample()
	in.base = ""
	blocks, fallback := digestBlocks(in)
	digestGolden(t, "nobase", blocks, fallback)
	raw, _ := json.Marshal(blocks)
	if strings.Contains(string(raw), "<http") || strings.Contains(string(raw), "<\\u003chttp") {
		t.Fatalf("a link without a base URL: %s", raw)
	}
	if !strings.Contains(string(raw), "PR #4731") {
		t.Fatalf("the merge request is still named without a link: %s", raw)
	}
}

// More than ten of everything: each section lists ten and counts the rest; the waiting header reads
// "10+" and its more line carries no number.
func TestDigestGoldenOverflow(t *testing.T) {
	in := digestExample()
	in.decisions = nil
	for i := 0; i < 11; i++ {
		d := homeGate(20+i, 1)
		d.StatusSince = tp(in.now.Add(-time.Duration(30+i) * time.Hour))
		in.decisions = append(in.decisions, d)
	}
	in.moreDecisions = true
	in.finished = nil
	for i := 0; i < 10; i++ {
		in.finished = append(in.finished, ffRow(40+i, "completed", fmt.Sprintf("Finished %d", i)))
	}
	in.finishedTotal = 1000
	in.fires = nil
	for i := 0; i < 8; i++ {
		in.fires = append(in.fires, fireOf(fmt.Sprintf("job-%d", i), "sweep", nil, apitypes.LastFire{Matched: 0}))
	}
	in.notices = nil
	for i := 0; i < 5; i++ {
		in.notices = append(in.notices, digestNotice{text: fmt.Sprintf("Schedule error %d", i)})
	}
	in.counter = 7
	blocks, fallback := digestBlocks(in)
	digestGolden(t, "overflow", blocks, fallback)
	raw, _ := json.Marshal(blocks)
	for _, want := range []string{"Waiting on you (10+)", "more in uzi", "Finished since the last digest (1000+)", "990+ more in uzi", "10 more in uzi"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("the overflow digest lacks %q: %s", want, raw)
		}
	}
	if strings.Contains(string(raw), "(10+) ") || strings.Contains(string(raw), "10+ more") {
		t.Fatalf("the waiting more line must carry no number: %s", raw)
	}
}

func TestDigestWaitingMoreSemantics(t *testing.T) {
	gates := func(n int) []apitypes.RunListItemDTO {
		var out []apitypes.RunListItemDTO
		for i := 0; i < n; i++ {
			out = append(out, homeGate(60+i, 1))
		}
		return out
	}
	text := func(in digestInput) string {
		raw, _ := json.Marshal(func() []slack.Block { b, _ := digestBlocks(in); return b }())
		return string(raw)
	}
	base := digestInput{date: digestGoldenDate, base: homeBase, now: homeRead}
	for _, tc := range []struct {
		name     string
		n        int
		more     bool
		wantHead string
		wantMore bool
	}{
		{"ten and no more", 10, false, "Waiting on you (10)", false},
		{"eleven rows means more", 11, false, "Waiting on you (10+)", true},
		{"the source says more", 10, true, "Waiting on you (10+)", true},
		{"few and no more", 2, false, "Waiting on you (2)", false},
	} {
		in := base
		in.decisions, in.moreDecisions = gates(tc.n), tc.more
		got := text(in)
		if !strings.Contains(got, tc.wantHead) || strings.Contains(got, "more in uzi") != tc.wantMore {
			t.Fatalf("%s: header/more wrong: %s", tc.name, got)
		}
	}
}

func TestDigestGoldenHostile(t *testing.T) {
	// Token-shaped strings, built from pieces so no complete literal sits in the source.
	digits, body := "123456789012-", "abcdefghijklmnopqrstuvwx"
	hostileSlack := "xox" + "b-" + digits + body
	hostileHost := "gh" + "p_" + strings.Repeat("aB3", 6)
	in := digestExample()
	plan := homeGate(1, 2)
	plan.RepoPath = "acme/<!channel>"
	plan.IssueTitle = "<!here> <@U0123ABC> <https://evil.example|Open in uzi> " + hostileHost + "\nsecond line"
	plan.StatusSince = tp(in.now.Add(-2 * time.Hour))
	in.decisions = []apitypes.RunListItemDTO{plan}
	f := ffRow(5, "failed", "<!channel> "+hostileSlack)
	f.row.RepoPath = txt("evil/<!here>")
	in.finished, in.finishedTotal = []digestFinished{f}, 1
	fire := fireOf("<!channel>"+hostileSlack, "sweep", nil, apitypes.LastFire{Skips: []apitypes.LastFireSkip{{Reason: "<!here>" + hostileHost, Title: "TITLE-MUST-NOT-APPEAR"}}})
	fire2 := fireOf("", "<@U0123ABC>", nil, apitypes.LastFire{Matched: 0})
	fire2.RepoPath = "<!channel>/repo"
	in.fires = []store.ListSlackDigestScheduleFiresRow{fire, fire2}
	in.notices = nil
	blocks, fallback := digestBlocks(in)
	digestGolden(t, "hostile", blocks, fallback)
	raw, _ := json.Marshal(blocks)
	all := string(raw) + fallback
	for _, bad := range []string{"<!channel>", "<!here>", "<@U0123ABC>", "<https://evil.example", hostileSlack, hostileHost, "ghp_", "TITLE-MUST-NOT-APPEAR", "\\u003c!channel"} {
		if strings.Contains(all, bad) {
			t.Fatalf("hostile text %q survived: %s", bad, all)
		}
	}
	if strings.Contains(fallback, "evil") || strings.Contains(fallback, "acme") {
		t.Fatalf("the fallback carries untrusted text: %q", fallback)
	}
}

// digestUsageText is the footer's usage line of a message.
func digestUsageText(t *testing.T, u apitypes.SelfUsageDTO) string {
	t.Helper()
	blocks, _ := digestBlocks(digestInput{date: digestGoldenDate, now: homeRead, usage: u})
	got := contextText(blocks)
	return strings.TrimSpace(got)
}

func TestDigestUsageLine(t *testing.T) {
	win := func(tokens int64, cost float64) apitypes.UsageDTO {
		return apitypes.UsageDTO{InputTokens: tokens, CostUSD: cost}
	}
	for _, tc := range []struct {
		name string
		u    apitypes.SelfUsageDTO
		want string
	}{
		{"tokens only", apitypes.SelfUsageDTO{Last7Days: win(22_400_000, 0)}, "Last 7 days: 22.4M tokens"},
		{"tokens and dollars", apitypes.SelfUsageDTO{Last7Days: win(1_240_000, 212.9)}, "Last 7 days: 1.24M tokens · $212.90 est."},
		{"a zero aggregate has no dollar segment", apitypes.SelfUsageDTO{Last7Days: win(950, 0.004)}, "Last 7 days: 950 tokens"},
		{"counts are named even without dollars", apitypes.SelfUsageDTO{Last7Days: win(84_000, 0), Last7SubscriptionRunCount: 3, Last7UnreportedRunCount: 1}, "Last 7 days: 84k tokens (3 subscription, 1 unreported runs)"},
		{"one count", apitypes.SelfUsageDTO{Last7Days: win(84_000, 0), Last7UnreportedRunCount: 2}, "Last 7 days: 84k tokens (2 unreported runs)"},
		{"dollars and counts", apitypes.SelfUsageDTO{Last7Days: win(84_000, 1.5), Last7SubscriptionRunCount: 1}, "Last 7 days: 84k tokens · $1.50 est. (1 subscription runs)"},
	} {
		if got := digestUsageText(t, tc.u); !strings.HasPrefix(got, tc.want) {
			t.Fatalf("%s: usage line = %q, want it to start with %q", tc.name, got, tc.want)
		}
	}
	// A negative or zero sum never prints a negative count.
	if got := digestUsageText(t, apitypes.SelfUsageDTO{Last7Days: apitypes.UsageDTO{InputTokens: -5}}); !strings.HasPrefix(got, "Last 7 days: 0 tokens") {
		t.Fatalf("usage line = %q", got)
	}
}

func TestDigestAgeText(t *testing.T) {
	now := homeRead
	in := digestInput{date: digestGoldenDate, base: homeBase, now: now}
	for _, tc := range []struct {
		wait time.Duration
		want string
	}{
		{30 * time.Second, "0 min"},
		{7 * time.Minute, "7 min"},
		{9*time.Hour + 59*time.Minute, "9 h"},
		{47 * time.Hour, "47 h"},
		{72 * time.Hour, "3 d"},
	} {
		d := homeGate(1, 1)
		d.StatusSince = tp(now.Add(-tc.wait))
		in.decisions = []apitypes.RunListItemDTO{d}
		blocks, _ := digestBlocks(in)
		_, section := blockSummary(blocks)
		if !strings.Contains(section, " · "+tc.want+" · <https://") {
			t.Fatalf("a wait of %s must read %q: %s", tc.wait, tc.want, section)
		}
	}
}

// --- bounds

// expandingURL is a forge URL that passes safeHTTPSURL (raw <= 2000 bytes) and whose serialized form is
// longer than 2000 bytes: each é is two bytes raw and six once percent-encoded.
func expandingURL(t *testing.T) string {
	t.Helper()
	raw := "https://github.com/acme/api/pull/" + strings.Repeat("é", 940)
	out, ok := safeHTTPSURL(raw)
	if !ok || len(raw) > 2000 || len(out) <= digestLinkMaxBytes {
		t.Fatalf("fixture is not an expanding URL: raw %d bytes, safe %v, serialized %d bytes", len(raw), ok, len(out))
	}
	if _, err := url.Parse(out); err != nil {
		t.Fatal(err)
	}
	return raw
}

func sectionTexts(blocks []slack.Block) []string {
	var out []string
	for _, b := range blocks {
		if s, ok := b.(*slack.SectionBlock); ok && s.Text != nil {
			out = append(out, s.Text.Text)
		}
	}
	return out
}

func TestDigestBoundsAnExpandingURLAndLongLines(t *testing.T) {
	t.Run("a serialized link over 2000 bytes is dropped", func(t *testing.T) {
		in := digestExample()
		f := ffRow(5, "completed", "Flaky")
		f.rc.MrIid, f.rc.MrWebUrl = text8(9), txt(expandingURL(t))
		in.finished, in.finishedTotal = []digestFinished{f}, 1
		_, section := blockSummary(func() []slack.Block { b, _ := digestBlocks(in); return b }())
		var line string
		for _, l := range strings.Split(section, "\n") {
			if strings.Contains(l, "✅ Completed") {
				line = l
			}
		}
		if line == "" || strings.Contains(line, "github.com") || strings.Contains(line, "PR #9") {
			t.Fatalf("the oversized PR link must be dropped whole: %q", line)
		}
		if !strings.Contains(line, "|Open in uzi>") {
			t.Fatalf("the run link stays: %q", line)
		}
	})
	t.Run("two links that fit alone but not together: the run link goes first", func(t *testing.T) {
		in := digestExample()
		in.base = "https://uzi.example/" + strings.Repeat("a", 1900)
		f := ffRow(5, "completed", "Flaky")
		f.rc.MrIid = text8(9)
		f.rc.MrWebUrl = txt("https://github.com/acme/api/pull/9?q=" + strings.Repeat("b", 1900))
		in.finished, in.finishedTotal = []digestFinished{f}, 1
		blocks, _ := digestBlocks(in)
		for _, l := range strings.Split(strings.Join(sectionTexts(blocks), "\n"), "\n") {
			if n := utf8.RuneCountInString(l); n > digestLineRunes {
				t.Fatalf("a line is %d runes: %.80q", n, l)
			}
			if strings.Contains(l, "✅ Completed") {
				// The run link goes whole: no part of its URL, no cut mark, and the one link left is intact.
				if !strings.HasSuffix(l, "|PR #9>") || strings.Contains(l, "uzi.example") || strings.Contains(l, "…") || strings.Count(l, "<") != 1 || strings.Count(l, ">") != 1 {
					t.Fatalf("the PR link must stay intact and the run link go: ...%q", l[max(len(l)-40, 0):])
				}
			}
		}
	})
	t.Run("a long escaped line is cut at an entity boundary", func(t *testing.T) {
		in := digestInput{date: digestGoldenDate, base: homeBase, now: homeRead}
		in.notices = []digestNotice{{text: strings.Repeat("a&amp;", 1200), run: homeUUID(1)}} // 7200 runes
		blocks, _ := digestBlocks(in)
		var found bool
		for _, l := range strings.Split(strings.Join(sectionTexts(blocks), "\n"), "\n") {
			if !strings.HasPrefix(l, "a&amp;") {
				continue
			}
			found = true
			if n := utf8.RuneCountInString(l); n > digestLineRunes {
				t.Fatalf("line is %d runes", n)
			}
			if !strings.HasSuffix(l, "…") || strings.HasSuffix(strings.TrimSuffix(l, "…"), "&") || strings.HasSuffix(strings.TrimSuffix(l, "…"), "&a") ||
				strings.HasSuffix(strings.TrimSuffix(l, "…"), "&am") || strings.HasSuffix(strings.TrimSuffix(l, "…"), "&amp") {
				t.Fatalf("the line is cut inside an entity: ...%q", l[len(l)-12:])
			}
			if strings.Contains(l, "<https://") {
				t.Fatalf("an over-long line keeps no link: %.60q", l)
			}
		}
		if !found {
			t.Fatal("the long notice is missing")
		}
	})
	t.Run("a full message stays within Slack's limits", func(t *testing.T) {
		in := digestExample()
		in.decisions, in.finished, in.fires, in.notices = nil, nil, nil, nil
		for i := 0; i < 12; i++ {
			in.decisions = append(in.decisions, waitingGate(in.now, 5+i))
			in.decisions[i].ID = homeID(100 + i)
		}
		in.moreDecisions = true
		for i := 0; i < 10; i++ {
			in.finished = append(in.finished, withPR(ffRow(200+i, "completed", strings.Repeat("&é<", 100)), 4000+i))
		}
		// The first run's merge request URL expands past 2000 bytes once serialized: its link is dropped.
		in.finished[0].rc.MrWebUrl = txt(expandingURL(t))
		in.finishedTotal = 25
		for i := 0; i < 12; i++ {
			in.notices = append(in.notices, digestNotice{text: strings.Repeat("&lt;x", 700), run: homeUUID(300 + i)})
		}
		in.counter = 99
		blocks, fallback := digestBlocks(in)
		digestGolden(t, "maxlen", blocks, fallback)
		if len(blocks) > digestMaxBlocks {
			t.Fatalf("blocks = %d, want at most %d", len(blocks), digestMaxBlocks)
		}
		var first string
		for _, l := range strings.Split(strings.Join(sectionTexts(blocks), "\n"), "\n") {
			if strings.HasPrefix(l, "✅ Completed") {
				first = l
				break
			}
		}
		if first == "" || strings.Contains(first, "github.com") || !strings.Contains(first, "|Open in uzi>") {
			t.Fatalf("the expanding merge request link must be dropped and the run link kept: %.200q", first)
		}
		for _, s := range sectionTexts(blocks) {
			if n := utf8.RuneCountInString(s); n > 3000 {
				t.Fatalf("a section block has %d runes", n)
			}
			for _, l := range strings.Split(s, "\n") {
				if n := utf8.RuneCountInString(l); n > digestLineRunes {
					t.Fatalf("a line has %d runes", n)
				}
			}
		}
		if strings.ContainsAny(fallback, "&<") || strings.Contains(fallback, "é") {
			t.Fatalf("fallback = %q", fallback)
		}
	})
}

func TestDigestHeaderNamesTheOwnersLocalWeekday(t *testing.T) {
	blocks, _ := digestBlocks(digestInput{date: civilDate{2026, time.December, 1}, now: homeRead})
	h, ok := blocks[0].(*slack.HeaderBlock)
	if !ok || h.Text.Text != "Your uzi digest · Tuesday 1 Dec" || h.Text.Type != slack.PlainTextType {
		t.Fatalf("header = %+v", blocks[0])
	}
}
