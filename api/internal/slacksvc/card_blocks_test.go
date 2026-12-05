package slacksvc

import (
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var updateCardGoldens = flag.Bool("update", false, "rewrite testdata/card_*.json")

const cardBase = "https://uzi.example.com"

func fixedNonce() string { return "n0nce" }

// renderGolden renders the view through cardBlocks and compares the marshalled JSON with
// testdata/card_<name>.json.
func renderGolden(t *testing.T, name string, v cardView) {
	t.Helper()
	blocks, fallback := cardBlocks(v, cardBase, fixedNonce)
	got, err := json.MarshalIndent(struct {
		Fallback string        `json:"fallback"`
		Blocks   []slack.Block `json:"blocks"`
	}{fallback, blocks}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "card_"+name+".json")
	if *updateCardGoldens {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := fs.ReadFile(os.DirFS("testdata"), "card_"+name+".json")
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("golden %s differs (run with -update to rewrite)\n--- got\n%s\n--- want\n%s", path, got, want)
	}
}

// cardGoldenCase is one golden case in both modes: the inputs of a card and its extension cap.
// view renders the details-on card (Compact false, the mode every existing golden pins) and
// compactView the compact one (issue #4952).
type cardGoldenCase struct {
	name         string
	rc           store.GetSlackRunContextRow
	dto          apitypes.RunDTO
	pp           *publicationPark
	cap          int
	planFallback bool
}

func (c cardGoldenCase) view() cardView {
	dto := c.dto
	dto.Status = c.rc.Status // the DTO and the run row describe one run
	v := withTestControls(projectCard(dto, c.rc, c.pp, cardRead), c.rc, c.cap)
	v.planFallback = c.planFallback
	return v
}

func (c cardGoldenCase) compactView() cardView {
	v := c.view()
	v.Compact = true
	return v
}

// cardGoldenTable is every golden case of the card renderer (the main table, the plan fallback,
// the extend cases and the sweep terminal cases), shared by the details-on goldens and the compact
// parity and property tests.
func cardGoldenTable() []cardGoldenCase {
	out := cardMainGoldenTable()
	pf := cardRCUsage(cardRC())
	out = append(out, cardGoldenCase{name: "plan_fallback", rc: pf, dto: cardDTO(), cap: cardTestCap, planFallback: true})
	out = append(out, extendGoldenTable()...)
	out = append(out, terminalSweepGoldenTable()...)
	return out
}

func cardMainGoldenTable() []cardGoldenCase {
	retry := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	since := time.Date(2026, 11, 29, 14, 10, 0, 0, time.UTC)
	finished := time.Date(2026, 11, 29, 14, 26, 0, 0, time.UTC)
	withUsage := func(rc store.GetSlackRunContextRow) store.GetSlackRunContextRow { return cardRCUsage(rc) }
	mr := func(rc *store.GetSlackRunContextRow) {
		rc.MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/4744", Valid: true}
		rc.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
	}
	lead := func(req, obs *string) func(*apitypes.RunDTO) {
		return func(d *apitypes.RunDTO) {
			d.LeadConfig = &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("implement", req, obs)}}
		}
	}
	cases := []struct {
		name string
		rc   func(*store.GetSlackRunContextRow)
		dto  func(*apitypes.RunDTO)
		pp   *publicationPark
	}{
		{"queued", func(rc *store.GetSlackRunContextRow) { rc.Status = "queued"; rc.StatusSince = ts(since) },
			func(d *apitypes.RunDTO) {
				*d = apitypes.RunDTO{Harness: "claude", QueueReason: sp("weekly_reserve"), Progress: &apitypes.RunProgress{State: "queued"}}
			}, nil},
		{"planning", nil, func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: "planning"}
			d.Milestones, d.MilestonesCompleted, d.MilestonesInProgress = nil, nil, nil
		}, nil},
		{"percent", nil, nil, nil},
		// An eval trial's card has no Cancel run button: its eval owns the run (PRD #4846).
		{"percent_eval_trial", func(rc *store.GetSlackRunContextRow) { rc.Kind = runkind.EvalTrial }, nil, nil},
		{"percent_with_pr", mr, nil, nil},
		{"usage_metered", nil, nil, nil},
		{"usage_subscription", nil, func(d *apitypes.RunDTO) { d.Usage.CostStatus = "subscription" }, nil},
		{"usage_unavailable", nil, func(d *apitypes.RunDTO) { d.Usage.CostStatus = "unreported" }, nil},
		{"usage_none", nil, func(d *apitypes.RunDTO) { d.Usage = nil }, nil},
		{"model_observed", nil, lead(sp("req-model"), sp("opus-5-5")), nil},
		{"model_configured", nil, lead(sp("opus-5-5"), nil), nil},
		{"model_harness_only", nil, lead(nil, nil), nil},
		{"near_deadline", func(rc *store.GetSlackRunContextRow) { rc.Health = healthSlow }, func(d *apitypes.RunDTO) {
			d.Progress.Pct, d.Progress.MilestoneDone = ip(84), 4
			d.MilestonesCompleted, d.MilestonesInProgress = []string{"M1", "M2", "M3", "M4"}, []string{"M5"}
			d.Progress.ActiveMilestoneID, d.BudgetUsedSeconds = "M5", ip(108*60+70)
		}, nil},
		{"gate", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.GateRevision, rc.StatusSince = "awaiting_approval", 2, ts(since)
		}, func(d *apitypes.RunDTO) { d.Progress = &apitypes.RunProgress{State: "waiting"} }, nil},
		// A revise leaves the run at awaiting_approval while the lead re-plans: the DTO's progress
		// state is planning, and the card must not ask for a review.
		{"revising", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.GateRevision, rc.StatusSince = "awaiting_approval", 2, ts(since)
		}, func(d *apitypes.RunDTO) { d.Progress = &apitypes.RunProgress{State: "planning"} }, nil},
		{"question", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.LatestQuestionItems, rc.StatusSince = "awaiting_input", 2, ts(since)
		}, func(d *apitypes.RunDTO) { d.Progress = &apitypes.RunProgress{State: "waiting"} }, nil},
		{"parked_timed", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.RecoveryWaitCause = "recovery_wait", pgtype.Text{String: "worker_lost", Valid: true}
			rc.RecoveryRetryNotBefore = ts(retry)
		}, nil, nil},
		{"parked_untimed", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.RecoveryWaitCause = "recovery_wait", pgtype.Text{String: "worker_lost", Valid: true}
		}, nil, nil},
		{"parked_publication_timed", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.RecoveryRetryNotBefore = "recovery_wait", ts(retry)
		}, nil, &publicationPark{}},
		{"parked_publication_hold", func(rc *store.GetSlackRunContextRow) { rc.Status = "recovery_wait" },
			nil, &publicationPark{hold: true, reason: "publication_source_unavailable"}},
		{"limit_wait", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.RetryNotBefore = "limit_wait", ts(retry)
		}, nil, nil},
		{"limit_wait_untimed", func(rc *store.GetSlackRunContextRow) { rc.Status = "limit_wait" }, nil, nil},
		{"stalled", func(rc *store.GetSlackRunContextRow) { rc.Health = healthStalled }, func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: "stalled", MilestoneDone: 3, MilestoneTotal: 5, ActiveMilestoneID: "M4"}
			d.MilestonesCompleted, d.MilestonesInProgress = []string{"M1", "M2", "M3"}, []string{"M4"}
		}, nil},
		{"paused", func(rc *store.GetSlackRunContextRow) { rc.Status = "paused" }, nil, nil},
		{"held_iteration", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.HoldReason = "paused", pgtype.Text{String: "iteration_budget_exhausted", Valid: true}
		}, nil, nil},
		{"held_provider", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.HoldReason = "paused", pgtype.Text{String: "provider_unavailable", Valid: true}
			rc.ProviderParkCount = 3
		}, nil, nil},
		{"held_spend_limit", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.RecoveryWaitCause = "recovery_wait", pgtype.Text{String: spendLimitCause, Valid: true}
		}, nil, nil},
		{"plan_overflow", nil, func(d *apitypes.RunDTO) {
			var done, rest []string
			d.Milestones = nil
			for i := 1; i <= 60; i++ {
				id := fmt.Sprintf("M%d", i)
				d.Milestones = append(d.Milestones, apitypes.Milestone{ID: id, Title: "Milestone " + id})
				if i <= 54 {
					done = append(done, id)
				}
			}
			rest = []string{"M55"}
			d.MilestonesCompleted, d.MilestonesInProgress = done, rest
			d.Progress.MilestoneDone, d.Progress.MilestoneTotal, d.Progress.ActiveMilestoneID = 54, 60, "M55"
		}, nil},
		{"completed", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.StatusSince = "completed", ts(finished)
			mr(rc)
		}, func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: "done", MilestoneDone: 5, MilestoneTotal: 5}
			d.MilestonesCompleted, d.MilestonesInProgress = []string{"M1", "M2", "M3", "M4", "M5"}, nil
			fin := finished
			d.FinishedAt = &fin
			d.BudgetUsedSeconds = ip(72 * 60)
			d.Usage = &apitypes.UsageDTO{InputTokens: 3_100_000, OutputTokens: 212_000, CostUSD: 9.8, CostStatus: "metered"}
		}, nil},
		{"failed", func(rc *store.GetSlackRunContextRow) {
			rc.Status, rc.StatusSince = "failed", ts(finished)
			rc.FailureReason = pgtype.Text{String: "Push rejected: the branch touches .github/workflows and the worker token lacks workflow scope.", Valid: true}
		}, func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: "done", MilestoneDone: 4, MilestoneTotal: 5}
			d.MilestonesCompleted, d.MilestonesInProgress = []string{"M1", "M2", "M3", "M4"}, nil
			fin := finished
			d.FinishedAt = &fin
			d.BudgetUsedSeconds = ip(63 * 60)
			d.Usage = &apitypes.UsageDTO{InputTokens: 2_400_000, OutputTokens: 160_000, CostUSD: 7.7, CostStatus: "metered"}
		}, nil},
	}
	var out []cardGoldenCase
	for _, c := range cases {
		rc, dto := withUsage(cardRC()), cardDTO()
		if c.rc != nil {
			c.rc(&rc)
		}
		if c.dto != nil {
			c.dto(&dto)
		}
		out = append(out, cardGoldenCase{name: c.name, rc: rc, dto: dto, pp: c.pp, cap: cardTestCap})
	}
	return out
}

