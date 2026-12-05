package slacksvc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// homeRead is the instant the fixture data was read; every window is measured against it.
var homeRead = time.Date(2026, 11, 29, 14, 32, 10, 0, time.UTC)

const homeBase = "https://uzi.example.com"

func homeID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func homeUUID(n int) uuid.UUID { return uuid.MustParse(homeID(n)) }

func i64p(v int64) *int64 { return &v }

func tp(t time.Time) *time.Time { return &t }

type homeEdit func(*apitypes.RunListItemDTO)

// homeItem is run n in the given status: acme/api#(4800+n), n minutes old, in its status since
// then.
func homeItem(n int, status string, edits ...homeEdit) apitypes.RunListItemDTO {
	at := homeRead.Add(-time.Duration(n) * time.Minute)
	d := apitypes.RunListItemDTO{
		RunDTO: apitypes.RunDTO{
			ID: homeID(n), Kind: "issue", IssueIID: i64p(int64(4800 + n)), IssueTitle: fmt.Sprintf("Task %d title", n),
			Harness: "claude", ForgeType: "github", Health: "ok", Status: status,
			CreatedAt: at, UpdatedAt: at, StatusSince: tp(at),
		},
		RepoPath: "acme/api",
	}
	for _, e := range edits {
		e(&d)
	}
	return d
}

func homeGate(n, rev int) apitypes.RunListItemDTO {
	return homeItem(n, "awaiting_approval", func(d *apitypes.RunListItemDTO) {
		d.GateRevision = int64(rev)
		d.Progress = &apitypes.RunProgress{State: "waiting"}
	})
}

func homeAsk(n int) apitypes.RunListItemDTO {
	return homeItem(n, "awaiting_input", func(d *apitypes.RunListItemDTO) {
		d.Progress = &apitypes.RunProgress{State: "waiting"}
	})
}

// homeLive is a running run at pct percent: milestone 3 of 5 active, two done.
func homeLive(n, pct int) apitypes.RunListItemDTO {
	return homeItem(n, "running", func(d *apitypes.RunListItemDTO) {
		d.Milestones = cardDTO().Milestones
		d.MilestonesCompleted, d.MilestonesInProgress = []string{"M1", "M2"}, []string{"M3"}
		d.Progress = &apitypes.RunProgress{State: "percent", Pct: ip(pct), MilestoneDone: 2, MilestoneTotal: 5, ActiveMilestoneID: "M3"}
	})
}

// homeEnded is a terminal run that finished at the given time.
func homeEnded(n int, status string, finished time.Time, edits ...homeEdit) apitypes.RunListItemDTO {
	return homeItem(n, status, append([]homeEdit{func(d *apitypes.RunListItemDTO) { d.FinishedAt = tp(finished) }}, edits...)...)
}

func homePR(n int) homeEdit {
	return func(d *apitypes.RunListItemDTO) {
		d.MrWebURL = sp(fmt.Sprintf("https://github.com/acme/api/pull/%d", n))
		d.MrIID = i64p(int64(n))
	}
}

func homeUsage() apitypes.SelfUsageDTO {
	return apitypes.SelfUsageDTO{Last7Days: apitypes.UsageDTO{InputTokens: 600_000, CacheReadTokens: 400_000, CacheCreationTokens: 100_000, OutputTokens: 100_000, CostUSD: 4.2}}
}

// homeExample1 is the PRD's example 1: R1 at a plan gate (revision 1), R2 running at 46% on
// milestone 3 of 5, R3 completed 3 h ago with PR #12.
func homeExample1() HomeData {
	r1 := homeItem(1, "awaiting_approval", func(d *apitypes.RunListItemDTO) {
		d.IssueIID, d.IssueTitle, d.GateRevision = i64p(4830), "Rate-limit the public jobs API", 1
		d.StatusSince = tp(homeRead.Add(-12 * time.Minute))
		d.Progress = &apitypes.RunProgress{State: "waiting"}
	})
	r2 := homeLive(2, 46)
	r2.IssueIID, r2.IssueTitle = i64p(4812), "Retry forge webhooks on 502"
	r3 := homeEnded(3, "completed", homeRead.Add(-3*time.Hour), homePR(12), func(d *apitypes.RunListItemDTO) {
		d.IssueIID, d.IssueTitle = i64p(4790), "Flaky: retry test timing"
	})
	return HomeData{Decisions: []apitypes.RunListItemDTO{r1}, Runs: []apitypes.RunListItemDTO{r1, r2, r3}, Usage: homeUsage(), ReadAt: homeRead}
}

// ---- golden and structure helpers ---------------------------------------------------------

