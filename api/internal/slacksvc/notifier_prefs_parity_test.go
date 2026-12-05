package slacksvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/slack-go/slack"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/runquestion"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Default-parity golden for the Slack notifier (PRD #4849). It scripts one event sequence that
// reaches every message class the notifier posts today, runs it in both notifier modes and
// records every Slack post (thread replies, roots and DMs, via Post and PostBlocks) in order.
// Later units add per-class notification preferences; with nothing saved the recorded list must
// stay byte-for-byte what testdata/notify_prefs_parity.golden.json holds.
//
// What is recorded: channel, thread_ts, fallback and the marshalled blocks of each post, plus the
// harness's own step label (not produced by the notifier). Root and card edits (UpdateBlocks) are
// not part of the golden.
//
// Modes: "legacy" has no card source (cardActive is false), so the drain posts each run's root
// itself; "card" is wired as cmd/server wires it (SetRunCardSource over a store that has the card
// queries), so the card writer owns the root. The writer goroutine is not run: its anchor is
// pre-seeded in the fake store and the drain handlers are driven directly, as the card tests do.
//
// Determinism: run ids, instants and retry times are fixed. Three notifier reads of the wall
// clock are controlled or normalised:
//   - "waited <d>" on a resume line is time.Since(park marker); the harness rewinds the stored
//     marker by a fixed duration (plus a 30s margin) just before the resume event, so the
//     rendered duration is stable while the event finishes within 30s.
//   - the near-timeout nudge's "(<d> left)" is deadline - time.Now(); the fixture's deadline is
//     in the past, which the notifier clamps to "0m", so the text is stable.
//   - the near-timeout nudge's "Last checkpoint pushed <age> ago." is time.Now() - a fixed
//     instant and cannot be fixed without a clock seam, so parityNormalise replaces the age with
//     "<age>". That is the only normalised field.
//
// -update (the flag the card_*.json goldens use) rewrites the golden.

type parityMode string

const (
	parityLegacy parityMode = "legacy"
	parityCard   parityMode = "card"

	parityGoldenFile = "notify_prefs_parity.golden.json"
	// parityRewindMargin keeps a rewound park marker clear of a minute boundary.
	parityRewindMargin = 30 * time.Second
)

var (
	parityModes = []parityMode{parityLegacy, parityCard}
	parityT0    = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	parityUser  = uuid.MustParse("00000000-0000-4000-8000-0000000000aa")

	// parityAgeRE is the one normalised field (see the file comment).
	parityAgeRE = regexp.MustCompile(`Last checkpoint pushed [^.]*? ago\.`)
)

// postRecord is one Slack post as the golden pins it.
type postRecord struct {
	Step     string          `json:"step"`
	Channel  string          `json:"channel"`
	ThreadTS string          `json:"thread_ts"`
	Fallback string          `json:"fallback"`
	Blocks   json.RawMessage `json:"blocks"`
	// Broadcast is true for a thread reply posted with reply_broadcast (#5022).
	Broadcast bool `json:"broadcast,omitempty"`
}

type parityGolden struct {
	Legacy []postRecord `json:"legacy"`
	Card   []postRecord `json:"card"`
}

// parityJSON marshals v without HTML escaping, so <!date^...> tokens read as written.
func parityJSON(v any, indent bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func parityNormalise(raw []byte) []byte {
	return parityAgeRE.ReplaceAll(raw, []byte("Last checkpoint pushed <age> ago."))
}

// parityPoster records every Post and PostBlocks the notifier makes and delegates to the fake.
type parityPoster struct {
	*fakePoster
	step  string
	posts []postRecord
	err   error
}

func (p *parityPoster) Post(ctx context.Context, ch, thread, text string) (string, error) {
	p.posts = append(p.posts, postRecord{Step: p.step, Channel: ch, ThreadTS: thread, Fallback: text, Blocks: json.RawMessage("null")})
	return p.fakePoster.Post(ctx, ch, thread, text)
}

func (p *parityPoster) PostBlocks(ctx context.Context, ch, thread, fallback string, blks []slack.Block) (string, error) {
	raw, err := parityJSON(blks, false)
	if err != nil && p.err == nil {
		p.err = fmt.Errorf("marshal blocks of %s: %w", p.step, err)
	}
	p.posts = append(p.posts, postRecord{Step: p.step, Channel: ch, ThreadTS: thread, Fallback: fallback, Blocks: parityNormalise(raw)})
	return p.fakePoster.PostBlocks(ctx, ch, thread, fallback, blks)
}

func (p *parityPoster) PostThreadBroadcast(ctx context.Context, ch, thread, fallback string, blks []slack.Block) (string, error) {
	raw, err := parityJSON(blks, false)
	if err != nil && p.err == nil {
		p.err = fmt.Errorf("marshal blocks of %s: %w", p.step, err)
	}
	p.posts = append(p.posts, postRecord{Step: p.step, Channel: ch, ThreadTS: thread, Fallback: fallback, Blocks: parityNormalise(raw), Broadcast: true})
	return p.fakePoster.PostThreadBroadcast(ctx, ch, thread, fallback, blks)
}

// parityStep is one scripted event of a run.
type parityStep struct {
	item string
	// edit mutates the run's context row (r.rc) and fake store before the event.
	edit func(r *parityRun)
	// state names a run-state transition (handle); health names a nudged health flag (handleHealth).
	state, health, reason string
	// rewind ages the stored park marker before the event, so a resume line reads a fixed wait.
	rewind time.Duration
	// quiet is why this step posts nothing today; cardQuiet is the same for card mode only.
	quiet, cardQuiet string
}

type parityRunSpec struct {
	label string
	// noStart skips the opening event that creates the root (legacy) or seeds the anchor (card).
	noStart bool
	// extCap is the per-request extension maximum the near-timeout nudge reads.
	extCap int
	// weekly, when set, wires WithWeeklyLimit with it (it may return nil).
	weekly func(runID uuid.UUID) *apitypes.WeeklyLimitDTO
	// setup runs once the anchor exists, before the first step.
	setup func(r *parityRun)
	steps []parityStep
}

// parityRun is one run of the script with its own store and notifier; the poster is shared.
type parityRun struct {
	t    *testing.T
	mode parityMode
	spec parityRunSpec
	ls   *liveStore
	fp   *parityPoster
	n    *Notifier
	rc   *store.GetSlackRunContextRow
	id   uuid.UUID
}

func parityRunID(i int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1))
}

