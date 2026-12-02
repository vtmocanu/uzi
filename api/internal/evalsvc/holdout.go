package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const HoldoutsEnabledKey = "eval_holdouts_enabled"

const holdoutVerificationAttemptLimit = 3

var (
	ErrHoldoutDisabled          = errors.New("holdouts_disabled")
	ErrHoldoutImageDenied       = errors.New("holdout_image_not_allowed")
	ErrHoldoutUnavailable       = errors.New("holdout_verifier_unavailable")
	ErrHoldoutConfirm           = errors.New("holdout_verification_required")
	ErrHoldoutTeardown          = errors.New("holdout_teardown_pending")
	ErrHoldoutReupload          = errors.New("holdout_reupload_required")
	ErrHoldoutAttemptsExhausted = errors.New("holdout_verification_attempts_exhausted")
	holdoutImagePattern         = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type HoldoutMetadata struct {
	AttemptID    *uuid.UUID `json:"attempt_id,omitempty"`
	Version      int32      `json:"version"`
	Revision     int32      `json:"revision"`
	BundleDigest string     `json:"bundle_digest"`
	ImageDigest  string     `json:"image_digest"`
	BaseSHA      string     `json:"base_sha"`
	Verification string     `json:"verification"`
	Reason       string     `json:"reason,omitempty"`
	ElapsedMS    *int32     `json:"elapsed_ms,omitempty"`
}

func (s *Service) GetHoldout(ctx context.Context, owner, id uuid.UUID) (HoldoutMetadata, error) {
	return s.GetHoldoutAttempt(ctx, owner, id, uuid.Nil)
}

func (s *Service) GetHoldoutAttempt(ctx context.Context, owner, id, attempt uuid.UUID) (HoldoutMetadata, error) {
	// A reservation or result transaction can commit after the previously
	// visible deadline. Only committed transitions are terminal for polling.
	// A committed result remains visible even if custody is later revoked.
	var out HoldoutMetadata
	err := s.db.QueryRow(ctx, `SELECT latest.id, h.version, e.revision, h.bundle_digest, h.image_digest, h.base_sha,
		COALESCE(latest.verification, 'unverified'), COALESCE(latest.reason, ''), latest.elapsed_ms
		FROM evals e JOIN eval_holdouts h ON h.eval_id=e.id
		LEFT JOIN LATERAL (
			SELECT a.id, COALESCE(r.verdict,a.state) AS verification,
			       r.reason, r.elapsed_ms
			FROM eval_holdout_attempts a LEFT JOIN eval_holdout_results r
			  ON r.attempt_id=a.id
			WHERE a.eval_id=h.eval_id AND a.version=h.version
			  AND a.trial_id IS NULL
			  AND (($3='00000000-0000-0000-0000-000000000000'::uuid AND a.verification_ordinal=h.verification_attempts) OR a.id=$3)
			LIMIT 1
		) latest ON true
		WHERE e.id=$1 AND e.owner_user_id=$2
		  AND h.version=(SELECT max(version) FROM eval_holdouts WHERE eval_id=e.id)
		  AND ($3='00000000-0000-0000-0000-000000000000'::uuid OR latest.id IS NOT NULL)
		ORDER BY h.version DESC LIMIT 1`, id, owner, attempt).
		Scan(&out.AttemptID, &out.Version, &out.Revision, &out.BundleDigest, &out.ImageDigest, &out.BaseSHA, &out.Verification, &out.Reason, &out.ElapsedMS)
	return out, mapNotFound(err)
}

func (s *Service) holdoutDraft(ctx context.Context, tx pgx.Tx, owner, id uuid.UUID) (store.Eval, error) {
	return s.lockHoldoutParent(ctx, tx, owner, id, false)
}

// lockHoldoutParent takes the common settings, owner and eval lock prefix.
func (s *Service) lockHoldoutParent(ctx context.Context, tx pgx.Tx, owner, id uuid.UUID, trial bool) (store.Eval, error) {
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return store.Eval{}, err
	}
	q := s.q.WithTx(tx)
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return store.Eval{}, err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return store.Eval{}, mapNotFound(err)
	}
	if trial {
		if !row.HoldoutVersion.Valid || (row.Status != "running" && row.Status != "grading") {
			return store.Eval{}, ErrStateConflict
		}
	} else if row.Status != "draft" {
		return store.Eval{}, ErrStateConflict
	}
	deleting, err := holdoutDeleteRequested(ctx, tx, id)
	if err != nil {
		return store.Eval{}, err
	}
	if deleting {
		return store.Eval{}, ErrHoldoutTeardown
	}
	enabled, err := HoldoutsEnabled(ctx, tx)
	if err != nil {
		return store.Eval{}, err
	}
	if !enabled {
		return store.Eval{}, ErrHoldoutDisabled
	}
	return row, nil
}

