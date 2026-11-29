package slacksvc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var (
	cardRunID = uuid.MustParse("0b0c0d0e-1111-4222-8333-444455556666")
	// cardRead is the instant the fixture DTO was read.
	cardRead = time.Date(2026, 11, 29, 14, 32, 10, 0, time.UTC)
)

func ts(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// cardRC is a running run on acme/api#4812.
func cardRC() store.GetSlackRunContextRow {
	return store.GetSlackRunContextRow{
		ID:                cardRunID,
		Status:            "running",
		Kind:              "issue",
		IssueIid:          pgtype.Int8{Int64: 4812, Valid: true},
		IssueTitle:        "Retry forge webhooks on 502 with backoff",
		PathWithNamespace: "acme/api",
		ForgeType:         "github",
		StatusSince:       ts(time.Date(2026, 11, 29, 13, 14, 0, 0, time.UTC)),
		Health:            "ok",
	}
}

// cardDTO is the percent-state run of the PRD's example 1: milestone 3 of 5 active, 2 complete.
func cardDTO() apitypes.RunDTO {
	first := time.Date(2026, 11, 29, 13, 14, 0, 0, time.UTC)
	dl := time.Date(2026, 11, 29, 15, 14, 0, 0, time.UTC)
	observed := "opus-5-5"
	return apitypes.RunDTO{
		Harness: "claude",
		Milestones: []apitypes.Milestone{
			{ID: "M1", Title: "Classify retryable webhook failures"},
			{ID: "M2", Title: "Exponential backoff with jitter in the forge client"},
			{ID: "M3", Title: "Persist retry attempts and surface them on the run"},
			{ID: "M4", Title: "CLI and web show the retry history"},
			{ID: "M5", Title: "Docs, changelog fragment and regression tests"},
		},
		MilestonesCompleted:  []string{"M1", "M2"},
		MilestonesInProgress: []string{"M3"},
		Progress: &apitypes.RunProgress{
			State: "percent", Pct: ip(46), MilestoneDone: 2, MilestoneTotal: 5,
			ActiveMilestoneID: "M3", Phase: "implement",
			NowNote: &apitypes.ProgressNote{Text: "Wiring the attempt counter into the delivery loop", At: time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC)},
		},
		CurrentActivity: &apitypes.RunActivity{Agent: "coder", AgentLabel: "Coder", Tool: "Edit", Detail: "api/internal/forge/webhook.go", At: time.Date(2026, 11, 29, 14, 31, 0, 0, time.UTC)},
		FirstStartedAt:  &first, DeadlineAt: &dl,
		// 70 s after the newest data timestamp (14:31:00): the card shows the budget as of then.
		BudgetUsedSeconds: ip(42*60 + 70), BudgetTotalSeconds: ip(120 * 60),
		LeadConfig: &apitypes.RunLeadConfigDTO{Current: true, Phases: []apitypes.LeadPhaseConfigDTO{
			{Phase: "implement", ObservedModel: &observed},
		}},
		Usage: &apitypes.UsageDTO{InputTokens: 100_000, CacheReadTokens: 1_100_000, CacheCreationTokens: 40_000, OutputTokens: 84_000, CostUSD: 4.31, CostStatus: "metered"},
	}
}

func cardRCUsage(rc store.GetSlackRunContextRow) store.GetSlackRunContextRow {
	rc.UsageUpdatedAt = ts(time.Date(2026, 11, 29, 14, 31, 0, 0, time.UTC))
	return rc
}

func TestSetRunCardSourceStoresAndClears(t *testing.T) {
	n := &Notifier{}
	if n.runCardSource() != nil {
		t.Fatal("a fresh notifier has a source")
	}
	src := fakeCardSource{}
	n.SetRunCardSource(src)
	if n.runCardSource() == nil {
		t.Fatal("source not stored")
	}
	n.SetRunCardSource(nil)
	if n.runCardSource() != nil {
		t.Fatal("nil must clear the source (today's root rendering)")
	}
}

type fakeCardSource struct{}

func (fakeCardSource) RunCard(context.Context, uuid.UUID, uuid.UUID) (apitypes.RunDTO, time.Time, error) {
	return apitypes.RunDTO{}, time.Time{}, nil
}

