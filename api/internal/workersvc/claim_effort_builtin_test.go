package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115: every claim that ships an effort says whether the shipped level came from uzi's built-in
// default (a provider model-map level may then replace it) or from an explicit choice (it may not). These
// tests drive the real claim paths and read the wire keys, so a flag that is wrong on the wire fails here.

// effortWireObject marshals v and returns its top-level JSON object.
func effortWireObject(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return m
}

// requireBuiltinKey checks the omitempty contract: the key is present (true) exactly when want, else absent.
func requireBuiltinKey(t *testing.T, name string, m map[string]any, key string, want bool) {
	t.Helper()
	v, present := m[key]
	if present != want || (present && v != true) {
		t.Errorf("%s: wire %s = %v (present %v), want present=%v", name, key, v, present, want)
	}
}

func TestLeadClaimDefaultEffortBuiltin(t *testing.T) {
	cases := []struct {
		name         string
		account      string // users.default_effort ("" = NULL)
		runEffort    string // frozen runs.effort with source run_override
		templatePin  string // the lead template's Claude effort pin
		wantEffort   string // "" = none shipped
		wantSource   string
		wantBuiltin  bool
		wantNoEffort bool
	}{
		{name: "a blank account preference is the built-in", wantEffort: "medium", wantSource: "builtin", wantBuiltin: true},
		{name: "a corrupt stored preference falls back to the built-in", account: "HI gh", wantEffort: "medium", wantSource: "builtin", wantBuiltin: true},
		{name: "an explicit run override is not built-in", runEffort: "high", wantEffort: "high", wantSource: "run_override"},
		{name: "a run override equal to the built-in level is still explicit", runEffort: "medium", wantEffort: "medium", wantSource: "run_override"},
		{name: "a lead template pin with the account preference unset is not built-in", templatePin: "low", wantEffort: "low", wantSource: "template"},
		{name: "an account level is not built-in", account: "xhigh", wantEffort: "xhigh", wantSource: "user_default"},
		{name: "an account level equal to the built-in is still explicit", account: "medium", wantEffort: "medium", wantSource: "user_default"},
		{name: "the account Runtime default ships no level and is not built-in", account: "runtime", wantSource: "user_default", wantNoEffort: true},
		{name: "a run override beats the account level", account: "low", runEffort: "max", wantEffort: "max", wantSource: "run_override"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := leadClaimFake(t, "issue", func(r *store.Run) {
				if tc.runEffort != "" {
					r.Effort = pgconv.TextOrNull(tc.runEffort)
					r.EffortSource = pgconv.TextOrNull("run_override")
				}
			})
			fs.defaultEffort = pgconv.TextOrNull(tc.account)
			if tc.templatePin != "" {
				fs.templates = []store.AgentTemplate{{Name: "lead", Effort: pgconv.TextOrNull(tc.templatePin)}}
			}
			p := leadClaim(t, fs)
			if tc.wantNoEffort != (p.Config.DefaultEffort == nil) || derefOr(p.Config.DefaultEffort, "") != tc.wantEffort {
				t.Fatalf("default_effort = %v, want %q (none=%v)", p.Config.DefaultEffort, tc.wantEffort, tc.wantNoEffort)
			}
			if got := derefOr(p.Config.DefaultEffortSource, ""); got != tc.wantSource {
				t.Fatalf("default_effort_source = %q, want %q", got, tc.wantSource)
			}
			if p.Config.DefaultEffortBuiltin != tc.wantBuiltin {
				t.Errorf("DefaultEffortBuiltin = %v, want %v", p.Config.DefaultEffortBuiltin, tc.wantBuiltin)
			}
			requireBuiltinKey(t, tc.name, effortWireObject(t, p.Config), "default_effort_builtin", tc.wantBuiltin)
		})
	}
}

