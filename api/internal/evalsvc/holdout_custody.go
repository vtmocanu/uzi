package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	holdoutVerificationMaxElapsedMS = 180_000
	// secretbox uses a 12-byte AES-GCM nonce and a 16-byte authentication tag.
	holdoutMaxCiphertextBytes = evalholdout.MaxBundleBytes + 28
)

// HoldoutCustodyIdentity is scoped to the independent holdout attempt.
// The dedicated route supplies JoinTokenHash from the authenticated bearer.
// ClaimGeneration is zero for a fresh claim and the returned generation
// thereafter. ImageDigest must match the current attachment and attestation.
type HoldoutCustodyIdentity struct {
	AttemptID       uuid.UUID
	RunID           uuid.UUID
	WorkerID        uuid.UUID
	PodUID          string
	JoinTokenHash   [sha256.Size]byte
	ImageDigest     string
	ClaimGeneration int64
	Trial           bool
}

// HoldoutClaim contains the immutable coordinates for staging and subsequent
// custody operations.
type HoldoutClaim struct {
	HoldoutPlacement
	*TrialHoldoutArtifact
	ClaimGeneration int64  `json:"claim_generation"`
	BaseSHA         string `json:"base_sha"`
	BundleDigest    string `json:"bundle_digest"`
}

// HoldoutVerificationResult is the closed verification summary accepted from
// the dedicated result route.
type HoldoutVerificationResult struct {
	Verdict   string                       `json:"verdict"`
	Reason    string                       `json:"reason,omitempty"`
	ElapsedMS int32                        `json:"elapsed_ms"`
	Evidence  *HoldoutVerificationEvidence `json:"evidence,omitempty"`
}

type HoldoutVerificationEvidence struct {
	BuildSucceeded bool   `json:"build_succeeded"`
	ExitCode       *int32 `json:"exit_code"`
	DeclaredCase   string `json:"declared_case"`
	BuildFailure   string `json:"build_failure,omitempty"`
}

