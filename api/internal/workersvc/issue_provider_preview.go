package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type IssueProviderCandidate struct {
	ID     uuid.UUID
	Name   string
	Engine Harness
}

type IssueProviderPreview struct {
	Candidates    []IssueProviderCandidate
	Selected      *IssueProviderCandidate
	VendorOnly    bool
	VendorHarness IssueHarnessSelection
	Refusal       error
}

// PreviewIssueProviders uses a fresh label snapshot for the authorized issue and includes only
// providers that can serve the proposed run.
func (s *Service) PreviewIssueProviders(ctx context.Context, userID, repoID uuid.UUID, iid int64, explicit *Harness, value, model *string, tokenOverride bool) (IssueProviderPreview, error) {
	run := store.Run{
		UserID: userID, Kind: runkind.Issue, Model: pgconv.TextPtr(model),
		ModelSource: pgconv.TextOrNull(string(runOverrideSource(model))),
	}
	return s.previewProviders(ctx, repoID, iid, explicit, value, tokenOverride, run, false)
}

// PreviewScheduleProviders returns eligible providers for a schedule that targets
// an issue. When iid is zero, the picker checks repository access and defers
// label compatibility until the sweep encounters each issue.
func (s *Service) PreviewScheduleProviders(ctx context.Context, userID, repoID uuid.UUID, iid int64, explicit *Harness, value, model *string, tokenOverride, overrideSubagentModel bool) (IssueProviderPreview, error) {
	return s.previewProviders(ctx, repoID, iid, explicit, value, tokenOverride, scheduleProviderModelRun(userID, model, overrideSubagentModel), true)
}

func (s *Service) previewProviders(ctx context.Context, repoID uuid.UUID, iid int64, explicit *Harness, value *string, tokenOverride bool, run store.Run, scheduled bool) (IssueProviderPreview, error) {
	out := IssueProviderPreview{Candidates: []IssueProviderCandidate{}}
	userID := run.UserID
	q, ok := s.q.(*store.Queries)
	if !ok {
		return out, errHarnessStoreUnavailable
	}
	repo, err := q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: repoID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrRepoNotFound
	}
	if err != nil {
		return out, err
	}
	if err := store.RefuseNeverEnabled(repo.AwaitingFirstEnable, repo.IssueSourceLocked); err != nil {
		return out, err
	}
	var capture *issueinput.Capture
	labelIID := iid
	if !scheduled || iid > 0 {
		_, err := q.GetIssueByIID(ctx, store.GetIssueByIIDParams{RepoID: repoID, ForgeIssueIid: iid})
		switch {
		case errors.Is(err, pgx.ErrNoRows) && scheduled:
			// A schedule can be saved before issue sync. Dispatch checks fresh labels.
			labelIID = 0
		case errors.Is(err, pgx.ErrNoRows):
			return out, ErrIssueNotFound
		case err != nil:
			return out, err
		default:
			capture, err = s.previewIssueLabels(ctx, userID, repo, iid)
			if err != nil {
				return out, err
			}
		}
	}
	choice := issueProviderChoice{}
	if value != nil {
		choice, out.Refusal = resolveIssueProviderChoiceOn(ctx, q, userID, *value, explicit, capture, repo.ForgeProjectID, labelIID, tokenOverride)
		if out.Refusal != nil && !issueProviderPreviewRefused(out.Refusal) {
			return out, out.Refusal
		}
	}
	out.VendorOnly = choice.vendorOnly()
	// A scheduled fire applies issue harness labels also to vendor choices.
	// Manual starts use them only to validate a named provider.
	if scheduled && out.VendorOnly && capture != nil {
		out.VendorHarness, out.Refusal = ResolveIssueHarness(capture, repo.ForgeProjectID, iid, explicit)
	}
	rows, err := q.ListVisibleProviders(ctx, userID)
	if err != nil {
		return out, err
	}
	profiles := make([]store.GetVisibleProviderForUseRow, 0, len(rows))
	if choice.named() {
		profiles = append(profiles, choice.snapshot)
	}
	for _, row := range rows {
		if choice.named() && row.ID == choice.snapshot.ID {
			continue // Use the same observed definition for selection and eligibility.
		}
		profile := store.GetVisibleProviderForUseRow(row)
		if checkNamedIssueProvider(profile, explicit, capture, repo.ForgeProjectID, labelIID, tokenOverride) == nil {
			profiles = append(profiles, profile)
		}
	}
	maps := make([]previewProviderMap, 0, len(profiles))
	eligible := profiles[:0]
	for _, profile := range profiles {
		models, err := s.checkNamedProviderModels(ctx, q, run, profile, true)
		if err != nil {
			if !issueProviderPreviewRefused(err) {
				return out, err
			}
			if choice.named() && choice.snapshot.ID == profile.ID {
				out.Refusal = err
			}
			continue
		}
		eligible = append(eligible, profile)
		if models != nil {
			maps = append(maps, previewProviderMap{ID: profile.ID, Models: models})
		}
	}
	refusals, err := s.previewTemplateRefusals(ctx, userID, maps)
	if err != nil {
		return out, err
	}
	for _, profile := range eligible {
		if err := refusals[profile.ID]; err != nil {
			if choice.named() && choice.snapshot.ID == profile.ID {
				out.Refusal = err
			}
			continue
		}
		candidate := issueProviderCandidate(profile)
		if choice.named() && choice.snapshot.ID == profile.ID {
			out.Selected = &candidate
		}
		out.Candidates = append(out.Candidates, candidate)
	}
	return out, nil
}