// TestLeadClaimPlanPhaseEffortBuiltin: the plan pair carries its OWN winning source. A planning default
// is explicit (false) even when the implement effort is built-in; a copied built-in implement effort is
// built-in (true); a copied run override or template pin is not.
func TestLeadClaimPlanPhaseEffortBuiltin(t *testing.T) {
	cases := []struct {
		name          string
		planModel     string
		planEffort    string
		account       string
		runEffort     string
		wantPlanBuilt bool
		wantImplBuilt bool
		wantPlanSrc   string
	}{
		{name: "a planning default is explicit while the implement effort stays built-in", planEffort: "high", wantPlanBuilt: false, wantImplBuilt: true, wantPlanSrc: "user_planning_default"},
		{name: "a copied built-in implement effort carries its built-in-ness", planModel: "opus", wantPlanBuilt: true, wantImplBuilt: true, wantPlanSrc: "builtin"},
		{name: "a copied account level is explicit", planModel: "opus", account: "low", wantPlanBuilt: false, wantImplBuilt: false, wantPlanSrc: "user_default"},
		{name: "a copied run override is explicit", planModel: "opus", runEffort: "max", wantPlanBuilt: false, wantImplBuilt: false, wantPlanSrc: "run_override"},
		{name: "a planning model with a planning effort is explicit", planModel: "opus", planEffort: "low", wantPlanBuilt: false, wantImplBuilt: true, wantPlanSrc: "user_planning_default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := leadClaimFake(t, "issue", func(r *store.Run) {
				if tc.runEffort != "" {
					r.Effort = pgconv.TextOrNull(tc.runEffort)
					r.EffortSource = pgconv.TextOrNull("run_override")
				}
			})
			fs.defaultEffort = pgconv.TextOrNull(tc.account)
			fs.planningModel = pgconv.TextOrNull(tc.planModel)
			fs.planningEffort = pgconv.TextOrNull(tc.planEffort)
			// A claim carrying a plan_phase requires the worker's phase-models capability.
			w := worker()
			w.ProtocolCapabilities = []string{phaseModelsCapability(HarnessClaude)}
			pp, err := newOffModeService(fs, newBox(t), testParams()).Claim(context.Background(), w, nil)
			if err != nil || pp == nil {
				t.Fatalf("Claim: %v (payload=%v)", err, pp)
			}
			p := *pp
			plan := p.Config.PlanPhase
			if plan == nil {
				t.Fatal("no plan_phase on the claim")
			}
			if plan.EffortSource != tc.wantPlanSrc {
				t.Fatalf("plan_phase.effort_source = %q, want %q", plan.EffortSource, tc.wantPlanSrc)
			}
			if plan.EffortBuiltin != tc.wantPlanBuilt {
				t.Errorf("plan_phase.EffortBuiltin = %v, want %v", plan.EffortBuiltin, tc.wantPlanBuilt)
			}
			if p.Config.DefaultEffortBuiltin != tc.wantImplBuilt {
				t.Errorf("DefaultEffortBuiltin = %v, want %v", p.Config.DefaultEffortBuiltin, tc.wantImplBuilt)
			}
			phaseWire, _ := effortWireObject(t, p.Config)["plan_phase"].(map[string]any)
			requireBuiltinKey(t, tc.name, phaseWire, "effort_builtin", tc.wantPlanBuilt)
		})
	}
}

