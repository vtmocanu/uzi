package evalsvc

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
)

const (
	publishLocal   = "local"
	publishDraftPR = "draft_pr"
	reviewLifetime = 7 * 24 * 60 * 60
)

var ErrPublicationPolicyConflict = errors.New("eval_publication_policy_conflict")

const (
	maxPublicationChecks         = 16
	maxPublicationCheckNameBytes = 255
)

type ExpectedPublicationCheck struct {
	AppID int64  `json:"app_id"`
	Name  string `json:"name"`
}

type PublicationPolicy struct {
	RepoID         uuid.UUID                  `json:"repo_id"`
	Revision       int64                      `json:"revision"`
	DraftPREnabled bool                       `json:"draft_pr_enabled"`
	ExpectedChecks []ExpectedPublicationCheck `json:"expected_checks"`
}

func validPublicationCheck(check ExpectedPublicationCheck) bool {
	return check.AppID > 0 && len(check.Name) <= maxPublicationCheckNameBytes &&
		strings.TrimSpace(check.Name) != "" && safePublicationText(check.Name)
}

func safePublicationText(text string) bool {
	return utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool {
		return termsafe.Unsafe(r) || unicode.In(r, unicode.Zl, unicode.Zp)
	}) < 0
}

func canonicalPublicationChecks(checks []ExpectedPublicationCheck) ([]ExpectedPublicationCheck, error) {
	if len(checks) > maxPublicationChecks {
		return nil, ErrInvalidRequest
	}
	canonical := append(make([]ExpectedPublicationCheck, 0, len(checks)), checks...)
	slices.SortFunc(canonical, func(a, b ExpectedPublicationCheck) int {
		if a.AppID != b.AppID {
			return cmp.Compare(a.AppID, b.AppID)
		}
		return cmp.Compare(a.Name, b.Name)
	})
	for i, check := range canonical {
		if !validPublicationCheck(check) || (i > 0 && check == canonical[i-1]) {
			return nil, ErrInvalidRequest
		}
	}
	return canonical, nil
}

func readExpectedPublicationChecks(raw []byte) ([]ExpectedPublicationCheck, error) {
	var checks []ExpectedPublicationCheck
	if err := json.Unmarshal(raw, &checks); err != nil {
		return nil, err
	}
	return canonicalPublicationChecks(checks)
}

type PublicationDisclosure struct {
	Mode                  string                     `json:"mode"`
	Reason                string                     `json:"reason,omitempty"`
	RepoID                uuid.UUID                  `json:"repo_id"`
	Repository            string                     `json:"repository,omitempty"`
	PolicyRevision        int64                      `json:"policy_revision"`
	Audience              forge.RepositoryVisibility `json:"audience,omitempty"`
	TargetRef             string                     `json:"target_ref,omitempty"`
	ImplicitBase          bool                       `json:"implicit_base,omitempty"`
	BaseSHA               string                     `json:"base_sha,omitempty"`
	MaxDrafts             int32                      `json:"max_drafts"`
	AutomationNotice      string                     `json:"automation_notice,omitempty"`
	ReviewLifetimeSeconds int                        `json:"review_lifetime_seconds,omitempty"`
	// M1 readers expect strings under expected_checks.
	ExpectedChecks []ExpectedPublicationCheck `json:"expected_check_pairs,omitempty"`
}

func (s *Service) GetPublicationPolicy(ctx context.Context, owner, repo uuid.UUID) (PublicationPolicy, error) {
	return readPublicationPolicy(ctx, s.q, owner, repo)
}

func readPublicationPolicy(ctx context.Context, q *store.Queries, owner, repo uuid.UUID) (PublicationPolicy, error) {
	policy, err := q.GetEvalPublicationPolicy(ctx, store.GetEvalPublicationPolicyParams{OwnerUserID: owner, RepoID: repo})
	if err != nil {
		return PublicationPolicy{}, mapNotFound(err)
	}
	checks, err := readExpectedPublicationChecks(policy.ExpectedChecks)
	return PublicationPolicy{RepoID: repo, Revision: policy.Revision, DraftPREnabled: policy.DraftPrEnabled, ExpectedChecks: checks}, err
}