// homeGolden compares the blocks, one block per line, with testdata/home_<name>.json (rewritten
// under -update, the flag the card goldens use).
func homeGolden(t *testing.T, name string, blocks []slack.Block) {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("[\n")
	for i, b := range blocks {
		var one bytes.Buffer
		enc := json.NewEncoder(&one)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(b); err != nil {
			t.Fatal(err)
		}
		buf.WriteString("  ")
		buf.Write(bytes.TrimRight(one.Bytes(), "\n"))
		if i < len(blocks)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString("]\n")
	path := filepath.Join("testdata", "home_"+name+".json")
	if *updateCardGoldens {
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := fs.ReadFile(os.DirFS("testdata"), "home_"+name+".json")
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("golden %s differs (run with -update to rewrite)\n--- got\n%s\n--- want\n%s", path, buf.Bytes(), want)
	}
}

type homeEl struct{ Type, Text string }

type homeBtn struct{ Label, URL, ActionID string }

type homeRowView struct {
	Line   string
	LineTy string
	Ctx    []homeEl
	Button *homeBtn
}

type homeSecView struct {
	Title    string
	Rows     []*homeRowView
	Overflow *homeEl
	Empty    string
}

var (
	homeTitleRe = regexp.MustCompile(`^home_(waiting|running|finished)_title$`)
	homeRowRe   = regexp.MustCompile(`^home_row_(waiting|running|finished)_\d+$`)
	homeCtxRe   = regexp.MustCompile(`^home_ctx_(waiting|running|finished)_\d+$`)
	homeMoreRe  = regexp.MustCompile(`^home_(waiting|running|finished)_more$`)
	homeEmptyRe = regexp.MustCompile(`^home_(waiting|running|finished)_empty$`)
)

func rawBlocks(t *testing.T, blocks []slack.Block) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func textOf(m any) homeEl {
	mm, _ := m.(map[string]any)
	ty, _ := mm["type"].(string)
	tx, _ := mm["text"].(string)
	return homeEl{ty, tx}
}

// parseHome reads the sections of a populated view back out of its JSON, by block id.
func parseHome(t *testing.T, blocks []slack.Block) map[string]*homeSecView {
	t.Helper()
	secs := map[string]*homeSecView{}
	last := map[string]*homeRowView{}
	for _, m := range rawBlocks(t, blocks) {
		id, _ := m["block_id"].(string)
		if sm := homeTitleRe.FindStringSubmatch(id); sm != nil {
			secs[sm[1]] = &homeSecView{Title: textOf(m["text"]).Text}
		} else if sm := homeRowRe.FindStringSubmatch(id); sm != nil {
			row := &homeRowView{}
			el := textOf(m["text"])
			row.Line, row.LineTy = el.Text, el.Type
			if acc, ok := m["accessory"].(map[string]any); ok {
				u, _ := acc["url"].(string)
				a, _ := acc["action_id"].(string)
				row.Button = &homeBtn{Label: textOf(acc["text"]).Text, URL: u, ActionID: a}
			}
			secs[sm[1]].Rows = append(secs[sm[1]].Rows, row)
			last[sm[1]] = row
		} else if sm := homeCtxRe.FindStringSubmatch(id); sm != nil {
			for _, e := range m["elements"].([]any) {
				last[sm[1]].Ctx = append(last[sm[1]].Ctx, textOf(e))
			}
		} else if sm := homeMoreRe.FindStringSubmatch(id); sm != nil {
			el := textOf(m["elements"].([]any)[0])
			secs[sm[1]].Overflow = &el
		} else if sm := homeEmptyRe.FindStringSubmatch(id); sm != nil {
			secs[sm[1]].Empty = textOf(m["elements"].([]any)[0]).Text
		}
	}
	return secs
}

func rowLines(s *homeSecView) []string {
	var out []string
	for _, r := range s.Rows {
		out = append(out, r.Line)
	}
	return out
}

func titlesIn(s *homeSecView) []string {
	re := regexp.MustCompile(`Task (\d+) title`)
	var out []string
	for _, r := range s.Rows {
		if m := re.FindStringSubmatch(r.Line); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

func eqStrings(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

// ---- the example and the sections ----------------------------------------------------------

func TestHomeExample1(t *testing.T) {
	blocks := homeBlocks(homeExample1(), homeBase, nil)
	homeGolden(t, "example1", blocks)

	s := parseHome(t, blocks)
	if want := "⏸️ Plan ready · revision 1 · acme/api#4830 · Rate-limit the public jobs API"; len(s["waiting"].Rows) != 1 || s["waiting"].Rows[0].Line != want {
		t.Fatalf("waiting rows = %q, want [%q]", rowLines(s["waiting"]), want)
	}
	if got, want := s["waiting"].Rows[0].Ctx, []homeEl{{"mrkdwn", "waiting since " + dateToken(homeRead.Add(-12*time.Minute))}}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("waiting context = %+v, want %+v", got, want)
	}
	if got, want := rowLines(s["running"]), []string{"▶️ Running · acme/api#4812 · Retry forge webhooks on 502"}; !eqStrings(got, want) {
		t.Fatalf("running rows = %q, want %q (the gate must not repeat under Running)", got, want)
	}
	if got, want := s["running"].Rows[0].Ctx, []homeEl{{"mrkdwn", "`██████░░░░░░` 46% · Milestone 3 of 5"}}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("running context = %+v, want %+v", got, want)
	}
	if got, want := rowLines(s["finished"]), []string{"✅ Completed · acme/api#4790 · Flaky: retry test timing"}; !eqStrings(got, want) {
		t.Fatalf("finished rows = %q, want %q", got, want)
	}
	wantCtx := []homeEl{
		{"mrkdwn", "🔀 <https://github.com/acme/api/pull/12|PR #12>"},
		{"mrkdwn", "finished " + dateToken(homeRead.Add(-3*time.Hour))},
	}
	if got := s["finished"].Rows[0].Ctx; len(got) != 2 || got[0] != wantCtx[0] || got[1] != wantCtx[1] {
		t.Fatalf("finished context = %+v, want %+v", got, wantCtx)
	}
	e := emittedText(t, blocks)
	if !strings.Contains(e.all(), "Last 7 days: 1.2M tokens · $4.20 est.") {
		t.Fatalf("stat line missing: %q", e.all())
	}
}

func TestHomeEmptyView(t *testing.T) {
	blocks := homeBlocks(HomeData{ReadAt: homeRead}, homeBase, nil)
	homeGolden(t, "empty", blocks)
	s := parseHome(t, blocks)
	for name, want := range map[string]string{
		"waiting": "Nothing is waiting on you.", "running": "Nothing is running.", "finished": "Nothing finished in the last 24 hours.",
	} {
		if s[name].Empty != want || len(s[name].Rows) != 0 || s[name].Overflow != nil {
			t.Errorf("%s section = %+v, want only the empty line %q", name, s[name], want)
		}
	}
	if got := emittedText(t, blocks).all(); !strings.Contains(got, "Last 7 days: 0 tokens") || strings.Contains(got, "$") {
		t.Fatalf("zero usage stat: %q", got)
	}
}

// Each section at the cap, one over it and far over it, with the others empty.
func TestHomeSectionGoldens(t *testing.T) {
	waiting := func(n int) HomeData {
		var ds []apitypes.RunListItemDTO
		for i := 1; i <= n; i++ {
			if i%2 == 0 {
				ds = append(ds, homeAsk(i))
			} else {
				ds = append(ds, homeGate(i, 1+i%3))
			}
		}
		// The oldest wait first: the highest n is the oldest.
		for l, r := 0, len(ds)-1; l < r; l, r = l+1, r-1 {
			ds[l], ds[r] = ds[r], ds[l]
		}
		return HomeData{Decisions: ds, ReadAt: homeRead}
	}
	running := func(n int) HomeData {
		var rs []apitypes.RunListItemDTO
		for i := 1; i <= n; i++ {
			if i%2 == 0 {
				rs = append(rs, homeItem(i, "queued", func(d *apitypes.RunListItemDTO) { d.Progress = &apitypes.RunProgress{State: "queued"} }))
			} else {
				rs = append(rs, homeLive(i, 10+i%80))
			}
		}
		return HomeData{Runs: rs, ReadAt: homeRead}
	}
	finished := func(n int) HomeData {
		var rs []apitypes.RunListItemDTO
		for i := 1; i <= n; i++ {
			at := homeRead.Add(-time.Duration(i) * time.Minute)
			if i%3 == 0 {
				rs = append(rs, homeEnded(i, "failed", at, func(d *apitypes.RunListItemDTO) { d.FailureReason = sp("Push rejected: workflow scope") }))
			} else {
				rs = append(rs, homeEnded(i, "completed", at, homePR(100+i)))
			}
		}
		return HomeData{Runs: rs, ReadAt: homeRead}
	}
	cases := []struct {
		section string
		data    func(int) HomeData
		more    func(n int) string
	}{
		{"waiting", waiting, func(int) string { return "More decisions waiting in uzi" }},
		{"running", running, func(n int) string { return fmt.Sprintf("…and %d more", n-10) }},
		{"finished", finished, func(n int) string { return fmt.Sprintf("…and %d more", n-10) }},
	}
	for _, c := range cases {
		for _, n := range []int{10, 11, 200} {
			t.Run(fmt.Sprintf("%s_%d", c.section, n), func(t *testing.T) {
				blocks := homeBlocks(c.data(n), homeBase, nil)
				homeGolden(t, fmt.Sprintf("%s_%d", c.section, n), blocks)

				s := parseHome(t, blocks)[c.section]
				if len(s.Rows) != 10 || s.Empty != "" {
					t.Fatalf("%d rows (empty line %q), want 10", len(s.Rows), s.Empty)
				}
				if n == 10 {
					if s.Overflow != nil {
						t.Fatalf("overflow line %+v at exactly the cap", s.Overflow)
					}
					return
				}
				if s.Overflow == nil || !strings.Contains(s.Overflow.Text, c.more(n)) {
					t.Fatalf("overflow = %+v, want a line carrying %q", s.Overflow, c.more(n))
				}
				if want := "<https://uzi.example.com/runs|" + c.more(n) + ">"; s.Overflow.Type != "mrkdwn" || s.Overflow.Text != want {
					t.Fatalf("overflow = %+v, want the Runs link %q", s.Overflow, want)
				}
				for other, v := range parseHome(t, blocks) {
					if other != c.section && (len(v.Rows) != 0 || v.Overflow != nil) {
						t.Fatalf("section %s is not empty: %+v", other, v)
					}
				}
			})
		}
	}
}

func TestHomeSectionOrderAndStatAtTheTop(t *testing.T) {
	blocks := homeBlocks(homeExample1(), homeBase, nil)
	raw := rawBlocks(t, blocks)
	if raw[0]["type"] != "header" || textOf(raw[0]["text"]) != (homeEl{"plain_text", "Your uzi"}) {
		t.Fatalf("first block = %v, want the Your uzi header (the nonce is stamped on it)", raw[0])
	}
	if id, _ := raw[1]["block_id"].(string); id != "home_stat" || raw[1]["type"] != "context" {
		t.Fatalf("second block = %v, want the stat context", raw[1])
	}
	var titles []string
	for _, m := range raw {
		if id, _ := m["block_id"].(string); homeTitleRe.MatchString(id) {
			titles = append(titles, textOf(m["text"]).Text)
		}
	}
	if want := []string{"*Waiting on you*", "*Running*", "*Finished in the last 24 h*"}; !eqStrings(titles, want) {
		t.Fatalf("section titles = %q, want %q", titles, want)
	}
	last := raw[len(raw)-2:]
	if id, _ := last[0]["block_id"].(string); id != "home_footer" {
		t.Fatalf("the footer disclosure is %v", last[0])
	}
	if want := fmt.Sprintf("Running and finished show your newest %d runs.", 200); textOf(last[0]["elements"].([]any)[0]).Text != want {
		t.Fatalf("disclosure = %v, want %q", last[0], want)
	}
	acts := last[1]["elements"].([]any)
	btn := acts[0].(map[string]any)
	if last[1]["type"] != "actions" || len(acts) != 1 || btn["url"] != "https://uzi.example.com/runs" || btn["action_id"] != "slack_home_open" || textOf(btn["text"]).Text != "Open uzi" {
		t.Fatalf("footer actions = %v", last[1])
	}
}

func TestHomeWaitingRows(t *testing.T) {
	older := homeGate(5, 3)
	older.StatusSince = tp(homeRead.Add(-3 * time.Hour))
	noRev := homeGate(6, 0)
	d := HomeData{ReadAt: homeRead, Decisions: []apitypes.RunListItemDTO{
		homeAsk(2), older, homeGate(1, 1), noRev, homeAsk(4),
	}}
	s := parseHome(t, homeBlocks(d, homeBase, nil))["waiting"]
	// Oldest wait first whatever the input order.
	if got, want := titlesIn(s), []string{"5", "6", "4", "2", "1"}; !eqStrings(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	byTitle := map[string]*homeRowView{}
	for i, r := range s.Rows {
		byTitle[titlesIn(&homeSecView{Rows: s.Rows[i : i+1]})[0]] = r
	}
	for n, want := range map[string]string{
		"1": "⏸️ Plan ready · revision 1 · acme/api#4801 · Task 1 title",
		"5": "⏸️ Plan ready · revision 3 · acme/api#4805 · Task 5 title",
		"6": "⏸️ Plan ready · acme/api#4806 · Task 6 title", // no revision recorded: none claimed
		"2": "❓ Question · acme/api#4802 · Task 2 title",
	} {
		if byTitle[n].Line != want {
			t.Errorf("row %s = %q, want %q", n, byTitle[n].Line, want)
		}
	}
	if got, want := byTitle["1"].Ctx, []homeEl{{"mrkdwn", "waiting since " + dateToken(homeRead.Add(-time.Minute))}}; len(got) != 1 || got[0] != want[0] {
		t.Errorf("gate context = %+v, want %+v", got, want)
	}
	if got, want := byTitle["2"].Ctx, []homeEl{{"mrkdwn", "Asked " + dateToken(homeRead.Add(-2*time.Minute))}}; len(got) != 1 || got[0] != want[0] {
		t.Errorf("question context = %+v, want %+v", got, want)
	}
	// The glyph is the status glyph's.
	if e, _ := statusGlyphOf(glyphFacts{Status: "awaiting_approval"}); !strings.HasPrefix(byTitle["1"].Line, e) {
		t.Errorf("gate glyph differs from the status glyph %q", e)
	}
	if e, _ := statusGlyphOf(glyphFacts{Status: "awaiting_input"}); !strings.HasPrefix(byTitle["2"].Line, e) {
		t.Errorf("question glyph differs from the status glyph %q", e)
	}
}

// A decision with no status_since falls back to updated_at, the DTO's own fallback.
func TestHomeWaitingSinceFallsBackToUpdatedAt(t *testing.T) {
	g := homeGate(1, 1)
	g.StatusSince = nil
	g.UpdatedAt = homeRead.Add(-7 * time.Minute)
	s := parseHome(t, homeBlocks(HomeData{Decisions: []apitypes.RunListItemDTO{g}, ReadAt: homeRead}, homeBase, nil))["waiting"]
	if got := s.Rows[0].Ctx; len(got) != 1 || got[0].Text != "waiting since "+dateToken(homeRead.Add(-7*time.Minute)) {
		t.Fatalf("context = %+v", got)
	}
	g.UpdatedAt = time.Time{}
	s = parseHome(t, homeBlocks(HomeData{Decisions: []apitypes.RunListItemDTO{g}, ReadAt: homeRead}, homeBase, nil))["waiting"]
	if len(s.Rows) != 1 || len(s.Rows[0].Ctx) != 0 {
		t.Fatalf("a decision with no known time must show no date: %+v", s.Rows)
	}
}

func TestHomeWaitingOverflowLine(t *testing.T) {
	const more = "More decisions waiting in uzi"
	gates := func(n int) []apitypes.RunListItemDTO {
		var out []apitypes.RunListItemDTO
		for i := 1; i <= n; i++ {
			out = append(out, homeGate(i, 1))
		}
		return out
	}
	revising := homeItem(90, "awaiting_approval", func(d *apitypes.RunListItemDTO) { d.IsRevising = true })
	cases := []struct {
		name string
		data HomeData
		want bool
	}{
		{"one decision", HomeData{Decisions: gates(1)}, false},
		{"ten decisions", HomeData{Decisions: gates(10)}, false},
		{"eleven decisions", HomeData{Decisions: gates(11)}, true},
		{"the fetch hit its limit", HomeData{Decisions: gates(1), MoreDecisions: true}, true},
		{"flag with no decision", HomeData{MoreDecisions: true}, true},
		{"undisplayed decision in the list", HomeData{Decisions: gates(10), Runs: append(gates(10), homeAsk(99))}, true},
		{"undisplayed decision, no decisions read", HomeData{Runs: []apitypes.RunListItemDTO{homeGate(7, 1)}}, true},
		{"the list holds only displayed decisions", HomeData{Decisions: gates(10), Runs: gates(10)}, false},
		{"a revising gate is Running, not a decision", HomeData{Decisions: gates(1), Runs: []apitypes.RunListItemDTO{revising}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.data.ReadAt = homeRead
			s := parseHome(t, homeBlocks(c.data, homeBase, nil))["waiting"]
			if got := s.Overflow != nil; got != c.want {
				t.Fatalf("overflow = %+v, want line=%v", s.Overflow, c.want)
			}
			if c.want && s.Overflow.Text != "<https://uzi.example.com/runs|"+more+">" {
				t.Fatalf("overflow text = %q", s.Overflow.Text)
			}
			// More waiting is never also "nothing is waiting".
			if c.want && s.Empty != "" {
				t.Fatalf("empty-state line %q beside the overflow line", s.Empty)
			}
		})
	}
}

// A decision row that is not an open decision any more (its status moved after the read) is not
// shown as one.
func TestHomeWaitingDropsRowsThatAreNoLongerDecisions(t *testing.T) {
	d := HomeData{ReadAt: homeRead, Decisions: []apitypes.RunListItemDTO{
		homeGate(1, 1),
		homeItem(2, "running"),
		homeItem(3, "awaiting_approval", func(d *apitypes.RunListItemDTO) { d.IsRevising = true }),
		homeGate(1, 1), // a duplicate id
	}}
	s := parseHome(t, homeBlocks(d, homeBase, nil))["waiting"]
	if got := titlesIn(s); !eqStrings(got, []string{"1"}) {
		t.Fatalf("waiting rows = %v, want only run 1 once", got)
	}
}

// The decision read and the Runs read are two reads (#4930): for a run in both, the Runs row (the
// newer read) decides. A run approved between them shows under Running only; a run still at the
// gate stays under Waiting; a decision beyond the Runs window stays under Waiting.
func TestHomeReconcilesDecisionsWithTheNewerRunsRead(t *testing.T) {
	approved := homeLive(1, 10) // run 1 was a gate at the decision read, running at the Runs read
	stillGate := homeGate(2, 1)
	stillGate.StatusSince = tp(homeRead.Add(-30 * time.Minute)) // the Runs read's newer gate stamp
	old := homeGate(250, 1)                                     // beyond the Runs window

	d := HomeData{ReadAt: homeRead,
		Decisions: []apitypes.RunListItemDTO{homeGate(1, 1), homeGate(2, 1), old},
		Runs:      []apitypes.RunListItemDTO{approved, stillGate},
	}
	s := parseHome(t, homeBlocks(d, homeBase, nil))
	if got, want := titlesIn(s["running"]), []string{"1"}; !eqStrings(got, want) {
		t.Fatalf("running = %v, want %v", got, want)
	}
	if got, want := titlesIn(s["waiting"]), []string{"250", "2"}; !eqStrings(got, want) {
		t.Fatalf("waiting = %v, want %v (the approved run must not also wait)", got, want)
	}
}

// For a run that is an open decision in both reads, the waiting row is the Runs row's.
func TestHomeReconcileRendersTheNewerRunsRow(t *testing.T) {
	stillGate := homeGate(2, 1)
	stillGate.StatusSince = tp(homeRead.Add(-30 * time.Minute)) // the Runs read's newer gate stamp
	d := HomeData{ReadAt: homeRead,
		Decisions: []apitypes.RunListItemDTO{homeGate(2, 1)},
		Runs:      []apitypes.RunListItemDTO{stillGate},
	}
	s := parseHome(t, homeBlocks(d, homeBase, nil))
	if n := len(s["waiting"].Rows); n != 1 {
		t.Fatalf("waiting rows = %d, want 1", n)
	}
	r := s["waiting"].Rows[0]
	want := []homeEl{{"mrkdwn", "waiting since " + dateToken(homeRead.Add(-30*time.Minute))}}
	if len(r.Ctx) != 1 || r.Ctx[0] != want[0] {
		t.Fatalf("run 2 context = %+v, want the Runs row's %+v", r.Ctx, want)
	}
	// A run listed twice in Runs: the first row (the list's own order) is the one used.
	stale := homeGate(2, 1)
	d.Runs = append(d.Runs, stale)
	s = parseHome(t, homeBlocks(d, homeBase, nil))
	if r := s["waiting"].Rows[0]; len(r.Ctx) != 1 || r.Ctx[0] != want[0] {
		t.Fatalf("duplicate Runs row: context = %+v, want the first row's %+v", r.Ctx, want)
	}
}

// Preservation controls for the reconcile: a gate in both reads and still a gate in Runs, and a
// decision missing from Runs, stay under Waiting only.
func TestHomeReconcileKeepsOpenDecisions(t *testing.T) {
	d := HomeData{ReadAt: homeRead,
		Decisions: []apitypes.RunListItemDTO{homeGate(2, 1), homeAsk(300)},
		Runs:      []apitypes.RunListItemDTO{homeGate(2, 1), homeLive(1, 10)},
	}
	s := parseHome(t, homeBlocks(d, homeBase, nil))
	if got, want := titlesIn(s["waiting"]), []string{"300", "2"}; !eqStrings(got, want) {
		t.Fatalf("waiting = %v, want %v", got, want)
	}
	if got, want := titlesIn(s["running"]), []string{"1"}; !eqStrings(got, want) {
		t.Fatalf("running = %v, want %v", got, want)
	}
}

func TestHomeRunningMembershipOrderAndStates(t *testing.T) {
	revising := homeItem(7, "awaiting_approval", func(d *apitypes.RunListItemDTO) {
		d.IsRevising, d.GateRevision = true, 2
		d.Progress = &apitypes.RunProgress{State: "planning"}
	})
	d := HomeData{ReadAt: homeRead, Runs: []apitypes.RunListItemDTO{
		homeAsk(1),     // a decision: Waiting only
		homeGate(2, 1), // a decision: Waiting only
		revising,       // a revising gate: Running
		homeItem(9, "queued"),
		homeLive(3, 46),
		homeItem(4, "paused"),
		homeItem(5, "limit_wait"),
		homeItem(6, "recovery_wait"),
		homeEnded(8, "completed", homeRead.Add(-time.Hour)), // terminal: Finished only
	}}
	s := parseHome(t, homeBlocks(d, homeBase, nil))
	// Newest first (created_at: a smaller n is newer), and no decision among them.
	if got, want := titlesIn(s["running"]), []string{"3", "4", "5", "6", "7", "9"}; !eqStrings(got, want) {
		t.Fatalf("running = %v, want %v", got, want)
	}
	if got, want := titlesIn(s["finished"]), []string{"8"}; !eqStrings(got, want) {
		t.Fatalf("finished = %v, want %v", got, want)
	}
	if n := len(s["waiting"].Rows); n != 0 {
		t.Fatalf("waiting = %d rows: the decisions are Decisions' to show, not Runs'", n)
	}
	// Runs holds undisplayed decisions, so the Waiting section says more are waiting.
	if s["waiting"].Overflow == nil {
		t.Fatal("two open decisions in the list but none shown: the overflow line must say so")
	}
	want7 := "🧭 Revising the plan · acme/api#4807 · Task 7 title"
	for _, r := range s["running"].Rows {
		if strings.Contains(r.Line, "Task 7 ") {
			if r.Line != want7 {
				t.Errorf("revising gate = %q, want %q", r.Line, want7)
			}
			if len(r.Ctx) != 1 || r.Ctx[0] != (homeEl{"mrkdwn", "Re-planning after your feedback"}) {
				t.Errorf("revising gate context = %+v", r.Ctx)
			}
		}
	}
}

func TestHomeRunningCapAndNewestFirst(t *testing.T) {
	perm := []int{7, 3, 11, 0, 9, 5, 1, 10, 2, 8, 4, 6}
	var runs []apitypes.RunListItemDTO
	for _, p := range perm {
		runs = append(runs, homeLive(p+1, 40)) // run p+1 is p+1 minutes old
	}
	s := parseHome(t, homeBlocks(HomeData{Runs: runs, ReadAt: homeRead}, homeBase, nil))["running"]
	if got, want := titlesIn(s), []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}; !eqStrings(got, want) {
		t.Fatalf("running = %v, want the 10 newest in order %v", got, want)
	}
	if s.Overflow == nil || s.Overflow.Text != "<https://uzi.example.com/runs|…and 2 more>" {
		t.Fatalf("overflow = %+v", s.Overflow)
	}
}

// Finished is the terminal runs within 24 h of the read: finished exactly 24 h before it is in,
// one nanosecond earlier is out.
func TestHomeFinishedWindowBoundary(t *testing.T) {
	cutoff := homeRead.Add(-24 * time.Hour)
	d := HomeData{ReadAt: homeRead, Runs: []apitypes.RunListItemDTO{
		homeEnded(1, "completed", cutoff),
		homeEnded(2, "completed", cutoff.Add(-time.Nanosecond)),
		homeEnded(3, "completed", cutoff.Add(time.Nanosecond)),
		homeEnded(4, "failed", homeRead.Add(time.Minute)), // clock skew: finished "after" the read
		homeItem(5, "completed"),                          // no finished_at: cannot be placed in the window
		homeEnded(6, "running", homeRead.Add(-time.Hour)), // not terminal, whatever finished_at says
	}}
	s := parseHome(t, homeBlocks(d, homeBase, nil))
	if got, want := titlesIn(s["finished"]), []string{"4", "3", "1"}; !eqStrings(got, want) {
		t.Fatalf("finished = %v, want %v (24 h exactly in, 1 ns earlier out)", got, want)
	}
	if got, want := titlesIn(s["running"]), []string{"6"}; !eqStrings(got, want) {
		t.Fatalf("running = %v, want %v", got, want)
	}
	// The window follows the read, not the render's clock: the same runs read a day later drop out.
	d.ReadAt = homeRead.Add(24 * time.Hour)
	s = parseHome(t, homeBlocks(d, homeBase, nil))
	if got := titlesIn(s["finished"]); len(got) != 1 || got[0] != "4" {
		t.Fatalf("finished a day later = %v", got)
	}
}

func TestHomeFinishedCapAndNewestFirst(t *testing.T) {
	perm := []int{7, 3, 11, 0, 9, 5, 1, 10, 2, 8, 4, 6}
	var runs []apitypes.RunListItemDTO
	for _, p := range perm {
		// Run p+1 finished p+1 minutes ago, so the lowest n finished last.
		runs = append(runs, homeEnded(p+1, "completed", homeRead.Add(-time.Duration(p+1)*time.Minute)))
	}
	s := parseHome(t, homeBlocks(HomeData{Runs: runs, ReadAt: homeRead}, homeBase, nil))["finished"]
	if got, want := titlesIn(s), []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10"}; !eqStrings(got, want) {
		t.Fatalf("finished = %v, want the 10 newest in order %v", got, want)
	}
	if s.Overflow == nil || s.Overflow.Text != "<https://uzi.example.com/runs|…and 2 more>" {
		t.Fatalf("overflow = %+v", s.Overflow)
	}
}

// Rows with the same time keep a fixed order whatever the input order.
func TestHomeOrderIsIndependentOfInputOrder(t *testing.T) {
	at := homeRead.Add(-time.Hour)
	mk := func(ids ...int) HomeData {
		var rs []apitypes.RunListItemDTO
		for _, n := range ids {
			rs = append(rs, homeEnded(n, "completed", at, func(d *apitypes.RunListItemDTO) { d.CreatedAt, d.StatusSince = at, tp(at) }))
			rs = append(rs, homeItem(n+100, "queued", func(d *apitypes.RunListItemDTO) { d.CreatedAt, d.StatusSince = at, tp(at) }))
		}
		return HomeData{Runs: rs, ReadAt: homeRead}
	}
	a := homeFingerprint(homeBlocks(mk(1, 2, 3, 4), homeBase, nil))
	b := homeFingerprint(homeBlocks(mk(4, 2, 3, 1), homeBase, nil))
	if a != b {
		t.Fatal("equal-time rows rendered in input order")
	}
}

// The row of every state a live run can be in, and of the outcomes.
func TestHomeRunningStatesGolden(t *testing.T) {
	retry := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	holdReason := func(r string) homeEdit { return func(d *apitypes.RunListItemDTO) { d.HoldReason = sp(r) } }
	states := []apitypes.RunListItemDTO{
		homeLive(1, 46),
		homeItem(2, "running", func(d *apitypes.RunListItemDTO) { d.Progress = &apitypes.RunProgress{State: "planning"} }),
		homeItem(3, "running", func(d *apitypes.RunListItemDTO) {
			d.Progress = &apitypes.RunProgress{State: "stalled", MilestoneDone: 3, MilestoneTotal: 5}
		}),
		homeItem(4, "running", func(d *apitypes.RunListItemDTO) {
			d.Health = healthSlow
			d.Progress = &apitypes.RunProgress{State: "percent", Pct: ip(84), MilestoneDone: 4, MilestoneTotal: 5}
		}),
		homeItem(5, "queued", func(d *apitypes.RunListItemDTO) { d.Progress = &apitypes.RunProgress{State: "queued"} }),
		homeItem(6, "queued", func(d *apitypes.RunListItemDTO) { d.StatusSince = nil }),
		homeItem(7, "limit_wait", func(d *apitypes.RunListItemDTO) { d.RetryNotBefore, d.LimitWaitCount = tp(retry), 2 }),
		homeItem(8, "limit_wait", func(d *apitypes.RunListItemDTO) { d.Harness = "codex" }),
		homeItem(9, "limit_wait", func(d *apitypes.RunListItemDTO) {
			d.RateLimitType = sp("provider_gateway_limit")
			d.RetryNotBefore = tp(retry)
		}),
		homeItem(10, "recovery_wait", func(d *apitypes.RunListItemDTO) {
			d.RecoveryWaitCause, d.RecoveryRetryNotBefore = sp("worker_lost"), tp(retry)
		}),
		homeItem(11, "recovery_wait", func(d *apitypes.RunListItemDTO) { d.RecoveryWaitCause = sp("worker_lost") }),
		homeItem(12, "recovery_wait", func(d *apitypes.RunListItemDTO) {
			d.RecoveryWaitCause, d.RecoveryWaitPhase, d.RecoveryRetryNotBefore = sp("forge_unreachable"), sp("publication"), tp(retry)
		}),
		homeItem(13, "recovery_wait", func(d *apitypes.RunListItemDTO) {
			d.RecoveryWaitCause, d.RecoveryWaitPhase, d.PublicationHoldReason = sp("forge_unreachable"), sp("publication"), sp("publication_source_unavailable")
		}),
		homeItem(14, "recovery_wait", func(d *apitypes.RunListItemDTO) { d.RecoveryWaitCause = sp("anthropic_spend_limit") }),
		homeItem(15, "paused"),
		homeItem(16, "paused", holdReason("iteration_budget_exhausted")),
		homeItem(17, "paused", holdReason("provider_unavailable")),
		homeItem(18, "paused", holdReason("weekly_reserve")),
		homeItem(19, "awaiting_followup"),
		homeItem(20, "awaiting_approval", func(d *apitypes.RunListItemDTO) {
			d.IsRevising, d.GateRevision = true, 2
			d.Progress = &apitypes.RunProgress{State: "planning"}
		}),
	}
	blocks := homeBlocks(HomeData{Runs: states, ReadAt: homeRead}, homeBase, nil)
	// 20 states: the first ten by recency, then the overflow line. Render them in two views so
	// every state reaches a golden.
	homeGolden(t, "running_states_1", blocks)
	blocks = homeBlocks(HomeData{Runs: states[10:], ReadAt: homeRead}, homeBase, nil)
	homeGolden(t, "running_states_2", blocks)
}

func TestHomeFinishedStatesGolden(t *testing.T) {
	at := func(m int) time.Time { return homeRead.Add(-time.Duration(m) * time.Minute) }
	states := []apitypes.RunListItemDTO{
		homeEnded(1, "completed", at(1), homePR(12)),
		homeEnded(2, "completed", at(2)),
		homeEnded(3, "failed", at(3), func(d *apitypes.RunListItemDTO) {
			d.FailureReason = sp("Push rejected: the branch touches .github/workflows and the worker token lacks workflow scope.")
		}),
		homeEnded(4, "failed", at(4), func(d *apitypes.RunListItemDTO) {
			d.LandingState = "needs_landing"
			d.FailureReason = sp("workflow scope missing")
		}),
		homeEnded(5, "failed", at(5), func(d *apitypes.RunListItemDTO) { d.StopKind = sp("plan_rejected") }),
		homeEnded(6, "cancelled", at(6)),
		homeEnded(7, "completed", at(7), func(d *apitypes.RunListItemDTO) {
			d.ForgeType = "gitlab"
			d.MrWebURL, d.MrIID = sp("https://gitlab.example/acme/api/-/merge_requests/9"), i64p(9)
		}),
		homeEnded(8, "completed", at(8), func(d *apitypes.RunListItemDTO) { d.IssueIID = nil; d.IssueTitle = ""; d.Title = sp("A chat run") }),
		// A merge request with an iid but no persisted url: no link, as on the web.
		homeEnded(9, "completed", at(9), func(d *apitypes.RunListItemDTO) { d.MrIID = i64p(31) }),
		homeEnded(10, "failed", at(10), func(d *apitypes.RunListItemDTO) { d.FailureReason = sp("   ") }),
	}
	homeGolden(t, "finished_states", homeBlocks(HomeData{Runs: states, ReadAt: homeRead}, homeBase, nil))

	s := parseHome(t, homeBlocks(HomeData{Runs: states, ReadAt: homeRead}, homeBase, nil))["finished"]
	if got := s.Rows[8].Ctx; len(got) != 1 || strings.Contains(got[0].Text, "🔀") {
		t.Errorf("an iid with no persisted url must show no PR link: %+v", got)
	}
	if got := s.Rows[9].Ctx; len(got) != 1 || !strings.HasPrefix(got[0].Text, "finished ") {
		t.Errorf("a blank failure reason must show nothing: %+v", got)
	}
}

// ---- the block cap -----------------------------------------------------------------------

func TestHomeBlockCapWith200RunsAnd11Decisions(t *testing.T) {
	var decisions, runs []apitypes.RunListItemDTO
	for i := 1; i <= 11; i++ {
		if i%2 == 0 {
			decisions = append(decisions, homeAsk(i))
		} else {
			decisions = append(decisions, homeGate(i, 1))
		}
	}
	runs = append(runs, decisions...)
	for i := 12; i <= 200; i++ {
		switch i % 3 {
		case 0:
			runs = append(runs, homeLive(i, 30))
		case 1:
			runs = append(runs, homeItem(i, "queued"))
		default:
			runs = append(runs, homeEnded(i, "completed", homeRead.Add(-time.Duration(i)*time.Minute), homePR(i)))
		}
	}
	d := HomeData{Decisions: decisions, Runs: runs, Usage: homeUsage(), ReadAt: homeRead, MoreDecisions: true}
	blocks := homeBlocks(d, homeBase, map[uuid.UUID]string{homeUUID(12): "https://acme.slack.com/archives/D1/p1"})
	homeGolden(t, "all_max", blocks)

	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(blocks); n > 76 {
		t.Fatalf("%d blocks, want at most 76 (Slack's limit is 100)", n)
	}
	var arr []any
	if err := json.Unmarshal(raw, &arr); err != nil || len(arr) != len(blocks) || len(arr) > 100 {
		t.Fatalf("rendered JSON has %d blocks (err %v)", len(arr), err)
	}
	s := parseHome(t, blocks)
	for name, want := range map[string]string{
		"waiting":  "<https://uzi.example.com/runs|More decisions waiting in uzi>",
		"running":  "<https://uzi.example.com/runs|…and 116 more>",
		"finished": "<https://uzi.example.com/runs|…and 53 more>",
	} {
		if len(s[name].Rows) != 10 || s[name].Overflow == nil || s[name].Overflow.Text != want {
			t.Errorf("%s: %d rows, overflow %+v, want 10 rows and %q", name, len(s[name].Rows), s[name].Overflow, want)
		}
	}
	// Every section is full: 4 up front, 23 per section, 2 in the footer.
	if len(blocks) != 75 {
		t.Errorf("a full view has %d blocks, want 75", len(blocks))
	}
}

// Slack rejects a view with a duplicate block id, an over-long text or an element over its count.
func TestHomeViewsRespectSlackLimits(t *testing.T) {
	long := strings.Repeat("x", 1000)
	hostile := homeEnded(2, "failed", homeRead.Add(-time.Hour), func(d *apitypes.RunListItemDTO) {
		d.IssueTitle, d.RepoPath, d.FailureReason = long, long, sp(long)
	})
	var many []apitypes.RunListItemDTO
	for i := 1; i <= 30; i++ {
		many = append(many, homeLive(i, 50), homeGate(100+i, 1), homeEnded(200+i, "completed", homeRead.Add(-time.Duration(i)*time.Minute), homePR(i)))
	}
	views := map[string][]slack.Block{
		"example":       homeBlocks(homeExample1(), homeBase, nil),
		"empty":         homeBlocks(HomeData{}, homeBase, nil),
		"hostile":       homeBlocks(HomeData{Runs: []apitypes.RunListItemDTO{hostile}, ReadAt: homeRead}, homeBase, nil),
		"many":          homeBlocks(HomeData{Decisions: many, Runs: many, ReadAt: homeRead}, homeBase, nil),
		"no base":       homeBlocks(homeExample1(), "", nil),
		"link":          homeLinkBlocks(homeBase),
		"blank":         homeBlankBlocks(homeBase),
		"link no base":  homeLinkBlocks(""),
		"blank no base": homeBlankBlocks(""),
	}
	for name, blocks := range views {
		t.Run(name, func(t *testing.T) {
			ids := map[string]bool{}
			for _, m := range rawBlocks(t, blocks) {
				id, _ := m["block_id"].(string)
				if id == "" || len(id) > 255 || ids[id] {
					t.Errorf("block id %q is empty, over 255 bytes or repeated", id)
				}
				ids[id] = true
				walk(m, func(o map[string]any) {
					ty, _ := o["type"].(string)
					tx, _ := o["text"].(string)
					switch {
					case (ty == "plain_text" || ty == "mrkdwn") && utf8.RuneCountInString(tx) > 3000:
						t.Errorf("%s text of %d runes", ty, utf8.RuneCountInString(tx))
					case ty == "header" && utf8.RuneCountInString(textOf(o["text"]).Text) > 150:
						t.Errorf("header over 150 runes")
					case ty == "context":
						if els, _ := o["elements"].([]any); len(els) > 10 || len(els) == 0 {
							t.Errorf("context with %d elements", len(els))
						}
					}
					if (ty == "plain_text" || ty == "mrkdwn") && tx == "" {
						t.Errorf("empty %s text object", ty)
					}
					if u, ok := o["url"].(string); ok && (len(u) > 3000 || u == "") {
						t.Errorf("button url of %d bytes", len(u))
					}
				})
			}
		})
	}
}

// ---- the stat line (R8) ------------------------------------------------------------------

func TestHomeStatLine(t *testing.T) {
	usage := func(in, cacheR, cacheW, out int64, cost float64, sub, unrep int64) apitypes.SelfUsageDTO {
		return apitypes.SelfUsageDTO{
			Last7Days:                 apitypes.UsageDTO{InputTokens: in, CacheReadTokens: cacheR, CacheCreationTokens: cacheW, OutputTokens: out, CostUSD: cost},
			Last7SubscriptionRunCount: sub, Last7UnreportedRunCount: unrep,
			// A lifetime figure and a count that must not leak into the 7-day line.
			Lifetime: apitypes.UsageDTO{InputTokens: 999_000_000, CostUSD: 777}, LifetimeSubscriptionRunCount: 9, LifetimeUnreportedRunCount: 9,
		}
	}
	cases := []struct {
		name string
		u    apitypes.SelfUsageDTO
		want string
	}{
		{"metered only", usage(600_000, 400_000, 100_000, 100_000, 4.2, 0, 0), "Last 7 days: 1.2M tokens · $4.20 est."},
		{"mixed", usage(600_000, 400_000, 100_000, 100_000, 4.2, 2, 1), "Last 7 days: 1.2M tokens · $4.20 est. (incomplete: 2 subscription, 1 unreported runs)"},
		{"subscription only, no dollars", usage(600_000, 400_000, 100_000, 100_000, 0, 3, 0), "Last 7 days: 1.2M tokens"},
		{"unreported with a partial amount", usage(40_000, 30_000, 4_000, 10_000, 0.5, 0, 4), "Last 7 days: 84k tokens · $0.50 est. (incomplete: 4 unreported runs)"},
		{"subscription runs with dollars", usage(1, 2, 4, 8, 12.346, 5, 0), "Last 7 days: 15 tokens · $12.35 est. (incomplete: 5 subscription runs)"},
		{"unreported only, no dollars", usage(500, 0, 0, 0, 0, 0, 2), "Last 7 days: 500 tokens"},
		{"zero usage", apitypes.SelfUsageDTO{}, "Last 7 days: 0 tokens"},
		{"sub-cent cost is not a fake zero", usage(1000, 0, 0, 0, 0.004, 0, 0), "Last 7 days: 1k tokens"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := homeStatLine(c.u); got != c.want {
				t.Fatalf("stat = %q, want %q", got, c.want)
			}
		})
	}
	// The tokens sum all four components (web/src/lib/usageByUser.ts breakdown).
	for name, u := range map[string]apitypes.SelfUsageDTO{
		"input":         usage(1_000_000, 0, 0, 0, 0, 0, 0),
		"cache read":    usage(0, 1_000_000, 0, 0, 0, 0, 0),
		"cache created": usage(0, 0, 1_000_000, 0, 0, 0, 0),
		"output":        usage(0, 0, 0, 1_000_000, 0, 0, 0),
	} {
		if got := homeStatLine(u); got != "Last 7 days: 1M tokens" {
			t.Errorf("%s only: %q", name, got)
		}
	}
}