func parityBaseRC(i int, spec parityRunSpec) store.GetSlackRunContextRow {
	return store.GetSlackRunContextRow{
		ID: parityRunID(i), UserID: parityUser, Status: "running", Kind: "issue", Health: "ok",
		IssueIid:          text8(int64(4900 + i)),
		IssueTitle:        "Parity: " + spec.label,
		PathWithNamespace: "acme/api", WebUrl: "https://github.com/acme/api", ForgeType: "github",
		StatusSince: ts(parityT0), StartedAt: ts(parityT0),
	}
}

func newParityRun(t *testing.T, mode parityMode, i int, spec parityRunSpec, fp *parityPoster, configure func(*Notifier)) *parityRun {
	t.Helper()
	rc := parityBaseRC(i, spec)
	ls := &liveStore{fakeNotifStore: &fakeNotifStore{rc: rc, planCount: 1}, slackID: "U1", user: store.User{ID: rc.UserID}}
	var st NotifierStore = ls
	if mode == parityCard {
		st = &cardLive{liveStore: ls}
	}
	opts := []NotifierOption{
		WithRunTimeout(2 * time.Hour),
		WithRunWallCeiling(24 * time.Hour),
		WithExtensionCap(func(context.Context) (int, error) { return spec.extCap, nil }),
	}
	if spec.weekly != nil {
		opts = append(opts, WithWeeklyLimit(func(_ context.Context, id uuid.UUID) *apitypes.WeeklyLimitDTO { return spec.weekly(id) }))
	}
	n := NewNotifier(st, fp, fixedBase, slog.New(slog.NewTextHandler(io.Discard, nil)), opts...)
	if mode == parityCard {
		n.SetRunCardSource(fakeCardSource{})
	}
	if configure != nil {
		configure(n)
	}
	return &parityRun{t: t, mode: mode, spec: spec, ls: ls, fp: fp, n: n, rc: &ls.rc, id: rc.ID}
}

func (r *parityRun) label(item string) string { return r.spec.label + "/" + item }

