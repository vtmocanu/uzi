package evalsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type GradeArtifact struct {
	BaseSHA string `json:"base_sha"`
	TreeSHA string `json:"tree_sha"`
	Patch   []byte `json:"patch"`
}

type GradeInput struct {
	BaseSHA   string          `json:"base_sha,omitempty"`
	TreeSHA   string          `json:"tree_sha,omitempty"`
	Prompt    string          `json:"prompt"`
	Patch     []byte          `json:"patch,omitempty"`
	Mode      string          `json:"mode,omitempty"`
	Artifacts []GradeArtifact `json:"artifacts,omitempty"`
}

type gradeClaim struct {
	trialID uuid.UUID
	mode    string
}

// withGradeClaim authorizes only the assigned registration and generation,
// before returning any artifact data or accepting a grade effect.
func (s *Service) withGradeClaim(ctx context.Context, presented store.Worker, runID uuid.UUID, generation int64,
	work func(pgx.Tx, *store.Queries, store.Eval, store.Run, gradeClaim) error) error {
	if generation != 1 {
		return ErrStaleClaim
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The organization-funded input fence takes a definition-row lock and then reads with plain statements. Those
	// reads must each take a fresh snapshot after the lock (a snapshot taken at the first statement could miss a
	// revoke that committed meanwhile), so the transaction runs READ COMMITTED whatever the pool's default is.
	// This must stay the first statement: the isolation level cannot change once a query has run.
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	worker, err := q.GetWorkerForUpdate(ctx, presented.ID)
	if err != nil {
		return mapNotFound(err)
	}
	if worker.UserID != presented.UserID || worker.SnapshotRegisterNonce != presented.SnapshotRegisterNonce ||
		!bytes.Equal(worker.TokenHash, presented.TokenHash) || worker.IsolatedLane ||
		(worker.Ephemeral && worker.EphemeralRunID != pgconv.UUID(runID)) {
		return ErrStaleClaim
	}
	var evalID uuid.UUID
	if err := tx.QueryRow(ctx, "SELECT eval_id FROM eval_gradings WHERE run_id=$1", runID).Scan(&evalID); err != nil {
		return mapNotFound(err)
	}
	if err := q.LockEvalOwner(ctx, worker.UserID); err != nil {
		return err
	}
	eval, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: evalID, OwnerUserID: worker.UserID})
	if err != nil {
		return mapNotFound(err)
	}
	if err := q.LockRunUsage(ctx, runID); err != nil {
		return err
	}
	run, err := q.GetRunByIDForUpdate(ctx, runID)
	if err != nil {
		return mapNotFound(err)
	}
	if run.Kind != runkind.EvalGrade || run.UserID != worker.UserID || run.WorkerID != pgconv.UUID(worker.ID) ||
		run.RepoID != pgconv.UUID(eval.RepoID) || run.ClaimGeneration != generation || run.ClaimReleasedAt.Valid ||
		run.StopKind.Valid || run.PauseRequestedAt.Valid || run.CredentialSwitchRequestedAt.Valid ||
		(run.Status != "claimed" && run.Status != "running") ||
		(eval.Status != "running" && eval.Status != "grading") {
		return ErrStaleClaim
	}
	var grade gradeClaim
	var authorized bool
	err = tx.QueryRow(ctx, `SELECT trial_id, mode,
	    COALESCE(claiming_registration_nonce=$3 AND deadline_at > clock_timestamp() AND finished_at IS NULL, false)
		FROM eval_gradings WHERE run_id=$1 AND eval_id=$2 FOR UPDATE`,
		runID, eval.ID, worker.SnapshotRegisterNonce).Scan(&grade.trialID, &grade.mode, &authorized)
	if err != nil {
		return mapNotFound(err)
	}
	if !authorized {
		return ErrStaleClaim
	}
	if err := work(tx, q, eval, run, grade); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) ReadGradeInput(ctx context.Context, worker store.Worker, runID uuid.UUID, generation int64) (GradeInput, error) {
	var input GradeInput
	err := workersvc.RetryEvalGradeProviderFence(ctx, func() error {
		return s.withGradeClaim(ctx, worker, runID, generation,
			func(tx pgx.Tx, q *store.Queries, eval store.Eval, run store.Run, grade gradeClaim) error {
				if run.ModelProviderID.Valid {
					if err := s.recheckGradeProviderInput(ctx, q, worker, run); err != nil {
						return err
					}
				}
				if grade.mode == "pairwise" {
					var err error
					input, err = readPairwiseInput(ctx, tx, eval, run.ID)
					return err
				}
				err := tx.QueryRow(ctx, `SELECT base_sha, tree_sha, patch FROM eval_trials
					WHERE id=$1 AND eval_id=$2 AND status='completed' AND usage_finalized_at IS NOT NULL`,
					grade.trialID, eval.ID).Scan(&input.BaseSHA, &input.TreeSHA, &input.Patch)
				if err != nil {
					return mapNotFound(err)
				}
				var ok bool
				input.Prompt, ok = evalgrade.SinglePrompt(eval.IssueTitle, eval.IssueBody, input.Patch)
				if !ok || len(input.Patch) == 0 {
					return ErrArtifactConflict
				}
				return nil
			})
	})
	if errors.Is(err, ErrCredentialUnavailable) || errors.Is(err, workersvc.ErrEvalGradeProviderBusy) {
		if err := s.rejectGradeInput(ctx, worker, runID, generation); err != nil {
			return GradeInput{}, err
		}
		return GradeInput{}, ErrCredentialUnavailable
	}
	if err != nil {
		return GradeInput{}, err
	}
	return input, nil
}

