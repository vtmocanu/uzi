package workersvc

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/leadcfg"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// effective_settings.go holds the read-only prediction primitives behind the effective-settings
// routes (PRD #3254 section 2). workersvc cannot import schedsvc or handler, so it exposes only
// what the claim and create paths already decide; the handler composes them. Nothing here writes,
// takes a lock, reads limit evidence or runs chooseAutomaticHarness.

// Harness prediction rules: which D11 step decided an exact harness. The handler maps them onto
// the wire harness_source (an explicit harness is run_override or, for a schedule, schedule_pin).
const (
	PredictRuleExplicit    = "explicit"
	PredictRuleUserDefault = "user_default"
	PredictRuleAutomatic   = "automatic"
)

// Creation-time harness policies a prediction can name. They are the wire note codes.
const (
	PredictPolicyAutomaticWeeklyReset = "automatic_weekly_reset"
	PredictPolicyOverflow             = "overflow"
)

// Credential prediction vocabulary (the wire credential kind, source and fixed_at tokens).
const (
	CredentialKindAnthropic = "anthropic"
	CredentialKindCodex     = "codex"

	CredentialSourceClaimSelection = "claim_selection"
	CredentialSourceCodexDefault   = "codex_default_credential" //nolint:gosec // G101: credential-source label, not a secret
	CredentialSourceChosenAtCreate = "chosen_at_create"
	CredentialSourceAutoSelection  = "auto_selection"
	CredentialSourceOwnerDefault   = "owner_default"
	CredentialSourceTokenOverride  = "token_override"

	FixedAtCreate = "create"
	FixedAtClaim  = "claim"
)

const (
	maxPredictedPinnedSubagents = 32
	predictLeadSourceBuiltin    = agenttmpl.WorkerDefaultSourceBuiltin
	predictIssueKind            = "issue"
)

// PredictOrigin is what the creation-time harness policies read about the request: the run kind,
// the trigger source, a frozen run model and whether a non-inherit Anthropic override is
// requested. It mirrors harnessCreationOrigin without the explicit harness, which is the
// separate PredictHarness argument.
type PredictOrigin struct {
	Kind              string
	TriggerSource     string
	Model             *string
	AnthropicOverride bool
	VendorOnly        bool
}

// IssueStartOrigin is the origin of a manual issue start with no model and no override: what the
// board, the issue page and the chat card send.
func IssueStartOrigin() PredictOrigin {
	return PredictOrigin{Kind: predictIssueKind, TriggerSource: "manual"}
}

// CredentialPrediction is the credential a run on the predicted harness would use, as wire
// tokens. It never carries an id, a label or a value.
type CredentialPrediction struct {
	Kind     string
	Source   string
	FixedAt  string
	AuthMode string // codex only
}

// HarnessPrediction is the read-only answer to "which harness would this creation use".
type HarnessPrediction struct {
	// Harness is the exact harness; empty exactly when ChosenAtCreate.
	Harness Harness
	// ChosenAtCreate is true when a creation-time policy (Policy) can choose the harness at
	// creation, so no harness is promised.
	ChosenAtCreate bool
	// Policy is PredictPolicyAutomaticWeeklyReset or PredictPolicyOverflow with ChosenAtCreate,
	// else empty.
	Policy string
	// Preferred is the pure D11 result the creation decision starts from (the harness an overflow
	// would move away from).
	Preferred Harness
	// Rule is the PredictRule* that decided Preferred.
	Rule string
	// DefaultSkipped is true when a stored default harness was unusable and skipped.
	DefaultSkipped bool
	// Credential is the credential of the exact harness; nil with ChosenAtCreate.
	Credential *CredentialPrediction
}

// predictStore is the read surface PredictHarness needs beyond the D11 resolver's.
type predictStore interface {
	harnessResolverStore
	GetHarnessCreationPolicy(ctx context.Context, id uuid.UUID) (store.GetHarnessCreationPolicyRow, error)
	GetCodexDefaultSelectionCandidate(ctx context.Context, arg store.GetCodexDefaultSelectionCandidateParams) (store.GetCodexDefaultSelectionCandidateRow, error)
}

