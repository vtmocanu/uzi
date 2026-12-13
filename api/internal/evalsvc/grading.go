package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type ReviewerRequest struct {
	Harness    string     `json:"harness"`
	Model      string     `json:"model"`
	Effort     string     `json:"effort,omitempty"`
	ProviderID *uuid.UUID `json:"provider,omitempty"`
}

type GradingConsent struct {
	LeadReviewer          ReviewerRequest  `json:"lead_reviewer"`
	Endpoint              string           `json:"endpoint"`
	LeadProviderRevision  *int32           `json:"lead_provider_revision,omitempty"`
	CrossReviewer         *ReviewerRequest `json:"cross_reviewer,omitempty"`
	CrossEndpoint         string           `json:"cross_endpoint,omitempty"`
	CrossProviderRevision *int32           `json:"cross_provider_revision,omitempty"`
	RubricVersion         int              `json:"rubric_version"`
	AdmissionNotice       string           `json:"admission_notice"`
	MaxPairwiseRuns       int32            `json:"max_pairwise_runs,omitempty"`
	MaxRuns               int32            `json:"max_runs"`
}

// Keep the lead vendor fields at the top level for existing drafts and claims.
type frozenGradeConfig struct {
	GradingConsent
	frozenReviewerBinding
	CrossBinding *frozenReviewerBinding `json:"cross_binding,omitempty"`
}

type frozenReviewerBinding struct {
	VendorSecretID      uuid.UUID  `json:"vendor_secret_id"`
	VendorAuthMode      string     `json:"vendor_auth_mode"`
	VendorEnablementRev int64      `json:"vendor_enablement_rev"`
	ProviderKeySecretID *uuid.UUID `json:"provider_key_secret_id,omitempty"`
	ProviderKeyRev      *int64     `json:"provider_key_rev,omitempty"`
	// ProviderKeyMode is the provider pin's frozen key mode. freezeReviewer
	// writes it for every provider pin, user_key and operator_key alike; only a
	// pin frozen before the organization mode existed has none, and keyMode reads
	// that as user_key. The schema Down guards and the documented pre-rollback
	// check read this JSON key at the top level (the lead pin) and inside
	// cross_binding.
	ProviderKeyMode string `json:"provider_key_mode,omitempty"`
	// EffortBuiltin (issue #5115) records that this reviewer's effort is uzi's built-in grading default
	// (the request named none) AND that the reviewer's OWN frozen provider revision maps at least one level,
	// so the grade claim can let that revision's level replace the default. It is frozen per reviewer
	// (top level for the lead pin, inside cross_binding for the cross pin), never from the candidate map
	// and never on ReviewerRequest, which is an API input. A pin without the key reads as false, and an
	// older replica's plain json.Unmarshal ignores the key.
	EffortBuiltin bool `json:"effort_builtin,omitempty"`
}

// keyMode returns the pin's frozen provider key mode, user_key for a legacy pin with none.
func (b frozenReviewerBinding) keyMode() string {
	if b.ProviderKeyMode == "" {
		return "user_key"
	}
	return b.ProviderKeyMode
}

func normalizeReviewer(reviewer ReviewerRequest, field string) (ReviewerRequest, error) {
	if reviewer.ProviderID != nil && *reviewer.ProviderID == uuid.Nil {
		return reviewer, fmt.Errorf("%w: invalid %s provider", ErrInvalidRequest, field)
	}
	model, err := agenttmpl.ValidateFamilyModel(reviewer.Harness, reviewer.Model)
	if err != nil || model == "" || model == "inherit" {
		return reviewer, fmt.Errorf("%w: %s requires a valid harness and explicit model", ErrInvalidRequest, field)
	}
	effort, err := agenttmpl.ValidateFamilyEffort(reviewer.Harness, reviewer.Effort)
	if err != nil {
		return reviewer, fmt.Errorf("%w: invalid %s effort", ErrInvalidRequest, field)
	}
	reviewer.Model, reviewer.Effort = model, effort
	return reviewer, nil
}

func maxPairwiseRuns(req CreateRequest) int32 {
	if len(req.Candidates) != 2 {
		return 0
	}
	runs := 2 * min(req.Candidates[0].Trials, req.Candidates[1].Trials)
	if req.CrossReviewer != nil {
		runs *= 2
	}
	return runs
}