func readPairwiseInput(ctx context.Context, tx pgx.Tx, eval store.Eval, runID uuid.UUID) (GradeInput, error) {
	artifacts := make([]GradeArtifact, 2)
	err := tx.QueryRow(ctx, `SELECT x.base_sha, x.tree_sha, x.patch, y.base_sha, y.tree_sha, y.patch
		FROM eval_preferences p JOIN eval_trials x ON x.id=p.x_trial_id AND x.eval_id=p.eval_id
		JOIN eval_trials y ON y.id=p.y_trial_id AND y.eval_id=p.eval_id
		WHERE p.run_id=$1 AND p.eval_id=$2 AND x.status='completed' AND y.status='completed'
		  AND x.usage_finalized_at IS NOT NULL AND y.usage_finalized_at IS NOT NULL
		  AND x.tree_sha IS NOT NULL AND y.tree_sha IS NOT NULL`, runID, eval.ID).Scan(
		&artifacts[0].BaseSHA, &artifacts[0].TreeSHA, &artifacts[0].Patch,
		&artifacts[1].BaseSHA, &artifacts[1].TreeSHA, &artifacts[1].Patch)
	if err != nil {
		return GradeInput{}, mapNotFound(err)
	}
	prompt, ok := evalgrade.PairwisePrompt(eval.IssueTitle, eval.IssueBody, artifacts[0].Patch, artifacts[1].Patch)
	if !ok || len(artifacts[0].Patch) == 0 || len(artifacts[1].Patch) == 0 {
		return GradeInput{}, ErrArtifactConflict
	}
	return GradeInput{Mode: "pairwise", Prompt: prompt, Artifacts: artifacts}, nil
}

func (s *Service) rejectGradeInput(ctx context.Context, worker store.Worker, runID uuid.UUID, generation int64) error {
	return s.withGradeClaim(ctx, worker, runID, generation,
		func(tx pgx.Tx, q *store.Queries, eval store.Eval, run store.Run, _ gradeClaim) error {
			grade, err := lockGradeLifecycle(ctx, tx, eval.ID, run.ID)
			if err != nil {
				return err
			}
			if err := closeGradeWithoutResult(ctx, tx, q, run, grade, "reviewer_unavailable"); err != nil {
				return err
			}
			if err := q.FinishEvalAfterGrades(ctx, eval.ID); err != nil {
				return err
			}
			return trimIfEvalTerminal(ctx, tx, eval.ID, eval.OwnerUserID)
		})
}