func TestCardGoldens(t *testing.T) {
	for _, c := range cardMainGoldenTable() {
		t.Run(c.name, func(t *testing.T) { renderGolden(t, c.name, c.view()) })
	}
}

func TestCardGoldenPlanFallback(t *testing.T) {
	for _, c := range cardGoldenTable() {
		if c.name == "plan_fallback" {
			renderGolden(t, c.name, c.view())
			return
		}
	}
	t.Fatal("no plan_fallback case")
}

// walk calls f on every JSON object of the marshalled blocks.
func walk(n any, f func(map[string]any)) {
	switch t := n.(type) {
	case map[string]any:
		f(t)
		for _, c := range t {
			walk(c, f)
		}
	case []any:
		for _, c := range t {
			walk(c, f)
		}
	}
}

type emitted struct{ mrkdwn, plain, rich, links []string }

func emittedText(t *testing.T, blocks []slack.Block) emitted {
	t.Helper()
	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	var e emitted
	walk(tree, func(m map[string]any) {
		typ, _ := m["type"].(string)
		txt, _ := m["text"].(string)
		switch typ {
		case "mrkdwn":
			e.mrkdwn = append(e.mrkdwn, txt)
		case "plain_text":
			e.plain = append(e.plain, txt)
		case "text":
			e.rich = append(e.rich, txt)
		case "link":
			u, _ := m["url"].(string)
			e.links = append(e.links, u)
		}
		if title, ok := m["title"].(string); ok && typ == "plan" {
			e.plain = append(e.plain, title)
		}
		if tasks, ok := m["tasks"].([]any); ok {
			for _, tk := range tasks {
				if tm, ok := tk.(map[string]any); ok {
					e.plain = append(e.plain, tm["title"].(string))
				}
			}
		}
	})
	return e
}