func TestHomeStatLineIsOneContextBlockAtTheTop(t *testing.T) {
	d := homeExample1()
	d.Usage.Last7SubscriptionRunCount, d.Usage.Last7UnreportedRunCount = 2, 1
	raw := rawBlocks(t, homeBlocks(d, homeBase, nil))
	els := raw[1]["elements"].([]any)
	if len(els) != 1 || textOf(els[0]) != (homeEl{"plain_text", "Last 7 days: 1.2M tokens · $4.20 est. (incomplete: 2 subscription, 1 unreported runs)"}) {
		t.Fatalf("stat block = %v", raw[1])
	}
}

// ---- untrusted text ----------------------------------------------------------------------

func TestHomeHostileTextNeverReachesMrkdwn(t *testing.T) {
	hostile := func(name string) string { return "<!channel> <@U123> <https://evil.example|" + name + "> " + name }
	secret := "glpat-" + "ABCDEFGHIJKLMNOPQRST"
	title := homeEnded(1, "failed", homeRead.Add(-time.Hour), func(d *apitypes.RunListItemDTO) {
		d.IssueTitle, d.RepoPath = hostile("title")+" "+secret, hostile("repo")
		d.FailureReason = sp(hostile("failure") + " " + secret)
	})
	live := homeLive(2, 50)
	live.IssueTitle, live.RepoPath = hostile("livetitle"), hostile("liverepo")
	gate := homeGate(3, 1)
	gate.IssueTitle, gate.RepoPath = hostile("gatetitle"), hostile("gaterepo")
	ask := homeAsk(4)
	ask.IssueTitle, ask.RepoPath = hostile("asktitle"), hostile("askrepo")
	chat := homeItem(5, "running")
	chat.IssueIID, chat.IssueTitle, chat.Title = nil, "", sp(hostile("chattitle"))

	blocks := homeBlocks(HomeData{Decisions: []apitypes.RunListItemDTO{gate, ask}, Runs: []apitypes.RunListItemDTO{title, live, gate, ask, chat}, ReadAt: homeRead}, homeBase, nil)
	e := emittedText(t, blocks)
	for _, m := range e.mrkdwn {
		for _, bad := range []string{"<!channel>", "<@U123>", "evil.example", secret} {
			if strings.Contains(m, bad) {
				t.Errorf("mrkdwn %q carries untrusted %q", m, bad)
			}
		}
	}
	all := e.all()
	if strings.Contains(all, secret) {
		t.Errorf("a credential reached the view: %q", all)
	}
	for _, field := range []string{"title", "repo", "failure", "livetitle", "liverepo", "gatetitle", "gaterepo", "asktitle", "askrepo", "chattitle"} {
		found := false
		for _, p := range e.plain {
			found = found || strings.Contains(p, field)
		}
		if !found {
			t.Errorf("hostile %s never reached a plain_text, so its handling is untested", field)
		}
	}
	// Every row line is plain_text.
	for name, s := range parseHome(t, blocks) {
		for _, r := range s.Rows {
			if r.LineTy != "plain_text" {
				t.Errorf("%s row %q is %s", name, r.Line, r.LineTy)
			}
		}
	}
	homeGolden(t, "hostile_text", blocks)
}