func (s *Service) previewIssueLabels(ctx context.Context, userID uuid.UUID, repo store.GetRepoForUserRow, iid int64) (*issueinput.Capture, error) {
	if s.forges == nil {
		return nil, ErrForgesUnavailable
	}
	f, err := s.forges.ForgeForConnection(repo.ForgeType, repo.BaseUrl, repo.TokenCiphertext)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForgeBuild, err)
	}
	tr, err := issuesource.For(ctx, s.issueSources, repo.IssueTrackerConnectionID.Valid, userID, repo.ID, f)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForgeBuild, err)
	}
	ctx, cancel := context.WithTimeout(ctx, issueinput.InteractiveAssessmentTimeout)
	defer cancel()
	issue, err := tr.GetIssue(ctx, repo.ForgeProjectID, iid)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrForgeIssueRead, err)
	}
	return &issueinput.Capture{ProjectID: repo.ForgeProjectID, Issue: issue}, nil
}

func issueProviderCandidate(row store.GetVisibleProviderForUseRow) IssueProviderCandidate {
	return IssueProviderCandidate{ID: row.ID, Name: row.Name, Engine: Harness(row.Engine)}
}

func issueProviderPreviewRefused(err error) bool {
	var incompatible *ModelIncompatibleError
	return errors.Is(err, ErrIssueProviderNotFound) || errors.Is(err, ErrIssueProviderAmbiguous) ||
		errors.Is(err, ErrIssueProviderModeUnsupported) || errors.Is(err, ErrIssueProviderHarnessConflict) ||
		errors.Is(err, ErrHarnessLabelInvalid) || errors.Is(err, ErrHarnessLabelConflict) ||
		errors.Is(err, ErrCredentialOverrideProviderSource) || errors.Is(err, ErrProviderSourceUnusable) ||
		errors.Is(err, ErrProviderModelUnmapped) || errors.As(err, &incompatible)
}

// checkNamedProviderModels returns the model map for the batched template check
// when a preview still needs to validate the template models.
func (s *Service) checkNamedProviderModels(ctx context.Context, q *store.Queries, run store.Run, row store.GetVisibleProviderForUseRow, preview bool) (providers.ModelMap, error) {
	result := s.evaluateNamedIssueProvider(row)
	if result.State != ProviderSourceUsable {
		return nil, &ProviderSourceUnusableError{ProviderID: row.ID, Reason: result.Reason, Named: true}
	}
	engine := Harness(row.Engine)
	if run.ModelSource.String == string(modelSourceRunOverride) && !runOverrideModelHonorable(engine, run.Model.String) {
		return nil, &ModelIncompatibleError{Model: run.Model.String, Harness: engine}
	}
	needsTemplates, err := s.checkProviderModelsWithTemplates(ctx, q, run, result.Source, preview)
	if err != nil || !needsTemplates {
		return nil, err
	}
	return result.Source.ModelMap, nil
}

type previewProviderMap struct {
	ID     uuid.UUID          `json:"id"`
	Models providers.ModelMap `json:"models"`
}

func (s *Service) previewTemplateRefusals(ctx context.Context, userID uuid.UUID, candidates []previewProviderMap) (map[uuid.UUID]error, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	// The check covers the entire roster in one statement. Limit its database
	// time without accepting a partial result or loading a page into Go.
	if s.txBeginner == nil {
		return nil, errHarnessStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("provider model preview: begin: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, "SET TRANSACTION READ ONLY"); err != nil {
		return nil, fmt.Errorf("provider model preview: read only: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '2s'"); err != nil {
		return nil, fmt.Errorf("provider model preview: deadline: %w", err)
	}
	return readProviderTemplateRefusals(ctx, store.New(tx), userID, candidates)
}

func readProviderTemplateRefusals(ctx context.Context, q *store.Queries, userID uuid.UUID, candidates []previewProviderMap) (map[uuid.UUID]error, error) {
	encoded, err := json.Marshal(candidates)
	if err != nil {
		return nil, fmt.Errorf("provider model preview: maps: %w", err)
	}
	// Match the Unicode whitespace trimmed by strings.TrimSpace in modelMapped.
	const whitespace = " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
	checks, err := q.CheckPreviewProviderTemplates(ctx, store.CheckPreviewProviderTemplatesParams{
		UserID: pgconv.UUID(userID), Aliases: providers.ModelAliases, Candidates: encoded, Whitespace: whitespace,
	})
	if err != nil {
		return nil, fmt.Errorf("provider model preview: templates: %w", err)
	}
	refusals := make(map[uuid.UUID]error)
	for _, check := range checks {
		if check.Unmapped {
			refusals[check.ProviderID] = ErrProviderModelUnmapped
		}
	}
	return refusals, nil
}
