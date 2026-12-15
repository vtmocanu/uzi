// Package evalsvc owns draft creation and trial admission for evaluations.
package evalsvc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

var (
	ErrInvalidRequest        = errors.New("invalid_eval_request")
	ErrModelDefaultRequired  = errors.New("model_default_required")
	ErrNotFound              = errors.New("eval_resource_not_found")
	ErrIssueNotOpen          = errors.New("issue_not_open")
	ErrIssueTooLarge         = errors.New("issue_too_large")
	ErrBaseLookupUnavailable = errors.New("eval_base_lookup_unavailable")
	ErrIdempotencyConflict   = errors.New("eval_idempotency_conflict")
	ErrRevisionConflict      = errors.New("eval_revision_conflict")
	ErrAdmissionChanged      = errors.New("eval_admission_changed")
	ErrCredentialUnavailable = errors.New("no_credential_for_harness")
	ErrCredentialBinding     = errors.New("eval_credential_binding_unavailable")
	// ErrPairedAdmissionDisabled refuses a new paired eval while the deployment
	// rollout flag is off.
	ErrPairedAdmissionDisabled = errors.New("paired_admission_disabled")
)

// trialWallSeconds is the default per-trial wall clock when a request omits
// trial_wall_seconds.
const trialWallSeconds = 7200

const (
	minTrialWallSeconds = 1800
	// workerTimerMaxWallSeconds is 24 days. The worker arms a setTimeout for
	// deadline - Date.now() and refuses a delay over 2^31-1 ms (about 24.8
	// days), so this ceiling keeps about 20.5 h of margin for clock lag between
	// the database and the worker. The value lives in workersvc.EvalTrialMaxWallSeconds,
	// which also bounds the in-turn wall every eval trial claim carries.
	workerTimerMaxWallSeconds = workersvc.EvalTrialMaxWallSeconds
)

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

type DB interface {
	store.DBTX
	Begin(context.Context) (pgx.Tx, error)
}

type RepoSides interface {
	IssueTrackerForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.IssueTracker, error)
	CodeHostForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.CodeHost, error)
}

// VendorCredentialBinder resolves at draft creation and binds the same alias
// at admission. Both calls run under the owner's shared secret-mutation lock.
type VendorCredentialBinder interface {
	ResolveEvalVendorCredential(context.Context, *store.Queries, uuid.UUID, workersvc.Harness) (workersvc.EvalVendorCredential, error)
	BindEvalVendorCredential(ctx context.Context, q *store.Queries, ownerID, runID uuid.UUID, candidate store.EvalCandidate) error
}

// EvalProviderDestinationChecker uses the worker service's provider allowlist.
type EvalProviderDestinationChecker interface {
	EvalProviderBaseURLAllowed(baseURL string) bool
}

type Service struct {
	gradeAdmissionEnabled  bool
	pairedAdmissionEnabled bool
	// trialWallMaxSeconds is the largest accepted trial_wall_seconds override.
	trialWallMaxSeconds int64
	// wallExtension configures the owner's extend of a running eval's trial wall (SetWallExtension).
	wallExtension WallExtensionConfig
	// nearLimitPercent resolves the live near-limit warning percentage from the view's settings rows
	// (SetNearLimitPercent). Nil means off.
	nearLimitPercent func([]store.AppSetting) (int, error)

	maintenance         maintenanceState
	cleanupVerification sync.Mutex
	db                  DB
	q                   *store.Queries
	forges              RepoSides
	harness             VendorCredentialBinder
}

func New(db DB, forges RepoSides, harness VendorCredentialBinder) *Service {
	return &Service{db: db, q: store.New(db), forges: forges, harness: harness}
}

type Candidate struct {
	Label      string     `json:"label"`
	Harness    string     `json:"harness"`
	Model      string     `json:"model"`
	Effort     string     `json:"effort,omitempty"`
	ProviderID *uuid.UUID `json:"provider_id,omitempty"`
	Trials     int32      `json:"trials"`
}