func TestHomeHostileTextIsBounded(t *testing.T) {
	long := strings.Repeat("é", 500) // multi-byte: the cut must not split a rune
	d := homeEnded(1, "failed", homeRead.Add(-time.Hour), func(d *apitypes.RunListItemDTO) {
		d.IssueTitle, d.RepoPath, d.FailureReason = long, long, sp(long)
	})
	s := parseHome(t, homeBlocks(HomeData{Runs: []apitypes.RunListItemDTO{d}, ReadAt: homeRead}, homeBase, nil))["finished"]
	row := s.Rows[0]
	parts := strings.Split(row.Line, " · ") // glyph and word, repo#iid, title
	if len(parts) != 3 {
		t.Fatalf("row = %q", row.Line)
	}
	repo := parts[1][:strings.LastIndex(parts[1], "#")]
	if n := utf8.RuneCountInString(parts[2]); n != homeTitleMax || !strings.HasSuffix(parts[2], "…") || !utf8.ValidString(parts[2]) {
		t.Errorf("title bound = %d runes, want %d ending in an ellipsis", n, homeTitleMax)
	}
	if n := utf8.RuneCountInString(repo); n != homeTitleMax || !strings.HasSuffix(repo, "…") || !utf8.ValidString(repo) {
		t.Errorf("repo bound = %d runes, want %d ending in an ellipsis", n, homeTitleMax)
	}
	var reason string
	for _, el := range row.Ctx {
		if el.Type == "plain_text" {
			reason = el.Text
		}
	}
	if utf8.RuneCountInString(reason) != 120 || !strings.HasSuffix(reason, "…") || !utf8.ValidString(reason) {
		t.Errorf("failure reason = %d runes %q, want 120 ending in an ellipsis", utf8.RuneCountInString(reason), reason)
	}
	homeGolden(t, "hostile_long", homeBlocks(HomeData{Runs: []apitypes.RunListItemDTO{d}, ReadAt: homeRead}, homeBase, nil))
}