func (e emitted) all() string {
	return strings.Join(append(append(append(append([]string{}, e.mrkdwn...), e.plain...), e.rich...), e.links...), "\n")
}

func TestCardPercentBarIs12Cells(t *testing.T) {
	v := projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead)
	blocks, fallback := cardBlocks(v, cardBase, fixedNonce)
	e := emittedText(t, blocks)
	var barText string
	for _, r := range e.rich {
		if strings.Contains(r, "█") || strings.Contains(r, "░") {
			barText = r
		}
	}
	if barText != "██████░░░░░░" || len([]rune(barText)) != 12 {
		t.Fatalf("bar = %q", barText)
	}
	wantLine := "46% · Milestone 3 of 5 · Persist retry attempts and surface them on the run · implement"
	found := false
	for _, r := range e.rich {
		found = found || r == wantLine
	}
	if !found {
		t.Fatalf("progress line missing, rich text: %q", e.rich)
	}
	if want := "Running · acme/api#4812 · 46% · milestone 3 of 5"; fallback != want {
		t.Fatalf("fallback = %q, want %q", fallback, want)
	}
	for _, p := range []int{0, 100, 7, 99} {
		if got := []rune(bar(p)); len(got) != 12 {
			t.Fatalf("bar(%d) has %d cells", p, len(got))
		}
	}
	if bar(0) != "░░░░░░░░░░░░" || bar(100) != "████████████" {
		t.Fatalf("bar extremes: %q %q", bar(0), bar(100))
	}
}