func (r *parityRun) play() {
	ctx := context.Background()
	if !r.spec.noStart {
		switch r.mode {
		case parityCard:
			// The card writer owns the root: its anchor already exists when the thread events start.
			r.ls.row = &store.SlackRunMessage{RunID: r.id, ChannelID: "D1", RootTs: "root-" + r.spec.label}
		default:
			r.fp.step = r.label("start")
			r.n.handle(ctx, stateEvent{runID: r.id, status: "running"})
		}
	}
	if r.spec.setup != nil {
		r.spec.setup(r)
	}
	for _, s := range r.spec.steps {
		r.fp.step = r.label(s.item)
		if s.edit != nil {
			s.edit(r)
		}
		if s.rewind > 0 && r.ls.row != nil && r.ls.row.LimitPausedAt.Valid {
			r.ls.row.LimitPausedAt = ts(time.Now().Add(-(s.rewind + parityRewindMargin)))
		}
		switch {
		case s.state != "":
			r.rc.Status = s.state
			r.n.handle(ctx, stateEvent{runID: r.id, status: s.state})
		case s.health != "":
			r.rc.Health = s.health
			r.n.handleHealth(ctx, healthEvent{runID: r.id, health: s.health, reason: s.reason, nudge: true})
		default:
			r.t.Fatalf("parity step %s has no event", r.label(s.item))
		}
	}
}

// --- fixtures

func parityMilestones(n int) []byte {
	titles := []string{"Classify retryable failures", "Add backoff with jitter", "Persist retry attempts", "Show the retry history", "Docs and regression tests"}
	ms := make([]apitypes.Milestone, 0, n)
	for i := 0; i < n; i++ {
		ms = append(ms, apitypes.Milestone{ID: fmt.Sprintf("M%d", i+1), Title: titles[i]})
	}
	b, _ := json.Marshal(ms)
	return b
}

func parityIDs(ids ...string) []byte {
	if len(ids) == 0 {
		return nil
	}
	b, _ := json.Marshal(ids)
	return b
}

// withMilestones freezes 3 milestones, marks `done` of them complete and `active` in progress, and
// tells the anchor the thread already carries a line for the completed count (the earlier lines
// are not part of the step under test).
func withMilestones(done int, active string) func(r *parityRun) {
	return func(r *parityRun) {
		r.rc.MilestonesFrozen = parityMilestones(3)
		completed := []string{"M1", "M2", "M3"}[:done]
		r.rc.MilestonesCompleted = parityIDs(completed...)
		if active != "" {
			r.rc.MilestonesInProgress = parityIDs(active)
		}
		if r.ls.row != nil {
			r.ls.row.MilestonesNotifiedCompleted = pgtype.Int4{Int32: int32(done), Valid: true} //nolint:gosec // G115: at most 3
		}
	}
}

func parityMR(r *parityRun) {
	r.rc.MrIid = text8(4711)
	r.rc.MrWebUrl = txt("https://github.com/acme/api/pull/4711")
}

func parityWeeklyBlock(fixes ...apitypes.WeeklyLimitFixDTO) *apitypes.WeeklyLimitDTO {
	return &apitypes.WeeklyLimitDTO{
		Reason: "can_switch", AlternativeLabel: "spare", CredentialLabel: "work", Tier: apitypes.WeeklyLimitTierWarning,
		Fix: fixes,
	}
}

// parkEdit stages a usage-limit park on the run context.
func parkEdit(rateLimitType string, retry time.Duration, count int32) func(r *parityRun) {
	return func(r *parityRun) {
		r.rc.RateLimitType = txt(rateLimitType)
		if retry > 0 {
			r.rc.RetryNotBefore = ts(parityT0.Add(retry))
		} else {
			r.rc.RetryNotBefore = pgtype.Timestamptz{}
		}
		r.rc.LimitWaitCount = count
		r.rc.StatusSince = ts(parityT0.Add(time.Hour))
	}
}

// pubParkEdit stages a publication-phase forge park: timed when retry > 0, an owner hold with the
// given reason otherwise.
func pubParkEdit(retry time.Duration, holdReason string) func(r *parityRun) {
	return func(r *parityRun) {
		r.rc.RecoveryWaitCause = txt("forge_unreachable")
		r.rc.Branch = txt("agent/issue-4906")
		r.rc.StatusSince = ts(parityT0.Add(time.Hour))
		if retry > 0 {
			r.rc.RecoveryRetryNotBefore = ts(parityT0.Add(retry))
		}
		r.ls.crossCheckRun.RecoveryWaitPhase = txt("publication")
		r.ls.pubSide = &store.RunPublicationResume{RunID: r.id, State: "active", WaitStartedAt: ts(parityT0.Add(time.Hour))}
		if holdReason != "" {
			r.ls.pubSide.HoldReason = txt(holdReason)
		}
	}
}

// resumeEdit clears every park field, as the run does once it is running again.
func resumeEdit(r *parityRun) {
	r.rc.HoldReason = pgtype.Text{}
	r.rc.RecoveryWaitCause = pgtype.Text{}
	r.rc.RecoveryRetryNotBefore = pgtype.Timestamptz{}
	r.rc.RetryNotBefore = pgtype.Timestamptz{}
	r.ls.crossCheckRun.RecoveryWaitPhase = pgtype.Text{}
	r.ls.pubSide = nil
}