func TestHomeHostileMRURLs(t *testing.T) {
	secret := "glpat-" + "ABCDEFGHIJKLMNOPQRST"
	cases := []struct {
		name, url string
		link      bool   // the element carries a link
		label     bool   // the element exists (a label alone, or a link)
		wantLink  string // the exact link element, when link
	}{
		{"clean", "https://github.com/acme/api/pull/12", true, true, "🔀 <https://github.com/acme/api/pull/12|PR #12>"},
		{"credential in the query", "https://github.com/acme/api/pull/12?private_token=" + secret, false, true, ""},
		{"credential in the path", "https://github.com/acme/api/pull/" + secret, false, true, ""},
		{"a pipe and a label of its own", "https://evil.example/x|Click here", true, true, "🔀 <https://evil.example/x%7CClick%20here|PR #12>"},
		{"plain http", "http://github.com/acme/api/pull/12", false, false, ""},
		{"a newline", "https://github.com/acme/api/pull/12\nhttps://evil.example/phish", false, false, ""},
		{"userinfo", "https://user:pw@github.com/acme/api/pull/12", false, false, ""},
		{"javascript", "javascript:alert(1)", false, false, ""},
		{"angle brackets", "https://github.com/acme/api/pull/12?a=<b>", false, false, ""},
		{"a format rune", "https://github.com/acme/api/pull/1?a=x\u202ey", false, false, ""},
	}
	var runs []apitypes.RunListItemDTO
	for i, c := range cases {
		runs = append(runs, homeEnded(i+1, "completed", homeRead.Add(-time.Duration(i+1)*time.Minute), func(d *apitypes.RunListItemDTO) {
			d.MrWebURL, d.MrIID = sp(c.url), i64p(12)
		}))
	}
	blocks := homeBlocks(HomeData{Runs: runs, ReadAt: homeRead}, homeBase, nil)
	homeGolden(t, "hostile_mr", blocks)
	s := parseHome(t, blocks)["finished"]
	for i, c := range cases {
		var mr string
		for _, el := range s.Rows[i].Ctx {
			if strings.HasPrefix(el.Text, "🔀") {
				mr = el.Text
			}
		}
		switch {
		case !c.label && mr != "":
			t.Errorf("%s: an unsafe URL produced %q", c.name, mr)
		case c.label && !c.link && mr != "🔀 PR #12":
			t.Errorf("%s: want the label alone, got %q", c.name, mr)
		case c.link && mr != c.wantLink:
			t.Errorf("%s: element = %q, want %q", c.name, mr, c.wantLink)
		}
		if strings.Contains(mr, secret) {
			t.Errorf("%s: the credential reached the element: %q", c.name, mr)
		}
	}
	if raw, _ := json.Marshal(blocks); strings.Contains(string(raw), secret) {
		t.Error("a credential-bearing MR URL reached the view JSON")
	}
}

// The Home applies the card's one link rule: for every URL both agree.
func TestHomeMRLinkIsTheCardsRule(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/acme/api/pull/4744", "http://github.com/x", "javascript:alert(1)", "https://", "https://u@evil.example/x",
		"https://ok.example/a|b>c", "//github.com/x", "", "https://ok.example/ x", "https://ok.example/a\nb",
	} {
		rc := cardRC()
		rc.MrWebUrl = pgtype.Text{String: raw, Valid: raw != ""}
		rc.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
		rc.WebUrl = ""
		item := homeItem(1, "completed")
		item.ForgeType = rc.ForgeType
		if raw != "" {
			item.MrWebURL = sp(raw)
		}
		item.MrIID = i64p(4744)
		cu, cl := cardMRLink(rc)
		hu, hl := mrLinkOf(mrFactsOfDTO(item.RunDTO))
		if cu != hu || cl != hl {
			t.Errorf("%q: card (%q, %q) vs home (%q, %q)", raw, cu, cl, hu, hl)
		}
	}
	// The labels follow the forge's vocabulary.
	for forge, want := range map[string]string{"github": "PR #7", "forgejo": "PR #7", "gitlab": "MR !7", "": "MR !7"} {
		item := homeItem(1, "completed")
		item.ForgeType, item.MrWebURL, item.MrIID = forge, sp("https://forge.example/pr/7"), i64p(7)
		if _, label := mrLinkOf(mrFactsOfDTO(item.RunDTO)); label != want {
			t.Errorf("forge %q label = %q, want %q", forge, label, want)
		}
	}
	// The card's rebuild of a GitLab URL needs a repo web url, which only its row has.
	rc := cardRC()
	rc.ForgeType, rc.MrIid, rc.WebUrl = "gitlab", pgtype.Int8{Int64: 7, Valid: true}, "https://gitlab.example/acme/api/"
	if u, l := cardMRLink(rc); u != "https://gitlab.example/acme/api/-/merge_requests/7" || l != "MR !7" {
		t.Errorf("card rebuild = %q %q", u, l)
	}
	item := homeItem(1, "completed")
	item.ForgeType, item.MrIID = "gitlab", i64p(7)
	if u, l := mrLinkOf(mrFactsOfDTO(item.RunDTO)); u != "" || l != "" {
		t.Errorf("a run with no persisted url must show no link on the home: %q %q", u, l)
	}
}