func (s *Service) PutHoldout(ctx context.Context, owner, id uuid.UUID, body io.Reader, box *secretbox.Box) (HoldoutMetadata, error) {
	var input bytes.Buffer
	manifest, err := evalholdout.Parse(io.TeeReader(body, &input))
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if box == nil {
		return HoldoutMetadata{}, ErrHoldoutUnavailable
	}
	// Seal the bounded validated wire bytes. Re-encoding can expand escaped
	// text past the transport cap and make an accepted bundle unreleasable.
	plain := input.Bytes()
	digest := fmt.Sprintf("%x", sha256.Sum256(plain))
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := s.holdoutDraft(ctx, tx, owner, id)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if err := checkHoldoutImage(ctx, tx, manifest.ImageDigest); err != nil {
		return HoldoutMetadata{}, err
	}
	pending, err := holdoutTeardownPending(ctx, tx, id)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if pending {
		// Finished attempts already deny custody. Keep their verification
		// evidence visible until the replacement actually changes the bundle.
		if _, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET state='revoked'
			WHERE eval_id=$1 AND state IN ('pending','active')`, id); err != nil {
			return HoldoutMetadata{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return HoldoutMetadata{}, err
		}
		return HoldoutMetadata{}, ErrHoldoutTeardown
	}
	if err := revokeHoldoutAttempts(ctx, tx, &id, nil); err != nil {
		return HoldoutMetadata{}, err
	}
	out := HoldoutMetadata{
		BundleDigest: digest, ImageDigest: manifest.ImageDigest, BaseSHA: row.BaseSha,
		Verification: "unverified",
	}
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version),0)+1 FROM eval_holdouts WHERE eval_id=$1`, id).Scan(&out.Version); err != nil {
		return HoldoutMetadata{}, err
	}
	aad := []byte(fmt.Sprintf("eval_holdout|%s|%s|%d|%s", owner, id, out.Version, digest))
	ciphertext, err := box.SealWithAAD(plain, aad)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE eval_holdouts SET ciphertext=NULL WHERE eval_id=$1 AND ciphertext IS NOT NULL`, id); err != nil {
		return HoldoutMetadata{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO eval_holdouts (eval_id,version,bundle_digest,image_digest,base_sha,ciphertext)
		VALUES ($1,$2,$3,$4,$5,$6)`, id, out.Version, digest, out.ImageDigest, out.BaseSHA, ciphertext); err != nil {
		return HoldoutMetadata{}, err
	}
	if err := tx.QueryRow(ctx, `UPDATE evals SET revision=revision+1 WHERE id=$1 AND owner_user_id=$2 RETURNING revision`,
		id, owner).Scan(&out.Revision); err != nil {
		return HoldoutMetadata{}, mapNotFound(err)
	}
	return out, tx.Commit(ctx)
}