// Recheck the frozen destination and key under the live input fence. NOWAIT
// matches claim delivery and avoids waiting on provider deletion under the run lock.
func (s *Service) recheckGradeProviderInput(ctx context.Context, q *store.Queries, worker store.Worker, run store.Run) error {
	params := store.GetClaimedEvalGradeParams{
		RunID: run.ID, OwnerID: run.UserID, WorkerID: run.WorkerID,
		RegistrationNonce: worker.SnapshotRegisterNonce, WorkerTokenHash: worker.TokenHash,
	}
	grade, err := q.GetClaimedEvalGrade(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStaleClaim
	}
	if err != nil {
		return err
	}
	var pin frozenReviewerBinding
	if err := json.Unmarshal(grade.GradeConfig, &pin); err != nil {
		return err
	}
	// The run's frozen mode must be the pin's, and only the two admitted modes are rechecked, each by its own
	// arm: neither falls back to the other's tables.
	mode := pin.keyMode()
	if pin.ProviderKeySecretID == nil || pin.ProviderKeyRev == nil ||
		run.ModelProviderKeySecretID != pgconv.UUID(*pin.ProviderKeySecretID) ||
		!run.ModelProviderKeyRev.Valid || run.ModelProviderKeyRev.Int64 != *pin.ProviderKeyRev ||
		(mode != evalKeyModeUser && mode != evalKeyModeOperator) || run.ModelProviderKeyMode.String != mode {
		return ErrCredentialUnavailable
	}
	if mode == evalKeyModeOperator {
		return s.recheckOperatorGradeProviderInput(ctx, q, params, grade, run, *pin.ProviderKeySecretID, *pin.ProviderKeyRev)
	}
	key, err := q.LockProviderBindingKeyForShareNowait(ctx, store.LockProviderBindingKeyForShareNowaitParams{
		ID: *pin.ProviderKeySecretID, UserID: run.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCredentialUnavailable
	}
	if err != nil {
		return err
	}
	if key.ProviderID != run.ModelProviderID || key.DisabledAt.Valid || key.EnablementRev != *pin.ProviderKeyRev {
		return ErrCredentialUnavailable
	}
	revision, err := q.LockProviderBindingRevisionForKeyShareNowait(ctx, store.LockProviderBindingRevisionForKeyShareNowaitParams{
		ProviderID: uuid.UUID(run.ModelProviderID.Bytes), Revision: run.ModelProviderRevision.Int32, OwnerUserID: run.UserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCredentialUnavailable
	}
	if err != nil {
		return err
	}
	destination, err := providers.NormalizeBaseURL(grade.Endpoint, true)
	if err != nil || revision.Engine != run.Harness || destination != revision.BaseUrl ||
		s.validateProviderProfile(run.Harness, run.Model.String, revision.Protocol, revision.AuthStyle, revision.BaseUrl, revision.ModelMap) != nil {
		return ErrCredentialUnavailable
	}
	return rereadClaimedGrade(ctx, q, params)
}

// rereadClaimedGrade repeats the exact-claim read after the provider checks, so a registration or claim
// that changed meanwhile is a stale claim, never a delivered input.
func rereadClaimedGrade(ctx context.Context, q *store.Queries, params store.GetClaimedEvalGradeParams) error {
	_, err := q.GetClaimedEvalGrade(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStaleClaim
	}
	return err
}

// recheckOperatorGradeProviderInput is the organization-funded arm of recheckGradeProviderInput. It takes
// the steps of the claim finisher's final decision in that decision's order: the definition row FOR SHARE
// NOWAIT, the frozen revision FOR KEY SHARE NOWAIT, plain reads of the custody row and the owner's grant,
// then the destination. It reads no personal secret and no per-user provider key, and it does not check the
// definition's retirement. Only a missing row or a mismatch refuses; any other error, a held lock (55P03)
// included, is returned unchanged for the caller's bounded whole-transaction retry.
func (s *Service) recheckOperatorGradeProviderInput(ctx context.Context, q *store.Queries, params store.GetClaimedEvalGradeParams,
	grade store.GetClaimedEvalGradeRow, run store.Run, frozenCustodyID uuid.UUID, frozenKeyRev int64) error {
	if (run.Harness != providers.EngineClaude && run.Harness != providers.EngineCodex) || !run.ModelProviderID.Valid || !run.ModelProviderRevision.Valid {
		return ErrCredentialUnavailable
	}
	providerID := uuid.UUID(run.ModelProviderID.Bytes)
	if _, err := q.LockOperatorBindingDefinitionForShareNowait(ctx, providerID); errors.Is(err, pgx.ErrNoRows) {
		return ErrCredentialUnavailable
	} else if err != nil {
		return err
	}
	revision, err := q.LockOperatorBindingRevisionForKeyShareNowait(ctx, store.LockOperatorBindingRevisionForKeyShareNowaitParams{
		ProviderID: providerID, Revision: run.ModelProviderRevision.Int32,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCredentialUnavailable
	}
	if err != nil {
		return err
	}
	custody, err := q.GetOperatorProviderKeyIdentity(ctx, providerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCredentialUnavailable
	}
	if err != nil {
		return err
	}
	if custody.ID != frozenCustodyID || custody.KeyRev != frozenKeyRev || custody.DisabledAt.Valid ||
		operatorGradeRevisionStale(run, revision) {
		return ErrCredentialUnavailable
	}
	granted, err := q.GetOperatorBindingGrant(ctx, store.GetOperatorBindingGrantParams{ProviderID: providerID, UserID: run.UserID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCredentialUnavailable
	}
	if err != nil {
		return err
	}
	if !granted {
		return ErrCredentialUnavailable
	}
	destination, err := providers.NormalizeBaseURL(grade.Endpoint, true)
	if err != nil || destination != revision.BaseUrl ||
		s.validateProviderProfile(run.Harness, run.Model.String, revision.Protocol, revision.AuthStyle, revision.BaseUrl, revision.ModelMap) != nil {
		return ErrCredentialUnavailable
	}
	return rereadClaimedGrade(ctx, q, params)
}

// operatorGradeRevisionStale is the revision half of the organization-funded identity judgement: the locked
// row is the run's frozen provider and revision, for the run's Claude engine, and its profile is valid.
func operatorGradeRevisionStale(run store.Run, revision store.LockOperatorBindingRevisionForKeyShareNowaitRow) bool {
	var models providers.ModelMap
	return revision.Engine != run.Harness || revision.Revision != run.ModelProviderRevision.Int32 ||
		revision.ProviderID != uuid.UUID(run.ModelProviderID.Bytes) || json.Unmarshal(revision.ModelMap, &models) != nil ||
		providers.ValidateProfile(run.Harness, revision.Protocol, revision.AuthStyle, models) != nil
}

func (s *Service) IngestGradeResult(ctx context.Context, worker store.Worker, runID uuid.UUID, generation int64, raw []byte) error {
	return s.withGradeClaim(ctx, worker, runID, generation, func(tx pgx.Tx, q *store.Queries, eval store.Eval, run store.Run, grade gradeClaim) error {
		result, resolvedModel := decodeGradeForMode(grade.mode, raw)
		count, err := q.SetRunCompleted(ctx, store.SetRunCompletedParams{
			ID: run.ID, WorkerID: run.WorkerID, ReportOnly: true,
			CompletionGeneration: pgtype.Int8{Int64: generation, Valid: true},
		})
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrStaleClaim
		}
		if err := settleGradeResult(ctx, tx, run, worker.SnapshotRegisterNonce, result, resolvedModel, true); err != nil {
			return err
		}
		if err := q.FinishEvalAfterGrades(ctx, eval.ID); err != nil {
			return err
		}
		return trimIfEvalTerminal(ctx, tx, eval.ID, eval.OwnerUserID)
	})
}

var resolvedGradeModel = regexp.MustCompile(`^[a-zA-Z0-9._:/@-]{1,256}$`)

func decodeGradeForMode(mode string, raw []byte) (any, string) {
	if mode == "pairwise" {
		result, err := evalgrade.DecodePairwiseResult(raw)
		if err != nil {
			return evalgrade.UnknownPreference("malformed_result"), ""
		}
		return result, ""
	}
	result, model, err := decodeGradeSubmission(raw)
	if err != nil {
		return evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: "malformed_result"}, ""
	}
	return result, model
}

func decodeGradeSubmission(raw []byte) (evalgrade.Result, string, error) {
	payload, model := unwrapGradeSubmission(raw)
	result, err := evalgrade.DecodeSingleResult(payload)
	if err != nil {
		return result, "", err
	}
	return result, observedGradeModel(model, result.Reason), nil
}

// Older workers send the bare result. Workers may attach observed model
// identity outside the model-authored JSON.
func unwrapGradeSubmission(raw []byte) ([]byte, string) {
	var submission struct {
		Result        json.RawMessage `json:"result"`
		ResolvedModel string          `json:"resolved_model,omitempty"`
	}
	if len(raw) <= evalgrade.MaxResultBytes && utf8.Valid(raw) {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if d.Decode(&submission) == nil && len(submission.Result) > 0 && d.Decode(new(any)) == io.EOF {
			return submission.Result, submission.ResolvedModel
		}
	}
	return raw, ""
}

func observedGradeModel(model, reason string) string {
	if reason != "" || !resolvedGradeModel.MatchString(model) {
		return ""
	}
	switch model {
	case "opus", "sonnet", "haiku", "fable", "inherit", "default":
		return ""
	}
	return model
}

type gradeLifecycle struct {
	mode     string
	nonce    pgtype.Text
	finished pgtype.Timestamptz
}

func lockGradeLifecycle(ctx context.Context, tx pgx.Tx, evalID, runID uuid.UUID) (gradeLifecycle, error) {
	var grade gradeLifecycle
	err := tx.QueryRow(ctx, `SELECT mode, claiming_registration_nonce, finished_at FROM eval_gradings
		WHERE eval_id=$1 AND run_id=$2 FOR UPDATE`, evalID, runID).Scan(&grade.mode, &grade.nonce, &grade.finished)
	return grade, mapNotFound(err)
}

// The caller holds the run and grade locks. Preserve terminal status and any
// existing release identity when recovering a grade whose result never arrived.
func closeGradeWithoutResult(ctx context.Context, tx pgx.Tx, q *store.Queries, run store.Run, grade gradeLifecycle, reason string) error {
	if grade.finished.Valid {
		return nil
	}
	transitioned := run.Status != "completed" && run.Status != "failed" && run.Status != "cancelled"
	if transitioned {
		count, err := q.CancelRunServerSide(ctx, store.CancelRunServerSideParams{ID: run.ID, UserID: run.UserID})
		if err != nil {
			return err
		}
		if count != 1 {
			return ErrStaleClaim
		}
	}
	var result any = evalgrade.Result{RubricVersion: evalgrade.RubricVersion, Verdict: "unknown", Reason: reason}
	if grade.mode == "pairwise" {
		result = evalgrade.UnknownPreference(reason)
	}
	return settleGradeResult(ctx, tx, run, grade.nonce, result, "", transitioned)
}

// Snapshot cost under the usage lock. A queued run has no claim to release.
// For an unreleased claim, revoke the capability against the original registration.
func settleGradeResult(ctx context.Context, tx pgx.Tx, run store.Run, nonce pgtype.Text, result any, resolvedModel string, stampRun bool) error {
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	const settle = `WITH stamp AS (
		SELECT clock_timestamp() AS at
	), closed AS (
		UPDATE runs r SET
			claim_released_at=CASE WHEN $2::boolean AND r.claim_released_at IS NULL THEN stamp.at ELSE r.claim_released_at END,
			released_worker_id=CASE WHEN $2 AND r.claim_released_at IS NULL THEN r.worker_id ELSE r.released_worker_id END,
			released_worker_nonce=CASE WHEN $2 AND r.claim_released_at IS NULL THEN $3 ELSE r.released_worker_nonce END,
			codex_cap_hash=NULL,
			codex_claim_epoch=r.codex_claim_epoch+CASE WHEN $2 AND r.claim_released_at IS NULL THEN 1 ELSE 0 END,
			finished_at=CASE WHEN $4::boolean THEN stamp.at ELSE r.finished_at END,
			status_since=CASE WHEN $4 THEN stamp.at ELSE r.status_since END,
			updated_at=CASE WHEN $4 THEN stamp.at ELSE r.updated_at END
		FROM stamp WHERE r.id=$1 AND r.kind='eval_grade'
		RETURNING r.id, stamp.at
	)
	UPDATE eval_gradings g SET result=$5, resolved_model=$6, finished_at=closed.at,
		cost_usd=(SELECT cost_usd FROM run_usage_totals WHERE run_id=$1 AND cost_status='metered'),
		usage_snapshot=COALESCE((SELECT jsonb_build_object(
		    'input_tokens', input_tokens, 'output_tokens', output_tokens,
		    'cache_read_tokens', cache_read_tokens, 'cache_creation_tokens', cache_creation_tokens,
		    'cost_status', cost_status)
		FROM run_usage_totals WHERE run_id=$1), '{"cost_status":"unreported"}'::jsonb)
	FROM closed WHERE g.run_id=closed.id AND g.finished_at IS NULL`
	tag, err := tx.Exec(ctx, settle, run.ID, run.ClaimGeneration > 0, nonce, stampRun, encoded, pgconv.TextOrNull(resolvedModel))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStaleClaim
	}
	return nil
}
