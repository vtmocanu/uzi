package evalsvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/runkind"
)

const (
	HoldoutPlacementProfile = "eval_holdout_v1"
	HoldoutTrialProfile     = "eval_holdout_v2"
)

type holdoutControllerProfileKey struct{}

// WithHoldoutControllerProfile carries the profile from the authenticated controller route.
func WithHoldoutControllerProfile(ctx context.Context, profile string) context.Context {
	return context.WithValue(ctx, holdoutControllerProfileKey{}, profile)
}

func holdoutControllerAdmitsTrial(ctx context.Context) bool {
	return ctx.Value(holdoutControllerProfileKey{}) == HoldoutTrialProfile
}

func validHoldoutControllerProfile(profile string) bool {
	return profile == HoldoutPlacementProfile || profile == HoldoutTrialProfile
}

var (
	ErrHoldoutIntakePaused  = errors.New("instance_intake_paused")
	ErrHoldoutPlacementBusy = errors.New("holdout_placement_busy")
)

// HoldoutPlacement is the durable desired placement for one pending attempt.
type HoldoutPlacement struct {
	AttemptID   uuid.UUID `json:"attempt_id"`
	OwnerID     uuid.UUID `json:"owner_id"`
	EvalID      uuid.UUID `json:"eval_id"`
	RepoID      uuid.UUID `json:"repo_id"`
	Version     int32     `json:"version"`
	Trial       bool      `json:"trial,omitempty"`
	RunID       uuid.UUID `json:"run_id"`
	WorkerID    uuid.UUID `json:"worker_id"`
	ImageDigest string    `json:"image_digest"`
	DeadlineAt  time.Time `json:"deadline_at"`
}