func holdEdit(reason string, extra func(r *parityRun)) func(r *parityRun) {
	return func(r *parityRun) {
		r.rc.HoldReason = txt(reason)
		r.rc.StatusSince = ts(parityT0.Add(2*time.Hour + 30*time.Minute))
		if extra != nil {
			extra(r)
		}
	}
}

const (
	parityPlanV1 = "## Plan\n\n1. Classify retryable webhook failures\n2. Back off with jitter in the forge client\n3. Persist retry attempts and show them on the run"
	parityPlanV2 = parityPlanV1 + "\n4. Show the retry history in the CLI"
)

func parityRuns() []parityRunSpec {
	terminal := func(item, status string, edit func(r *parityRun)) []parityStep {
		return []parityStep{{item: item, state: status, edit: edit}}
	}
	return []parityRunSpec{
		{label: "milestones", steps: []parityStep{
			{item: "1-of-3", state: "running", edit: func(r *parityRun) {
				r.rc.MilestonesFrozen = parityMilestones(3)
				r.rc.MilestonesCompleted = parityIDs("M1")
				r.rc.MilestonesInProgress = parityIDs("M2")
			}},
			{item: "report-redelivered", state: "running", quiet: "the completed count did not advance, so a redelivered running report posts nothing"},
			{item: "2-of-3", state: "running", edit: func(r *parityRun) {
				r.rc.MilestonesCompleted = parityIDs("M1", "M2")
				r.rc.MilestonesInProgress = parityIDs("M3")
			}},
			{item: "3-of-3", state: "running", edit: func(r *parityRun) {
				r.rc.MilestonesCompleted = parityIDs("M1", "M2", "M3")
				r.rc.MilestonesInProgress = nil
			}},
		}},
		{label: "usage-limit", steps: []parityStep{
			{item: "park", state: "limit_wait", edit: parkEdit("five_hour", 3*time.Hour, 1)},
			{item: "park-redelivered", state: "limit_wait"},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 2*time.Hour + 13*time.Minute},
		}},
		{label: "credential-switch", setup: withMilestones(1, "M2"), steps: []parityStep{
			{item: "park", state: "limit_wait", edit: parkEdit("five_hour", 3*time.Hour, 2)},
			{item: "resume-on-new-token", state: "running", rewind: 45 * time.Minute, edit: func(r *parityRun) {
				resumeEdit(r)
				r.ls.credSwitch = []byte(`{"label":"spare-token"}`)
			}},
		}},
		{label: "weekly-limit", weekly: func(id uuid.UUID) *apitypes.WeeklyLimitDTO {
			return parityWeeklyBlock(apitypes.WeeklyLimitFixDTO{Kind: "set_token", TargetID: "spare", Command: "uzi run set-token " + id.String() + " -- spare"})
		}, steps: []parityStep{
			{item: "park", state: "limit_wait", edit: parkEdit("seven_day", 5*time.Hour, 1)},
		}},
		{label: "weekly-limit-no-block", weekly: func(uuid.UUID) *apitypes.WeeklyLimitDTO { return nil }, steps: []parityStep{
			{item: "park", state: "limit_wait", edit: parkEdit("seven_day", 5*time.Hour, 1)},
		}},
		{label: "gateway-timed", steps: []parityStep{
			{item: "park", state: "limit_wait", edit: parkEdit(workersvc.RateLimitTypeProviderGatewayLimit, 30*time.Minute, 1)},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 30 * time.Minute},
		}},
		{label: "gateway-untimed", steps: []parityStep{
			{item: "park", state: "limit_wait", edit: parkEdit(workersvc.RateLimitTypeProviderGatewayLimit, 0, 4)},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 6*time.Hour + 40*time.Minute},
		}},
		{label: "publication-timed", steps: []parityStep{
			{item: "park", state: "recovery_wait", edit: pubParkEdit(2*time.Hour, "")},
			{item: "park-redelivered", state: "recovery_wait", quiet: "the owner episode is already announced"},
			{item: "retried-running", state: "running", edit: resumeEdit, quiet: "a timed wait ends by automatic retry, which is not news"},
		}},
		{label: "publication-hold", steps: []parityStep{
			{item: "hold", state: "recovery_wait", edit: func(r *parityRun) {
				parityMR(r)
				pubParkEdit(0, "publication_retry_exhausted")(r)
			}},
			{item: "hold-redelivered", state: "recovery_wait", quiet: "the hold is already announced"},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 3*time.Hour + 10*time.Minute},
		}},
		{label: "publication-first-root", noStart: true, steps: []parityStep{
			{item: "hold-first-event", state: "recovery_wait", edit: pubParkEdit(0, "publication_forge_auth_rejected"),
				cardQuiet: "card mode: the run has no anchor yet, so the writer creates the root and the reply is dropped"},
		}},
		{label: "iteration-hold", steps: []parityStep{
			{item: "hold", state: "paused", edit: holdEdit("iteration_budget_exhausted", func(r *parityRun) {
				r.rc.BudgetWallSeconds = pgtype.Int4{Int32: 7200, Valid: true}
			})},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 20 * time.Minute},
		}},
		{label: "provider-hold", setup: func(r *parityRun) {
			withMilestones(1, "M2")(r)
			r.rc.ProviderParkCount = 3
			r.rc.ProviderParkStreakStartedAt = ts(parityT0)
		}, steps: []parityStep{
			{item: "hold", state: "paused", edit: holdEdit("provider_unavailable", nil)},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 50 * time.Minute},
		}},
		{label: "weekly-reserve-hold", setup: withMilestones(1, "M2"), weekly: func(id uuid.UUID) *apitypes.WeeklyLimitDTO {
			return parityWeeklyBlock(
				apitypes.WeeklyLimitFixDTO{Kind: "resume_reserve", Command: "uzi run resume " + id.String()},
				apitypes.WeeklyLimitFixDTO{Kind: "set_token", TargetID: "spare", Command: "uzi run set-token " + id.String() + " -- spare"})
		}, steps: []parityStep{
			{item: "hold", state: "paused", edit: holdEdit("weekly_reserve", nil)},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 4 * time.Hour},
		}},
		{label: "owner-pause", setup: withMilestones(1, "M2"), steps: []parityStep{
			{item: "pause", state: "paused", edit: func(r *parityRun) {
				r.rc.CheckpointTip = txt("9f8e7d6c5b4a39281706")
				r.rc.StatusSince = ts(parityT0.Add(2 * time.Hour))
			}},
			{item: "resume", state: "running", edit: resumeEdit, rewind: 15 * time.Minute},
		}},
		{label: "gate", setup: func(r *parityRun) {
			r.rc.RepoAgentNames = []string{"frontend-dev", "backend-dev"}
			r.rc.RepoAgentFolder = ".claude/agents"
		}, steps: []parityStep{
			{item: "plan-and-gate", state: "awaiting_approval", edit: func(r *parityRun) {
				r.rc.PlanMd = txt(parityPlanV1)
				r.rc.GateRevision = 3
				r.ls.planCount = 1
			}},
			{item: "gate-redelivered", state: "awaiting_approval", quiet: "the plan generation did not advance"},
			{item: "approval-idle-nudge", health: healthApprovalIdle, reason: "no response for 25 minutes"},
			{item: "revised-plan-and-gate", state: "awaiting_approval", edit: func(r *parityRun) {
				r.rc.PlanMd = txt(parityPlanV2)
				r.rc.GateRevision = 4
				r.ls.planCount = 2
			}},
			{item: "approved-running", state: "running", quiet: "closing the gate edits the card and posts nothing"},
		}},
		{label: "question", steps: []parityStep{
			{item: "first-question", state: "awaiting_input", edit: func(r *parityRun) {
				r.ls.question = questionJSON(r.t, "q-1", runquestion.Item{
					Header: "Storage backend", Question: "Which store should the cache use?",
					Options: []runquestion.Option{{Label: "Postgres", Description: "one more table"}, {Label: "Redis", Description: "a new dependency"}},
				})
			}},
			{item: "question-redelivered", state: "awaiting_input", quiet: "the same question is already on screen"},
			{item: "answered-running", state: "running", quiet: "answering closes the card with an edit and posts nothing"},
			{item: "second-question", state: "awaiting_input", edit: func(r *parityRun) {
				r.ls.question = questionJSON(r.t, "q-2", runquestion.Item{Header: "Rollout", Question: "Ship behind a flag?"})
			}},
		}},
		{label: "completed", steps: terminal("done", "completed", parityMR)},
		{label: "completed-scope-capped", setup: withMilestones(2, ""), steps: terminal("done", "completed", func(r *parityRun) {
			parityMR(r)
			r.rc.StopKind = txt("scope_capped")
		})},
		{label: "completed-advisory", steps: terminal("done", "completed", func(r *parityRun) {
			parityMR(r)
			r.ls.codeCC = &store.CrossCheck{Outcome: txt("failed"), ReasonClass: txt("model_timeout")}
		})},
		{label: "completed-advisory-read-error", steps: terminal("done", "completed", func(r *parityRun) {
			parityMR(r)
			r.ls.codeCCErr = errors.New("database unavailable")
		})},
		{label: "failed", steps: terminal("failed", "failed", func(r *parityRun) {
			r.rc.FailureReason = txt("tests failed in <module> & the run timed out")
		})},
		{label: "failed-needs-landing", steps: terminal("failed", "failed", func(r *parityRun) {
			r.rc.FailureReason = txt("branch changes .github/workflows without the workflow scope")
			r.rc.FailOrigin = txt("workflow_scope_missing")
			r.rc.HasPreservedPatch = true
		})},
		{label: "cancelled", steps: terminal("cancelled", "cancelled", nil)},
		{label: "plan-rejected", steps: terminal("rejected", "failed", func(r *parityRun) { r.rc.StopKind = txt("plan_rejected") })},
		{label: "health-nudges", steps: []parityStep{
			{item: "stalled", health: healthStalled, reason: "no tool output for 14 minutes"},
			{item: "looping-repeating", health: healthLooping, reason: "the same Bash call ran 6 times"},
			{item: "looping-not-saving", health: healthLooping, reason: reasonPersistFailing},
			{item: "publication-withheld", health: healthPublicationWithheld, reason: "a secret scan blocked the checkpoint"},
		}},
		{label: "health-slow", extCap: 57600, setup: func(r *parityRun) {
			r.rc.StartedAt = ts(parityT0)
			r.rc.BudgetWallSeconds = pgtype.Int4{Int32: 7200, Valid: true}
			r.rc.CheckpointTipAt = ts(parityT0.Add(55 * time.Minute))
		}, steps: []parityStep{
			{item: "near-timeout-with-extend", health: healthSlow, reason: "it has used most of its time"},
		}},
		{label: "health-slow-no-extend", extCap: 0, setup: func(r *parityRun) {
			r.rc.StartedAt = ts(parityT0)
			r.rc.BudgetWallSeconds = pgtype.Int4{Int32: 7200, Valid: true}
		}, steps: []parityStep{
			{item: "near-timeout-extension-off", health: healthSlow, reason: "it has used most of its time"},
		}},
		{label: "health-waiting", setup: func(r *parityRun) { r.rc.Status = "queued" }, steps: []parityStep{
			{item: "waiting-worker", health: healthWaitingWorker, reason: "no worker has capacity for this repo"},
			{item: "waiting-verdict-undelivered", health: healthWaitingWorker, reason: reasonVerdictUndelivered},
			{item: "waiting-custody-bound", health: healthWaitingWorker, reason: apitypes.ReasonCustodyRunHoldBound},
		}},
	}
}