func TestCardPlanJSONExact(t *testing.T) {
	v := projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead)
	blocks, _ := cardBlocks(v, cardBase, fixedNonce)
	var plan slack.Block
	for _, b := range blocks {
		if b.BlockType() == "plan" {
			plan = b
		}
	}
	if plan == nil {
		t.Fatal("no plan block")
	}
	got, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"plan","block_id":"plan-n0nce","title":"Milestones 2/5","tasks":[` +
		`{"task_id":"M1","title":"Classify retryable webhook failures","status":"complete"},` +
		`{"task_id":"M2","title":"Exponential backoff with jitter in the forge client","status":"complete"},` +
		`{"task_id":"M3","title":"Persist retry attempts and surface them on the run","status":"in_progress"},` +
		`{"task_id":"M4","title":"CLI and web show the retry history","status":"pending"},` +
		`{"task_id":"M5","title":"Docs, changelog fragment and regression tests","status":"pending"}]}`
	if string(got) != want {
		t.Fatalf("plan JSON\n got: %s\nwant: %s", got, want)
	}
}

func TestCardPlanWindowKeepsActiveMilestone(t *testing.T) {
	for _, active := range []int{1, 25, 30, 55, 60} {
		t.Run(fmt.Sprint(active), func(t *testing.T) {
			dto := cardDTO()
			dto.Milestones, dto.MilestonesCompleted, dto.MilestonesInProgress = nil, nil, nil
			for i := 1; i <= 60; i++ {
				id := fmt.Sprintf("M%d", i)
				dto.Milestones = append(dto.Milestones, apitypes.Milestone{ID: id, Title: id})
				if i < active {
					dto.MilestonesCompleted = append(dto.MilestonesCompleted, id)
				}
			}
			dto.MilestonesInProgress = []string{fmt.Sprintf("M%d", active)}
			v := projectCard(dto, cardRC(), nil, cardRead)
			blocks, _ := cardBlocks(v, cardBase, fixedNonce)
			var tasks []planTask
			var more string
			for _, b := range blocks {
				if p, ok := b.(planBlock); ok {
					tasks = p.tasks
				}
			}
			e := emittedText(t, blocks)
			for _, m := range e.mrkdwn {
				if strings.HasPrefix(m, "…and") {
					more = m
				}
			}
			if len(tasks) != 49 {
				t.Fatalf("window has %d tasks, want 49", len(tasks))
			}
			var has bool
			for _, tk := range tasks {
				has = has || (tk.ID == fmt.Sprintf("M%d", active) && tk.Status == "in_progress")
			}
			if !has {
				t.Fatalf("active milestone M%d not in the window", active)
			}
			if more != "…and 11 more" {
				t.Fatalf("overflow line = %q", more)
			}
		})
	}
}

func TestCardTerminalCompactLayout(t *testing.T) {
	rc, dto := cardRCUsage(cardRC()), cardDTO()
	rc.Status, dto.Status = "completed", "completed"
	fin := cardRead
	dto.FinishedAt = &fin
	dto.BudgetUsedSeconds = ip(72 * 60)
	dto.MilestonesCompleted, dto.MilestonesInProgress = []string{"M1", "M2", "M3", "M4", "M5"}, nil
	v := projectCard(dto, rc, nil, cardRead)
	blocks, fallback := cardBlocks(v, cardBase, fixedNonce)
	for _, b := range blocks {
		if b.BlockType() == "plan" || b.ID() == "card_progress" || b.ID() == "card_note" {
			t.Fatalf("terminal card has %s block", b.ID())
		}
	}
	if want := "Completed · acme/api#4812 · 5/5 milestones · 1h 12m"; fallback != want {
		t.Fatalf("fallback = %q, want %q", fallback, want)
	}
	// status, one context line, footer
	if len(blocks) != 3 {
		t.Fatalf("terminal card has %d blocks, want 3", len(blocks))
	}
}

func TestCardNoUsageNeverShowsZeroDollars(t *testing.T) {
	dto := cardDTO()
	dto.Usage = nil
	blocks, _ := cardBlocks(projectCard(dto, cardRC(), nil, cardRead), cardBase, fixedNonce)
	if all := emittedText(t, blocks).all(); strings.Contains(all, "$") || strings.Contains(all, "🔢") {
		t.Fatalf("usage segment without usage rows: %q", all)
	}
	dto = cardDTO()
	dto.Usage.CostStatus = "subscription"
	if all := emittedText(t, mustBlocks(projectCard(dto, cardRC(), nil, cardRead))).all(); strings.Contains(all, "$") || !strings.Contains(all, "subscription") {
		t.Fatalf("subscription card: %q", all)
	}
}

func mustBlocks(v cardView) []slack.Block {
	b, _ := cardBlocks(v, cardBase, fixedNonce)
	return b
}

// ---- hostile input ----

func TestCardHostileTitleStaysLiteral(t *testing.T) {
	rc, dto := cardRC(), cardDTO()
	hostile := "<!channel> *bold* <https://evil.example|x> <@U123> `code` ~s~"
	rc.IssueTitle = hostile
	rc.PathWithNamespace = "<!here>/acme"
	dto.Progress.NowNote.Text = "<!channel> *note* <https://evil.example|click>"
	dto.CurrentActivity.Detail = "<https://evil.example|detail>"
	dto.Milestones[2].Title = "<!everyone> m3"
	v := projectCard(dto, rc, nil, cardRead)
	blocks, fallback := cardBlocks(v, cardBase, fixedNonce)
	e := emittedText(t, blocks)

	for _, m := range e.mrkdwn {
		for _, bad := range []string{"<!channel>", "<!here>", "<!everyone>", "evil.example", "<@U123>", "*bold*", "*note*"} {
			if strings.Contains(m, bad) {
				t.Errorf("mrkdwn text %q carries untrusted %q", m, bad)
			}
		}
	}
	for _, l := range e.links {
		if strings.Contains(l, "evil") {
			t.Errorf("link built from untrusted text: %q", l)
		}
	}
	var title bool
	for _, p := range e.plain {
		title = title || p == "▶️ Running · <!here>/acme#4812 · "+hostile
	}
	if !title {
		t.Errorf("status line is not the literal plain text; plain: %q", e.plain)
	}
	var note bool
	for _, r := range e.rich {
		note = note || r == "<!channel> *note* <https://evil.example|click>"
	}
	if !note {
		t.Errorf("note not emitted as literal rich text: %q", e.rich)
	}
	// The fallback is the message text, which Slack reads as mrkdwn: the repo path is escaped.
	if strings.Contains(fallback, "<!here>") || !strings.Contains(fallback, "&lt;!here&gt;/acme#4812") {
		t.Errorf("fallback = %q", fallback)
	}
}

func TestCardTokenShapedStringsAreScrubbed(t *testing.T) {
	tok := "xoxb-" + "123456789012-" + "abcdefghijklmnopqrstuvwx"
	gl := "glpat-" + "ABCDEFGHIJKLMNOPQRST"
	rc, dto := cardRC(), cardDTO()
	rc.IssueTitle = "deploy with " + tok
	dto.Progress.NowNote.Text = "using " + gl
	dto.CurrentActivity.Detail = "curl -H " + tok
	dto.Milestones[0].Title = "rotate " + gl
	// a zero-width rune must not hide the token from the scrub
	dto.Milestones[1].Title = "x" + tok[:6] + "\u200b" + tok[6:]
	rc.Status = "failed"
	rc.FailureReason = pgtype.Text{String: "boom " + tok, Valid: true}
	for _, c := range []struct{ name string }{{"live"}, {"terminal"}} {
		if c.name == "terminal" {
			rc.Status = "failed"
		} else {
			rc.Status = "running"
		}
		blocks, fallback := cardBlocks(projectCard(dto, rc, nil, cardRead), cardBase, fixedNonce)
		raw, _ := json.Marshal(blocks)
		for _, s := range []string{string(raw), fallback} {
			if strings.Contains(s, tok) || strings.Contains(s, gl) || strings.Contains(s, "abcdefghijklmnopqrstuvwx") || strings.Contains(s, "ABCDEFGHIJKLMNOPQRST") {
				t.Fatalf("%s card leaks a token: %s", c.name, s)
			}
		}
	}
}

func TestCardTextBounds(t *testing.T) {
	big := strings.Repeat("é", 10_000) // 10 KB of 2-byte runes
	dto := cardDTO()
	dto.Progress.NowNote.Text = big
	dto.CurrentActivity.Detail = big
	dto.CurrentActivity.Tool = big
	dto.Milestones[2].Title = big
	rc := cardRC()
	rc.IssueTitle = big
	dto.LeadConfig = &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{leadPhase("implement", nil, sp(big))}}
	blocks, _ := cardBlocks(projectCard(dto, rc, nil, cardRead), cardBase, fixedNonce)
	e := emittedText(t, blocks)

	check := func(what, prefix string, max int) {
		t.Helper()
		var hit bool
		for _, s := range append(append([]string{}, e.rich...), e.plain...) {
			if !strings.Contains(s, "é") {
				continue
			}
			s = strings.TrimPrefix(s, prefix)
			if n := countRunes(s, "é"); n == max-1 && strings.HasSuffix(s, "…") {
				hit = true
			}
		}
		if !hit {
			t.Errorf("no %s text cut to %d runes", what, max)
		}
	}
	check("note", "", cardNoteMax)
	// tool is 60-bounded, detail 200: "coder · <tool> · <detail>" in one plain text
	var activity string
	for _, p := range e.plain {
		if strings.HasPrefix(p, "coder · ") {
			activity = p
		}
	}
	parts := strings.Split(activity, " · ")
	if len(parts) != 3 || len([]rune(parts[1])) != cardShortMax || len([]rune(parts[2])) != cardDetailMax {
		t.Errorf("activity parts = %q, want tool %d runes and detail %d runes", parts, cardShortMax, cardDetailMax)
	}
	var model, title string
	for _, p := range e.plain {
		if strings.HasPrefix(p, "🤖 ") {
			model = strings.TrimPrefix(p, "🤖 Claude · ")
		}
		if strings.HasPrefix(p, "▶️ Running · acme/api#4812 · ") {
			title = strings.TrimPrefix(p, "▶️ Running · acme/api#4812 · ")
		}
	}
	if len([]rune(model)) != cardModelMax {
		t.Errorf("model = %d runes, want %d", len([]rune(model)), cardModelMax)
	}
	if len([]rune(title)) != cardTitleMax {
		t.Errorf("title = %d runes, want %d", len([]rune(title)), cardTitleMax)
	}
	var line string
	for _, s := range e.rich {
		if strings.HasPrefix(s, "46% · Milestone 3 of 5 · ") {
			line = s
		}
	}
	if !strings.Contains(line, " · "+strings.Repeat("é", cardTitleMax-1)+"… · implement") {
		t.Errorf("active milestone title not bounded to %d runes in %q", cardTitleMax, line)
	}
}

func countRunes(s, r string) int { return strings.Count(strings.TrimSuffix(s, "…"), r) + 0 }

func TestCardTextInvalidUTF8AndSurrogates(t *testing.T) {
	cases := map[string]string{
		"lone surrogate bytes": "ab\xed\xa0\x80cd",
		"truncated multibyte":  "ab\xe2\x82cd",
		"stray continuation":   "ab\x80\x80cd",
		"control and bidi":     "ab\x00\u202ecd\u200b",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			got := cardText(in, 50)
			if !strings.EqualFold(got, "abcd") {
				t.Fatalf("cardText(%q) = %q, want abcd", in, got)
			}
			rc := cardRC()
			rc.IssueTitle = in
			blocks, fallback := cardBlocks(projectCard(cardDTO(), rc, nil, cardRead), cardBase, fixedNonce)
			raw, err := json.Marshal(blocks)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `�`) || strings.Contains(fallback, "�") || !json.Valid(raw) {
				t.Fatalf("invalid bytes leaked as U+FFFD or broke the JSON: %s", raw)
			}
		})
	}
	// A cut never splits a rune: the 2-byte rune boundary survives.
	if got := cardText(strings.Repeat("é", 20), 10); got != strings.Repeat("é", 9)+"…" {
		t.Fatalf("cut = %q", got)
	}
}

func TestCardMRLinkNotBuiltFromBadURL(t *testing.T) {
	for _, raw := range []string{"http://github.com/acme/api/pull/1", "javascript:alert(1)", "https://", "not a url", "https://u@evil.example/x"} {
		rc := cardRC()
		rc.MrWebUrl = pgtype.Text{String: raw, Valid: true}
		rc.MrIid = pgtype.Int8{Int64: 1, Valid: true}
		blocks, _ := cardBlocks(projectCard(cardDTO(), rc, nil, cardRead), cardBase, fixedNonce)
		if all := emittedText(t, blocks).all(); strings.Contains(all, "🔀") || (raw != "https://" && strings.Contains(all, raw)) {
			t.Errorf("%q produced a PR link: %q", raw, all)
		}
	}
	rc := cardRC()
	rc.MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/4744", Valid: true}
	rc.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
	blocks, _ := cardBlocks(projectCard(cardDTO(), rc, nil, cardRead), cardBase, fixedNonce)
	if all := emittedText(t, blocks).all(); !strings.Contains(all, "<https://github.com/acme/api/pull/4744|PR #4744>") {
		t.Errorf("https PR link missing: %q", all)
	}
}

// ---- fingerprint ----

func fpOf(v cardView, nonce func() string) string {
	blocks, fallback := cardBlocks(v, cardBase, nonce)
	return cardFingerprint(fallback, blocks)
}

func TestCardFingerprintIgnoresNonceAndBlockIDs(t *testing.T) {
	v := projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead)
	a := fpOf(v, func() string { return "aaaa" })
	b := fpOf(v, func() string { return "bbbb" })
	if a == "" || a != b {
		t.Fatalf("fingerprint depends on the plan nonce: %q vs %q", a, b)
	}
	if a != fpOf(v, func() string { return "aaaa" }) {
		t.Fatal("fingerprint is not deterministic")
	}

	// Every block_id, at any depth, is stripped: ids on two otherwise equal trees do not matter.
	mk := func(id string) []slack.Block {
		return []slack.Block{
			slack.NewContextBlock(id, mrkdwnText("x")),
			slack.NewRichTextBlock(id, slack.NewRichTextSection(textElem("y"))),
			planBlock{blockID: id, title: "t", tasks: []planTask{{ID: "M1", Title: "a", Status: "pending"}}},
		}
	}
	if cardFingerprint("f", mk("one")) != cardFingerprint("f", mk("two")) {
		t.Fatal("block_id leaks into the fingerprint")
	}
	// A nested block_id is stripped too.
	nested := func(id string) []slack.Block {
		return []slack.Block{nestedIDBlock{inner: id}}
	}
	if cardFingerprint("f", nested("one")) != cardFingerprint("f", nested("two")) {
		t.Fatal("a nested block_id leaks into the fingerprint")
	}
}

type nestedIDBlock struct{ inner string }

func (nestedIDBlock) BlockType() slack.MessageBlockType { return "nested" }
func (nestedIDBlock) ID() string                        { return "" }
func (b nestedIDBlock) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"nested","elements":[{"type":"x","block_id":"` + b.inner + `"}]}`), nil
}