func TestProjectCardUsesNotifierClassifiers(t *testing.T) {
	cases := []struct {
		name      string
		edit      func(*store.GetSlackRunContextRow)
		dto       func(*apitypes.RunDTO)
		pp        *publicationPark
		emoji, lb string
	}{
		{"running", func(*store.GetSlackRunContextRow) {}, nil, nil, "▶️", "Running"},
		{"queued", func(rc *store.GetSlackRunContextRow) { rc.Status = "queued" }, nil, nil, "⏳", "Queued"},
		{"planning", nil, func(d *apitypes.RunDTO) { d.Progress = &apitypes.RunProgress{State: "planning"} }, nil, "🧭", "Planning"},
		{"stalled", nil, func(d *apitypes.RunDTO) {
			d.Progress = &apitypes.RunProgress{State: "stalled", MilestoneDone: 3, MilestoneTotal: 5}
		}, nil, "💤", "Running · stalled"},
		{"gate", func(rc *store.GetSlackRunContextRow) { rc.Status = "awaiting_approval" }, nil, nil, "⏸️", "Needs your approval"},
		{"question", func(rc *store.GetSlackRunContextRow) { rc.Status = "awaiting_input" }, nil, nil, "❓", "Needs your answer"},
		{"limit", func(rc *store.GetSlackRunContextRow) { rc.Status = "limit_wait" }, nil, nil, "⏸️", "Paused · usage limit"},
		{"owner paused", func(rc *store.GetSlackRunContextRow) { rc.Status = "paused" }, nil, nil, "⏸️", "Paused"},
		{"iteration hold", func(rc *store.GetSlackRunContextRow) {
			rc.Status = "paused"
			rc.HoldReason = pgtype.Text{String: "iteration_budget_exhausted", Valid: true}
		}, nil, nil, "⚠️", "Iteration limit reached"},
		{"publication hold", func(rc *store.GetSlackRunContextRow) { rc.Status = "recovery_wait" }, nil, &publicationPark{hold: true}, "⚠️", "Needs your attention · publishing held"},
		{"completed", func(rc *store.GetSlackRunContextRow) { rc.Status = "completed" }, nil, nil, "✅", "Completed"},
		{"failed", func(rc *store.GetSlackRunContextRow) { rc.Status = "failed" }, nil, nil, "❌", "Failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rc, dto := cardRC(), cardDTO()
			if c.edit != nil {
				c.edit(&rc)
			}
			if c.dto != nil {
				c.dto(&dto)
			}
			v := projectCard(dto, rc, c.pp, cardRead)
			if v.Emoji != c.emoji || v.Label != c.lb {
				t.Fatalf("glyph = %q %q, want %q %q", v.Emoji, v.Label, c.emoji, c.lb)
			}
			if wantEmoji, wantLabel := statusGlyph(rc); c.pp == nil && c.name != "planning" && c.name != "stalled" && c.name != "owner paused" &&
				(v.Emoji != wantEmoji || v.Label != wantLabel) {
				t.Fatalf("diverges from statusGlyph: %q %q vs %q %q", v.Emoji, v.Label, wantEmoji, wantLabel)
			}
		})
	}
}

func TestProjectCardNearTimeoutShowsDeadline(t *testing.T) {
	rc, dto := cardRC(), cardDTO()
	rc.Health = healthSlow
	v := projectCard(dto, rc, nil, cardRead)
	if v.Emoji != "⏰" || !v.ShowDeadline || v.HealthLabel != "near timeout" {
		t.Fatalf("near timeout: %q show=%v health=%q", v.Emoji, v.ShowDeadline, v.HealthLabel)
	}
}

func TestProjectCardUpdatedIsNewestDataTimestamp(t *testing.T) {
	rc, dto := cardRC(), cardDTO()
	late := time.Date(2026, 11, 29, 14, 40, 0, 0, time.UTC)
	for name, edit := range map[string]func(){
		"status_since":  func() { rc.StatusSince = ts(late) },
		"activity":      func() { dto.CurrentActivity.At = late },
		"note":          func() { dto.Progress.NowNote.At = late },
		"usage_updated": func() { rc.UsageUpdatedAt = ts(late) },
	} {
		t.Run(name, func(t *testing.T) {
			rc, dto = cardRC(), cardDTO()
			edit()
			if got := projectCard(dto, rc, nil, late.Add(time.Hour)).Updated; !got.Equal(late) {
				t.Fatalf("Updated = %v, want %v", got, late)
			}
		})
	}
	// The render time never enters it.
	rc, dto = cardRC(), cardDTO()
	a := projectCard(dto, rc, nil, cardRead).Updated
	b := projectCard(dto, rc, nil, cardRead.Add(3*time.Hour)).Updated
	if !a.Equal(b) {
		t.Fatalf("Updated moved with readAt: %v vs %v", a, b)
	}
}