// PredictHarness predicts the harness a creation would freeze, without writing anything. It runs
// resolveRunHarnessQ unchanged (so a refusal is the create sentinel) and then reads the
// creation-time policies with the same predicates createRunAtomic uses:
//
//   - the automatic policy (automaticHarnessEligible) applies: the harness is chosen at create;
//   - an unset default with no automatic policy is the pure D11 answer (no overflow);
//   - the opt-in overflow policy applies for an eligible origin when the other harness is usable
//     and, with Claude preferred, the Codex default is structurally available (the structural
//     exclusion evaluateCreationOverflow applies): the harness is chosen at create;
//   - otherwise the exact D11 harness.
//
// explicit is the harness the caller asks for outright; an explicit harness is always exact.
func (s *Service) PredictHarness(ctx context.Context, userID uuid.UUID, explicit *Harness, o PredictOrigin) (HarnessPrediction, error) {
	q, ok := s.q.(predictStore)
	if !ok {
		return HarnessPrediction{}, errHarnessStoreUnavailable
	}
	res, err := s.resolveRunHarnessMode(ctx, userID, explicit, q, o.VendorOnly)
	if err != nil {
		return HarnessPrediction{}, err
	}
	origin := harnessCreationOrigin{
		Kind: o.Kind, TriggerSource: o.TriggerSource, Explicit: explicit, Model: o.Model,
		AnthropicOverride: o.AnthropicOverride,
	}
	out := HarnessPrediction{
		Harness: res.Harness, Preferred: res.Harness, Rule: predictRule(res.Rule),
		DefaultSkipped: res.DefaultSkipped && explicit == nil,
	}

	// Only an issue creation consults the policies; any other kind is never eligible, so skip the read.
	if origin.Kind == predictIssueKind {
		policy, perr := q.GetHarnessCreationPolicy(ctx, userID)
		if perr != nil {
			return HarnessPrediction{}, fmt.Errorf("harness predict: creation policy: %w", perr)
		}
		switch {
		case automaticHarnessEligible(res, explicit, origin, policy):
			out.Harness, out.ChosenAtCreate, out.Policy = "", true, PredictPolicyAutomaticWeeklyReset
		case res.ClaudeSourceSet || res.CodexSourceSet || res.DefaultUnset || !policy.HarnessOverflowEnabled || !origin.eligible(policy):
			// A set provider source is excluded from automatic choice and overflow (PRD #4320
			// D13), exactly as evaluateCreationOverflow does.
			// The pure D11 answer stands: no policy can move the harness.
		default:
			applies, aerr := s.overflowApplies(ctx, q, userID, res, o.VendorOnly)
			if aerr != nil {
				return HarnessPrediction{}, aerr
			}
			if applies {
				out.Harness, out.ChosenAtCreate, out.Policy = "", true, PredictPolicyOverflow
			}
		}
	}
	if !out.ChosenAtCreate {
		out.Credential = predictCredential(res)
	}
	return out, nil
}

func predictRule(r harnessRule) string {
	switch r {
	case harnessRuleExplicit:
		return PredictRuleExplicit
	case harnessRuleUserDefault:
		return PredictRuleUserDefault
	default:
		return PredictRuleAutomatic
	}
}

// overflowApplies reports whether evaluateCreationOverflow would go on to compare limit headroom
// for res: the other harness must be usable (else the decision is excluded), and a Claude-preferred
// creation excludes overflow when the default Codex subscription is structurally unavailable (the
// Claude run must not fail on an unavailable destination). It reads no limit evidence.
func (s *Service) overflowApplies(ctx context.Context, q predictStore, userID uuid.UUID, res resolvedHarness, vendorOnly bool) (bool, error) {
	if res.ClaudeSourceSet || res.CodexSourceSet {
		return false, nil // mirrors evaluateCreationOverflow's exclusion for a set provider source
	}
	otherHarness := HarnessClaude
	if res.Harness == HarnessClaude {
		otherHarness = HarnessCodex
	}
	other, err := s.resolveRunHarnessMode(ctx, userID, &otherHarness, q, vendorOnly)
	if err != nil {
		if errors.Is(err, errNoCredentialForHarness) || errors.Is(err, errNoUsableCredential) || errors.Is(err, errCodexPoolUnavailable) {
			return false, nil
		}
		return false, err
	}
	codex := res
	if res.Harness != HarnessCodex {
		codex = other
	}
	if codex.Codex != nil && codex.Codex.Select != codexChoicePool && codex.Codex.AuthMode == codexAuthModeSubscription {
		row, rerr := q.GetCodexDefaultSelectionCandidate(ctx, store.GetCodexDefaultSelectionCandidateParams{UserID: userID, AliasID: codex.Codex.SecretID})
		if rerr != nil {
			return false, fmt.Errorf("harness predict: default codex candidate: %w", rerr)
		}
		if !codexPoolRowStructural(store.ListCodexPoolAliasesRow(row)) && res.Harness == HarnessClaude {
			return false, nil
		}
	}
	return true, nil
}