func TestCardFingerprintChangesWithContent(t *testing.T) {
	base := projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead)
	want := fpOf(base, fixedNonce)
	mutate := map[string]func(*apitypes.RunDTO, *store.GetSlackRunContextRow){
		"pct":     func(d *apitypes.RunDTO, _ *store.GetSlackRunContextRow) { d.Progress.Pct = ip(47) },
		"note":    func(d *apitypes.RunDTO, _ *store.GetSlackRunContextRow) { d.Progress.NowNote.Text = "other" },
		"tokens":  func(d *apitypes.RunDTO, _ *store.GetSlackRunContextRow) { d.Usage.OutputTokens += 5000 },
		"status":  func(_ *apitypes.RunDTO, rc *store.GetSlackRunContextRow) { rc.Status = "paused" },
		"title":   func(_ *apitypes.RunDTO, rc *store.GetSlackRunContextRow) { rc.IssueTitle = "other" },
		"updated": func(_ *apitypes.RunDTO, rc *store.GetSlackRunContextRow) { rc.StatusSince = ts(cardRead) },
		"plan": func(d *apitypes.RunDTO, _ *store.GetSlackRunContextRow) {
			d.MilestonesCompleted = append(d.MilestonesCompleted, "M3")
		},
	}
	for name, m := range mutate {
		dto, rc := cardDTO(), cardRCUsage(cardRC())
		m(&dto, &rc)
		if got := fpOf(projectCard(dto, rc, nil, cardRead), fixedNonce); got == want {
			t.Errorf("changing %s did not change the fingerprint", name)
		}
	}
}

