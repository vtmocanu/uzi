package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/leadcfg"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const EvalConfigurationInvalidated = "configuration_invalidated"

var ErrEvalConfigurationInvalidated = errors.New(EvalConfigurationInvalidated)

// EvalModelDefaultRequiredError identifies a vendor candidate whose inherited model could not be resolved.
type EvalModelDefaultRequiredError struct {
	Label string
}

func (e *EvalModelDefaultRequiredError) Error() string {
	return fmt.Sprintf("candidate %q has no saved default model for its harness", e.Label)
}

// EvalTrialSettings is the versioned, credential-free settings shared by an eval's trials.
// It stores the effective worker inputs so subsequent claims do not resolve mutable preferences.
type EvalTrialSettings struct {
	Version          int                              `json:"version"`
	Candidates       map[string]EvalCandidateSettings `json:"candidates"`
	ToolPackages     []string                         `json:"tool_packages"`
	Skills           []ClaimSkill                     `json:"skills"`
	SkillsDropped    []ClaimSkillDrop                 `json:"skills_dropped"`
	RepoSkills       bool                             `json:"repo_skills"`
	RepoClaudemd     bool                             `json:"repo_claudemd"`
	RepoDevbox       bool                             `json:"repo_devbox"`
	WallSeconds      int32                            `json:"wall_seconds"`
	MaxIterations    int32                            `json:"max_iterations"`
	IdleSeconds      int                              `json:"idle_seconds"`
	PlanMaxRevisions int                              `json:"plan_max_revisions"`
	SkillMaxBytes    int                              `json:"skill_max_bytes"`
	SkillsMaxPerRun  int                              `json:"skills_max_per_run"`
}

type EvalCandidateSettings struct {
	Harness      string       `json:"harness"`
	PinnedModel  string       `json:"pinned_model"`
	PinnedEffort string       `json:"pinned_effort"`
	Model        *string      `json:"model"`
	Effort       *string      `json:"effort"`
	Agents       []ClaimAgent `json:"agents"`
	// EffortBuiltin (issue #5115) records that Effort is uzi's built-in default (no candidate pin, no owner
	// level, an owner who has not chosen), so a provider model-map level may replace it at claim time. It is
	// written ONLY when the candidate's frozen provider revision maps at least one level: every other snapshot
	// stays byte-identical to the V1 shape, which older replicas decode exactly (DecodeEvalTrialSettings).
	EffortBuiltin bool `json:"effort_builtin,omitempty"`
}