// --- notifications

type parityNotification struct {
	// kind is the notification kind the producer publishes. It labels the step and is passed to
	// notifyEvent.kind; the rendered message does not depend on it.
	kind string
	ev   notifyEvent
}

func parityNotifications() []parityNotification {
	soon := parityT0.Add(26 * time.Hour)
	seen := parityT0.Add(24 * time.Hour)
	dateFact := func(label string, at time.Time) string {
		return fmt.Sprintf("%s <!date^%d^{time}|%s>", label, at.Unix(), at.UTC().Format("15:04 MST"))
	}
	n := func(kind string, ev notifyEvent) parityNotification {
		ev.userID = parityUser
		ev.kind = kind
		return parityNotification{kind: kind, ev: ev}
	}
	return []parityNotification{
		n("schedule_error", notifyEvent{emoji: "⏸️", title: "Scheduled run paused",
			body: "A scheduled run was paused because the repo was disconnected. Reconnect the repo or update the schedule to resume it."}),
		n("selfimprove_skipped", notifyEvent{emoji: "🔧", title: "Self-improvement cycle skipped", body: "No open recommendations to act on."}),
		n("ci_autofix_halted", notifyEvent{emoji: "🛑", title: "CI auto-fix stopped", linkLabel: "Open the pipeline",
			body: "uzi stopped fixing CI automatically on agent/issue-4850: it reached the attempt limit. Use Fix CI in uzi to try again yourself.",
			link: "https://github.com/acme/api/actions/runs/991"}),
		n("mr_rework_halted", notifyEvent{emoji: "✋", title: "MR rework stopped",
			body:  "uzi stopped reworking review comments automatically on agent/issue-4850. To run another cycle, press Rework now on the run page.",
			facts: []string{"`3`-cycle limit"}, link: "https://uzi.example/runs/" + parityRunID(0).String()}),
		n("judge_review", notifyEvent{emoji: "🔎", title: "Run review ready", link: "https://uzi.example/reviews/42",
			facts: []string{"✅ *Approve*", "2 recommendations", "`improve_agent`", "`adjust_template`"},
			body:  "The run met its plan.\n\n- Tests cover the new retry path.\n- One follow-up: document the backoff cap."}),
		n("vault_locked", notifyEvent{emoji: "🔒", title: "Your vault is locked", link: "https://uzi.example/settings/vault",
			body:  "Queued runs and firing schedules cannot start until you unlock it.",
			facts: []string{"*2* queued runs", "*1* firing schedule"}}),
		n("early_limit_reset", notifyEvent{emoji: "🚨", title: "7-DAY RATE LIMIT RESET EARLY",
			body:  "Anthropic reopened your weekly window ahead of schedule.",
			facts: []string{"reset ~2h early", dateFact("observed", seen), dateFact("expected", soon)}}),
		n("weekly_limit_warning", notifyEvent{emoji: "⚠️", title: "WEEKLY LIMIT NEARLY REACHED",
			body:  "**work** is at 88% of its 90% weekly limit.\n1 run uses this credential:\n• `00000000` Parity - waits: `uzi run set-token 00000000 -- spare`",
			facts: []string{dateFact("resets", soon)}}),
		n("guardrail_override_decided", notifyEvent{emoji: "✅", title: "Guardrail override approved", link: "https://uzi.example/repos",
			body: "Your request to override the guardrail on acme/api was approved."}),
		n("guard_role_excluded", notifyEvent{emoji: "🛡️", title: "A guard role was left out of this run", link: "https://uzi.example/runs/" + parityRunID(1).String(),
			body: "The spec-keeper role was excluded, so specs were not checked."}),
		n("custody_episode", notifyEvent{emoji: "🛑", title: "Unpublished work is blocking your runs", link: "https://uzi.example/workers",
			body:  "Held work at your limit is stopping new runs from starting.",
			facts: []string{"*4* open holds", "*4* admission units", "*2* blocked runs", "`uzi run discard <run> --hold <id>`"}}),
		n("health_episode", notifyEvent{emoji: "🛑", title: "uzi found problems that need you", link: "https://uzi.example/settings/health",
			body:  "Disk: the worker volume is 96% full\n\nQueue: 14 runs are waiting",
			facts: []string{"*2* checks in danger"}}),
		n("unknown_kind", notifyEvent{title: "Something happened", body: "A notification of a kind this notifier has no special case for."}),
	}
}