func TestCardFingerprintIdleRunStableAcrossReadsInOneBucket(t *testing.T) {
	rc := cardRCUsage(cardRC())
	r1 := time.Date(2026, 11, 29, 14, 32, 10, 0, time.UTC)
	r2 := time.Date(2026, 11, 29, 14, 39, 50, 0, time.UTC) // same 10-minute bucket (14:30-14:40)
	d1, d2 := cardDTO(), cardDTO()
	d2.BudgetUsedSeconds = ip(*d1.BudgetUsedSeconds + int(r2.Sub(r1)/time.Second))
	a := fpOf(projectCard(d1, rc, nil, r1), fixedNonce)
	b := fpOf(projectCard(d2, rc, nil, r2), func() string { return "different" })
	if a != b {
		t.Fatalf("an idle running card changed fingerprint between reads in one bucket")
	}
}

func TestCardDateTokenFormat(t *testing.T) {
	got := dateToken(time.Date(2026, 11, 29, 14, 31, 0, 0, time.UTC))
	want := "<!date^1795962660^{date_short_pretty} {time}|2026-11-29 14:31 UTC>"
	if got != want {
		t.Fatalf("dateToken = %q, want %q", got, want)
	}
	blocks := mustBlocks(projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead))
	if all := emittedText(t, blocks).all(); strings.Contains(all, " ago") {
		t.Fatalf("relative time in the card: %q", all)
	}
}

