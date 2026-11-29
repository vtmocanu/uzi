package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type ReviewerRequest struct {
	Harness    string     `json:"harness"`
	Model      string     `json:"model"`
	Effort     string     `json:"effort,omitempty"`
	ProviderID *uuid.UUID `json:"provider_id,omitempty"`
}

type GradingConsent struct {
	LeadReviewer    ReviewerRequest `json:"lead_reviewer"`
	Endpoint        string          `json:"endpoint"`
	RubricVersion   int             `json:"rubric_version"`
	AdmissionNotice string          `json:"admission_notice"`
	MaxRuns         int32           `json:"max_runs"`
}

type frozenGradeConfig struct {
	GradingConsent
	VendorSecretID      uuid.UUID `json:"vendor_secret_id"`
	VendorAuthMode      string    `json:"vendor_auth_mode"`
	VendorEnablementRev int64     `json:"vendor_enablement_rev"`
}

func normalizeReviewer(reviewer ReviewerRequest) (ReviewerRequest, error) {
	if reviewer.ProviderID != nil {
		return reviewer, fmt.Errorf("%w: lead_reviewer requires a native endpoint", ErrInvalidRequest)
	}
	model, err := agenttmpl.ValidateFamilyModel(reviewer.Harness, reviewer.Model)
	if err != nil || model == "" || model == "inherit" {
		return reviewer, fmt.Errorf("%w: lead_reviewer requires a valid harness and explicit model", ErrInvalidRequest)
	}
	effort, err := agenttmpl.ValidateFamilyEffort(reviewer.Harness, reviewer.Effort)
	if err != nil {
		return reviewer, fmt.Errorf("%w: invalid lead_reviewer effort", ErrInvalidRequest)
	}
	reviewer.Model, reviewer.Effort = model, effort
	return reviewer, nil
}

func (s *Service) freezeGrading(ctx context.Context, q *store.Queries, ownerID uuid.UUID, reviewer ReviewerRequest, maxRuns int32) (frozenGradeConfig, error) {
	if s.harness == nil {
		return frozenGradeConfig{}, ErrCredentialBinding
	}
	binding, err := s.harness.ResolveEvalVendorCredential(ctx, q, ownerID, workersvc.Harness(reviewer.Harness))
	if errors.Is(err, workersvc.ErrNoCredentialForHarness) || errors.Is(err, workersvc.ErrCodexPoolUnavailable) {
		return frozenGradeConfig{}, ErrCredentialUnavailable
	}
	if err != nil {
		return frozenGradeConfig{}, err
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
		return frozenGradeConfig{}, ErrCredentialBinding
	}
	if binding.SecretID == uuid.Nil {
		return frozenGradeConfig{}, ErrCredentialBinding
	}
	if reviewer.Effort == "" {
		reviewer.Effort = agenttmpl.CrossCheckDefaultEffort
	}
	return frozenGradeConfig{
		GradingConsent: GradingConsent{LeadReviewer: reviewer, Endpoint: endpoint, RubricVersion: evalgrade.RubricVersion, MaxRuns: maxRuns, AdmissionNotice: "If grade admission is disabled, trials can incur charges while their grades remain pending until admission opens."},
		VendorSecretID: binding.SecretID, VendorAuthMode: binding.AuthMode, VendorEnablementRev: binding.EnablementRev,
	}, nil
}

func checkGradingConsent(ctx context.Context, tx pgx.Tx, q *store.Queries, row store.Eval, confirmGrading bool) error {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT grade_config FROM evals WHERE id = $1 AND owner_user_id = $2`, row.ID, row.OwnerUserID).Scan(&raw); err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	if !confirmGrading {
		return fmt.Errorf("%w: confirm_grading is required for this revision", ErrInvalidRequest)
	}
	if row.Status != "draft" {
		return nil
	}
	var config frozenGradeConfig
	if err := json.Unmarshal(raw, &config); err != nil {
		return err
	}
	meta, err := q.GetSecretEnablement(ctx, store.GetSecretEnablementParams{ID: config.VendorSecretID, UserID: row.OwnerUserID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (meta.DisabledAt.Valid || meta.EnablementRev != config.VendorEnablementRev)) {
		return ErrAdmissionChanged
	}
	return err
}