func runParityNotifications(t *testing.T, mode parityMode, fp *parityPoster, configure func(*Notifier)) {
	t.Helper()
	ls := &liveStore{fakeNotifStore: &fakeNotifStore{}, slackID: "U1", user: store.User{ID: parityUser}}
	var st NotifierStore = ls
	if mode == parityCard {
		st = &cardLive{liveStore: ls}
	}
	n := NewNotifier(st, fp, fixedBase, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if mode == parityCard {
		n.SetRunCardSource(fakeCardSource{})
	}
	if configure != nil {
		configure(n)
	}
	for _, c := range parityNotifications() {
		fp.step = "notify/" + c.kind
		n.handleNotify(context.Background(), c.ev)
	}
}

// runParityScript plays the whole script against a fresh notifier per run in the given mode and
// returns every post in order. configure, when non-nil, is applied to each notifier right after
// NewNotifier (the notifications' included); nil adds nothing.
func runParityScript(t *testing.T, mode parityMode, configure func(*Notifier)) []postRecord {
	t.Helper()
	fp := &parityPoster{fakePoster: &fakePoster{dmFor: map[string]string{"U1": "D1"}}}
	for i, spec := range parityRuns() {
		newParityRun(t, mode, i, spec, fp, configure).play()
	}
	runParityNotifications(t, mode, fp, configure)
	if fp.err != nil {
		t.Fatal(fp.err)
	}
	return fp.posts
}

// parityStepInfo names one scripted step and, when it posts nothing today, why.
type parityStepInfo struct{ label, quiet string }

func parityScriptSteps(mode parityMode) []parityStepInfo {
	var out []parityStepInfo
	for _, spec := range parityRuns() {
		if mode == parityLegacy && !spec.noStart {
			out = append(out, parityStepInfo{spec.label + "/start", ""})
		}
		for _, s := range spec.steps {
			quiet := s.quiet
			if mode == parityCard && s.cardQuiet != "" {
				quiet = s.cardQuiet
			}
			out = append(out, parityStepInfo{spec.label + "/" + s.item, quiet})
		}
	}
	for _, c := range parityNotifications() {
		out = append(out, parityStepInfo{"notify/" + c.kind, ""})
	}
	return out
}

func parityCounts(recs []postRecord) map[string]int {
	counts := make(map[string]int)
	for _, r := range recs {
		counts[r.Step]++
	}
	return counts
}

func TestNotifierPrefsParityGolden(t *testing.T) {
	got := parityGolden{
		Legacy: runParityScript(t, parityLegacy, nil),
		Card:   runParityScript(t, parityCard, nil),
	}
	gotJSON, err := parityJSON(got, true)
	if err != nil {
		t.Fatal(err)
	}
	gotJSON = append(gotJSON, '\n')
	path := filepath.Join("testdata", parityGoldenFile)
	if *updateCardGoldens {
		if err := os.WriteFile(path, gotJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	wantJSON, err := os.ReadFile(path) //nolint:gosec // G304: a fixed testdata path
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if bytes.Equal(gotJSON, wantJSON) {
		return
	}
	var want parityGolden
	if err := json.Unmarshal(wantJSON, &want); err != nil {
		t.Fatalf("golden %s does not parse: %v", path, err)
	}
	for _, m := range []struct {
		mode      parityMode
		got, want []postRecord
	}{{parityLegacy, got.Legacy, want.Legacy}, {parityCard, got.Card, want.Card}} {
		if msg := firstParityMismatch(m.got, m.want); msg != "" {
			t.Fatalf("%s mode differs from %s (run with -update to rewrite): %s", m.mode, path, msg)
		}
	}
	t.Fatalf("golden %s differs in formatting only (run with -update to rewrite)", path)
}

// firstParityMismatch reports the first differing post of two lists, bounded, or "" when equal.
func firstParityMismatch(got, want []postRecord) string {
	const limit = 1500
	full := func(rec postRecord) string {
		b, _ := parityJSON(rec, false)
		return string(b)
	}
	// clip shortens only the failure text; records are compared in full, so a change past the
	// cutoff still reports a mismatch.
	clip := func(rec postRecord) string {
		s := full(rec)
		if len(s) > limit {
			s = s[:limit] + "..."
		}
		return s
	}
	for i := 0; i < len(got) || i < len(want); i++ {
		switch {
		case i >= len(want):
			return fmt.Sprintf("post %d is extra (%d posts, golden has %d): %s", i, len(got), len(want), clip(got[i]))
		case i >= len(got):
			return fmt.Sprintf("post %d is missing (%d posts, golden has %d): %s", i, len(got), len(want), clip(want[i]))
		}
		if full(got[i]) != full(want[i]) {
			return fmt.Sprintf("post %d differs\n got: %s\nwant: %s", i, clip(got[i]), clip(want[i]))
		}
	}
	return ""
}

// A difference past the failure-text cutoff is still a mismatch (CodeRabbit on PR #4906).
func TestFirstParityMismatchComparesFullRecords(t *testing.T) {
	long := strings.Repeat("x", 2000)
	want := []postRecord{{Step: "s", Fallback: long + "a"}}
	got := []postRecord{{Step: "s", Fallback: long + "b"}}
	if msg := firstParityMismatch(got, want); msg == "" {
		t.Fatal("records differing only past the clip limit compared equal")
	}
	if msg := firstParityMismatch(want, want); msg != "" {
		t.Fatalf("identical records reported a mismatch: %s", msg)
	}
}

// Every scripted step posts today, except the steps that name why not; the golden would otherwise
// pin a script whose items silently stopped exercising their class.
func TestNotifierPrefsParityScriptCoversEveryStep(t *testing.T) {
	for _, mode := range parityModes {
		t.Run(string(mode), func(t *testing.T) {
			counts := parityCounts(runParityScript(t, mode, nil))
			seen := make(map[string]bool)
			for _, s := range parityScriptSteps(mode) {
				if seen[s.label] {
					t.Errorf("step %s is scripted twice", s.label)
				}
				seen[s.label] = true
				switch got := counts[s.label]; {
				case s.quiet == "" && got == 0:
					t.Errorf("step %s posted nothing", s.label)
				case s.quiet != "" && got != 0:
					t.Errorf("step %s is marked quiet (%s) but posted %d", s.label, s.quiet, got)
				}
			}
			for label := range counts {
				if !seen[label] {
					t.Errorf("posts recorded under unscripted step %q", label)
				}
			}
		})
	}
}