// ReserveHoldoutPlacement is for authenticated controllers only. The caller
// supplies the profile negotiated by the controller protocol. A successful
// return gives the caller committed coordinates for the dedicated placement.
// Intake pause gates new reservations. A still-authorized pending reservation
// can be read back during a pause so a controller can recover its coordinates.
func (s *Service) ReserveHoldoutPlacement(ctx context.Context, attemptID uuid.UUID, profile string) (HoldoutPlacement, error) {
	if !validHoldoutControllerProfile(profile) {
		return HoldoutPlacement{}, ErrHoldoutUnavailable
	}
	if attemptID == uuid.Nil {
		return HoldoutPlacement{}, ErrInvalidRequest
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return HoldoutPlacement{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	out, err := s.reserveHoldoutPlacement(WithHoldoutControllerProfile(ctx, profile), tx, attemptID)
	if err != nil {
		return HoldoutPlacement{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return HoldoutPlacement{}, err
	}
	return out, nil
}

func (s *Service) reserveHoldoutPlacement(ctx context.Context, tx pgx.Tx, attemptID uuid.UUID) (HoldoutPlacement, error) {
	out := HoldoutPlacement{AttemptID: attemptID}
	// Discover keys before taking settings, owner, eval and attempt locks.
	err := tx.QueryRow(ctx, `SELECT e.id,e.owner_user_id,a.trial_id IS NOT NULL
		FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE a.id=$1`, attemptID).
		Scan(&out.EvalID, &out.OwnerID, &out.Trial)
	if err != nil {
		return out, mapNotFound(err)
	}
	if out.Trial && !holdoutControllerAdmitsTrial(ctx) {
		return out, ErrHoldoutUnavailable
	}
	eval, err := s.lockHoldoutParent(ctx, tx, out.OwnerID, out.EvalID, out.Trial)
	if err != nil {
		return out, err
	}
	out.RepoID = eval.RepoID

	var runID, workerID *uuid.UUID
	var instanceGeneration, imageGeneration int64
	err = tx.QueryRow(ctx, `SELECT version,run_id,worker_id,deadline_at,instance_generation,image_generation
		FROM eval_holdout_attempts
		WHERE id=$1 AND eval_id=$2 AND (trial_id IS NOT NULL)=$3 AND state='pending' AND NOT delete_requested
		  AND claim_generation IS NULL AND pod_uid IS NULL AND teardown_confirmed_at IS NULL
		FOR UPDATE`, attemptID, out.EvalID, out.Trial).
		Scan(&out.Version, &runID, &workerID, &out.DeadlineAt, &instanceGeneration, &imageGeneration)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrStateConflict
	}
	if err != nil {
		return out, err
	}

	var version int32
	var attached bool
	var currentInstance, currentImage int64
	err = tx.QueryRow(ctx, `SELECT h.version,h.image_digest,
		       h.ciphertext IS NOT NULL AND octet_length(h.ciphertext)>0 AND h.base_sha=$2,
		       COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=''),0),
		       COALESCE((SELECT generation FROM eval_holdout_policy_generations WHERE policy_key=h.image_digest),0)
		FROM eval_holdouts h WHERE h.eval_id=$1 ORDER BY h.version DESC LIMIT 1 FOR SHARE`,
		out.EvalID, eval.BaseSha).Scan(&version, &out.ImageDigest, &attached, &currentInstance, &currentImage)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrAdmissionChanged
	}
	if err != nil {
		return out, err
	}
	if !attached || version != out.Version || instanceGeneration != currentInstance || imageGeneration != currentImage ||
		(out.Trial && eval.HoldoutVersion.Int32 != out.Version) {
		return out, ErrAdmissionChanged
	}
	if err := checkHoldoutImage(ctx, tx, out.ImageDigest); err != nil {
		return out, err
	}

	// The run insert also needs a key-share lock for its owner FK. A
	// concurrent account delete can hold that row before reaching the
	// already-locked eval in its cascade.
	var liveOwner uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR KEY SHARE NOWAIT`, out.OwnerID).Scan(&liveOwner)
	if err != nil {
		return out, holdoutPlacementLockError(mapNotFound(err))
	}

	var ownedRepo uuid.UUID
	err = tx.QueryRow(ctx, `SELECT r.id FROM repos r JOIN forge_connections c ON c.id=r.connection_id
		WHERE r.id=$1 AND c.user_id=$2 FOR SHARE OF r,c NOWAIT`, out.RepoID, out.OwnerID).Scan(&ownedRepo)
	if err != nil {
		return out, holdoutPlacementLockError(mapNotFound(err))
	}

	switch {
	case runID != nil && workerID != nil:
		var queuedRun uuid.UUID
		err = tx.QueryRow(ctx, `SELECT id FROM runs
			WHERE id=$1 AND user_id=$2 AND repo_id=$3 AND kind=$4 AND issue_iid IS NULL
			  AND status='queued' AND worker_id IS NULL AND claim_generation=0 FOR SHARE NOWAIT`,
			*runID, out.OwnerID, out.RepoID, runkind.EvalHoldout).Scan(&queuedRun)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, ErrStateConflict
		}
		if err != nil {
			return out, holdoutPlacementLockError(err)
		}
		out.RunID, out.WorkerID = *runID, *workerID
	case runID == nil && workerID == nil:
		if err := checkHoldoutFreshIntake(ctx, tx); err != nil {
			return out, err
		}
	default:
		return out, ErrStateConflict
	}

	var current bool
	if err := tx.QueryRow(ctx, `SELECT $1::timestamptz > clock_timestamp()`, out.DeadlineAt).Scan(&current); err != nil {
		return out, err
	}
	if !current {
		return out, ErrAdmissionChanged
	}
	if runID != nil {
		return out, nil
	}

	out.WorkerID = uuid.New()
	if err := tx.QueryRow(ctx, `WITH new_run AS (
		INSERT INTO runs (user_id,repo_id,kind,issue_title,issue_description,report_only)
		VALUES ($1,$2,$3,'Holdout verification','',true) RETURNING id
	)
	UPDATE eval_holdout_attempts SET run_id=new_run.id,worker_id=$4
	FROM new_run WHERE eval_holdout_attempts.id=$5 RETURNING run_id`,
		out.OwnerID, out.RepoID, runkind.EvalHoldout, out.WorkerID, attemptID).Scan(&out.RunID); err != nil {
		return out, err
	}
	return out, nil
}

func checkHoldoutFreshIntake(ctx context.Context, tx pgx.Tx) error {
	// Serialize with maintenance toggles through the singleton row. Read the
	// pause function in a fresh statement after any writer we waited for commits.
	var singleton bool
	err := tx.QueryRow(ctx, `SELECT id FROM instance_intake_pause WHERE id FOR SHARE`).Scan(&singleton)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrHoldoutIntakePaused
	}
	if err != nil {
		return err
	}
	var paused bool
	if err := tx.QueryRow(ctx, `SELECT fn_instance_intake_paused()`).Scan(&paused); err != nil {
		return err
	}
	if paused {
		return ErrHoldoutIntakePaused
	}
	return nil
}

// Parent deletes take locks on runs and sources before cascading to evals.
// Lifecycle operations already hold the eval lock, so they use NOWAIT at
// the reverse seam and roll back promptly rather than wait in a deadlock.
func holdoutPlacementLockError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return ErrHoldoutPlacementBusy
	}
	return err
}