// TestReviewClaimEffortBuiltin covers a task-review claim: task_review_effort_builtin is true only for a
// blank review column that inherited a built-in worker effort with no run override, and the claim's
// default_effort_builtin follows the winning source of the shipped worker effort (a run override reaches
// this non-lead lane).
func TestReviewClaimEffortBuiltin(t *testing.T) {
	capable := []string{capability.TaskReviewSettingsV1}
	cases := []struct {
		name            string
		caps            []string
		review          string
		worker          string
		runOverride     string
		wantReview      bool
		wantReviewLevel string // "" = none shipped
		wantDefault     bool
	}{
		{name: "inherited built-in", caps: capable, wantReview: true, wantReviewLevel: "medium", wantDefault: true},
		{name: "a corrupt worker effort inherits as the built-in", caps: capable, worker: "bogus", wantReview: true, wantReviewLevel: "medium", wantDefault: true},
		{name: "a review column that is set is explicit", caps: capable, review: "high", wantReview: false, wantReviewLevel: "high", wantDefault: true},
		{name: "a review column equal to the built-in is explicit", caps: capable, review: "medium", wantReview: false, wantReviewLevel: "medium", wantDefault: true},
		{name: "an inherited explicit worker level is explicit", caps: capable, worker: "low", wantReview: false, wantReviewLevel: "low", wantDefault: false},
		{name: "a run override applied is not built-in", caps: capable, runOverride: "max", wantReview: false, wantReviewLevel: "medium", wantDefault: false},
		{name: "an inherited Runtime default worker ships no level", caps: capable, worker: "runtime", wantReview: false, wantDefault: false},
		{name: "an explicit review Runtime default ships no level", caps: capable, review: "runtime", wantReview: false, wantDefault: true},
		{name: "a worker that withholds the review settings ships no review level", caps: nil, wantReview: false, wantDefault: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := reviewClaim(t, "claude", tc.caps, func(fs *fakeStore) {
				fs.taskReviewEffort = pgconv.TextOrNull(tc.review)
				fs.defaultEffort = pgconv.TextOrNull(tc.worker)
				if tc.runOverride != "" {
					fs.claimRun.Effort = pgconv.TextOrNull(tc.runOverride)
					fs.claimRun.EffortSource = pgconv.TextOrNull("run_override")
				}
			})
			if got := derefOr(p.TaskReviewEffort, ""); got != tc.wantReviewLevel {
				t.Fatalf("task_review_effort = %q, want %q", got, tc.wantReviewLevel)
			}
			if p.TaskReviewEffortBuiltin != tc.wantReview {
				t.Errorf("TaskReviewEffortBuiltin = %v, want %v", p.TaskReviewEffortBuiltin, tc.wantReview)
			}
			if p.Config.DefaultEffortBuiltin != tc.wantDefault {
				t.Errorf("DefaultEffortBuiltin = %v, want %v", p.Config.DefaultEffortBuiltin, tc.wantDefault)
			}
			requireBuiltinKey(t, tc.name, effortWireObject(t, p), "task_review_effort_builtin", tc.wantReview)
		})
	}
}

// TestNonReviewClaimNeverCarriesTaskReviewEffortBuiltin: only a review claim carries the flag.
func TestNonReviewClaimNeverCarriesTaskReviewEffortBuiltin(t *testing.T) {
	fs := leadClaimFake(t, "task", nil)
	w := worker()
	w.ProtocolCapabilities = []string{capability.TaskReviewSettingsV1}
	p, err := newOffModeService(fs, newBox(t), testParams()).Claim(context.Background(), w, nil)
	if err != nil || p == nil {
		t.Fatalf("Claim: %v", err)
	}
	if p.TaskReviewEffortBuiltin {
		t.Fatal("a non-review claim carries task_review_effort_builtin")
	}
}

func TestChatClaimDefaultEffortBuiltin(t *testing.T) {
	for _, tc := range []struct {
		name, account string
		want          bool
		wantNone      bool
	}{
		{name: "the owner has not chosen", want: true},
		{name: "an explicit level", account: "max"},
		{name: "an explicit level equal to the built-in", account: "medium"},
		{name: "Runtime default ships no level", account: "runtime", wantNone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := newBox(t)
			sealedTok, _ := box.Seal([]byte("anthropic-chat-builtin-abcdef1234567890"))
			uid := uuid.New()
			fs := &fakeStore{
				chatClaimRun:  store.Run{ID: uuid.New(), UserID: uid, Kind: runkind.Chat, Status: "claimed", Title: pgtype.Text{String: "t", Valid: true}},
				anthropic:     sealedTok,
				defaultEffort: pgconv.TextOrNull(tc.account),
			}
			p, err := newOffModeService(fs, box, testParams()).ClaimChat(context.Background(), store.Worker{ID: uuid.New(), UserID: uid})
			if err != nil || p == nil {
				t.Fatalf("ClaimChat: payload=%v err=%v", p, err)
			}
			if tc.wantNone != (p.Config.DefaultEffort == nil) {
				t.Fatalf("default_effort = %v, want none=%v", p.Config.DefaultEffort, tc.wantNone)
			}
			if p.Config.DefaultEffortBuiltin != tc.want {
				t.Errorf("DefaultEffortBuiltin = %v, want %v", p.Config.DefaultEffortBuiltin, tc.want)
			}
			requireBuiltinKey(t, tc.name, effortWireObject(t, p.Config), "default_effort_builtin", tc.want)
		})
	}
}