func (s *Service) ClaimHoldout(ctx context.Context, id HoldoutCustodyIdentity) (HoldoutClaim, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return HoldoutClaim{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	claim, err := s.lockHoldoutCustody(ctx, tx, id, true)
	if err != nil {
		return HoldoutClaim{}, err
	}
	if err := checkHoldoutFreshIntake(ctx, tx); err != nil {
		return HoldoutClaim{}, err
	}
	err = tx.QueryRow(ctx, `UPDATE eval_holdout_attempts a
		SET state='active', claim_generation=1
		WHERE id=$1 AND state='pending' AND claim_generation IS NULL`+holdoutClaimTimeFence+
		` RETURNING claim_generation`, id.AttemptID).Scan(&claim.ClaimGeneration)
	if err != nil {
		return HoldoutClaim{}, holdoutCustodyMutationError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return HoldoutClaim{}, err
	}
	return claim, nil
}

// ReleaseHoldoutBundle records the one-shot spend and validates the bundle
// under the same authority lock. A lost response or validation failure leaves
// the spend committed. Only validated bytes make a launch eligible.
func (s *Service) ReleaseHoldoutBundle(ctx context.Context, id HoldoutCustodyIdentity, box *secretbox.Box) ([]byte, error) {
	if box == nil {
		return nil, ErrHoldoutUnavailable
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	claim, err := s.lockHoldoutCustody(ctx, tx, id, false)
	if err != nil {
		return nil, err
	}
	var ciphertext []byte
	err = tx.QueryRow(ctx, `UPDATE eval_holdout_attempts a SET bundle_released_at=clock_timestamp()
		FROM eval_holdouts h
		WHERE id=$1 AND bundle_released_at IS NULL AND (trial_id IS NULL OR artifact_verified_at IS NOT NULL)
		  AND h.eval_id=$2 AND h.version=$3 AND octet_length(h.ciphertext) <= $4`+
		holdoutPrelaunchTimeFence+` RETURNING h.ciphertext`,
		id.AttemptID, claim.EvalID, claim.Version, holdoutMaxCiphertextBytes).Scan(&ciphertext)
	if err != nil {
		return nil, holdoutCustodyMutationError(err)
	}
	aad := []byte(fmt.Sprintf("eval_holdout|%s|%s|%d|%s", claim.OwnerID, claim.EvalID, claim.Version, claim.BundleDigest))
	plain, openErr := box.OpenWithAAD(ciphertext, aad)
	manifest, parseErr := evalholdout.Parse(bytes.NewReader(plain))
	valid := openErr == nil && parseErr == nil && manifest.ImageDigest == claim.ImageDigest &&
		fmt.Sprintf("%x", sha256.Sum256(plain)) == claim.BundleDigest
	if valid {
		tag, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts a SET bundle_validated_at=clock_timestamp()
			WHERE id=$1 AND bundle_validated_at IS NULL`+holdoutPrelaunchTimeFence, id.AttemptID)
		if err != nil {
			return nil, err
		}
		valid = tag.RowsAffected() == 1
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if !valid {
		return nil, ErrHoldoutUnavailable
	}
	return plain, nil
}

// ReserveHoldoutLaunch permits one sandbox launch after bundle release. A
// process that does not receive a successful response cannot retry the launch.
func (s *Service) ReserveHoldoutLaunch(ctx context.Context, id HoldoutCustodyIdentity) error {
	if id.Trial {
		return ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := s.lockHoldoutCustody(ctx, tx, id, false); err != nil {
		return err
	}
	var reserved bool
	err = tx.QueryRow(ctx, `UPDATE eval_holdout_attempts a SET launch_reserved_at=clock_timestamp(),
		    deadline_at=clock_timestamp()+interval '185 seconds'
		WHERE id=$1 AND bundle_validated_at IS NOT NULL AND launch_reserved_at IS NULL`+
		holdoutPrelaunchTimeFence+` RETURNING true`, id.AttemptID).Scan(&reserved)
	if err != nil {
		return holdoutCustodyMutationError(err)
	}
	return tx.Commit(ctx)
}

// FinishHoldoutVerification commits the bounded result and makes the attempt
// discoverable as teardown work in the same transaction.
func (s *Service) FinishHoldoutVerification(ctx context.Context, id HoldoutCustodyIdentity, result HoldoutVerificationResult) error {
	if id.Trial || !result.valid() {
		return ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := s.lockHoldoutCustody(ctx, tx, id, false); err != nil {
		return err
	}
	earlySetupFailure := result.Evidence == nil && result.Verdict == "ungradable"
	var finished uuid.UUID
	err = tx.QueryRow(ctx, `WITH finished AS (
		UPDATE eval_holdout_attempts a SET state='finished'
		WHERE id=$1 AND ((launch_reserved_at IS NOT NULL AND bundle_validated_at IS NOT NULL) OR $5::boolean)`+holdoutResultTimeFence+`
		RETURNING id
	)
	INSERT INTO eval_holdout_results (attempt_id,verdict,reason,elapsed_ms)
	SELECT id,$2,NULLIF($3,''),$4 FROM finished RETURNING attempt_id`,
		id.AttemptID, result.Verdict, result.Reason, result.ElapsedMS, earlySetupFailure).Scan(&finished)
	if err != nil {
		return holdoutCustodyMutationError(err)
	}
	return tx.Commit(ctx)
}

func (r HoldoutVerificationResult) valid() bool {
	if r.ElapsedMS < 0 || r.ElapsedMS > holdoutVerificationMaxElapsedMS {
		return false
	}
	if r.Evidence == nil {
		if r.Verdict != "ungradable" {
			return false
		}
		switch r.Reason {
		case "base_setup_failed", "setup_failed", "timeout", "oom", "overlay_conflict", "dependency_unavailable":
			return true
		default:
			return false
		}
	}

	e := r.Evidence
	if e.BuildFailure != "" || !e.BuildSucceeded || e.ExitCode == nil || *e.ExitCode < 0 || *e.ExitCode > 255 {
		return false
	}
	switch e.DeclaredCase {
	case "passed":
		if *e.ExitCode == 0 {
			return r.Verdict == "green" && r.Reason == ""
		}
	case "failed":
		if *e.ExitCode != 0 {
			return r.Verdict == "red" && r.Reason == ""
		}
	case "invalid":
		return r.Verdict == "ungradable" && r.Reason == "base_setup_failed"
	default:
		return false
	}
	return r.Verdict == "ungradable" && r.Reason == "inconsistent_result"
}

// The launch stores a new one-shot result window so a valid 180-second
// execution can finish and report even after preparation evidence ages out.
const holdoutResultTimeFence = `
		AND a.deadline_at > clock_timestamp()`

const holdoutClaimTimeFence = holdoutResultTimeFence + `
		AND a.profile_verified_at BETWEEN a.created_at AND clock_timestamp()
		AND a.profile_verified_at > clock_timestamp()-interval '180 seconds'`

const holdoutPrelaunchTimeFence = holdoutResultTimeFence + `
		AND a.profile_verified_at BETWEEN a.created_at AND clock_timestamp()
		AND a.profile_verified_at > clock_timestamp()-interval '30 seconds'`

func holdoutCustodyMutationError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStateConflict
	}
	return err
}

func (s *Service) lockHoldoutCustody(ctx context.Context, tx pgx.Tx, id HoldoutCustodyIdentity, fresh bool) (HoldoutClaim, error) {
	if id.AttemptID == uuid.Nil || id.RunID == uuid.Nil || id.WorkerID == uuid.Nil ||
		id.PodUID == "" || len(id.PodUID) > 128 || id.JoinTokenHash == ([sha256.Size]byte{}) ||
		!holdoutImagePattern.MatchString(id.ImageDigest) {
		return HoldoutClaim{}, ErrInvalidRequest
	}
	state := "active"
	var generation *int64
	if fresh {
		if id.ClaimGeneration != 0 {
			return HoldoutClaim{}, ErrInvalidRequest
		}
		state = "pending"
	} else {
		if id.ClaimGeneration <= 0 {
			return HoldoutClaim{}, ErrInvalidRequest
		}
		generation = &id.ClaimGeneration
	}

	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return HoldoutClaim{}, err
	}
	claim := HoldoutClaim{HoldoutPlacement: HoldoutPlacement{
		AttemptID: id.AttemptID, RunID: id.RunID, WorkerID: id.WorkerID, ImageDigest: id.ImageDigest, Trial: id.Trial,
	}}
	// Discover the owner and parent keys. holdoutDraft locks both and
	// rechecks the live parent before the attempt can be locked.
	err := tx.QueryRow(ctx, `SELECT a.eval_id,e.owner_user_id
		FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id
		WHERE a.id=$1 AND a.run_id=$2 AND a.worker_id=$3 AND a.pod_uid=$4`,
		id.AttemptID, id.RunID, id.WorkerID, id.PodUID).Scan(&claim.EvalID, &claim.OwnerID)
	if err != nil {
		return HoldoutClaim{}, holdoutCustodyMutationError(err)
	}
	eval, err := s.lockHoldoutParent(ctx, tx, claim.OwnerID, claim.EvalID, id.Trial)
	if err != nil {
		return HoldoutClaim{}, err
	}
	claim.RepoID, claim.BaseSHA = eval.RepoID, eval.BaseSha

	var tokenHash []byte
	var instanceGeneration, imageGeneration int64
	err = tx.QueryRow(ctx, `SELECT version,deadline_at,join_token_hash,instance_generation,image_generation
		FROM eval_holdout_attempts
		WHERE id=$1 AND eval_id=$2 AND run_id=$3 AND worker_id=$4 AND pod_uid=$5
		  AND state=$6 AND claim_generation IS NOT DISTINCT FROM $7::bigint
		  AND prepared_image_digest=$8 AND NOT delete_requested AND teardown_confirmed_at IS NULL
		  AND (trial_id IS NOT NULL)=$9
		FOR UPDATE`, id.AttemptID, claim.EvalID, id.RunID, id.WorkerID, id.PodUID,
		state, generation, id.ImageDigest, id.Trial).
		Scan(&claim.Version, &claim.DeadlineAt, &tokenHash, &instanceGeneration, &imageGeneration)
	if err != nil {
		return HoldoutClaim{}, holdoutCustodyMutationError(err)
	}
	if subtle.ConstantTimeCompare(tokenHash, id.JoinTokenHash[:]) != 1 {
		return HoldoutClaim{}, ErrStateConflict
	}

	if err := lockHoldoutPlacementPolicy(ctx, tx, claim.HoldoutPlacement, claim.BaseSHA,
		instanceGeneration, imageGeneration, &claim.BundleDigest); err != nil {
		return HoldoutClaim{}, err
	}
	if id.Trial {
		if eval.HoldoutVersion.Int32 != claim.Version {
			return HoldoutClaim{}, ErrStateConflict
		}
		artifact := new(TrialHoldoutArtifact)
		artifact.AttemptID = id.AttemptID
		err := tx.QueryRow(ctx, `SELECT trial_id,artifact_receipt_id,artifact_digest,tree_sha,patch_sha,local_image_id
			FROM eval_holdout_attempts WHERE id=$1`, id.AttemptID).Scan(
			&artifact.TrialID, &artifact.ArtifactReceiptID, &artifact.ArtifactDigest, &artifact.TreeSHA,
			&artifact.PatchSHA, &artifact.LocalImageID)
		if err != nil {
			return HoldoutClaim{}, holdoutCustodyMutationError(err)
		}
		claim.TrialHoldoutArtifact = artifact
	}
	return claim, nil
}

// The caller holds settings, owner, eval and attempt locks. The run and its
// source ownership must survive until the custody transaction commits.
func lockHoldoutPlacementPolicy(ctx context.Context, tx pgx.Tx, placement HoldoutPlacement, baseSHA string,
	instanceGeneration, imageGeneration int64, bundleDigest *string,
) error {
	var latestVersion int32
	var currentInstance, currentImage int64
	var attached bool
	err := tx.QueryRow(ctx, `SELECT version,bundle_digest,
		       (base_sha=$2 AND image_digest=$3 AND ciphertext IS NOT NULL AND octet_length(ciphertext)>0),
		       COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0),
		       COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=$3),0)
		FROM eval_holdouts WHERE eval_id=$1 ORDER BY version DESC LIMIT 1 FOR SHARE`,
		placement.EvalID, baseSHA, placement.ImageDigest).
		Scan(&latestVersion, bundleDigest, &attached, &currentInstance, &currentImage)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrAdmissionChanged
	}
	if err != nil {
		return err
	}
	if !attached || latestVersion != placement.Version || instanceGeneration != currentInstance || imageGeneration != currentImage {
		return ErrAdmissionChanged
	}
	if err := checkHoldoutImage(ctx, tx, placement.ImageDigest); err != nil {
		return err
	}

	var ownedRepo uuid.UUID
	err = tx.QueryRow(ctx, `SELECT r.id FROM repos r JOIN forge_connections c ON c.id=r.connection_id
		WHERE r.id=$1 AND c.user_id=$2 FOR SHARE OF r,c NOWAIT`, placement.RepoID, placement.OwnerID).Scan(&ownedRepo)
	if err != nil {
		return holdoutPlacementLockError(holdoutCustodyMutationError(err))
	}

	// The ordinary run is a placement coordinate. Its ownership must still
	// match and its ordinary claim must remain unused.
	var run uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM runs
		WHERE id=$1 AND user_id=$2 AND repo_id=$3 AND kind=$4 AND issue_iid IS NULL
		  AND status='queued' AND worker_id IS NULL AND claim_generation=0
		FOR SHARE NOWAIT`, placement.RunID, placement.OwnerID, placement.RepoID, runkind.EvalHoldout).Scan(&run)
	if err != nil {
		return holdoutPlacementLockError(holdoutCustodyMutationError(err))
	}
	return nil
}