// predictCredential is the no-override credential of an exact resolution. A Claude run's token is
// chosen when a worker claims it; a Codex run binds its credential at creation (the default
// credential, or, in account mode auto with a configured pool, an account picked by headroom).
func predictCredential(res resolvedHarness) *CredentialPrediction {
	if res.ProviderSource != nil {
		// A provider-sourced run spends the provider's frozen key, which is neither an
		// Anthropic token nor a Codex credential: no vendor credential is predicted.
		return nil
	}
	if res.Harness != HarnessCodex || res.Codex == nil {
		return &CredentialPrediction{Kind: CredentialKindAnthropic, Source: CredentialSourceClaimSelection, FixedAt: FixedAtClaim}
	}
	source := CredentialSourceCodexDefault
	if res.Codex.Select == codexChoicePool {
		source = CredentialSourceChosenAtCreate
	}
	return &CredentialPrediction{Kind: CredentialKindCodex, Source: source, FixedAt: FixedAtCreate, AuthMode: res.Codex.AuthMode}
}

// PredictSelfImproveCredential is the Anthropic credential a self_improve claim would spend for
// userID. The claim ladder (resolveClaimSecret) sends that run kind to judgeChoice, the owner's
// judge binding, so this runs the same function on a run that carries only the owner and maps its
// choice to the wire sources: a pinned judge token is token_override, the auto ranker (a picked or
// floored pool token) is auto_selection, and the default, an unbound pin or the empty-pool fallback
// is owner_default. The second result is true when the binding is auto: the empty-pool fallback
// maps to owner_default yet still re-ranks at the claim, so the source alone cannot say whether the
// token is fixed. No id or label leaves this function.
func (s *Service) PredictSelfImproveCredential(ctx context.Context, userID uuid.UUID) (*CredentialPrediction, bool, error) {
	bound, err := s.q.GetUserJudgeAnthropicBinding(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("self_improve credential predict: judge binding lookup: %w", err)
	}
	choice, err := s.judgeChoice(ctx, store.Run{UserID: userID, Kind: runkind.SelfImprove})
	if err != nil {
		return nil, false, fmt.Errorf("self_improve credential predict: %w", err)
	}
	source := CredentialSourceAutoSelection
	switch {
	case choice.secretID == nil:
		source = CredentialSourceOwnerDefault
	case choice.reason == selectReasonJudge:
		source = CredentialSourceTokenOverride
	}
	return &CredentialPrediction{Kind: CredentialKindAnthropic, Source: source, FixedAt: FixedAtClaim}, bound.JudgeAnthropicBindMode == BindModeAuto, nil
}

// SubagentPin is one own subagent whose template pins a model for the harness.
type SubagentPin struct {
	Name  string
	Model string
}

// Subagent prediction modes.
const (
	SubagentModeFollowLead = "follow_lead"
	SubagentModeOwnPins    = "own_pins"
)

// SubagentPrediction is how the owner's allocated subagents pick a model.
type SubagentPrediction struct {
	Mode string
	// LeadValue is the lead's model ("" when the SDK decides).
	LeadValue string
	// Pinned lists, for own_pins, every allocated subagent with a pin for the harness, sorted by
	// name and capped; the rest follow the lead (or the SDK default when LeadValue is empty).
	Pinned          []SubagentPin
	PinnedTruncated bool
}