// ---- links and buttons -------------------------------------------------------------------

func TestHomeThreadLinks(t *testing.T) {
	d := HomeData{ReadAt: homeRead,
		Decisions: []apitypes.RunListItemDTO{homeGate(1, 1)},
		Runs: []apitypes.RunListItemDTO{
			homeLive(2, 40),
			homeLive(3, 40),
			homeEnded(4, "completed", homeRead.Add(-time.Hour)),
			homeLive(5, 40),
			homeLive(6, 40),
			homeLive(7, 40),
		},
	}
	links := map[uuid.UUID]string{ //nolint:gosec // G101: hostile thread-link fixtures (a userinfo URL, a split token) the renderer must reject, not credentials.
		homeUUID(1): "https://acme.slack.com/archives/D1/p100",
		homeUUID(2): "https://acme.slack.com/archives/D1/p200",
		homeUUID(3): "http://acme.slack.com/archives/D1/p300", // not https: the web link
		homeUUID(4): "https://acme.slack.com/archives/D1/p400",
		homeUUID(5): "javascript:alert(1)",
		homeUUID(6): "https://u:pw@acme.slack.com/archives/D1/p600",
		homeUUID(7): "https://acme.slack.com/archives/D1/p700?token=" + "glpat-" + "ABCDEFGHIJKLMNOPQRST", // a credential: the web link
		homeUUID(9): "https://acme.slack.com/archives/D1/p900",                                            // not in the view
	}
	blocks := homeBlocks(d, homeBase, links)
	homeGolden(t, "thread_links", blocks)
	s := parseHome(t, blocks)
	want := map[string]homeBtn{
		"1": {"Open thread", "https://acme.slack.com/archives/D1/p100", "slack_home_open"},
		"2": {"Open thread", "https://acme.slack.com/archives/D1/p200", "slack_home_open"},
		"3": {"Open in uzi", "https://uzi.example.com/runs/" + homeID(3), "slack_home_open"},
		"4": {"Open thread", "https://acme.slack.com/archives/D1/p400", "slack_home_open"},
		"5": {"Open in uzi", "https://uzi.example.com/runs/" + homeID(5), "slack_home_open"},
		"6": {"Open in uzi", "https://uzi.example.com/runs/" + homeID(6), "slack_home_open"},
		"7": {"Open in uzi", "https://uzi.example.com/runs/" + homeID(7), "slack_home_open"},
	}
	for _, sec := range []string{"waiting", "running", "finished"} {
		for _, r := range s[sec].Rows {
			n := titlesIn(&homeSecView{Rows: []*homeRowView{r}})[0]
			if *r.Button != want[n] {
				t.Errorf("run %s button = %+v, want %+v", n, *r.Button, want[n])
			}
		}
	}
	// With no map (the first milestone) every row links to the web.
	for _, r := range parseHome(t, homeBlocks(d, homeBase, nil))["running"].Rows {
		if r.Button.Label != "Open in uzi" || !strings.HasPrefix(r.Button.URL, "https://uzi.example.com/runs/") {
			t.Errorf("no thread links: %+v", r.Button)
		}
	}
}