func (s *Service) freezeGrading(ctx context.Context, q *store.Queries, ownerID uuid.UUID, lead ReviewerRequest, cross *ReviewerRequest, maxRuns int32) (frozenGradeConfig, error) {
	config := frozenGradeConfig{GradingConsent: GradingConsent{
		RubricVersion: evalgrade.RubricVersion, MaxRuns: maxRuns,
		AdmissionNotice: "If grade admission is disabled, trials can incur charges while their grades remain pending until admission opens.",
	}}
	var err error
	config.LeadReviewer, config.Endpoint, config.LeadProviderRevision, config.frozenReviewerBinding, err = s.freezeReviewer(ctx, q, ownerID, lead)
	if err != nil || cross == nil {
		return config, err
	}
	reviewer, endpoint, revision, binding, err := s.freezeReviewer(ctx, q, ownerID, *cross)
	if err != nil {
		return frozenGradeConfig{}, err
	}
	config.CrossReviewer, config.CrossEndpoint, config.CrossProviderRevision, config.CrossBinding = &reviewer, endpoint, revision, &binding
	config.MaxRuns += maxRuns
	return config, nil
}

func (s *Service) freezeReviewer(ctx context.Context, q *store.Queries, ownerID uuid.UUID, reviewer ReviewerRequest) (ReviewerRequest, string, *int32, frozenReviewerBinding, error) {
	var pin frozenReviewerBinding
	// defaulted records that the request named no effort, so uzi's grading default below is built-in.
	defaulted := reviewer.Effort == ""
	if defaulted {
		reviewer.Effort = agenttmpl.CrossCheckDefaultEffort
	}
	if reviewer.ProviderID != nil {
		frozen, err := s.freezeCandidate(ctx, q, ownerID, Candidate{Harness: reviewer.Harness, Model: reviewer.Model, ProviderID: reviewer.ProviderID})
		if err != nil {
			return reviewer, "", nil, pin, err
		}
		// The destination comes from the revision the freeze froze, read through the statement that matches its
		// mode: the per-user read misses an organization-funded definition, which has no owner. Each arm
		// records the mode on the pin beside the custody id and key_rev, so every new provider pin names its
		// mode; a pin frozen before the organization mode existed has none and reads as user_key (keyMode).
		var baseURL string
		switch frozen.ProviderKeyMode.String {
		case evalKeyModeOperator:
			rev, err := q.GetOperatorBindingRevision(ctx, store.GetOperatorBindingRevisionParams{
				ProviderID: *reviewer.ProviderID, Revision: frozen.ProviderRevision.Int32,
			})
			if err != nil {
				return reviewer, "", nil, pin, mapNotFound(err)
			}
			baseURL = rev.BaseUrl
			pin.ProviderKeyMode = evalKeyModeOperator
			pin.EffortBuiltin = defaulted && providers.ModelMapJSONHasEffortLevel(rev.ModelMap)
		case evalKeyModeUser:
			rev, err := q.GetModelProviderRevisionForOwner(ctx, store.GetModelProviderRevisionForOwnerParams{
				ProviderID: *reviewer.ProviderID, Revision: frozen.ProviderRevision.Int32, OwnerUserID: ownerID,
			})
			if err != nil {
				return reviewer, "", nil, pin, mapNotFound(err)
			}
			baseURL = rev.BaseUrl
			pin.ProviderKeyMode = evalKeyModeUser
			pin.EffortBuiltin = defaulted && providers.ModelMapJSONHasEffortLevel(rev.ModelMap)
		default:
			return reviewer, "", nil, pin, ErrCredentialBinding
		}
		key := uuid.UUID(frozen.ProviderKeySecretID.Bytes)
		pin.ProviderKeySecretID, pin.ProviderKeyRev = &key, &frozen.ProviderKeyRev.Int64
		return reviewer, baseURL, &frozen.ProviderRevision.Int32, pin, nil
	}
	if s.harness == nil {
		return reviewer, "", nil, pin, ErrCredentialBinding
	}
	binding, err := s.harness.ResolveEvalVendorCredential(ctx, q, ownerID, workersvc.Harness(reviewer.Harness))
	if errors.Is(err, workersvc.ErrNoCredentialForHarness) || errors.Is(err, workersvc.ErrCodexPoolUnavailable) {
		err = ErrCredentialUnavailable
	}
	if err != nil {
		return reviewer, "", nil, pin, err
	}
	var endpoint string
	switch {
	case reviewer.Harness == "claude" && binding.AuthMode == "oauth":
		endpoint = "https://api.anthropic.com"
	case reviewer.Harness == "codex" && binding.AuthMode == "api_key":
		endpoint = "https://api.openai.com/v1"
	case reviewer.Harness == "codex" && binding.AuthMode == "subscription":
		endpoint = "https://chatgpt.com/backend-api/codex"
	default:
		return reviewer, "", nil, pin, ErrCredentialBinding
	}
	if binding.SecretID == uuid.Nil {
		return reviewer, "", nil, pin, ErrCredentialBinding
	}
	pin = frozenReviewerBinding{VendorSecretID: binding.SecretID, VendorAuthMode: binding.AuthMode, VendorEnablementRev: binding.EnablementRev}
	return reviewer, endpoint, nil, pin, nil
}

