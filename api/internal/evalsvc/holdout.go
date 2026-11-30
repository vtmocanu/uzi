package evalsvc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

var (
	ErrHoldoutDisabled    = errors.New("holdouts_disabled")
	ErrHoldoutImageDenied = errors.New("holdout_image_not_allowed")
	ErrHoldoutUnavailable = errors.New("holdout_verifier_unavailable")
	ErrHoldoutConfirm     = errors.New("holdout_admission_unavailable")
	ErrHoldoutTeardown    = errors.New("holdout_teardown_pending")
	holdoutImagePattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type HoldoutMetadata struct {
	Version      int32  `json:"version"`
	Revision     int32  `json:"revision"`
	BundleDigest string `json:"bundle_digest"`
	ImageDigest  string `json:"image_digest"`
	BaseSHA      string `json:"base_sha"`
	Verification string `json:"verification"`
	Reason       string `json:"reason,omitempty"`
	ElapsedMS    *int32 `json:"elapsed_ms,omitempty"`
}

func (s *Service) GetHoldout(ctx context.Context, owner, id uuid.UUID) (HoldoutMetadata, error) {
	var out HoldoutMetadata
	err := s.db.QueryRow(ctx, `SELECT h.version, e.revision, h.bundle_digest, h.image_digest, h.base_sha,
		COALESCE(latest.verification, 'unverified'), COALESCE(latest.reason, ''), latest.elapsed_ms
		FROM evals e JOIN eval_holdouts h ON h.eval_id=e.id
		LEFT JOIN LATERAL (
			SELECT CASE WHEN a.state='pending' AND a.deadline_at <= statement_timestamp()
			            THEN 'expired' ELSE COALESCE(r.verdict,a.state) END AS verification,
			       r.reason, r.elapsed_ms
			FROM eval_holdout_attempts a LEFT JOIN eval_holdout_results r
			  ON r.attempt_id=a.id AND a.state='finished'
			WHERE a.eval_id=h.eval_id AND a.version=h.version
			ORDER BY a.created_at DESC,a.id DESC LIMIT 1
		) latest ON true
		WHERE e.id=$1 AND e.owner_user_id=$2 ORDER BY h.version DESC LIMIT 1`, id, owner).
		Scan(&out.Version, &out.Revision, &out.BundleDigest, &out.ImageDigest, &out.BaseSHA, &out.Verification, &out.Reason, &out.ElapsedMS)
	return out, mapNotFound(err)
}

func (s *Service) holdoutDraft(ctx context.Context, tx pgx.Tx, owner, id uuid.UUID) (store.Eval, error) {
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
	if row.Status != "draft" {
		return store.Eval{}, ErrStateConflict
	}
	var deleting bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM eval_holdout_attempts
		WHERE eval_id=$1 AND delete_requested)`, id).Scan(&deleting); err != nil {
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
	manifest, err := evalholdout.Parse(body)
	if err != nil {
		return HoldoutMetadata{}, err
	}
	if box == nil {
		return HoldoutMetadata{}, ErrHoldoutUnavailable
	}
	plain, err := json.Marshal(manifest)
	if err != nil {
		return HoldoutMetadata{}, err
	}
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

// RequestHoldoutVerification records one short-lived intent. The controller
// integration must be installed before any run or worker identity is issued.
func (s *Service) RequestHoldoutVerification(ctx context.Context, owner, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.holdoutDraft(ctx, tx, owner, id); err != nil {
		return err
	}
	var version int32
	var image string
	err = tx.QueryRow(ctx, `SELECT version,image_digest FROM (SELECT version,image_digest,ciphertext FROM eval_holdouts
		WHERE eval_id=$1 ORDER BY version DESC LIMIT 1) latest WHERE ciphertext IS NOT NULL`, id).Scan(&version, &image)
	if err != nil {
		return mapNotFound(err)
	}
	if err := checkHoldoutImage(ctx, tx, image); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET state='revoked'
		WHERE eval_id=$1 AND state='pending' AND deadline_at <= statement_timestamp()`, id); err != nil {
		return err
	}
	pending, err := holdoutTeardownPending(ctx, tx, id)
	if err != nil {
		return err
	}
	if pending {
		return ErrHoldoutTeardown
	}
	if _, err := tx.Exec(ctx, `INSERT INTO eval_holdout_attempts (eval_id,version,state,deadline_at,instance_generation,image_generation)
		VALUES ($1,$2,'pending',statement_timestamp()+interval '180 seconds',
		        COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0),
		        COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=$3),0))
		ON CONFLICT DO NOTHING`, id, version, image); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return ErrHoldoutUnavailable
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