func TestHomeButtonsAreURLButtonsWithTheHomeActionID(t *testing.T) {
	if ActionHomeOpen != "slack_home_open" {
		t.Fatalf("ActionHomeOpen = %q", ActionHomeOpen)
	}
	d := homeExample1()
	d.Runs = append(d.Runs, homeAsk(4))
	d.Decisions = append(d.Decisions, homeAsk(4))
	views := map[string][]slack.Block{
		"populated": homeBlocks(d, homeBase+"/", map[uuid.UUID]string{homeUUID(2): "https://acme.slack.com/archives/D1/p2"}),
		"link":      homeLinkBlocks(homeBase),
		"blank":     homeBlankBlocks(homeBase),
	}
	for name, blocks := range views {
		n := 0
		for _, m := range rawBlocks(t, blocks) {
			walk(m, func(o map[string]any) {
				if o["type"] != "button" {
					return
				}
				n++
				if o["action_id"] != "slack_home_open" {
					t.Errorf("%s: button action id %v", name, o["action_id"])
				}
				if u, _ := o["url"].(string); !strings.HasPrefix(u, "https://uzi.example.com/") && !strings.HasPrefix(u, "https://acme.slack.com/") || strings.Contains(u, "//runs") {
					t.Errorf("%s: button url %q", name, u)
				}
				if _, has := o["value"]; has {
					t.Errorf("%s: a URL button carries a value: %v", name, o)
				}
			})
		}
		if n == 0 {
			t.Errorf("%s: no buttons", name)
		}
	}
	// A base the operator did not set, or a malformed one, leaves the rows without buttons rather
	// than sending Slack a URL it would reject.
	for _, base := range []string{"", "   ", "javascript:alert(1)", "ftp://uzi.example.com", "https://uzi.example.com/a b", "not a url"} {
		raw, err := json.Marshal(homeBlocks(homeExample1(), base, nil))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"button"`) || strings.Contains(string(raw), `"url"`) {
			t.Errorf("base %q: a button or url was emitted: %s", base, raw)
		}
	}
}

func TestHomeBaseURLIsEscapedWhereItLandsInMrkdwn(t *testing.T) {
	d := HomeData{Runs: nil, ReadAt: homeRead}
	for i := 1; i <= 11; i++ {
		d.Runs = append(d.Runs, homeLive(i, 10))
	}
	s := parseHome(t, homeBlocks(d, "https://uzi.example.com/a?x=1&y=<2>", nil))["running"]
	if s.Overflow == nil || s.Overflow.Text != "<https://uzi.example.com/a?x=1&amp;y=&lt;2&gt;/runs|…and 1 more>" {
		t.Fatalf("overflow = %+v", s.Overflow)
	}
	// A pipe would end the link early: the line is plain text instead.
	s = parseHome(t, homeBlocks(d, "https://uzi.example.com/a|b", nil))["running"]
	if s.Overflow == nil || s.Overflow.Type != "plain_text" || s.Overflow.Text != "…and 1 more" {
		t.Fatalf("overflow with a pipe in the base = %+v", s.Overflow)
	}
	// With no base the line is plain text.
	s = parseHome(t, homeBlocks(d, "", nil))["running"]
	if s.Overflow == nil || s.Overflow.Type != "plain_text" {
		t.Fatalf("overflow with no base = %+v", s.Overflow)
	}
}

// ---- the static views --------------------------------------------------------------------

func TestHomeStaticViews(t *testing.T) {
	link, blank := homeLinkBlocks(homeBase), homeBlankBlocks(homeBase)
	homeGolden(t, "link", link)
	homeGolden(t, "blank", blank)

	for name, c := range map[string]struct {
		blocks []slack.Block
		text   string
		button string
		url    string
	}{
		"link":  {link, "Link your uzi account in uzi → Settings → Notifications to see your runs here.", "Open uzi settings", "https://uzi.example.com/settings"},
		"blank": {blank, "Your uzi Home is updating.", "Open uzi", "https://uzi.example.com/runs"},
	} {
		raw := rawBlocks(t, c.blocks)
		if len(raw) != 3 || raw[0]["type"] != "header" || textOf(raw[0]["text"]).Text != "Your uzi" {
			t.Fatalf("%s: blocks = %v", name, raw)
		}
		if got := textOf(raw[1]["text"]); got != (homeEl{"plain_text", c.text}) {
			t.Errorf("%s: text = %+v, want %q", name, got, c.text)
		}
		btn := raw[2]["elements"].([]any)[0].(map[string]any)
		if textOf(btn["text"]).Text != c.button || btn["url"] != c.url || btn["action_id"] != "slack_home_open" {
			t.Errorf("%s: button = %v", name, btn)
		}
	}
	// No per-user data: the views do not depend on anything but the base.
	if a, b := homeFingerprint(homeLinkBlocks(homeBase)), homeFingerprint(homeBlankBlocks(homeBase)); a == b || a == "" || b == "" {
		t.Errorf("the link and blank views must differ: %q %q", a, b)
	}
	for name, blocks := range map[string][]slack.Block{"link": homeLinkBlocks(""), "blank": homeBlankBlocks("")} {
		if raw, _ := json.Marshal(blocks); strings.Contains(string(raw), `"button"`) {
			t.Errorf("%s with no base still has a button: %s", name, raw)
		}
	}
	for _, blocks := range [][]slack.Block{link, blank} {
		if all := emittedText(t, blocks).all(); strings.Contains(all, "Last 7 days") || strings.Contains(all, "Running") || strings.Contains(all, "acme") {
			t.Errorf("a static view carries run data: %q", all)
		}
	}
}

// ---- the fingerprint ---------------------------------------------------------------------

func TestHomeFingerprintIgnoresReadTimeAndTheNonceStamp(t *testing.T) {
	d := homeExample1()
	a := homeBlocks(d, homeBase, nil)
	later := d
	later.ReadAt = d.ReadAt.Add(7 * time.Minute) // r3 finished 3 h ago: no run crosses the window
	b := homeBlocks(later, homeBase, nil)

	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if bytes.Equal(ja, jb) || !strings.Contains(string(jb), "Updated") {
		t.Fatal("the views must differ in the Updated stamp, or the test proves nothing")
	}
	if fa, fb := homeFingerprint(a), homeFingerprint(b); fa == "" || fa != fb {
		t.Fatalf("a different read time changed the fingerprint: %q vs %q", fa, fb)
	}

	// The poster's stamp replaces the first block's id and nothing else.
	want := homeFingerprint(a)
	for _, nonce := range []string{"0123456789abcdef", "ffffffffffffffff", "n"} {
		stamped, err := stampHomeNonce(a, nonce)
		if err != nil {
			t.Fatal(err)
		}
		if raw := rawBlocks(t, stamped); raw[0]["block_id"] != nonce || len(raw) != len(a) {
			t.Fatalf("stamped view = %v", raw[0])
		}
		if got := homeFingerprint(stamped); got != want {
			t.Fatalf("nonce %q changed the fingerprint", nonce)
		}
	}
	// A zero read time has no stamp at all.
	zero := d
	zero.ReadAt = time.Time{}
	for _, m := range rawBlocks(t, homeBlocks(zero, homeBase, nil)) {
		if m["block_id"] == "home_updated" {
			t.Fatal("an Updated stamp for a read with no time")
		}
	}
}

// decisionEdit applies edit to homeExample1's decision in both reads (Decisions[0] and Runs[0]).
func decisionEdit(edit func(*apitypes.RunListItemDTO)) func(*HomeData) {
	return func(d *HomeData) {
		edit(&d.Decisions[0])
		edit(&d.Runs[0])
	}
}

func TestHomeFingerprintChangesWithAnyVisibleDatum(t *testing.T) {
	base := homeExample1()
	want := homeFingerprint(homeBlocks(base, homeBase, nil))
	clone := func(edit func(*HomeData)) HomeData {
		d := base
		d.Decisions = append([]apitypes.RunListItemDTO(nil), base.Decisions...)
		d.Runs = append([]apitypes.RunListItemDTO(nil), base.Runs...)
		edit(&d)
		return d
	}
	mutations := map[string]func(*HomeData){
		// The decision is run 1, also Runs[0]: the Runs row is what Waiting renders (#4930), so
		// the edit is made in both reads.
		"decision title": decisionEdit(func(r *apitypes.RunListItemDTO) { r.IssueTitle = "Other title" }),
		"gate revision":  decisionEdit(func(r *apitypes.RunListItemDTO) { r.GateRevision = 2 }),
		"waiting since":  decisionEdit(func(r *apitypes.RunListItemDTO) { r.StatusSince = tp(homeRead.Add(-13 * time.Minute)) }),
		"decision kind":  decisionEdit(func(r *apitypes.RunListItemDTO) { r.Status = "awaiting_input" }),
		"more decisions": func(d *HomeData) { d.MoreDecisions = true },
		"percent": func(d *HomeData) {
			d.Runs[1].Progress = &apitypes.RunProgress{State: "percent", Pct: ip(47), MilestoneDone: 2, MilestoneTotal: 5}
		},
		"running status":    func(d *HomeData) { d.Runs[1].Status = "paused" },
		"running milestone": func(d *HomeData) { d.Runs[1].MilestonesCompleted = []string{"M1", "M2", "M3"} },
		"running health":    func(d *HomeData) { d.Runs[1].Health = healthSlow },
		"finished outcome":  func(d *HomeData) { d.Runs[2].Status = "failed"; d.Runs[2].FailureReason = sp("boom") },
		"finished time":     func(d *HomeData) { d.Runs[2].FinishedAt = tp(homeRead.Add(-4 * time.Hour)) },
		"pr link":           func(d *HomeData) { d.Runs[2].MrWebURL = sp("https://github.com/acme/api/pull/13") },
		"another run":       func(d *HomeData) { d.Runs = append(d.Runs, homeLive(9, 10)) },
		"tokens":            func(d *HomeData) { d.Usage.Last7Days.OutputTokens += 50_000 },
		"cost":              func(d *HomeData) { d.Usage.Last7Days.CostUSD = 4.3 },
		"subscription runs": func(d *HomeData) { d.Usage.Last7SubscriptionRunCount = 1 },
		"unreported runs":   func(d *HomeData) { d.Usage.Last7UnreportedRunCount = 1 },
	}
	for name, m := range mutations {
		if got := homeFingerprint(homeBlocks(clone(m), homeBase, nil)); got == want {
			t.Errorf("changing %s did not change the fingerprint", name)
		}
	}
	// The thread link and the base are visible too.
	if homeFingerprint(homeBlocks(base, homeBase, map[uuid.UUID]string{homeUUID(2): "https://acme.slack.com/archives/D1/p2"})) == want {
		t.Error("a thread link did not change the fingerprint")
	}
	if homeFingerprint(homeBlocks(base, "https://other.example.com", nil)) == want {
		t.Error("the base URL did not change the fingerprint")
	}
	// Unchanged data renders the same fingerprint every time.
	if got := homeFingerprint(homeBlocks(clone(func(*HomeData) {}), homeBase, nil)); got != want {
		t.Error("a render of the same data changed the fingerprint")
	}
}

func TestHomeFingerprintHandlesNil(t *testing.T) {
	a, b := homeFingerprint(nil), homeFingerprint([]slack.Block{})
	if a == "" || b == "" {
		t.Fatalf("empty block lists must still fingerprint: %q %q", a, b)
	}
}

// ---- the DTO / run-context parity ---------------------------------------------------------

type parityCase struct {
	name     string
	rc       func(*store.GetSlackRunContextRow)
	dto      func(*apitypes.RunDTO)
	pp       *publicationPark
	revising bool
	emoji    string
	label    string
	held     string
}

func parityCases() []parityCase {
	since := time.Date(2026, 11, 29, 14, 10, 0, 0, time.UTC)
	retry := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	tok, rtok := dateToken(since), dateToken(retry)
	rcHold := func(reason string) func(*store.GetSlackRunContextRow) {
		return func(rc *store.GetSlackRunContextRow) { rc.HoldReason = pgtype.Text{String: reason, Valid: true} }
	}
	dHold := func(reason string) func(*apitypes.RunDTO) {
		return func(d *apitypes.RunDTO) { d.HoldReason = sp(reason) }
	}
	status := func(s string) (func(*store.GetSlackRunContextRow), func(*apitypes.RunDTO)) {
		return func(rc *store.GetSlackRunContextRow) { rc.Status = s }, func(d *apitypes.RunDTO) { d.Status = s }
	}
	both := func(s string, rcx func(*store.GetSlackRunContextRow), dx func(*apitypes.RunDTO)) (func(*store.GetSlackRunContextRow), func(*apitypes.RunDTO)) {
		rs, ds := status(s)
		return func(rc *store.GetSlackRunContextRow) {
				rs(rc)
				if rcx != nil {
					rcx(rc)
				}
			}, func(d *apitypes.RunDTO) {
				ds(d)
				if dx != nil {
					dx(d)
				}
			}
	}
	var cases []parityCase
	add := func(name, st string, rcx func(*store.GetSlackRunContextRow), dx func(*apitypes.RunDTO), pp *publicationPark, revising bool, emoji, label, held string) {
		r, d := both(st, rcx, dx)
		cases = append(cases, parityCase{name, r, d, pp, revising, emoji, label, held})
	}
	add("queued", "queued", nil, nil, nil, false, "⏳", "Queued", "Waiting for a free worker · queued since "+tok)
	add("queued without a time", "queued", func(rc *store.GetSlackRunContextRow) { rc.StatusSince = pgtype.Timestamptz{} },
		func(d *apitypes.RunDTO) { d.StatusSince = nil }, nil, false, "⏳", "Queued", "Waiting for a free worker")
	add("running", "running", nil, nil, nil, false, "▶️", "Running", "")
	add("claimed", "claimed", nil, nil, nil, false, "▶️", "Running", "")
	add("gate", "awaiting_approval", func(rc *store.GetSlackRunContextRow) { rc.GateRevision = 2 }, func(d *apitypes.RunDTO) { d.GateRevision = 2 },
		nil, false, "⏸️", "Needs your approval", "Revision 2 · waiting since "+tok+" · review it in the thread ↓")
	add("gate without a revision", "awaiting_approval", nil, nil, nil, false, "⏸️", "Needs your approval", "Plan waiting · waiting since "+tok+" · review it in the thread ↓")
	add("revising gate", "awaiting_approval", func(rc *store.GetSlackRunContextRow) { rc.GateRevision = 2 },
		func(d *apitypes.RunDTO) { d.GateRevision, d.IsRevising = 2, true }, nil, true, "⏸️", "Needs your approval", "Re-planning after your feedback")
	add("question", "awaiting_input", nil, nil, nil, false, "❓", "Needs your answer", "A question · asked "+tok+" · answer in the thread ↓")
	add("followup", "awaiting_followup", nil, nil, nil, false, "💬", "Awaiting your follow-up", "")
	add("limit wait, timed, paused twice", "limit_wait",
		func(rc *store.GetSlackRunContextRow) {
			rc.RetryNotBefore, rc.LimitWaitCount = pgtype.Timestamptz{Time: retry, Valid: true}, 2
		},
		func(d *apitypes.RunDTO) { d.RetryNotBefore, d.LimitWaitCount = tp(retry), 2 },
		nil, false, "⏸️", "Paused · usage limit", "Claude limit reached (pause 2). Retry eligible at "+rtok)
	add("limit wait, untimed, codex", "limit_wait", nil, func(d *apitypes.RunDTO) { d.Harness = "codex" }, nil, false, "⏸️", "Paused · usage limit", "Codex limit reached")
	add("limit wait, unknown harness", "limit_wait", nil, func(d *apitypes.RunDTO) { d.Harness = "" }, nil, false, "⏸️", "Paused · usage limit", "Usage limit reached")
	add("gateway limit, timed", "limit_wait",
		func(rc *store.GetSlackRunContextRow) {
			rc.RateLimitType = pgtype.Text{String: "provider_gateway_limit", Valid: true}
			rc.RetryNotBefore = pgtype.Timestamptz{Time: retry, Valid: true}
		},
		func(d *apitypes.RunDTO) { d.RateLimitType, d.RetryNotBefore = sp("provider_gateway_limit"), tp(retry) },
		nil, false, "⏸️", "Waiting · provider gateway rate limit",
		"Your provider's gateway is rate limiting; retrying <!date^1795968000^{time}|16:00 UTC>")
	add("gateway limit, owner wait", "limit_wait",
		func(rc *store.GetSlackRunContextRow) {
			rc.RateLimitType, rc.LimitWaitCount = pgtype.Text{String: "provider_gateway_limit", Valid: true}, 4
		},
		func(d *apitypes.RunDTO) { d.RateLimitType, d.LimitWaitCount = sp("provider_gateway_limit"), 4 },
		nil, false, "⏸️", "Waiting · provider gateway rate limit",
		"Your provider's gateway is rate limiting; waiting for you to resume from the run page or `uzi run resume "+cardRunID.String()+"` (pause 4)")
	add("paused by the owner", "paused", nil, nil, nil, false, "", "paused", "")
	rs, ds := rcHold("iteration_budget_exhausted"), dHold("iteration_budget_exhausted")
	add("iteration hold", "paused", rs, ds, nil, false, "⚠️", "Iteration limit reached", "")
	rs, ds = rcHold("provider_unavailable"), dHold("provider_unavailable")
	add("provider hold", "paused", rs, ds, nil, false, "⚠️", "Needs your attention · provider unavailable", "")
	rs, ds = rcHold("weekly_reserve"), dHold("weekly_reserve")
	add("weekly reserve", "paused", rs, ds, nil, false, "⏸️", "Paused · weekly usage reserve", "")
	rs, ds = rcHold("something_new"), dHold("something_new")
	add("an unknown hold", "paused", rs, ds, nil, false, "", "paused", "")
	// recov is a recovery park of the given cause on both sides, with an optional retry stamp, publication
	// phase and publication hold reason.
	recov := func(cause string, retryAt *time.Time, phase, holdReason string) (func(*store.GetSlackRunContextRow), func(*apitypes.RunDTO)) {
		return func(rc *store.GetSlackRunContextRow) {
				if cause != "" {
					rc.RecoveryWaitCause = pgtype.Text{String: cause, Valid: true}
				}
				if retryAt != nil {
					rc.RecoveryRetryNotBefore = pgtype.Timestamptz{Time: *retryAt, Valid: true}
				}
			}, func(d *apitypes.RunDTO) {
				if cause != "" {
					d.RecoveryWaitCause = sp(cause)
				}
				if retryAt != nil {
					d.RecoveryRetryNotBefore = tp(*retryAt)
				}
				if phase != "" {
					d.RecoveryWaitPhase = sp(phase)
				}
				if holdReason != "" {
					d.PublicationHoldReason = sp(holdReason)
				}
			}
	}
	const park = "Publishing paused · forge unreachable · retrying automatically · next retry "
	add("recovery, untyped", "recovery_wait", nil, nil, nil, false, "🔄", "Recovering", "")
	rcx, dx := recov("worker_lost", &retry, "", "")
	add("recovery, timed", "recovery_wait", rcx, dx, nil, false, "🔄", "Recovering", "Retry eligible at "+rtok)
	rcx, dx = recov("anthropic_spend_limit", nil, "", "")
	add("spend limit hold", "recovery_wait", rcx, dx, nil, false, "⚠️", "Needs your attention · API spend limit", "")
	rcx, dx = recov("provider_outage", &retry, "", "")
	add("provider outage", "recovery_wait", rcx, dx, nil, false, "🔄", "Recovering · provider outage", "Retry eligible at "+rtok)
	rcx, dx = recov("forge_unreachable", &retry, "publication", "")
	add("publication park, timed", "recovery_wait", rcx, dx, &publicationPark{}, false, "🔄", "Recovering", park+rtok)
	rcx, dx = recov("forge_unreachable", nil, "publication", "publication_source_unavailable")
	add("publication hold", "recovery_wait", rcx, dx,
		&publicationPark{hold: true, reason: "publication_source_unavailable"}, false, "🔄", "Recovering", "The unpublished work is not available")
	rcx, dx = recov("forge_unreachable", nil, "publication", "")
	add("publication hold without a reason", "recovery_wait", rcx, dx, &publicationPark{hold: true}, false, "🔄", "Recovering", "No hold reason was reported")
	// A forge park met before the run published anything is not a publication park.
	rcx, dx = recov("forge_unreachable", &retry, "", "")
	add("a forge park outside publication", "recovery_wait", rcx, dx, nil, false, "🔄", "Recovering", "Retry eligible at "+rtok)
	add("completed", "completed", nil, nil, nil, false, "✅", "Completed", "")
	add("failed", "failed", nil, nil, nil, false, "❌", "Failed", "")
	add("failed, needs landing", "failed",
		func(rc *store.GetSlackRunContextRow) {
			rc.FailOrigin = pgtype.Text{String: "workflow_scope_missing", Valid: true}
			rc.HasPreservedPatch = true
		},
		func(d *apitypes.RunDTO) { d.FailOrigin, d.LandingState = sp("workflow_scope_missing"), "needs_landing" },
		nil, false, "❌", "Failed — needs landing", "")
	add("failed, unrecoverable", "failed",
		func(rc *store.GetSlackRunContextRow) {
			rc.FailOrigin = pgtype.Text{String: "workflow_scope_missing", Valid: true}
		},
		func(d *apitypes.RunDTO) { d.FailOrigin, d.LandingState = sp("workflow_scope_missing"), "unrecoverable" },
		nil, false, "❌", "Failed", "")
	add("failed, stopped by the owner", "failed",
		func(rc *store.GetSlackRunContextRow) { rc.StopKind = pgtype.Text{String: "cancelled", Valid: true} },
		func(d *apitypes.RunDTO) { d.StopKind = sp("cancelled") }, nil, false, "🚫", "Cancelled", "")
	add("failed, plan rejected", "failed",
		func(rc *store.GetSlackRunContextRow) { rc.StopKind = pgtype.Text{String: "plan_rejected", Valid: true} },
		func(d *apitypes.RunDTO) { d.StopKind = sp("plan_rejected") }, nil, false, "🚫", "Stopped (plan rejected)", "")
	add("failed, an unknown stop kind", "failed",
		func(rc *store.GetSlackRunContextRow) { rc.StopKind = pgtype.Text{String: "auto_stopped", Valid: true} },
		func(d *apitypes.RunDTO) { d.StopKind = sp("auto_stopped") }, nil, false, "❌", "Failed", "")
	add("cancelled", "cancelled", nil, nil, nil, false, "🚫", "Cancelled", "")
	add("an unknown status", "future_state", nil, nil, nil, false, "", "future_state", "")
	return cases
}

func parityPair(c parityCase) (store.GetSlackRunContextRow, apitypes.RunDTO) {
	since := time.Date(2026, 11, 29, 14, 10, 0, 0, time.UTC)
	rc := cardRC()
	rc.StatusSince = ts(since)
	d := apitypes.RunDTO{ID: cardRunID.String(), Harness: "claude", StatusSince: tp(since)}
	c.rc(&rc)
	c.dto(&d)
	return rc, d
}

// The same run state read from the notifier's run-context row and from the API's run DTO gets the
// same glyph, word and held line.
func TestGlyphAndHeldLineAgreeBetweenRunContextAndDTO(t *testing.T) {
	for _, c := range parityCases() {
		t.Run(c.name, func(t *testing.T) {
			rc, d := parityPair(c)
			re, rl := statusGlyphOf(glyphFactsOfRow(rc))
			de, dl := statusGlyphOf(glyphFactsOfDTO(d))
			if re != c.emoji || rl != c.label {
				t.Errorf("row glyph = %q %q, want %q %q", re, rl, c.emoji, c.label)
			}
			if de != c.emoji || dl != c.label {
				t.Errorf("dto glyph = %q %q, want %q %q", de, dl, c.emoji, c.label)
			}
			if oe, ol := statusGlyph(rc); oe != re || ol != rl {
				t.Errorf("statusGlyph wrapper = %q %q, want %q %q", oe, ol, re, rl)
			}

			rowHeld := heldLineOf(parkFactsOfRow(rc, c.pp, d.Harness, c.revising))
			dtoHeld := heldLineOf(parkFactsOfDTO(d))
			if rowHeld != c.held {
				t.Errorf("row held line = %q, want %q", rowHeld, c.held)
			}
			if dtoHeld != c.held {
				t.Errorf("dto held line = %q, want %q", dtoHeld, c.held)
			}
		})
	}
}

// The held line of the card is the one line the shared function gives, for every status it speaks about.
func TestCardLinesComeFromTheSharedHeldLine(t *testing.T) {
	for _, c := range parityCases() {
		t.Run(c.name, func(t *testing.T) {
			rc, d := parityPair(c)
			// The card's own DTO says whether a re-plan is in flight through its progress state.
			d.Progress = &apitypes.RunProgress{State: "waiting"}
			if c.revising {
				d.Progress = &apitypes.RunProgress{State: "planning"}
			}
			v := projectCard(d, rc, c.pp, cardRead)
			var got string
			if len(v.Lines) > 0 {
				got = v.Lines[0]
			}
			if got != c.held {
				t.Errorf("card line = %q, want %q", got, c.held)
			}
		})
	}
}

// A run's status line on the Home (glyph and word, and the near-timeout flag) is the card's.
func TestHomeLiveGlyphIsTheCards(t *testing.T) {
	type c struct {
		name string
		rc   func(*store.GetSlackRunContextRow)
		dto  func(*apitypes.RunDTO)
		pp   *publicationPark
		want string
		// deadline is the near-timeout flag both paths must set: true only near the timeout (#4930).
		deadline bool
	}
	prog := func(state string) func(*apitypes.RunDTO) {
		return func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: state, MilestoneDone: 3, MilestoneTotal: 5}
		}
	}
	cases := []c{
		{"percent", nil, prog("percent"), nil, "▶️ Running", false},
		{"planning", nil, prog("planning"), nil, "🧭 Planning", false},
		{"stalled", nil, prog("stalled"), nil, "💤 Running · stalled", false},
		{"near timeout", func(rc *store.GetSlackRunContextRow) { rc.Health = healthSlow }, func(d *apitypes.RunDTO) { d.Health = healthSlow; prog("percent")(d) }, nil, "⏰ Running", true},
		{"owner pause", func(rc *store.GetSlackRunContextRow) { rc.Status = "paused" }, func(d *apitypes.RunDTO) { d.Status = "paused" }, nil, "⏸️ Paused", false},
		{"revising", func(rc *store.GetSlackRunContextRow) { rc.Status = "awaiting_approval" },
			func(d *apitypes.RunDTO) { d.Status, d.IsRevising = "awaiting_approval", true; prog("planning")(d) }, nil, "🧭 Revising the plan", false},
		{"publication hold", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.RecoveryWaitCause = "recovery_wait", pgtype.Text{String: "forge_unreachable", Valid: true}
		}, func(d *apitypes.RunDTO) {
			d.Status, d.RecoveryWaitCause, d.RecoveryWaitPhase = "recovery_wait", sp("forge_unreachable"), sp("publication")
			d.PublicationHoldReason = sp("publication_source_unavailable")
		}, &publicationPark{hold: true, reason: "publication_source_unavailable"}, "⚠️ Needs your attention · publishing held", false},
		{"plain gate", func(rc *store.GetSlackRunContextRow) { rc.Status = "awaiting_approval" },
			func(d *apitypes.RunDTO) { d.Status = "awaiting_approval"; prog("waiting")(d) }, nil, "⏸️ Needs your approval", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rc, d := cardRC(), cardDTO()
			d.ID = rc.ID.String()
			d.Status = rc.Status
			if c.rc != nil {
				c.rc(&rc)
			}
			if c.dto != nil {
				c.dto(&d)
			}
			v := projectCard(d, rc, c.pp, cardRead)
			if got := strings.TrimSpace(v.Emoji + " " + v.Label); got != c.want {
				t.Fatalf("card status line = %q, want %q", got, c.want)
			}
			if v.ShowDeadline != c.deadline {
				t.Fatalf("card deadline flag = %v, want %v", v.ShowDeadline, c.deadline)
			}
			emoji, label, deadline := liveGlyphOf(liveFactsOfDTO(d))
			if got := strings.TrimSpace(emoji + " " + label); got != c.want || deadline != c.deadline {
				t.Fatalf("home status line = %q (deadline %v), want %q (deadline %v)", got, deadline, c.want, c.deadline)
			}
		})
	}
}

func TestPublicationParkOfDTOIsThePublicationParkOfTheRow(t *testing.T) {
	d := apitypes.RunDTO{Status: "recovery_wait", RecoveryWaitCause: sp("forge_unreachable"), RecoveryWaitPhase: sp("publication")}
	if pp := publicationParkOfDTO(d); pp == nil || !pp.hold || pp.reason != "" {
		t.Fatalf("no retry stamp is an owner hold: %+v", pp)
	}
	d.RecoveryRetryNotBefore = tp(homeRead)
	if pp := publicationParkOfDTO(d); pp == nil || pp.hold {
		t.Fatalf("a retry stamp is a timed park: %+v", pp)
	}
	d.PublicationHoldReason = sp("publication_retry_exhausted")
	if pp := publicationParkOfDTO(d); pp == nil || !pp.hold || pp.reason != "publication_retry_exhausted" {
		t.Fatalf("a hold reason is an owner hold: %+v", pp)
	}
	for name, edit := range map[string]func(*apitypes.RunDTO){
		"another phase":  func(d *apitypes.RunDTO) { d.RecoveryWaitPhase = sp("clone") },
		"no phase":       func(d *apitypes.RunDTO) { d.RecoveryWaitPhase = nil },
		"another cause":  func(d *apitypes.RunDTO) { d.RecoveryWaitCause = sp("worker_lost") },
		"another status": func(d *apitypes.RunDTO) { d.Status = "running" },
	} {
		x := d
		edit(&x)
		if pp := publicationParkOfDTO(x); pp != nil {
			t.Errorf("%s: %+v", name, pp)
		}
	}
}

func TestHomeFirstBlockIsTheHeaderTheNonceIsStampedOn(t *testing.T) {
	for name, blocks := range map[string][]slack.Block{
		"populated": homeBlocks(homeExample1(), homeBase, nil),
		"empty":     homeBlocks(HomeData{}, homeBase, nil),
		"link":      homeLinkBlocks(homeBase),
		"blank":     homeBlankBlocks(homeBase),
	} {
		stamped, err := stampHomeNonce(blocks, "nonce1")
		if err != nil {
			t.Fatal(err)
		}
		first := rawBlocks(t, stamped)[0]
		if first["type"] != "header" || first["block_id"] != "nonce1" || textOf(first["text"]).Text != "Your uzi" {
			t.Errorf("%s: stamped first block = %v", name, first)
		}
		// Only the first block changes.
		a, b := rawBlocks(t, blocks), rawBlocks(t, stamped)
		for i := 1; i < len(a); i++ {
			ja, _ := json.Marshal(a[i])
			jb, _ := json.Marshal(b[i])
			if !bytes.Equal(ja, jb) {
				t.Errorf("%s: block %d changed by the stamp", name, i)
			}
		}
	}
}