type CreateRequest struct {
	Publish           string           `json:"publish,omitempty"`
	RepoID            uuid.UUID        `json:"repo_id"`
	IssueIID          int64            `json:"issue_iid"`
	BaseSHA           string           `json:"base_sha,omitempty"`
	IdempotencyKey    string           `json:"idempotency_key"`
	SpendThresholdUSD *float64         `json:"spend_threshold_usd,omitempty"`
	Candidates        []Candidate      `json:"candidates"`
	LeadReviewer      *ReviewerRequest `json:"lead_reviewer,omitempty"`
	CrossReviewer     *ReviewerRequest `json:"cross_reviewer,omitempty"`
	// Paired opts the eval into admitting both candidates of an ordinal together.
	Paired bool `json:"paired,omitempty"`
	// TrialWallSeconds overrides the per-trial wall clock. Nil means the default.
	TrialWallSeconds *int64 `json:"trial_wall_seconds,omitempty"`
}

type AdmissionSummary struct {
	Publication       *PublicationDisclosure `json:"publication,omitempty"`
	MaxIterations     *int32                 `json:"max_iterations,omitempty"`
	PlanMaxRevisions  *int                   `json:"plan_max_revisions,omitempty"`
	RepoDevboxOptIn   *bool                  `json:"repo_devbox_opt_in,omitempty"`
	ToolPackages      []string               `json:"tool_packages,omitempty"`
	IssueDigest       string                 `json:"issue_digest"`
	BaseSHA           string                 `json:"base_sha"`
	MaxTrials         int32                  `json:"max_trials"`
	TrialWallSeconds  int                    `json:"trial_wall_seconds"`
	EstimatedSpendUSD *float64               `json:"estimated_spend_usd"`
	SpendThresholdUSD *float64               `json:"spend_threshold_usd,omitempty"`
	CapacityNotice    string                 `json:"capacity_notice"`
	SpendNotice       string                 `json:"spend_notice"`
	HasRepoEnv        bool                   `json:"has_repo_env"`
	ProviderRevision  *int32                 `json:"provider_revision,omitempty"`
	Candidate         *Candidate             `json:"candidate,omitempty"`
	Candidates        []AdmissionCandidate   `json:"candidates,omitempty"`
	Grading           *GradingConsent        `json:"grading,omitempty"`
	// Paired reports the eval's frozen admission mode. loadView sets it from the
	// evals.paired column, so the stored copy is never read back.
	Paired bool `json:"paired"`
}

type AdmissionCandidate struct {
	Candidate
	ProviderRevision *int32 `json:"provider_revision,omitempty"`
}

type storedAdmission struct {
	AdmissionSummary
	RequestDigest        string `json:"request_digest"`
	RequestedPublication string `json:"requested_publication,omitempty"`
}

type View struct {
	FinishedAt       *time.Time       `json:"finished_at,omitempty"`
	Trials           []TrialView      `json:"trials,omitempty"`
	ID               uuid.UUID        `json:"id"`
	RepoID           uuid.UUID        `json:"repo_id"`
	IssueIID         int64            `json:"issue_iid"`
	Revision         int32            `json:"revision"`
	Status           string           `json:"status"`
	FailureReason    string           `json:"failure_reason,omitempty"`
	AdmissionSummary AdmissionSummary `json:"admission_summary"`
	TrialID          *uuid.UUID       `json:"trial_id,omitempty"`
	// WallExtensions is the owner's extension ledger, oldest first, each with its derived delivery state.
	// AdmissionSummary.TrialWallSeconds stays the frozen base; EffectiveTrialWallSeconds is the base plus
	// every extension.
	WallExtensions            []WallExtensionView `json:"wall_extensions"`
	EffectiveTrialWallSeconds int64               `json:"effective_trial_wall_seconds"`
	// NearLimitPercent is the live warning threshold a running trial's time_limit.near_limit is judged by. 0
	// means the warning is off.
	NearLimitPercent int `json:"near_limit_percent"`
}