// Call under the owner fence after checking the frozen settings' cancellation
// marker. Disabling drafts revokes confirmed authority through that marker.
// Check policy updates can advance the policy revision without revoking consent.
func publicationPolicyAllows(ctx context.Context, q *store.Queries, eval store.Eval, frozenRevision int64) (bool, error) {
	current, err := q.GetEvalPublicationPolicy(ctx, store.GetEvalPublicationPolicyParams{
		OwnerUserID: eval.OwnerUserID, RepoID: eval.RepoID,
	})
	if err != nil {
		return false, mapNotFound(err)
	}
	if current.DraftPrEnabled {
		return true, nil
	}
	var admission storedAdmission
	if err := json.Unmarshal(eval.AdmissionSummary, &admission); err != nil {
		return false, err
	}
	return admission.RequestedPublication == publishDraftPR && admission.Publication != nil &&
		admission.Publication.Mode == publishDraftPR && admission.Publication.PolicyRevision == frozenRevision, nil
}

func (s *Service) ConfigurePublicationPolicy(ctx context.Context, owner, repo uuid.UUID, revision int64, enabled bool, checks []ExpectedPublicationCheck) (PublicationPolicy, error) {
	if revision < 0 || revision == math.MaxInt64 {
		return PublicationPolicy{}, ErrInvalidRequest
	}
	var rawChecks []byte
	if checks != nil {
		canonical, err := canonicalPublicationChecks(checks)
		if err != nil {
			return PublicationPolicy{}, err
		}
		rawChecks, err = json.Marshal(canonical)
		if err != nil {
			return PublicationPolicy{}, err
		}
		checks = canonical
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return PublicationPolicy{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return PublicationPolicy{}, err
	}
	current, err := readPublicationPolicy(ctx, q, owner, repo)
	if err != nil {
		return PublicationPolicy{}, err
	}
	if current.Revision != revision {
		return PublicationPolicy{}, ErrPublicationPolicyConflict
	}
	policy, err := q.SetEvalPublicationPolicy(ctx, store.SetEvalPublicationPolicyParams{
		OwnerUserID: owner, RepoID: repo, ExpectedRevision: revision, DraftPrEnabled: enabled, ExpectedChecks: rawChecks,
	})
	if err != nil {
		return PublicationPolicy{}, mapNotFound(err)
	}
	if current.DraftPREnabled && !enabled {
		const revoke = `WITH revoked AS (
		    UPDATE eval_publication_settings s SET cancelled_at = clock_timestamp()
		    FROM evals e WHERE s.eval_id=e.id AND e.owner_user_id=$1 AND e.repo_id=$2
		        AND e.confirmed_at IS NOT NULL AND s.cancelled_at IS NULL
		    RETURNING s.eval_id
		)
		UPDATE eval_publications p SET authority_revoked_at=clock_timestamp(),
		    generation=generation+1, next_attempt_at=clock_timestamp()
		FROM revoked WHERE p.eval_id=revoked.eval_id AND p.slot IS NOT NULL AND p.authority_revoked_at IS NULL`
		if _, err := tx.Exec(ctx, revoke, owner, repo); err != nil {
			return PublicationPolicy{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PublicationPolicy{}, err
	}
	if checks == nil {
		checks = current.ExpectedChecks
	}
	return PublicationPolicy{RepoID: repo, Revision: policy.Revision, DraftPREnabled: policy.DraftPrEnabled, ExpectedChecks: checks}, nil
}

type publicationObservation struct {
	scope          store.GetEvalPublicationScopeRow
	policyRevision int64
	repository     forge.DraftRepository
	targetHead     string
	reason         string
}

// Observe outside the admission transaction. The owner lock protects policy
// resolution, and a locked scope read checks that this observation still applies.
func (s *Service) observePublication(ctx context.Context, owner, repo uuid.UUID, requested string) (publicationObservation, error) {
	policy, err := readPublicationPolicy(ctx, s.q, owner, repo)
	if err != nil {
		return publicationObservation{}, err
	}
	scope, err := s.q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{OwnerUserID: owner, RepoID: repo})
	if err != nil {
		return publicationObservation{}, mapNotFound(err)
	}
	observed := publicationObservation{scope: scope, policyRevision: policy.Revision}
	switch {
	case requested == publishLocal:
		observed.reason = "local_requested"
	case scope.ForgeType != "github":
		observed.reason = "draft_unsupported"
	case !scope.Enabled:
		observed.reason = "repository_disabled"
	case !scope.Verified:
		observed.reason = "connection_unverified"
	case scope.ForgeOrigin == "" || scope.ForgeProjectID <= 0:
		observed.reason = "draft_unavailable"
	case requested == "" && !policy.DraftPREnabled:
		observed.reason = "repository_opted_out"
	default:
		code, err := s.forges.CodeHostForRepo(ctx, owner, repo)
		if err != nil {
			observed.reason = "draft_unavailable"
			break
		}
		resolved, err := code.ResolveDraftRepository(ctx, scope.ForgeProjectID)
		switch {
		case errors.Is(err, forge.ErrUnsupported):
			observed.reason = "draft_unsupported"
		case err != nil || resolved.ID != scope.ForgeProjectID || !validPublicationRepoPath(resolved.Path) || !validPublicationTargetRef(resolved.TargetRef):
			observed.reason = "draft_unavailable"
		default:
			switch resolved.Visibility {
			case forge.RepositoryPublic, forge.RepositoryPrivate, forge.RepositoryInternal:
				observed.repository = resolved
			default:
				observed.reason = "draft_unavailable"
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return publicationObservation{}, err
	}
	return observed, nil
}

func (s *Service) observeDraftTargetHead(ctx context.Context, owner, repo uuid.UUID, observed publicationObservation) (string, error) {
	code, err := s.forges.CodeHostForRepo(ctx, owner, repo)
	if err != nil {
		return "", err
	}
	lookup, ok := code.(interface {
		LookupDraftTargetHead(context.Context, forge.DraftRepository) (string, error)
	})
	if !ok {
		return "", ErrBaseLookupUnavailable
	}
	head, err := lookup.LookupDraftTargetHead(ctx, observed.repository)
	if err != nil {
		return "", err
	}
	if !fullSHA.MatchString(head) {
		return "", ErrBaseLookupUnavailable
	}
	return head, nil
}

func resolvePublication(ctx context.Context, q *store.Queries, owner, repo uuid.UUID, base string, implicit bool, maxTrials int32, observed publicationObservation) (*PublicationDisclosure, error) {
	scope, err := q.GetEvalPublicationScope(ctx, store.GetEvalPublicationScopeParams{OwnerUserID: owner, RepoID: repo})
	if err != nil {
		return nil, mapNotFound(err)
	}
	if scope != observed.scope {
		return nil, ErrAdmissionChanged
	}
	policy, err := readPublicationPolicy(ctx, q, owner, repo)
	if err != nil {
		return nil, err
	}
	if policy.Revision != observed.policyRevision {
		return nil, ErrAdmissionChanged
	}
	disclosure := &PublicationDisclosure{
		Mode: publishLocal, Reason: observed.reason, RepoID: repo, Repository: scope.PathWithNamespace,
		PolicyRevision: policy.Revision, ImplicitBase: implicit,
	}
	if observed.reason != "" {
		return disclosure, nil
	}
	disclosure.Mode = publishDraftPR
	if len(policy.ExpectedChecks) > 0 {
		disclosure.ExpectedChecks = policy.ExpectedChecks
	}
	disclosure.Repository = observed.repository.Path
	disclosure.Audience = observed.repository.Visibility
	disclosure.TargetRef = observed.repository.TargetRef
	disclosure.BaseSHA = base
	disclosure.MaxDrafts = maxTrials
	disclosure.AutomationNotice = "Draft pull requests expose trial changes to the repository audience and trigger CI and installed apps and bots."
	disclosure.ReviewLifetimeSeconds = reviewLifetime
	return disclosure, nil
}

func freezePublication(ctx context.Context, q *store.Queries, row store.Eval, disclosure *PublicationDisclosure) error {
	if disclosure.Mode == publishLocal {
		return nil
	}
	// The settings column requires a JSON array even when the disclosure omits it.
	checks, err := json.Marshal(append([]ExpectedPublicationCheck{}, disclosure.ExpectedChecks...))
	if err != nil {
		return err
	}
	_, err = q.FreezeEvalPublicationSettings(ctx, store.FreezeEvalPublicationSettingsParams{
		EvalID: row.ID, OwnerUserID: row.OwnerUserID, EvalRevision: row.Revision,
		PolicyRevision: disclosure.PolicyRevision, TargetRef: disclosure.TargetRef,
		RepositoryVisibility: pgconv.TextOrNull(string(disclosure.Audience)), ExpectedChecks: checks,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAdmissionChanged
	}
	return err
}

func refreshPublicationAdmission(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval, admission storedAdmission, observed publicationObservation) (store.Eval, bool, error) {
	previous := admission.Publication
	next, err := resolvePublication(ctx, q, row.OwnerUserID, row.RepoID, row.BaseSha, previous.ImplicitBase, row.MaxTrials, observed)
	if err != nil {
		return store.Eval{}, false, err
	}
	if next.Mode == publishDraftPR && observed.targetHead != "" {
		next.BaseSHA = observed.targetHead
		admission.BaseSHA = observed.targetHead
	}
	changed := !reflect.DeepEqual(previous, next)
	if previous.Mode == publishDraftPR {
		frozen, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: row.ID, OwnerUserID: row.OwnerUserID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return store.Eval{}, false, err
		}
		changed = changed || frozen.ConnectionID != observed.scope.ConnectionID ||
			frozen.ForgeOrigin != observed.scope.ForgeOrigin || frozen.ForgeProjectID != observed.scope.ForgeProjectID
	}
	if !changed {
		return row, false, nil
	}
	admission.Publication = next
	raw, err := json.Marshal(admission)
	if err != nil {
		return store.Eval{}, false, err
	}
	row, err = q.RefreshEvalPublicationAdmission(ctx, store.RefreshEvalPublicationAdmissionParams{
		ID: row.ID, OwnerUserID: row.OwnerUserID, Revision: row.Revision, AdmissionSummary: raw,
	})
	if err != nil {
		return store.Eval{}, false, err
	}
	if next.Mode == publishDraftPR && row.BaseSha != next.BaseSHA {
		// A return to this base later must not revive the old attachment.
		// Keep its metadata while retiring the ciphertext and custody.
		if err := revokeHoldoutAttempts(ctx, tx, &row.ID, nil); err != nil {
			return store.Eval{}, false, err
		}
		if _, err := tx.Exec(ctx, `UPDATE eval_holdouts SET ciphertext=NULL WHERE eval_id=$1 AND ciphertext IS NOT NULL`, row.ID); err != nil {
			return store.Eval{}, false, err
		}
		if _, err := tx.Exec(ctx, "UPDATE evals SET base_sha = $2 WHERE id = $1", row.ID, next.BaseSHA); err != nil {
			return store.Eval{}, false, err
		}
		if _, err := tx.Exec(ctx, "UPDATE eval_trials SET base_sha = $2 WHERE eval_id = $1", row.ID, next.BaseSHA); err != nil {
			return store.Eval{}, false, err
		}
		row.BaseSha = next.BaseSHA
	}
	if next.Mode == publishLocal {
		err = q.ClearDraftEvalPublicationSettings(ctx, store.ClearDraftEvalPublicationSettingsParams{EvalID: row.ID, OwnerUserID: row.OwnerUserID})
	} else {
		err = freezePublication(ctx, q, row, next)
	}
	return row, true, err
}