func (f frozenGradeConfig) reviewer(role string) (ReviewerRequest, *int32, frozenReviewerBinding, error) {
	switch {
	case role == "lead":
		return f.LeadReviewer, f.LeadProviderRevision, f.frozenReviewerBinding, nil
	case role == "cross" && f.CrossReviewer != nil && f.CrossBinding != nil:
		return *f.CrossReviewer, f.CrossProviderRevision, *f.CrossBinding, nil
	default:
		return ReviewerRequest{}, nil, frozenReviewerBinding{}, ErrCredentialBinding
	}
}

func (s *Service) validateFrozenReviewer(ctx context.Context, q *store.Queries, ownerID uuid.UUID, reviewer ReviewerRequest, revision *int32, pin frozenReviewerBinding) error {
	secretID, enablement := pin.VendorSecretID, pin.VendorEnablementRev
	if reviewer.ProviderID != nil {
		if revision == nil || pin.ProviderKeySecretID == nil || pin.ProviderKeyRev == nil {
			return ErrCredentialBinding
		}
		mode := pin.keyMode()
		if mode != evalKeyModeUser && mode != evalKeyModeOperator {
			return ErrCredentialBinding
		}
		frozen := store.EvalCandidate{Harness: reviewer.Harness, Model: reviewer.Model,
			ProviderID: pgconv.UUID(*reviewer.ProviderID), ProviderRevision: pgtype.Int4{Int32: *revision, Valid: true},
			ProviderKeyMode:     pgtype.Text{String: mode, Valid: true},
			ProviderKeySecretID: pgconv.UUID(*pin.ProviderKeySecretID),
			ProviderKeyRev:      pgtype.Int8{Int64: *pin.ProviderKeyRev, Valid: true}}
		if err := s.validateFrozenCredential(ctx, q, ownerID, frozen); err != nil {
			return err
		}
		if mode == evalKeyModeOperator {
			// The pin's key id is a custody row, not a personal secret, and its generation is checked
			// by validateFrozenCredential: the personal-secret enablement read below never sees it.
			return nil
		}
		secretID, enablement = *pin.ProviderKeySecretID, *pin.ProviderKeyRev
	}
	meta, err := q.GetSecretEnablement(ctx, store.GetSecretEnablementParams{ID: secretID, UserID: ownerID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (meta.DisabledAt.Valid || meta.EnablementRev != enablement)) {
		return ErrAdmissionChanged
	}
	return err
}

func (s *Service) checkGradingConsent(ctx context.Context, q *store.Queries, row store.Eval, confirmGrading, confirmCrossGrading, confirmPairwise bool) error {
	if len(row.GradeConfig) == 0 {
		return nil
	}
	if !confirmGrading {
		return fmt.Errorf("%w: confirm_grading is required for this revision", ErrInvalidRequest)
	}
	var config frozenGradeConfig
	if err := json.Unmarshal(row.GradeConfig, &config); err != nil {
		return err
	}
	if config.CrossReviewer != nil && !confirmCrossGrading {
		return fmt.Errorf("%w: confirm_cross_grading is required for this revision; use an updated CLI to review both destinations", ErrInvalidRequest)
	}
	if config.MaxPairwiseRuns > 0 && !confirmPairwise {
		return fmt.Errorf("%w: confirm_pairwise_grading is required for this revision; use an updated CLI to review the pairwise run maximum", ErrInvalidRequest)
	}
	if row.Status != "draft" {
		return nil
	}
	if err := s.validateFrozenReviewer(ctx, q, row.OwnerUserID, config.LeadReviewer, config.LeadProviderRevision, config.frozenReviewerBinding); err != nil {
		return err
	}
	if config.CrossReviewer != nil {
		reviewer, revision, pin, err := config.reviewer("cross")
		if err != nil {
			return err
		}
		return s.validateFrozenReviewer(ctx, q, row.OwnerUserID, reviewer, revision, pin)
	}
	return nil
}