// hostileCard fills every untrusted string the card renders with a marker-bearing, mention- and
// link-shaped value, so a field that reaches mrkdwn instead of plain or rich text shows up.
func TestCardHostileFieldsNeverReachMrkdwn(t *testing.T) {
	hostile := func(name string) string { return "<!channel> <@U123> <https://evil.example|" + name + "> " + name }
	rc, dto := cardRC(), cardDTO()
	rc.PathWithNamespace = hostile("repo")
	rc.IssueTitle = hostile("title")
	v := projectCard(dto, rc, nil, cardRead)
	v.Engine = CardEngine{Harness: hostile("harness"), Model: hostile("model"), ModelConfigured: true}
	v.QueueWhy = hostile("queue")
	v.Progress.Phase = hostile("phase")
	v.Activity = &CardActivity{Agent: hostile("agent"), AgentLabel: hostile("agentlabel"), Tool: hostile("tool"), Detail: hostile("detail"), At: cardRead}
	v.Milestones.IDs = []string{hostile("msid")}
	v.Milestones.Titles = map[string]string{v.Milestones.IDs[0]: hostile("mstitle")}
	v.Milestones.Completed, v.Milestones.InProgress = nil, nil

	live := emittedText(t, mustBlocks(v))
	fin := projectCard(cardDTO(), func() store.GetSlackRunContextRow {
		r := cardRC()
		r.Status, r.FailureReason = "failed", pgtype.Text{String: hostile("failure"), Valid: true}
		return r
	}(), nil, cardRead)
	failed := emittedText(t, mustBlocks(fin))

	for name, e := range map[string]emitted{"live": live, "failed": failed} {
		for _, m := range e.mrkdwn {
			for _, bad := range []string{"<!channel>", "<@U123>", "evil.example"} {
				if strings.Contains(m, bad) {
					t.Errorf("%s card: mrkdwn text %q carries untrusted %q", name, m, bad)
				}
			}
		}
		for _, l := range e.links {
			if strings.Contains(l, "evil") {
				t.Errorf("%s card: link built from untrusted text: %q", name, l)
			}
		}
	}
	for _, field := range []string{"repo", "title", "harness", "model", "queue", "phase", "agent", "tool", "detail", "mstitle"} {
		if !strings.Contains(live.all(), field) {
			t.Errorf("hostile %s never reached the card, so its escaping is untested", field)
		}
	}
	if !strings.Contains(failed.all(), "failure") {
		t.Error("hostile failure reason never reached the card")
	}
}

