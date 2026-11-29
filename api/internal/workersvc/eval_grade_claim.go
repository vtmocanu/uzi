package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type ClaimEvalGrade struct {
	Mode           string    `json:"mode"`
	Harness        string    `json:"harness"`
	WallDeadlineAt time.Time `json:"wall_deadline_at"`
	// This is a release operation capability, never an access/refresh token.
	CodexCapability string `json:"codex_capability,omitempty"`
	CodexAuthMode   string `json:"codex_auth_mode,omitempty"`
}

type gradeClaimReader interface {
	GetClaimedEvalGrade(context.Context, store.GetClaimedEvalGradeParams) (store.GetClaimedEvalGradeRow, error)
}

func readGradeClaim(ctx context.Context, q any, worker store.Worker, runID uuid.UUID) (store.GetClaimedEvalGradeRow, error) {
	reader, ok := q.(gradeClaimReader)
	if !ok || worker.IsolatedLane || !worker.SnapshotRegisterNonce.Valid {
		return store.GetClaimedEvalGradeRow{}, ErrRunNotOwned
	}
	return reader.GetClaimedEvalGrade(ctx, store.GetClaimedEvalGradeParams{
		RunID: runID, OwnerID: worker.UserID, WorkerID: pgconv.UUID(worker.ID),
		RegistrationNonce: worker.SnapshotRegisterNonce, WorkerTokenHash: worker.TokenHash,
	})
}

type gradeVendorPin struct {
	Secret     uuid.UUID `json:"vendor_secret_id"`
	Mode       string    `json:"vendor_auth_mode"`
	Enablement int64     `json:"vendor_enablement_rev"`
}

func verifyGradeVendor(ctx context.Context, q evalVendorCredentialReader, row store.GetClaimedEvalGradeRow, owner uuid.UUID, harness string, secret pgtype.UUID) error {
	var pin gradeVendorPin
	if err := json.Unmarshal(row.GradeConfig, &pin); err != nil {
		return err
	}
	if !secret.Valid || uuid.UUID(secret.Bytes) != pin.Secret {
		return ErrNoCredentialForHarness
	}
	current, err := evalVendorEnablement(ctx, q, owner, harness, pin.Secret, pin.Mode)
	if err != nil {
		return err
	}
	if current != pin.Enablement {
		return ErrNoCredentialForHarness
	}
	return nil
}

func (s *Service) assembleGradeClaim(ctx context.Context, worker store.Worker, run store.Run) (*ClaimPayload, error) {
	if !slices.Contains(worker.ProtocolCapabilities, capability.EvalGradeV1) || run.ClaimGeneration != 1 {
		return nil, ErrRunNotOwned
	}
	readers, ok := s.q.(evalVendorCredentialReader)
	if !ok {
		return nil, ErrNoCredentialForHarness
	}
	row, err := readGradeClaim(ctx, s.q, worker, run.ID)
	if err != nil {
		return nil, err
	}
	rc, err := s.q.GetRunClaimContext(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	botPAT, err := s.box.Open(rc.TokenCiphertext)
	if err != nil {
		return nil, errCredentialUnavailable
	}
	payload := &ClaimPayload{
		RunID: run.ID.String(), Kind: runkind.EvalGrade, Status: run.Status, ClaimGeneration: run.ClaimGeneration,
		EvalGrade: &ClaimEvalGrade{Mode: "single", Harness: run.Harness, WallDeadlineAt: row.DeadlineAt.Time.UTC()},
		Repo:      ClaimRepo{ID: uuid.UUID(run.RepoID.Bytes).String(), CloneURL: rc.RepoWebUrl + ".git"},
		Secrets:   ClaimSecrets{ForgeFetchPAT: string(botPAT), ForgeUsername: rc.BotUsername},
		Config:    ClaimConfig{DefaultModel: textPtr(run.Model), DefaultEffort: textPtr(run.Effort)},
	}
	switch run.Harness {
	case harnessClaude:
		if err := verifyGradeVendor(ctx, readers, row, run.UserID, run.Harness, run.CredentialOverrideSecretID); err != nil {
			return nil, err
		}
		token, err := secretopen.OpenByIDOfKind(ctx, s.q, s.vlt, s.box, run.UserID, uuid.UUID(run.CredentialOverrideSecretID.Bytes), store.KindAnthropicToken)
		if err != nil {
			return nil, errCredentialUnavailable
		}
		payload.Secrets.AnthropicOAuthToken = string(token)
	case harnessCodex:
		q, ok := s.codexStore()
		if !ok {
			return nil, errCodexStoreUnavailable
		}
		if err := verifyGradeVendor(ctx, readers, row, run.UserID, run.Harness, run.CodexSecretID); err != nil {
			return nil, err
		}
		plaintext, hash := mintCodexCapability()
		epoch, err := q.SetRunCodexClaimCapability(ctx, store.SetRunCodexClaimCapabilityParams{
			Hash: hash, ID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration,
		})
		if err != nil {
			return nil, err
		}
		payload.EvalGrade.CodexCapability = formatCodexCapability(epoch, plaintext)
		payload.EvalGrade.CodexAuthMode = run.CodexAuthMode.String
	default:
		return nil, ErrNoCredentialForHarness
	}
	if _, err := readGradeClaim(ctx, s.q, worker, run.ID); err != nil {
		return nil, err
	}
	return payload, nil
}

func authorizeGradeCodexRelease(ctx context.Context, q codexAuthzStore, wkr store.Worker, runID uuid.UUID, row store.GetRunCodexAuthContextRow, scope CodexOpScope) error {
	if scope != ScopeReleaseAccessToken {
		return ErrCodexScopeNotApplicable
	}
	grade, err := readGradeClaim(ctx, q, wkr, runID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCodexRunNotActivelyClaimed
	}
	if err != nil {
		return err
	}
	reader, ok := q.(evalVendorCredentialReader)
	if !ok {
		return ErrCodexRunNotBound
	}
	return verifyGradeVendor(ctx, reader, grade, wkr.UserID, harnessCodex, row.CodexSecretID)
}