func TestJudgeClaimDefaultEffortBuiltin(t *testing.T) {
	for _, tc := range []struct {
		name, account string
		readErr       error
		want          bool
		wantNone      bool
	}{
		{name: "the owner has not chosen", want: true},
		{name: "an explicit level", account: "high"},
		{name: "Runtime default ships no level", account: "runtime", wantNone: true},
		{name: "a best-effort read failure falls back to the built-in", readErr: errors.New("db down"), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := newBox(t)
			sealedTok, _ := box.Seal([]byte("anthropic-judge-token-abcdef1234567890"))
			uid, target := uuid.New(), uuid.New()
			fs := &fakeStore{claimRun: judgeRun(uid, target), anthropic: sealedTok, defaultEffort: pgconv.TextOrNull(tc.account), defaultEffortErr: tc.readErr}
			svc := newOffModeService(fs, box, testParams())
			svc.SetSettings(fakeSettings{enabled: true, model: "haiku"})
			p, err := svc.Claim(context.Background(), store.Worker{ID: uuid.New(), UserID: uid}, nil)
			if err != nil || p == nil {
				t.Fatalf("Claim: payload=%v err=%v", p, err)
			}
			if tc.wantNone != (p.Config.DefaultEffort == nil) {
				t.Fatalf("default_effort = %v, want none=%v", p.Config.DefaultEffort, tc.wantNone)
			}
			if p.Config.DefaultEffortBuiltin != tc.want {
				t.Errorf("DefaultEffortBuiltin = %v, want %v", p.Config.DefaultEffortBuiltin, tc.want)
			}
			requireBuiltinKey(t, tc.name, effortWireObject(t, p.Config), "default_effort_builtin", tc.want)
		})
	}
}

// TestDecodeEvalTrialSettingsRefusesForgedEffortBuiltin: the flag is meaningful only for an unpinned
// candidate that ships a level; any other combination is a corrupt or forged snapshot.
func TestDecodeEvalTrialSettingsRefusesForgedEffortBuiltin(t *testing.T) {
	level := "medium"
	model := "haiku"
	for _, tc := range []struct {
		name string
		c    EvalCandidateSettings
		ok   bool
	}{
		{"unpinned with a level", EvalCandidateSettings{Harness: "claude", PinnedModel: "haiku", Model: &model, Effort: &level, Agents: []ClaimAgent{}, EffortBuiltin: true}, true},
		{"pinned", EvalCandidateSettings{Harness: "claude", PinnedModel: "haiku", PinnedEffort: "medium", Model: &model, Effort: &level, Agents: []ClaimAgent{}, EffortBuiltin: true}, false},
		{"no level shipped", EvalCandidateSettings{Harness: "claude", PinnedModel: "haiku", Model: &model, Agents: []ClaimAgent{}, EffortBuiltin: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(EvalTrialSettings{
				Version: 1, Candidates: map[string]EvalCandidateSettings{"a": tc.c}, ToolPackages: []string{},
				Skills: []ClaimSkill{}, SkillsDropped: []ClaimSkillDrop{}, WallSeconds: 7200,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = DecodeEvalTrialSettings(raw, 1, 7200)
			if (err == nil) != tc.ok {
				t.Fatalf("DecodeEvalTrialSettings err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