// FreezeEvalTrialSettings projects claim inputs using the same template, skill,
// tool and effort resolution as the ordinary claim path.
func (s *Service) FreezeEvalTrialSettings(ctx context.Context, q *store.Queries, ownerID, repoID uuid.UUID, wall int32, candidates []store.CreateEvalCandidateParams) (EvalTrialSettings, error) {
	out := EvalTrialSettings{
		Version: 1, Candidates: make(map[string]EvalCandidateSettings, len(candidates)), WallSeconds: wall,
		IdleSeconds: int(s.p.RunIdleTimeout.Seconds()), PlanMaxRevisions: s.p.PlanMaxRevisions,
		SkillMaxBytes: s.p.SkillMaxBytes, SkillsMaxPerRun: s.p.SkillsMaxPerRun,
	}
	if s.p.RunMaxIterations < 0 || s.p.RunMaxIterations > math.MaxInt32 {
		return out, ErrEvalConfigurationInvalidated
	}
	out.MaxIterations = int32(s.p.RunMaxIterations)
	repo, err := q.GetEvalRepoSettings(ctx, store.GetEvalRepoSettingsParams{RepoID: repoID, OwnerUserID: ownerID})
	if err != nil {
		return out, err
	}
	out.RepoSkills, out.RepoClaudemd, out.RepoDevbox = repo.RepoSkillsEnabled, repo.RepoClaudemdEnabled, repo.RepoDevboxOptIn
	out.ToolPackages, err = resolveClaimToolProfile(ctx, q, ownerID, repoID)
	if errors.Is(err, errToolPackagesRejected) {
		return out, fmt.Errorf("%w: %v", ErrEvalConfigurationInvalidated, err)
	}
	if err != nil {
		return out, err
	}
	templateSnapshot, err := q.GetEvalTemplateSnapshot(ctx, pgconv.UUID(ownerID))
	if err != nil {
		return out, err
	}
	if !templateSnapshot.WithinLimit {
		return out, fmt.Errorf("%w: agent templates exceed the eval snapshot limit", ErrEvalConfigurationInvalidated)
	}
	var templates []store.AgentTemplate
	if err := json.Unmarshal(templateSnapshot.Payload, &templates); err != nil {
		return out, fmt.Errorf("read bounded eval templates: %w", err)
	}
	allocations, err := q.ListEvalSkillAllocations(ctx, pgconv.UUID(ownerID))
	if err != nil {
		return out, err
	}
	skillRows := make([]store.ListRunSkillAllocationsRow, 0, len(allocations))
	for _, row := range allocations {
		if !row.WithinLimit {
			return out, fmt.Errorf("%w: skill allocations exceed the eval snapshot limit", ErrEvalConfigurationInvalidated)
		}
		skillRows = append(skillRows, store.ListRunSkillAllocationsRow{
			TemplateName: row.TemplateName, SkillID: row.SkillID, SkillName: row.SkillName,
			Description: row.Description, Body: row.Body, Scope: row.Scope,
		})
	}
	skills := assembleRunSkills(skillRows, out.SkillsMaxPerRun)
	out.Skills, out.SkillsDropped = skills.union, skills.dropped
	lanes, err := q.GetUserHarnessModelDefaults(ctx, ownerID)
	if err != nil {
		return out, err
	}
	for _, c := range candidates {
		harness := Harness(c.Harness)
		lane := lanes.DefaultClaudeModel
		var ownerEffort pgtype.Text
		if harness == HarnessCodex {
			lane = lanes.DefaultCodexModel
			ownerEffort, err = q.GetUserDefaultCodexEffort(ctx, ownerID)
		} else {
			ownerEffort, err = q.GetUserDefaultEffort(ctx, ownerID)
		}
		if err != nil {
			return out, err
		}
		model := pgconv.Text(c.Model)
		inheritsVendorModel := c.Model == "inherit" && !c.ProviderID.Valid
		if inheritsVendorModel {
			model = resolveLeadSettings(LeadSettingsInput{Harness: harness, LaneModel: lane}).Model
		}
		effort, effortSource, bad := leadEffortFor(harness, pgconv.TextOrNull(c.Effort),
			pgconv.Text(string(leadcfg.EffortSourceRunOverride)), ownerEffort)
		if bad {
			return out, ErrEvalConfigurationInvalidated
		}
		effortBuiltin := false
		if c.Effort == "" && effortSourceBuiltin(effort, effortSource) && c.ProviderID.Valid && c.ProviderRevision.Valid {
			rev, err := q.GetModelProviderRevision(ctx, store.GetModelProviderRevisionParams{
				ProviderID: uuid.UUID(c.ProviderID.Bytes), Revision: c.ProviderRevision.Int32,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return out, ErrEvalConfigurationInvalidated
			}
			if err != nil {
				return out, err
			}
			effortBuiltin = providers.ModelMapJSONHasEffortLevel(rev.ModelMap)
		}
		if !model.Valid || model.String == "" || model.String == "inherit" {
			if inheritsVendorModel {
				return out, &EvalModelDefaultRequiredError{Label: c.Label}
			}
			return out, ErrEvalConfigurationInvalidated
		}
		out.Candidates[c.Label] = EvalCandidateSettings{
			Harness: c.Harness, PinnedModel: c.Model, PinnedEffort: c.Effort, Model: textPtr(model), Effort: effort,
			Agents: agentsFromTemplates(templates, skills.perTemplate, c.Harness, true), EffortBuiltin: effortBuiltin,
		}
	}
	return out, nil
}

// DecodeEvalTrialSettings accepts SQL NULL only for a legacy single-trial eval.
func DecodeEvalTrialSettings(raw []byte, maxTrials, wallSeconds int32) (*EvalTrialSettings, error) {
	if raw == nil && maxTrials == 1 {
		return nil, nil
	}
	var settings EvalTrialSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil, ErrEvalConfigurationInvalidated
	}
	// Require the exact V1 shape, including zero-valued fields. A truncated
	// object must never silently substitute Go zero values for settings.
	var stored, canonical map[string]any
	encoded, err := json.Marshal(settings)
	if err != nil || json.Unmarshal(raw, &stored) != nil || json.Unmarshal(encoded, &canonical) != nil ||
		!reflect.DeepEqual(stored, canonical) || settings.Version != 1 ||
		settings.WallSeconds <= 0 || settings.WallSeconds != wallSeconds ||
		settings.MaxIterations < 0 || settings.IdleSeconds < 0 || settings.PlanMaxRevisions < 0 ||
		settings.SkillMaxBytes < 0 || settings.SkillsMaxPerRun < 0 || settings.ToolPackages == nil ||
		(maxTrials == 1 && len(settings.Candidates) != 1) || (maxTrials > 1 && len(settings.Candidates) != 2) {
		return nil, ErrEvalConfigurationInvalidated
	}
	for label, c := range settings.Candidates {
		model, err := agenttmpl.ValidateFamilyModel(c.Harness, c.PinnedModel)
		effort, effortErr := agenttmpl.ValidateFamilyEffort(c.Harness, c.PinnedEffort)
		if (label != "a" && label != "b") || err != nil || model == "" || model != c.PinnedModel ||
			effortErr != nil || effort != c.PinnedEffort || c.Agents == nil ||
			(c.Effort != nil && !slices.Contains(agenttmpl.EffortLevels, *c.Effort)) {
			return nil, ErrEvalConfigurationInvalidated
		}
		if c.Model == nil || *c.Model == "" || *c.Model == "inherit" || (c.PinnedModel != "inherit" && *c.Model != c.PinnedModel) {
			return nil, ErrEvalConfigurationInvalidated
		}
		if c.PinnedEffort != "" && (c.Effort == nil || *c.Effort != c.PinnedEffort) {
			return nil, ErrEvalConfigurationInvalidated
		}
		// A built-in flag on a pinned candidate or on one that ships no level is a forged or corrupt snapshot.
		if c.EffortBuiltin && (c.PinnedEffort != "" || c.Effort == nil) {
			return nil, ErrEvalConfigurationInvalidated
		}
	}
	return &settings, nil
}