func TestCardPlanTaskIDsAreUnique(t *testing.T) {
	rc, dto := cardRC(), cardDTO()
	v := projectCard(dto, rc, nil, cardRead)
	// "M2" is also what the empty id at index 1 falls back to; the two long ids truncate alike.
	long := strings.Repeat("a", cardShortMax+5)
	v.Milestones.IDs = []string{"M2", "", long + "x", long + "y", "M2"}
	v.Milestones.Titles = map[string]string{}
	seen := map[string]bool{}
	for _, b := range mustBlocks(v) {
		pb, ok := b.(planBlock)
		if !ok {
			continue
		}
		if len(pb.tasks) != 5 {
			t.Fatalf("want 5 tasks, got %d", len(pb.tasks))
		}
		for _, tk := range pb.tasks {
			if seen[tk.ID] {
				t.Errorf("duplicate task id %q in %+v", tk.ID, pb.tasks)
			}
			seen[tk.ID] = true
		}
		return
	}
	t.Fatal("no plan block")
}

func TestCardMRLinkURLIsEscapedAndFallbackRepoIsEscaped(t *testing.T) {
	v := projectCard(cardDTO(), cardRC(), nil, cardRead)
	v.MRURL, v.MRLabel = "https://github.com/acme/api/pull/1?a=1&b=<2>", "PR #1"
	if got := mrElem(v); strings.Contains(got, "<2>") || !strings.Contains(got, "&amp;b=&lt;2&gt;") {
		t.Errorf("mrElem = %q", got)
	}
}

// A format (Cf) rune such as a bidi override or a zero-width space in the URL means no link: it
// would otherwise reach the emitted link unencoded.
func TestCardMRLinkWithFormatRuneInURLEmitsNoLink(t *testing.T) {
	for name, r := range map[string]string{"bidi override": "\u202e", "zero-width space": "\u200b"} {
		t.Run(name, func(t *testing.T) {
			rc := cardRC()
			rc.MrWebUrl = pgtype.Text{String: "https://github.com/acme/api/pull/1?a=x" + r + "y", Valid: true}
			rc.MrIid = pgtype.Int8{Int64: 1, Valid: true}
			blocks, _ := cardBlocks(projectCard(cardDTO(), rc, nil, cardRead), cardBase, fixedNonce)
			if all := emittedText(t, blocks).all(); strings.Contains(all, "pull/1") || strings.Contains(all, r) {
				t.Fatalf("a URL with a format rune must emit no link: %q", all)
			}
		})
	}
}

// A credential-shaped value in the PR URL's path or query means no link at all: the label alone,
// never a link to a partly redacted target, and the value appears nowhere in the card JSON.
func TestCardMRLinkWithCredentialInURLEmitsNoLink(t *testing.T) {
	secret := "glpat-" + "ABCDEFGHIJKLMNOPQRST"
	for name, raw := range map[string]string{
		"path":  "https://github.com/acme/api/pull/1/" + secret,
		"query": "https://github.com/acme/api/pull/1?private_token=" + secret,
	} {
		t.Run(name, func(t *testing.T) {
			v := projectCard(cardDTO(), cardRCUsage(cardRC()), nil, cardRead)
			v.Terminal = true
			v.MRURL, v.MRLabel = raw, "PR #1"
			blocks, fallback := cardBlocks(v, cardBase, fixedNonce)
			raw2, err := json.Marshal(struct {
				F string
				B []slack.Block
			}{fallback, blocks})
			if err != nil {
				t.Fatal(err)
			}
			out := string(raw2)
			if strings.Contains(out, secret) || strings.Contains(out, "pull/1") {
				t.Fatalf("the credential-bearing PR URL must not be emitted: %s", out)
			}
			if !strings.Contains(out, "PR #1") {
				t.Fatalf("the label alone must remain: %s", out)
			}
		})
	}
}