func TestProjectCardBudgetAgedToUpdated(t *testing.T) {
	rc, dto := cardRC(), cardDTO()
	rc = cardRCUsage(rc) // Updated = 14:31:00
	v := projectCard(dto, rc, nil, cardRead)
	if v.BudgetUsedMin == nil || *v.BudgetUsedMin != 42 || v.BudgetTotalMin == nil || *v.BudgetTotalMin != 120 {
		t.Fatalf("budget = %v of %v, want 42 of 120", deref(v.BudgetUsedMin), deref(v.BudgetTotalMin))
	}
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestProjectCardBudgetFrozenForPausedAndFinished(t *testing.T) {
	rc, dto := cardRC(), cardDTO()
	rc.Status, dto.Status = "paused", "paused"
	if v := projectCard(dto, rc, nil, cardRead); *v.BudgetUsedMin != 43 { // 42m70s floors to 43
		t.Fatalf("paused budget = %d, want the DTO's 43 minutes untouched", *v.BudgetUsedMin)
	}
	rc, dto = cardRC(), cardDTO()
	rc.Status, dto.Status = "completed", "completed"
	fin := cardRead.Add(-time.Hour)
	dto.FinishedAt = &fin
	if v := projectCard(dto, rc, nil, cardRead); *v.BudgetUsedMin != 43 || !v.HasDuration || v.Duration != (42*60+70)*time.Second {
		t.Fatalf("finished budget = %d duration %v", *v.BudgetUsedMin, v.Duration)
	}
}

// The freeze follows the DTO's own status, the one its budget figure was computed against.
func TestProjectCardBudgetFreezeFollowsTheDTOStatus(t *testing.T) {
	rc, dto := cardRCUsage(cardRC()), cardDTO()
	rc.Status, dto.Status = "paused", "running" // the run resumed between the two reads
	aged := projectCard(dto, rc, nil, cardRead)
	if *aged.BudgetUsedMin != 42 { // aged to Updated (14:31:00): 42m, not the DTO's 43
		t.Fatalf("a running DTO must be aged whatever the row says: %d", *aged.BudgetUsedMin)
	}
	rc, dto = cardRCUsage(cardRC()), cardDTO()
	rc.Status, dto.Status = "running", "paused" // the DTO's figure is already frozen: no second aging
	if v := projectCard(dto, rc, nil, cardRead); *v.BudgetUsedMin != 43 {
		t.Fatalf("a paused DTO's frozen figure must not be aged again: %d", *v.BudgetUsedMin)
	}
}

func TestProjectCardBudgetIdleRunStableWithinBucket(t *testing.T) {
	rc := cardRCUsage(cardRC()) // Updated 14:31:00 -> bucket floor 14:30 is older, so asOf = Updated
	r1 := time.Date(2026, 11, 29, 14, 32, 10, 0, time.UTC)
	r2 := r1.Add(6 * time.Minute) // 14:38:10, same 10-minute bucket
	d1 := cardDTO()
	d2 := cardDTO()
	d2.BudgetUsedSeconds = ip(*d1.BudgetUsedSeconds + int(r2.Sub(r1)/time.Second))
	a := projectCard(d1, rc, nil, r1)
	b := projectCard(d2, rc, nil, r2)
	if *a.BudgetUsedMin != *b.BudgetUsedMin {
		t.Fatalf("idle budget drifted inside one bucket: %d vs %d", *a.BudgetUsedMin, *b.BudgetUsedMin)
	}
	// Across the bucket boundary the figure advances to the new bucket start.
	r3 := time.Date(2026, 11, 29, 14, 41, 0, 0, time.UTC)
	d3 := cardDTO()
	d3.BudgetUsedSeconds = ip(*d1.BudgetUsedSeconds + int(r3.Sub(r1)/time.Second))
	c := projectCard(d3, rc, nil, r3)
	if *c.BudgetUsedMin <= *a.BudgetUsedMin {
		t.Fatalf("budget did not advance across a bucket: %d then %d", *a.BudgetUsedMin, *c.BudgetUsedMin)
	}
}

func TestProjectCardWaitLines(t *testing.T) {
	since := time.Date(2026, 11, 29, 14, 10, 0, 0, time.UTC)
	rc, dto := cardRC(), cardDTO()
	rc.Status = "awaiting_approval"
	rc.GateRevision = 2
	rc.StatusSince = ts(since)
	v := projectCard(dto, rc, nil, cardRead)
	want := "Revision 2 · waiting since " + dateToken(since) + " · review it in the thread ↓"
	if len(v.Lines) != 1 || v.Lines[0] != want {
		t.Fatalf("gate line = %q, want %q", v.Lines, want)
	}

	rc.Status = "awaiting_input"
	rc.LatestQuestionItems = 2
	v = projectCard(dto, rc, nil, cardRead)
	want = "2 questions · asked " + dateToken(since) + " · answer in the thread ↓"
	if len(v.Lines) != 1 || v.Lines[0] != want {
		t.Fatalf("question line = %q, want %q", v.Lines, want)
	}
	rc.LatestQuestionItems = 1
	if v = projectCard(dto, rc, nil, cardRead); !strings.HasPrefix(v.Lines[0], "1 question · asked") {
		t.Fatalf("singular question line = %q", v.Lines[0])
	}
}

func TestProjectCardRetryEligibleOnlyForTimedPark(t *testing.T) {
	retry := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	rc, dto := cardRC(), cardDTO()
	rc.Status = "limit_wait"
	untimed := projectCard(dto, rc, nil, cardRead).Lines[0]
	if strings.Contains(untimed, "Retry eligible") || untimed != "Claude limit reached" {
		t.Fatalf("untimed limit wait = %q", untimed)
	}
	rc.RetryNotBefore = ts(retry)
	timed := projectCard(dto, rc, nil, cardRead).Lines[0]
	if timed != "Claude limit reached. Retry eligible at "+dateToken(retry) {
		t.Fatalf("timed limit wait = %q", timed)
	}

	rc = cardRC()
	rc.Status = "recovery_wait"
	if lines := projectCard(dto, rc, nil, cardRead).Lines; len(lines) != 0 {
		t.Fatalf("untimed recovery park has a retry line: %q", lines)
	}
	rc.RecoveryRetryNotBefore = ts(retry)
	if lines := projectCard(dto, rc, nil, cardRead).Lines; len(lines) != 1 || lines[0] != "Retry eligible at "+dateToken(retry) {
		t.Fatalf("timed recovery park = %q", lines)
	}
}

func TestProjectCardMRLinkOnlyHTTPS(t *testing.T) {
	cases := map[string]bool{
		"https://github.com/acme/api/pull/4744": true,
		"http://github.com/acme/api/pull/4744":  false,
		"javascript:alert(1)":                   false,
		"https://":                              false,
		"https://user@evil.example/x":           false,
		"https://ok.example/a|b>c":              true, // url.Parse percent-encodes the path
		"//github.com/x":                        false,
		"https://ok.example/ x":                 true,
		"":                                      false,
	}
	for raw, ok := range cases {
		rc := cardRC()
		rc.MrWebUrl = pgtype.Text{String: raw, Valid: true}
		rc.MrIid = pgtype.Int8{Int64: 4744, Valid: true}
		rc.WebUrl = ""
		url, label := cardMRLink(rc)
		if (url != "") != ok {
			t.Errorf("%q: link=%q, want link=%v", raw, url, ok)
		}
		if url != "" && (strings.ContainsAny(url, "<>| ") || label != "PR #4744") {
			t.Errorf("%q: unsafe link %q label %q", raw, url, label)
		}
	}
	rc := cardRC()
	rc.ForgeType = "gitlab"
	rc.MrIid = pgtype.Int8{Int64: 7, Valid: true}
	rc.WebUrl = "https://gitlab.example/acme/api/"
	if url, label := cardMRLink(rc); url != "https://gitlab.example/acme/api/-/merge_requests/7" || label != "MR !7" {
		t.Errorf("rebuilt gitlab link = %q %q", url, label)
	}
}