// ValidateEvalTrialTools rechecks operator authorization for the frozen tools.
func ValidateEvalTrialTools(ctx context.Context, q claimToolReader, settings *EvalTrialSettings) error {
	allowed, err := validateClaimToolPackages(ctx, q, settings.ToolPackages)
	if errors.Is(err, errToolPackagesRejected) || (err == nil && !slices.Equal(settings.ToolPackages, allowed)) {
		return ErrEvalConfigurationInvalidated
	}
	return err
}

type evalSettingsClaimReader interface {
	claimToolReader
	GetEvalTrialSettingsForRun(context.Context, store.GetEvalTrialSettingsForRunParams) (store.GetEvalTrialSettingsForRunRow, error)
}

func evalSettingsForClaim(ctx context.Context, q evalSettingsClaimReader, run store.Run) (*EvalTrialSettings, EvalCandidateSettings, error) {
	row, err := q.GetEvalTrialSettingsForRun(ctx, store.GetEvalTrialSettingsForRunParams{
		RunID: pgconv.UUID(run.ID), OwnerUserID: run.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrEvalConfigurationInvalidated
	}
	if err != nil {
		return nil, EvalCandidateSettings{}, err
	}
	settings, err := DecodeEvalTrialSettings(row.TrialSettings, row.MaxTrials, row.TrialWallSeconds)
	if err != nil || settings == nil {
		return nil, EvalCandidateSettings{}, err
	}
	candidate, ok := settings.Candidates[row.Label]
	if !ok || candidate.Harness != run.Harness || !run.Model.Valid || candidate.Model == nil || *candidate.Model != run.Model.String ||
		candidate.PinnedEffort != run.Effort.String || !run.BudgetWallSeconds.Valid ||
		run.BudgetWallSeconds.Int32 != settings.WallSeconds || run.BudgetMaxIterations.Valid != (settings.MaxIterations > 0) ||
		run.BudgetMaxIterations.Int32 != settings.MaxIterations {
		return nil, EvalCandidateSettings{}, ErrEvalConfigurationInvalidated
	}
	if err := ValidateEvalTrialTools(ctx, q, settings); err != nil {
		return nil, EvalCandidateSettings{}, err
	}
	return settings, candidate, nil
}