// LeadPrediction is the lead worker model and effort a run on Harness would use, with where each
// value comes from. For a task review it is the owner's review model, else the reviewer's built-in,
// and the review effort (the owner's, else their worker effort).
type LeadPrediction struct {
	Harness Harness
	Review  bool
	// LaneModel and UserEffort are the owner's stored values (nil = unset).
	LaneModel  *string
	UserEffort *string
	// ClaimModel is the default_model the claim ships (nil: none, the worker decides) with its
	// default_model_source.
	ClaimModel       *string
	ClaimModelSource string
	// Model is the model the lead runs, "" when the SDK decides; ModelSource is user_default,
	// schedule_pin, template or builtin.
	Model       string
	ModelSource string
	// DefaultModel and DefaultModelSource are the walk without the owner's lane and any frozen model.
	DefaultModel       string
	DefaultModelSource string
	// DroppedRunModel is a frozen model the harness cannot run, ignored in favour of the lane.
	DroppedRunModel *string
	// Effort is the claim's default_effort (nil: nothing is sent); EffortSource its provenance. For
	// a review it is the task_review_effort the review claim ships (nil: Runtime default), with
	// UserEffort the stored review preference.
	Effort       *string
	EffortSource string
	// ReviewEffort, ReviewEffortInherited and ReviewWorkerEffort are set on a review only (PRD
	// #1570): the final review resolution, whether it came from the owner's worker effort, and that
	// worker effort's own resolution (what a reset of the review effort selects).
	ReviewEffort          agenttmpl.EffortResolution
	ReviewEffortInherited bool
	ReviewWorkerEffort    agenttmpl.EffortResolution
	// TemplateEffort is the lead template's valid effort for the harness (nil: none), what an unset
	// preference resolves to.
	TemplateEffort *string
	// Plan is the claim's plan_phase pair (PRDs #3252/#3253), nil unless the owner's planning lane for Harness
	// contributes a value; it is exactly what resolveLeadSettings ships on the claim.
	Plan *ClaimPhaseSettings
	// Subagents is nil for a review.
	Subagents *SubagentPrediction
	// Unhonorable is set when a start-time run_override model or effort cannot run on Harness; every
	// other field is then unset (the claim would park the run, never substitute).
	Unhonorable *RunOverrideUnhonorable
}

// leadPredictStore is the read surface PredictLead needs beyond the Store interface.
type leadPredictStore interface {
	ListUserCrossCheckPins(ctx context.Context, userID uuid.UUID) ([]store.ListUserCrossCheckPinsRow, error)
	ListClaimAgentTemplates(ctx context.Context, userID pgtype.UUID) ([]store.AgentTemplate, error)
}

// PredictLead predicts the lead model and effort of a run on harness, and its subagents. A
// task-review run never reaches the lead path, so the review branch is decided first: it runs the
// owner's review model and effort for the harness (ResolveTaskReview), else the built-in model
// (Codex: the curated review model, Claude: no model, the SDK decides) and the inherited worker
// effort. Otherwise the
// claim's own rule (resolveLeadSettings, over the lanes and efforts ListUserCrossCheckPins reads
// with the lead template's pins) decides, and an empty claim model falls to the worker default
// (agenttmpl.ResolveWorkerDefaultModel). frozenModel is a schedule's frozen run model.
func (s *Service) PredictLead(ctx context.Context, userID uuid.UUID, harness Harness, frozenModel *string, overrideSubagent bool, review bool) (LeadPrediction, error) {
	return s.predictLead(ctx, userID, harness, leadRunChoice{model: frozenModel}, overrideSubagent, review)
}

// PredictScheduleProviderLead presents the schedule pin without loading
// subagent templates. The provider chooser checks their models in PostgreSQL.
func (s *Service) PredictScheduleProviderLead(ctx context.Context, userID uuid.UUID, harness Harness, model *string, overrideSubagent bool) (LeadPrediction, error) {
	return s.predictLead(ctx, userID, harness, leadRunChoice{model: model, leadOnly: true}, overrideSubagent, false)
}

// PredictRunOverrideLead predicts the lead only for a manual start with a start-time model and/or
// effort (PRD #3250): both are frozen onto the run with source run_override, so resolveLeadSettings
// decides them exactly as a claim of that run would. A model the harness cannot run is not replaced:
// the result carries Unhonorable. A nil argument is simply absent.
func (s *Service) PredictRunOverrideLead(ctx context.Context, userID uuid.UUID, harness Harness, model, effort *string) (LeadPrediction, error) {
	return s.predictLead(ctx, userID, harness, leadRunChoice{model: model, effort: effort, runOverride: true}, false, false)
}