func normalize(req CreateRequest) (CreateRequest, error) {
	if req.RepoID == uuid.Nil || req.IssueIID <= 0 || strings.TrimSpace(req.IdempotencyKey) == "" ||
		len(req.IdempotencyKey) > 256 || strings.ContainsRune(req.IdempotencyKey, 0) {
		return req, ErrInvalidRequest
	}
	switch req.Publish {
	case "draft-pr":
		req.Publish = publishDraftPR
	case "", publishLocal, publishDraftPR:
	default:
		return req, fmt.Errorf("%w: expected local or draft-pr publication", ErrInvalidRequest)
	}
	req.BaseSHA = strings.ToLower(req.BaseSHA)
	if req.BaseSHA != "" && !fullSHA.MatchString(req.BaseSHA) {
		return req, fmt.Errorf("%w: expected a full base SHA", ErrInvalidRequest)
	}
	if threshold := req.SpendThresholdUSD; threshold != nil &&
		(*threshold < 0 || math.IsNaN(*threshold) || math.IsInf(*threshold, 0)) {
		return req, fmt.Errorf("%w: expected a finite non-negative spend threshold", ErrInvalidRequest)
	}
	if len(req.Candidates) != 2 && (len(req.Candidates) != 1 || req.Candidates[0].Trials != 1) {
		return req, fmt.Errorf("%w: expected two candidates, or one legacy candidate with one trial", ErrInvalidRequest)
	}
	req.Candidates = slices.Clone(req.Candidates)
	for i, candidate := range req.Candidates {
		if (candidate.Label != "a" && candidate.Label != "b") || candidate.Trials < 1 || candidate.Trials > 3 ||
			(candidate.ProviderID != nil && *candidate.ProviderID == uuid.Nil) {
			return req, fmt.Errorf("%w: invalid candidate label, trials or provider", ErrInvalidRequest)
		}
		model, err := agenttmpl.ValidateFamilyModel(candidate.Harness, candidate.Model)
		if err != nil || model == "" {
			return req, fmt.Errorf("%w: invalid candidate harness or model", ErrInvalidRequest)
		}
		effort, err := agenttmpl.ValidateFamilyEffort(candidate.Harness, candidate.Effort)
		if err != nil {
			return req, fmt.Errorf("%w: invalid candidate effort", ErrInvalidRequest)
		}
		req.Candidates[i].Model, req.Candidates[i].Effort = model, effort
	}
	if len(req.Candidates) == 2 {
		if req.Candidates[0].Label == req.Candidates[1].Label {
			return req, fmt.Errorf("%w: candidate labels must be unique", ErrInvalidRequest)
		}
		if req.Candidates[0].Label == "b" {
			req.Candidates[0], req.Candidates[1] = req.Candidates[1], req.Candidates[0]
		}
	}
	if req.LeadReviewer != nil {
		reviewer, err := normalizeReviewer(*req.LeadReviewer, "lead_reviewer")
		if err != nil {
			return req, err
		}
		req.LeadReviewer = &reviewer
	}
	if req.CrossReviewer != nil {
		if req.LeadReviewer == nil {
			return req, fmt.Errorf("%w: cross_reviewer requires lead_reviewer", ErrInvalidRequest)
		}
		reviewer := *req.CrossReviewer
		opposite, _ := workersvc.OppositeHarness(req.LeadReviewer.Harness)
		if reviewer.Harness != "" && reviewer.Harness != string(opposite) {
			return req, fmt.Errorf("%w: cross_reviewer must use the opposite harness", ErrInvalidRequest)
		}
		reviewer.Harness = string(opposite)
		reviewer, err := normalizeReviewer(reviewer, "cross_reviewer")
		if err != nil {
			return req, err
		}
		req.CrossReviewer = &reviewer
	}
	return req, nil
}

func mapNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func getOwnedRepo(ctx context.Context, q *store.Queries, ownerID, repoID uuid.UUID) (store.GetRepoForUserRow, error) {
	row, err := q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: repoID, UserID: ownerID})
	if err != nil {
		return row, mapNotFound(err)
	}
	return row, store.RefuseNeverEnabled(row.AwaitingFirstEnable, row.IssueSourceLocked)
}

func hasRepoEnv(ctx context.Context, tx store.DBTX, ownerID, repoID uuid.UUID) (bool, error) {
	// Mirror the effective repo scope in ListRunEnvEffectiveForRun.
	const query = `SELECT EXISTS (
		SELECT 1 FROM run_env_vars WHERE user_id = $1 AND repo_id = $2
		  AND disabled_at IS NULL AND retired_at IS NULL AND pending_delete_at IS NULL
	)`
	var has bool
	err := tx.QueryRow(ctx, query, ownerID, repoID).Scan(&has)
	return has, err
}

func (s *Service) freezeSource(ctx context.Context, ownerID uuid.UUID, repo store.GetRepoForUserRow, req CreateRequest) (forge.Issue, string, error) {
	issue, err := s.openIssue(ctx, ownerID, repo, req.IssueIID)
	if err != nil {
		return forge.Issue{}, "", err
	}
	code, err := s.forges.CodeHostForRepo(ctx, ownerID, repo.ID)
	if err != nil {
		return forge.Issue{}, "", mapNotFound(err)
	}
	base, err := resolveBase(ctx, code, repo.ForgeProjectID, req.BaseSHA)
	return issue, base, err
}

// openIssue reads the issue from the forge and refuses one that is missing, a pull
// request, closed, or over the issue-body cap. Create and Confirm both call it, so an
// issue closed after the draft was created cannot start trials.
func (s *Service) openIssue(ctx context.Context, ownerID uuid.UUID, repo store.GetRepoForUserRow, iid int64) (forge.Issue, error) {
	issueSide, err := s.forges.IssueTrackerForRepo(ctx, ownerID, repo.ID)
	if err != nil {
		return forge.Issue{}, mapNotFound(err)
	}
	issue, err := forge.GetIssueBounded(ctx, issueSide, repo.ForgeProjectID, iid)
	if err != nil {
		var missing *forge.IssueNotFoundError
		var tooLarge *forge.ResponseTooLargeError
		switch {
		case errors.As(err, &missing):
			err = ErrNotFound
		case errors.As(err, &tooLarge):
			err = ErrIssueTooLarge
		}
		return forge.Issue{}, err
	}
	if issue.IID != iid || issue.IsPullRequest {
		return forge.Issue{}, ErrNotFound
	}
	if issue.State != string(forge.StateOpened) {
		return forge.Issue{}, ErrIssueNotOpen
	}
	if len(issue.Description) > 256*1024 {
		return forge.Issue{}, ErrIssueTooLarge
	}
	return issue, nil
}

func resolveBase(ctx context.Context, code forge.CodeHost, projectID int64, requested string) (string, error) {
	var sha string
	var err error
	if requested == "" {
		lookup, ok := code.(forge.DefaultBranchLookup)
		if !ok {
			return "", ErrBaseLookupUnavailable
		}
		sha, err = lookup.LookupDefaultBranchHead(ctx, projectID)
	} else {
		lookup, ok := code.(forge.CommitLookup)
		if !ok {
			return "", ErrBaseLookupUnavailable
		}
		sha, err = lookup.LookupCommit(ctx, projectID, requested)
	}
	if errors.Is(err, forge.ErrCommitNotFound) || errors.Is(err, forge.ErrRefNotFound) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !fullSHA.MatchString(sha) || (requested != "" && sha != requested) {
		return "", ErrBaseLookupUnavailable
	}
	return sha, nil
}

func digestJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func numericThreshold(threshold *float64) (pgtype.Numeric, error) {
	var value pgtype.Numeric
	if threshold == nil {
		return value, nil
	}
	// pgtype's float scanner handles decimal exponents and returns a numeric.
	err := value.ScanScientific(fmt.Sprint(*threshold))
	return value, err
}