// RequestHoldoutVerification binds the receipt polling coordinates in the
// same transaction as the queued intent. A repeated request can follow the
// current attempt while it is still pending or active.
func (s *Service) RequestHoldoutVerification(ctx context.Context, owner, id uuid.UUID) (HoldoutMetadata, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := s.holdoutDraft(ctx, tx, owner, id)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	out := HoldoutMetadata{Revision: row.Revision}
	var encryptedSize int
	err = tx.QueryRow(ctx, `SELECT version,image_digest,bundle_digest,base_sha,octet_length(ciphertext) FROM (
		SELECT version,image_digest,bundle_digest,base_sha,ciphertext FROM eval_holdouts
		WHERE eval_id=$1 ORDER BY version DESC LIMIT 1
	) latest WHERE ciphertext IS NOT NULL`, id).
		Scan(&out.Version, &out.ImageDigest, &out.BundleDigest, &out.BaseSHA, &encryptedSize)
	if err != nil {
		return HoldoutMetadata{}, mapNotFound(err)
	}
	if encryptedSize > holdoutMaxCiphertextBytes {
		return HoldoutMetadata{}, ErrHoldoutReupload
	}
	if err := checkHoldoutImage(ctx, tx, out.ImageDigest); err != nil {
		return HoldoutMetadata{}, err
	}
	err = tx.QueryRow(ctx, `SELECT id,state FROM eval_holdout_attempts
		WHERE eval_id=$1 AND version=$2 AND trial_id IS NULL AND state IN ('pending','active')
		  AND deadline_at > clock_timestamp()`, id, out.Version).Scan(&out.AttemptID, &out.Verification)
	if err == nil {
		return out, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return HoldoutMetadata{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET state='revoked'
		WHERE eval_id=$1 AND state IN ('pending','active') AND deadline_at <= clock_timestamp()`, id); err != nil {
		return HoldoutMetadata{}, err
	}
	pending, err := holdoutTeardownPending(ctx, tx, id)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if pending {
		if err := tx.Commit(ctx); err != nil {
			return HoldoutMetadata{}, err
		}
		return HoldoutMetadata{}, ErrHoldoutTeardown
	}
	// Charge only new intents. The attachment keeps the count after attempt
	// rows are pruned, and a failed insert rolls back the charge.
	var ordinal int32
	err = tx.QueryRow(ctx, `UPDATE eval_holdouts
		SET verification_attempts=verification_attempts+1
		WHERE eval_id=$1 AND version=$2 AND verification_attempts < $3
		RETURNING verification_attempts`, id, out.Version, holdoutVerificationAttemptLimit).Scan(&ordinal)
	if errors.Is(err, pgx.ErrNoRows) {
		// Preserve any expiry revocation performed above.
		if err := tx.Commit(ctx); err != nil {
			return HoldoutMetadata{}, err
		}
		return HoldoutMetadata{}, ErrHoldoutAttemptsExhausted
	}
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if err := tx.QueryRow(ctx, `INSERT INTO eval_holdout_attempts (eval_id,version,state,deadline_at,instance_generation,image_generation,verification_ordinal)
		VALUES ($1,$2,'pending',clock_timestamp()+interval '300 seconds',
		        COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0),
		        COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=$3),0),$4)
		RETURNING id`, id, out.Version, out.ImageDigest, ordinal).Scan(&out.AttemptID); err != nil {
		return HoldoutMetadata{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return HoldoutMetadata{}, err
	}
	out.Verification = "pending"
	return out, nil
}

// Read while holding the eval lock, which serializes holdout admission.
func holdoutTeardownPending(ctx context.Context, tx pgx.Tx, id uuid.UUID) (bool, error) {
	var pending bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM eval_holdout_attempts
		WHERE eval_id=$1 AND run_id IS NOT NULL AND teardown_confirmed_at IS NULL)`, id).Scan(&pending)
	return pending, err
}

func (s *Service) expireHoldoutCiphertext(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	_, err := s.db.Exec(ctx, `WITH batch AS (
		SELECT h.eval_id,h.version FROM eval_holdouts h JOIN evals e ON e.id=h.eval_id
		WHERE h.ciphertext IS NOT NULL AND e.finished_at <= statement_timestamp()-interval '7 days'
		ORDER BY e.finished_at,h.eval_id,h.version LIMIT $1 FOR UPDATE OF h SKIP LOCKED
	)
	UPDATE eval_holdouts h SET ciphertext=NULL FROM batch b
	WHERE h.eval_id=b.eval_id AND h.version=b.version`, maintenanceBatchSize)
	return err
}
