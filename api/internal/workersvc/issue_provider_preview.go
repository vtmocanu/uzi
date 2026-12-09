package workersvc

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var ErrIssueProviderPreviewRosterTooLarge = errors.New("provider_preview_roster_too_large")

type IssueProviderCandidate struct {
	ID     uuid.UUID
	Name   string
	Engine Harness
}

type IssueProviderPreview struct {
	Candidates []IssueProviderCandidate
	Selected   *IssueProviderCandidate
	VendorOnly bool
	Refusal    error
}

// PreviewIssueProviders uses a fresh label snapshot for the authorized issue and includes only
// providers that can serve the proposed run.
func (s *Service) PreviewIssueProviders(ctx context.Context, userID, repoID uuid.UUID, iid int64, explicit *Harness, value, model *string, tokenOverride bool) (IssueProviderPreview, error) {
	out := IssueProviderPreview{Candidates: []IssueProviderCandidate{}}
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
	if _, err := q.GetIssueByIID(ctx, store.GetIssueByIIDParams{RepoID: repoID, ForgeIssueIid: iid}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrIssueNotFound
		}
		return out, err
	}
	capture, err := s.previewIssueLabels(ctx, userID, repo, iid)
	if err != nil {
		return out, err
	}
	choice := issueProviderChoice{}
	if value != nil {
		choice, out.Refusal = s.resolveIssueProviderChoice(ctx, userID, *value, explicit, capture, repo.ForgeProjectID, iid, tokenOverride)
		if out.Refusal != nil && !issueProviderPreviewRefused(out.Refusal) {
			return out, out.Refusal
		}
	}
	out.VendorOnly = choice.vendorOnly()
	if choice.named() {
		out.Refusal = s.checkIssueProviderCandidate(ctx, q, userID, choice.snapshot, model)
		if out.Refusal != nil && !issueProviderPreviewRefused(out.Refusal) {
			return out, out.Refusal
		}
		if out.Refusal == nil {
			selected := issueProviderCandidate(choice.snapshot)
			out.Selected = &selected
		}
	}
	rows, err := q.ListVisibleProviders(ctx, userID)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		profile := store.GetVisibleProviderForUseRow(row)
		if err := checkNamedIssueProvider(profile, explicit, capture, repo.ForgeProjectID, iid, tokenOverride); err != nil {
			continue
		}
		if err := s.checkIssueProviderCandidate(ctx, q, userID, profile, model); err != nil {
			if issueProviderPreviewRefused(err) {
				continue
			}
			return out, err
		}
		out.Candidates = append(out.Candidates, issueProviderCandidate(profile))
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
		errors.Is(err, ErrProviderModelUnmapped) || errors.Is(err, ErrIssueProviderPreviewRosterTooLarge) || errors.As(err, &incompatible)
}

func (s *Service) checkIssueProviderCandidate(ctx context.Context, q *store.Queries, userID uuid.UUID, row store.GetVisibleProviderForUseRow, model *string) error {
	result := s.evaluateNamedIssueProvider(row)
	if err := result.Err(); err != nil {
		return err
	}
	engine := Harness(row.Engine)
	if model != nil && !runOverrideModelHonorable(engine, *model) {
		return &ModelIncompatibleError{Model: *model, Harness: engine}
	}
	run := store.Run{
		UserID: userID, Kind: runkind.Issue, Model: pgconv.TextPtr(model),
		ModelSource: pgconv.TextOrNull(string(runOverrideSource(model))),
	}
	return s.checkProviderModelsWithTemplates(ctx, q, run, result.Source, true)
}

func hasUnmappedPreviewTemplate(ctx context.Context, q *store.Queries, userID uuid.UUID, models providers.ModelMap) error {
	aliases := make([]string, 0, len(models))
	targets := make([]string, 0, len(models))
	for alias, entry := range models {
		aliases = append(aliases, alias)
		targets = append(targets, entry.Model)
	}
	// Match the Unicode whitespace trimmed by strings.TrimSpace in modelMapped.
	const whitespace = " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
	check, err := q.HasUnmappedClaimAgentTemplate(ctx, store.HasUnmappedClaimAgentTemplateParams{
		UserID: pgconv.UUID(userID), Aliases: providers.ModelAliases, MappedAliases: aliases,
		MappedTargets: targets, Whitespace: whitespace,
	})
	if err != nil {
		return fmt.Errorf("provider model preview: templates: %w", err)
	}
	if check.RosterOverflow {
		return ErrIssueProviderPreviewRosterTooLarge
	}
	if check.Unmapped {
		return ErrProviderModelUnmapped
	}
	return nil
}