// leadRunChoice is the run-frozen model and effort a lead prediction starts from. runOverride marks
// them as a start-time choice (source run_override); otherwise a model is a schedule pin.
type leadRunChoice struct {
	model, effort *string
	runOverride   bool
	leadOnly      bool
}

func (c leadRunChoice) apply(in *LeadSettingsInput) {
	in.RunModel = pgconv.TextOrNull(derefString(c.model))
	if !c.runOverride {
		return
	}
	if in.RunModel.Valid {
		in.RunModelSource = pgtype.Text{String: string(leadcfg.ModelSourceRunOverride), Valid: true}
	}
	if c.effort != nil {
		in.RunEffort = pgtype.Text{String: *c.effort, Valid: true}
		in.RunEffortSource = pgtype.Text{String: string(leadcfg.EffortSourceRunOverride), Valid: true}
	}
}

func (s *Service) predictLead(ctx context.Context, userID uuid.UUID, harness Harness, choice leadRunChoice, overrideSubagent bool, review bool) (LeadPrediction, error) {
	if review {
		// The review path never reaches the lead resolver: it uses ResolveTaskReview, the rule the
		// review claim applies (PRD #1570), over the owner's stored review model for the harness.
		tr, err := s.resolveUserTaskReview(ctx, userID, harness)
		if err != nil {
			return LeadPrediction{}, fmt.Errorf("lead predict: %w", err)
		}
		return LeadPrediction{
			Harness: harness, Review: true, LaneModel: tr.StoredModel, Model: tr.Model, ModelSource: tr.ModelSource,
			DefaultModel: tr.BuiltinModel, DefaultModelSource: predictLeadSourceBuiltin,
			UserEffort: tr.StoredEffort, Effort: tr.EffortLevelPtr(), EffortSource: tr.Effort.Source,
			ReviewEffort: tr.Effort, ReviewEffortInherited: tr.EffortInherited, ReviewWorkerEffort: tr.WorkerEffort,
		}, nil
	}
	q, ok := s.q.(leadPredictStore)
	if !ok {
		return LeadPrediction{}, errHarnessStoreUnavailable
	}
	rows, err := q.ListUserCrossCheckPins(ctx, userID)
	if err != nil {
		return LeadPrediction{}, fmt.Errorf("lead predict: read lanes: %w", err)
	}
	var row store.ListUserCrossCheckPinsRow
	if len(rows) > 0 {
		row = rows[0] // lanes, efforts and the lead template's pins are identical on every row
	}
	lane, effort := row.DefaultClaudeModel, row.DefaultEffort
	if harness == HarnessCodex {
		lane, effort = row.DefaultCodexModel, row.DefaultCodexEffort
	}
	tClaude, tCodex := textPtr(row.TemplateModel), textPtr(row.TemplateCodexModel)

	// Issue #3258 N3: the lead template's effort for this harness's family, the tier below the
	// owner's default (the same value a claim derives from agenttmpl.SelectLead over its templates).
	var templateEffort pgtype.Text
	if e := agenttmpl.EffortForHarness(string(harness), derefString(textPtr(row.TemplateEffort)), derefString(textPtr(row.TemplateCodexEffort))); e != "" {
		templateEffort = pgtype.Text{String: e, Valid: true}
	}
	in := LeadSettingsInput{Harness: harness, LaneModel: lane, UserEffort: effort, TemplateEffort: templateEffort}
	// Read the same harness-specific planning columns as claim assembly.
	planningModel, planningEffort, perr := s.readPlanningDefaults(ctx, userID, harness)
	if perr != nil {
		return LeadPrediction{}, fmt.Errorf("lead predict: read planning defaults: %w", perr)
	}
	in.PlanningModel, in.PlanningEffort = planningModel, planningEffort
	choice.apply(&in)
	settings := resolveLeadSettings(in)
	if settings.Unhonorable != nil {
		return LeadPrediction{Harness: harness, Unhonorable: settings.Unhonorable}, nil
	}
	out := LeadPrediction{
		Harness: harness, LaneModel: textPtr(lane), UserEffort: textPtr(effort),
		Effort: settings.Effort, EffortSource: string(settings.EffortSource),
		DroppedRunModel: textPtr(settings.DroppedRunModel),
		TemplateEffort:  textPtr(templateEffort),
		Plan:            settings.Plan,
	}
	out.DefaultModel, out.DefaultModelSource = agenttmpl.ResolveWorkerDefaultModel(string(harness), nil, tClaude, tCodex)
	if settings.Model.Valid {
		m := settings.Model.String
		out.ClaimModel, out.ClaimModelSource = &m, string(settings.ModelSource)
		out.Model, out.ModelSource = m, string(settings.ModelSource)
		if harness == HarnessClaude && m == "" {
			// The worker's resolveLeadRequest (agent/src/lead-config-report.ts) takes
			// claimModel || templateModel for Claude, so a valid but empty claim model runs the
			// template. Codex takes ?? and keeps "".
			out.Model, out.ModelSource = out.DefaultModel, out.DefaultModelSource
		}
	} else {
		out.Model, out.ModelSource = out.DefaultModel, out.DefaultModelSource
	}

	if choice.runOverride {
		// The start preview has no subagent response.
		return out, nil
	}
	if choice.leadOnly {
		if overrideSubagent && (harness == HarnessCodex || out.Model != "") {
			out.Subagents = &SubagentPrediction{Mode: SubagentModeFollowLead, LeadValue: out.Model}
		}
		return out, nil
	}
	subs, err := s.predictSubagents(ctx, q, userID, harness, out.Model, overrideSubagent)
	if err != nil {
		return LeadPrediction{}, err
	}
	out.Subagents = subs
	return out, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// predictSubagents follows the executors: Codex clears every subagent pin when the override is on;
// Claude applies it only when the lead model is non-empty. Otherwise each own subagent keeps the
// pin its template carries for the harness (agenttmpl.PinForHarness, as agentsFromTemplates).
func (s *Service) predictSubagents(ctx context.Context, q leadPredictStore, userID uuid.UUID, harness Harness, lead string, overrideSubagent bool) (*SubagentPrediction, error) {
	if overrideSubagent && (harness == HarnessCodex || lead != "") {
		return &SubagentPrediction{Mode: SubagentModeFollowLead, LeadValue: lead}, nil
	}
	templates, err := q.ListClaimAgentTemplates(ctx, pgconv.UUID(userID))
	if err != nil {
		return nil, fmt.Errorf("lead predict: list claim agent templates: %w", err)
	}
	names := make([]string, len(templates))
	for i, t := range templates {
		names[i] = t.Name
	}
	leadIdx, hasLead := agenttmpl.SelectLead(names)
	pins := make([]SubagentPin, 0, len(templates))
	for i, t := range templates {
		if hasLead && i == leadIdx {
			continue
		}
		if m := agenttmpl.PinForHarness(string(harness), derefString(textPtr(t.Model)), derefString(textPtr(t.CodexModel))); m != "" {
			pins = append(pins, SubagentPin{Name: t.Name, Model: m})
		}
	}
	sort.Slice(pins, func(i, j int) bool { return pins[i].Name < pins[j].Name })
	out := &SubagentPrediction{Mode: SubagentModeOwnPins, LeadValue: lead}
	if len(pins) > maxPredictedPinnedSubagents {
		pins, out.PinnedTruncated = pins[:maxPredictedPinnedSubagents], true
	}
	out.Pinned = pins
	return out, nil
}

func (s *Service) readPlanningDefaults(ctx context.Context, userID uuid.UUID, harness Harness) (pgtype.Text, pgtype.Text, error) {
	if harness == HarnessCodex {
		row, err := s.q.GetUserPlanningCodex(ctx, userID)
		return row.PlanningCodexModel, row.PlanningCodexEffort, err
	}
	if harness == HarnessClaude {
		row, err := s.q.GetUserPlanningClaude(ctx, userID)
		return row.PlanningClaudeModel, row.PlanningClaudeEffort, err
	}
	return pgtype.Text{}, pgtype.Text{}, nil
}
