package workersvc

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

var (
	ErrIssueProviderNotFound        = errors.New("provider_not_found")
	ErrIssueProviderAmbiguous       = errors.New("provider_ambiguous")
	ErrIssueProviderModeUnsupported = errors.New("provider_mode_unsupported")
	ErrIssueProviderHarnessConflict = errors.New("provider_harness_conflict")
	ErrIssueProviderTokenConflict   = fmt.Errorf("%w: chosen provider and vendor token", ErrCredentialOverrideProviderSource)
)

const (
	issueProviderNone  = "none"
	issueProviderNamed = "named"
)

type issueProviderChoice struct {
	mode     string
	snapshot store.GetVisibleProviderForUseRow
}

func (c issueProviderChoice) named() bool      { return c.mode == issueProviderNamed }
func (c issueProviderChoice) vendorOnly() bool { return c.mode == issueProviderNone }

func (s *Service) resolveIssueProviderChoice(ctx context.Context, userID uuid.UUID, value string, explicit *Harness, capture *issueinput.Capture, projectID, issueIID int64, tokenOverride bool) (issueProviderChoice, error) {
	q, _ := s.q.(*store.Queries)
	return resolveIssueProviderChoiceOn(ctx, q, userID, value, explicit, capture, projectID, issueIID, tokenOverride)
}

// IsVendorOnlyProviderChoice recognizes the reserved provider keyword before name lookup.
func IsVendorOnlyProviderChoice(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), issueProviderNone)
}

func resolveIssueProviderChoiceOn(ctx context.Context, q *store.Queries, userID uuid.UUID, value string, explicit *Harness, capture *issueinput.Capture, projectID, issueIID int64, tokenOverride bool) (issueProviderChoice, error) {
	if IsVendorOnlyProviderChoice(value) {
		return issueProviderChoice{mode: issueProviderNone}, nil
	}
	if q == nil {
		return issueProviderChoice{}, errHarnessStoreUnavailable
	}
	row, err := findIssueProvider(ctx, q, userID, strings.TrimSpace(value))
	if err != nil {
		return issueProviderChoice{}, err
	}
	if err := checkNamedIssueProvider(row, explicit, capture, projectID, issueIID, tokenOverride); err != nil {
		return issueProviderChoice{}, err
	}
	return issueProviderChoice{mode: issueProviderNamed, snapshot: row}, nil
}

func findIssueProvider(ctx context.Context, q *store.Queries, userID uuid.UUID, value string) (store.GetVisibleProviderForUseRow, error) {
	if id, err := uuid.Parse(value); err == nil {
		row, err := q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{ID: id, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return row, ErrIssueProviderNotFound
		}
		return row, err
	}
	rows, err := q.ListVisibleProviders(ctx, userID)
	if err != nil {
		return store.GetVisibleProviderForUseRow{}, err
	}
	var match store.GetVisibleProviderForUseRow
	for _, row := range rows {
		if !strings.EqualFold(row.Name, value) {
			continue
		}
		if match.ID != uuid.Nil {
			return store.GetVisibleProviderForUseRow{}, ErrIssueProviderAmbiguous
		}
		match = store.GetVisibleProviderForUseRow(row)
	}
	if match.ID == uuid.Nil {
		return match, ErrIssueProviderNotFound
	}
	return match, nil
}

func checkNamedIssueProvider(row store.GetVisibleProviderForUseRow, explicit *Harness, capture *issueinput.Capture, projectID, issueIID int64, tokenOverride bool) error {
	if row.CredentialMode.String == providerKeyModeOperator {
		return ErrIssueProviderModeUnsupported
	}
	engine := Harness(row.Engine)
	if capture != nil || issueIID != 0 {
		if _, err := ResolveIssueHarness(capture, projectID, issueIID, &engine); err != nil {
			return err
		}
	}
	if explicit != nil && *explicit != engine {
		return ErrIssueProviderHarnessConflict
	}
	if tokenOverride {
		return ErrIssueProviderTokenConflict
	}
	return nil
}

// The visibility query joins the engine-specific key on both the caller and the definition id.
// Adapt those facts to the common evaluator used for an account source.
func (s *Service) evaluateNamedIssueProvider(row store.GetVisibleProviderForUseRow) ProviderSourceResult {
	return evaluateProviderSource(row.Engine, store.GetUserProviderSourceRow{
		ProviderID:       pgconv.UUID(row.ID),
		CurrentRevision:  pgtype.Int4{Int32: row.CurrentRevision, Valid: true},
		RetiredAt:        row.RetiredAt,
		Engine:           pgconv.Text(row.Engine),
		Protocol:         pgconv.Text(row.Protocol),
		AuthStyle:        pgconv.Text(row.AuthStyle),
		BaseUrl:          pgconv.Text(row.BaseUrl),
		ModelMap:         row.ModelMap,
		CredentialMode:   row.CredentialMode,
		KeySecretID:      row.KeySecretID,
		KeyDisabledAt:    row.KeyDisabledAt,
		KeyEnablementRev: row.KeyEnablementRev,
		KeyKind:          pgconv.Text(providerKeyKind(row.Engine)),
		KeyProviderID:    pgconv.UUID(row.ID),
	}, s.providerAllow, true)
}

func (s *Service) freezeNamedIssueProvider(ctx context.Context, tx store.DBTX, q *store.Queries, userID uuid.UUID, snapshot store.GetVisibleProviderForUseRow) (providerSource, error) {
	if s.p.BeforeNamedProviderLock != nil {
		s.p.BeforeNamedProviderLock(ctx)
	}
	if err := store.LockSecretMutationShared(ctx, tx, userID); err != nil {
		return providerSource{}, fmt.Errorf("named provider: secret lock: %w", err)
	}
	unusable := func(reason string) (providerSource, error) {
		return providerSource{}, &ProviderSourceUnusableError{ProviderID: snapshot.ID, Reason: reason, Named: true}
	}
	_, err := q.LockModelProviderForShare(ctx, store.LockModelProviderForShareParams{ID: snapshot.ID, OwnerUserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return unusable(SourceUnusableProviderMissing)
	}
	if err != nil {
		return providerSource{}, fmt.Errorf("named provider: definition lock: %w", err)
	}
	// A separate READ COMMITTED statement sees mutations the lock waited for.
	row, err := q.GetVisibleProviderForUse(ctx, store.GetVisibleProviderForUseParams{ID: snapshot.ID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return unusable(SourceUnusableProviderMissing)
	}
	if err != nil {
		return providerSource{}, fmt.Errorf("named provider: re-read: %w", err)
	}
	res := s.evaluateNamedIssueProvider(row)
	if res.State != ProviderSourceUsable {
		return unusable(res.Reason)
	}
	if row.Engine != snapshot.Engine || row.CurrentRevision != snapshot.CurrentRevision ||
		row.KeySecretID != snapshot.KeySecretID || row.KeyEnablementRev != snapshot.KeyEnablementRev {
		return unusable(SourceUnusableBindingChanged)
	}
	return res.Source, nil
}

func namedProviderResolution(src providerSource) resolvedHarness {
	return resolvedHarness{
		Harness: Harness(src.Engine), Rule: harnessRuleExplicit, ProviderSource: &src,
		ClaudeSourceSet: src.Engine == string(HarnessClaude), CodexSourceSet: src.Engine == string(HarnessCodex),
	}
}
