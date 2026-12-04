package evalsvc

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/jointoken"
)

// HoldoutProvision operations are for authenticated controllers. Observation
// inputs attest facts from the controller's trusted Kubernetes/runtime sources.
type HoldoutProvision struct {
	AttemptID      uuid.UUID          `json:"attempt_id"`
	RunID          *uuid.UUID         `json:"run_id,omitempty"`
	WorkerID       *uuid.UUID         `json:"worker_id,omitempty"`
	ImageDigest    string             `json:"image_digest,omitempty"`
	Trial          bool               `json:"trial,omitempty"`
	Namespace      string             `json:"namespace,omitempty"`
	Revision       int64              `json:"revision"`
	Secret         HoldoutCreateState `json:"secret_create"`
	SecretUID      string             `json:"secret_uid,omitempty"`
	Pod            HoldoutCreateState `json:"pod_create"`
	PodUID         string             `json:"pod_uid,omitempty"`
	NodeName       string             `json:"node_name,omitempty"`
	Bound          bool               `json:"bound"`
	Stopping       bool               `json:"stopping"`
	ProcessStopped bool               `json:"process_stopped"`
	Stopped        bool               `json:"stopped"`
}

type HoldoutCreateState string

const (
	HoldoutCreateUnissued       HoldoutCreateState = "unissued"
	HoldoutCreateOutstanding    HoldoutCreateState = "outstanding"
	HoldoutCreateSucceeded      HoldoutCreateState = "succeeded"
	HoldoutCreateNeverCommitted HoldoutCreateState = "never_committed"
)

type HoldoutProvisionResource string

const (
	HoldoutProvisionSecret HoldoutProvisionResource = "secret"
	HoldoutProvisionPod    HoldoutProvisionResource = "pod"
)

// HoldoutCreateAuthorization may be spent once by the caller that receives the
// committed response. Readback only tells the caller what must be reconciled.
type HoldoutCreateAuthorization struct {
	HoldoutProvision
	JoinToken string `json:"join_token,omitempty"`
}

// HoldoutCreateObservation records a successful create or authoritative proof
// the single dispatch did not and can no longer commit. Object absence alone
// cannot establish NeverCommitted, even after a stop request.
type HoldoutCreateObservation struct {
	Resource HoldoutProvisionResource `json:"resource"`
	Outcome  HoldoutCreateState       `json:"outcome"`
	UID      string                   `json:"uid,omitempty"`
	NodeName string                   `json:"node_name,omitempty"`
}

type HoldoutProfileEvidence struct {
	PodUID               string    `json:"pod_uid"`
	NodeName             string    `json:"node_name"`
	ObservedAt           time.Time `json:"observed_at"`
	ImageDigest          string    `json:"image_digest"`
	LocalImageID         string    `json:"local_image_id"`
	Rootless             bool      `json:"rootless"`
	Preloaded            bool      `json:"preloaded"`
	OuterCgroupEnforced  bool      `json:"outer_cgroup_enforced"`
	CgroupControlsHidden bool      `json:"cgroup_controls_hidden"`
	CPUMillis            int64     `json:"cpu_millis"`
	MemoryBytes          int64     `json:"memory_bytes"`
	PIDs                 int64     `json:"pids"`
	ScratchBytes         int64     `json:"scratch_bytes"`
	StageBytes           int64     `json:"stage_bytes"`
}

// HoldoutCleanupEvidence attests termination and volume removal for the exact
// pod UID/node, and join material removal for the exact Secret UID.
type HoldoutCleanupEvidence struct {
	PodUID         string `json:"pod_uid,omitempty"`
	NodeName       string `json:"node_name,omitempty"`
	PodTerminated  bool   `json:"pod_terminated"`
	VolumesRemoved bool   `json:"volumes_removed"`
	SecretUID      string `json:"secret_uid,omitempty"`
	JoinRemoved    bool   `json:"join_removed"`
}

var (
	ErrHoldoutProvisionUnavailable = errors.New("holdout_provision_unavailable")
	holdoutNamespacePattern        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	holdoutIdentityPattern         = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,252}$`)
)

const holdoutProvisionColumns = `attempt_id,run_id,worker_id,image_digest,namespace,revision,trial,
	secret_create,secret_uid,pod_create,pod_uid,node_name,bound,stopping,process_stopped,stopped`

func scanHoldoutProvision(row pgx.Row) (HoldoutProvision, error) {
	var p HoldoutProvision
	err := row.Scan(&p.AttemptID, &p.RunID, &p.WorkerID, &p.ImageDigest, &p.Namespace, &p.Revision, &p.Trial,
		&p.Secret, &p.SecretUID, &p.Pod, &p.PodUID, &p.NodeName, &p.Bound, &p.Stopping, &p.ProcessStopped, &p.Stopped)
	return p, mapNotFound(err)
}

func readHoldoutProvision(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, attempt uuid.UUID, lock bool) (HoldoutProvision, error) {
	query := `SELECT ` + holdoutProvisionColumns + ` FROM eval_holdout_provisions WHERE attempt_id=$1`
	if lock {
		query += ` FOR UPDATE NOWAIT`
	}
	return scanHoldoutProvision(db.QueryRow(ctx, query, attempt))
}

func saveHoldoutProvision(ctx context.Context, tx pgx.Tx, p HoldoutProvision) (HoldoutProvision, error) {
	next, err := scanHoldoutProvision(tx.QueryRow(ctx, `UPDATE eval_holdout_provisions SET revision=revision+1,
		secret_create=$3,secret_uid=$4,pod_create=$5,pod_uid=$6,node_name=$7,
		bound=$8,stopping=$9,process_stopped=$10,stopped=$11,
		cleaned_at=CASE WHEN $11::boolean THEN COALESCE(cleaned_at,clock_timestamp()) ELSE NULL END
		WHERE attempt_id=$1 AND revision=$2 RETURNING `+holdoutProvisionColumns,
		p.AttemptID, p.Revision, p.Secret, p.SecretUID, p.Pod, p.PodUID, p.NodeName, p.Bound, p.Stopping, p.ProcessStopped, p.Stopped))
	if errors.Is(err, ErrNotFound) {
		return HoldoutProvision{}, ErrRevisionConflict
	}
	return next, err
}

func holdoutProvisionError(err error) error {
	err = holdoutPlacementLockError(err)
	switch err {
	case nil, ErrInvalidRequest, ErrNotFound, ErrRevisionConflict, ErrStateConflict,
		ErrAdmissionChanged, ErrHoldoutIntakePaused, ErrHoldoutPlacementBusy,
		ErrHoldoutDisabled, ErrHoldoutTeardown, ErrHoldoutUnavailable, ErrHoldoutImageDenied:
		return err
	default:
		return ErrHoldoutProvisionUnavailable
	}
}

// A fixed deadline bounds lock waits. A response carrying new authority is
// returned only after a successful commit; callers reconcile ambiguous commits
// with LoadHoldoutProvision and must never redispatch an outstanding create.
func holdoutProvisionTx[T any](ctx context.Context, s *Service, fn func(context.Context, pgx.Tx) (T, error)) (T, error) {
	var zero T
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return zero, holdoutProvisionError(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := fn(ctx, tx)
	if err != nil {
		return zero, holdoutProvisionError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, holdoutProvisionError(err)
	}
	return out, nil
}

// ReserveHoldoutProvision records the controller namespace with the placement.
// Controllers use attempt-unique, deterministic names within that namespace.
func (s *Service) ReserveHoldoutProvision(ctx context.Context, attempt uuid.UUID, profile, namespace string) (HoldoutProvision, error) {
	if !validHoldoutControllerProfile(profile) {
		return HoldoutProvision{}, ErrHoldoutUnavailable
	}
	if attempt == uuid.Nil || !holdoutNamespacePattern.MatchString(namespace) {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(WithHoldoutControllerProfile(ctx, profile), s, func(ctx context.Context, tx pgx.Tx) (HoldoutProvision, error) {
		placement, err := s.reserveHoldoutPlacement(ctx, tx, attempt)
		if err != nil {
			return HoldoutProvision{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO eval_holdout_provisions (attempt_id,namespace,run_id,worker_id,image_digest,trial)
			VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (attempt_id) DO NOTHING`,
			attempt, namespace, placement.RunID, placement.WorkerID, placement.ImageDigest, placement.Trial)
		if err != nil {
			return HoldoutProvision{}, err
		}
		p, err := readHoldoutProvision(ctx, tx, attempt, true)
		if err == nil && (p.Namespace != namespace || !p.matchesPlacement(placement) || p.Stopping) {
			return HoldoutProvision{}, ErrStateConflict
		}
		return p, err
	})
}

func (s *Service) LoadHoldoutProvision(ctx context.Context, attempt uuid.UUID) (HoldoutProvision, error) {
	if attempt == uuid.Nil {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	p, err := readHoldoutProvision(ctx, s.db, attempt, false)
	if err == nil && p.Trial && !holdoutControllerAdmitsTrial(ctx) {
		return HoldoutProvision{}, ErrHoldoutUnavailable
	}
	return p, holdoutProvisionError(err)
}

func (p HoldoutProvision) matchesPlacement(placement HoldoutPlacement) bool {
	return p.RunID != nil && *p.RunID == placement.RunID && p.WorkerID != nil &&
		*p.WorkerID == placement.WorkerID && p.ImageDigest == placement.ImageDigest && p.Trial == placement.Trial
}

func lockHoldoutProvision(ctx context.Context, tx pgx.Tx, attempt uuid.UUID, revision int64) (HoldoutProvision, error) {
	p, err := readHoldoutProvision(ctx, tx, attempt, true)
	if err != nil {
		return HoldoutProvision{}, err
	}
	if p.Trial && !holdoutControllerAdmitsTrial(ctx) {
		return HoldoutProvision{}, ErrHoldoutUnavailable
	}
	if p.Revision != revision {
		return HoldoutProvision{}, ErrRevisionConflict
	}
	return p, nil
}

// Keep the same parent/run lock order as placement and worker custody. Stop
// and cleanup take the attempt before the provision row and need no live parent.
func (s *Service) lockLiveHoldoutProvision(ctx context.Context, tx pgx.Tx, attempt uuid.UUID, revision int64) (HoldoutProvision, error) {
	placement, err := s.reserveHoldoutPlacement(ctx, tx, attempt)
	if err != nil {
		return HoldoutProvision{}, err
	}
	if err := checkHoldoutFreshIntake(ctx, tx); err != nil {
		return HoldoutProvision{}, err
	}
	p, err := lockHoldoutProvision(ctx, tx, attempt, revision)
	if err == nil && (p.Stopping || p.Bound || !p.matchesPlacement(placement)) {
		return HoldoutProvision{}, ErrStateConflict
	}
	return p, err
}

func (s *Service) AuthorizeHoldoutCreate(ctx context.Context, attempt uuid.UUID, revision int64, resource HoldoutProvisionResource) (HoldoutCreateAuthorization, error) {
	if attempt == uuid.Nil || revision <= 0 || (resource != HoldoutProvisionSecret && resource != HoldoutProvisionPod) {
		return HoldoutCreateAuthorization{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(ctx, s, func(ctx context.Context, tx pgx.Tx) (HoldoutCreateAuthorization, error) {
		p, err := s.lockLiveHoldoutProvision(ctx, tx, attempt, revision)
		if err != nil {
			return HoldoutCreateAuthorization{}, err
		}
		var token string
		if resource == HoldoutProvisionSecret {
			if p.Secret != HoldoutCreateUnissued {
				return HoldoutCreateAuthorization{}, ErrStateConflict
			}
			var hash []byte
			token, hash, err = jointoken.Generate()
			if err != nil {
				return HoldoutCreateAuthorization{}, err
			}
			tag, err := tx.Exec(ctx, `UPDATE eval_holdout_attempts SET join_token_hash=$2
				WHERE id=$1 AND join_token_hash IS NULL AND deadline_at > clock_timestamp()`, attempt, hash)
			if err != nil {
				return HoldoutCreateAuthorization{}, err
			}
			if tag.RowsAffected() != 1 {
				return HoldoutCreateAuthorization{}, ErrStateConflict
			}
			p.Secret = HoldoutCreateOutstanding
		} else {
			if p.Pod != HoldoutCreateUnissued || p.Secret != HoldoutCreateSucceeded {
				return HoldoutCreateAuthorization{}, ErrStateConflict
			}
			var current bool
			err := tx.QueryRow(ctx, `SELECT deadline_at > clock_timestamp() AND join_token_hash IS NOT NULL
				FROM eval_holdout_attempts WHERE id=$1`, attempt).Scan(&current)
			if err != nil {
				return HoldoutCreateAuthorization{}, err
			}
			if !current {
				return HoldoutCreateAuthorization{}, ErrStateConflict
			}
			p.Pod = HoldoutCreateOutstanding
		}
		next, err := saveHoldoutProvision(ctx, tx, p)
		return HoldoutCreateAuthorization{HoldoutProvision: next, JoinToken: token}, err
	})
}

func (s *Service) ObserveHoldoutCreate(ctx context.Context, attempt uuid.UUID, revision int64, obs HoldoutCreateObservation) (HoldoutProvision, error) {
	if attempt == uuid.Nil || revision <= 0 || !obs.valid() {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(ctx, s, func(ctx context.Context, tx pgx.Tx) (HoldoutProvision, error) {
		p, err := lockHoldoutProvision(ctx, tx, attempt, revision)
		if err != nil {
			return HoldoutProvision{}, err
		}
		if p.Stopped {
			return HoldoutProvision{}, ErrStateConflict
		}
		state, uid := &p.Secret, &p.SecretUID
		if obs.Resource == HoldoutProvisionPod {
			state, uid = &p.Pod, &p.PodUID
		}
		if *state == HoldoutCreateOutstanding {
			*state, *uid = obs.Outcome, obs.UID
		} else if *state != obs.Outcome || *uid != obs.UID {
			return HoldoutProvision{}, ErrStateConflict
		} else if obs.NodeName == "" || p.NodeName == obs.NodeName {
			return p, nil
		}
		if obs.NodeName != "" {
			if p.NodeName != "" && p.NodeName != obs.NodeName {
				return HoldoutProvision{}, ErrStateConflict
			}
			p.NodeName = obs.NodeName
		}
		return saveHoldoutProvision(ctx, tx, p)
	})
}

func (o HoldoutCreateObservation) valid() bool {
	if o.Resource != HoldoutProvisionSecret && o.Resource != HoldoutProvisionPod {
		return false
	}
	if o.Outcome == HoldoutCreateNeverCommitted {
		return o.UID == "" && o.NodeName == ""
	}
	return o.Outcome == HoldoutCreateSucceeded && len(o.UID) <= 128 && holdoutIdentityPattern.MatchString(o.UID) &&
		(o.NodeName == "" || (o.Resource == HoldoutProvisionPod && holdoutIdentityPattern.MatchString(o.NodeName)))
}

// BindHoldoutPod binds the observed pod or refreshes evidence for the
// same binding. A refresh only advances the attempt's observation timestamp.
func (s *Service) BindHoldoutPod(ctx context.Context, attempt uuid.UUID, revision int64, e HoldoutProfileEvidence) (HoldoutProvision, error) {
	if attempt == uuid.Nil || revision <= 0 || !e.valid() {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(ctx, s, func(ctx context.Context, tx pgx.Tx) (HoldoutProvision, error) {
		placement := HoldoutPlacement{AttemptID: attempt, ImageDigest: e.ImageDigest}
		err := tx.QueryRow(ctx, `SELECT a.eval_id,e.owner_user_id,a.trial_id IS NOT NULL
			FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE a.id=$1`, attempt).
			Scan(&placement.EvalID, &placement.OwnerID, &placement.Trial)
		if err != nil {
			return HoldoutProvision{}, mapNotFound(err)
		}
		if placement.Trial && !holdoutControllerAdmitsTrial(ctx) {
			return HoldoutProvision{}, ErrHoldoutUnavailable
		}
		if placement.Trial && !holdoutImagePattern.MatchString(e.LocalImageID) {
			return HoldoutProvision{}, ErrInvalidRequest
		}
		eval, err := s.lockHoldoutParent(ctx, tx, placement.OwnerID, placement.EvalID, placement.Trial)
		if err != nil {
			return HoldoutProvision{}, err
		}
		placement.RepoID = eval.RepoID

		var instanceGeneration, imageGeneration int64
		var bound bool
		err = tx.QueryRow(ctx, `SELECT version,run_id,worker_id,instance_generation,image_generation,pod_uid IS NOT NULL
			FROM eval_holdout_attempts
			WHERE id=$1 AND eval_id=$2 AND run_id IS NOT NULL AND worker_id IS NOT NULL
			  AND (trial_id IS NOT NULL)=$5
			  AND ((pod_uid IS NULL AND state='pending' AND profile_verified_at IS NULL)
			       OR (pod_uid=$3 AND prepared_image_digest=$4 AND profile_verified_at IS NOT NULL
			           AND (NOT $5::boolean OR local_image_id=$6)))
			  AND join_token_hash IS NOT NULL
			  AND ((state='pending' AND claim_generation IS NULL) OR (state='active' AND claim_generation > 0))
			  AND NOT delete_requested AND teardown_confirmed_at IS NULL
			FOR UPDATE`, attempt, placement.EvalID, e.PodUID, e.ImageDigest, placement.Trial, e.LocalImageID).
			Scan(&placement.Version, &placement.RunID, &placement.WorkerID, &instanceGeneration, &imageGeneration, &bound)
		if err != nil {
			return HoldoutProvision{}, holdoutCustodyMutationError(err)
		}

		if placement.Trial && eval.HoldoutVersion.Int32 != placement.Version {
			return HoldoutProvision{}, ErrAdmissionChanged
		}

		// Account deletion can take the owner row before cascading to the eval.
		var owner uuid.UUID
		err = tx.QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR KEY SHARE NOWAIT`, placement.OwnerID).Scan(&owner)
		if err != nil {
			return HoldoutProvision{}, mapNotFound(err)
		}
		var bundleDigest string
		if err := lockHoldoutPlacementPolicy(ctx, tx, placement, eval.BaseSha, instanceGeneration, imageGeneration, &bundleDigest); err != nil {
			return HoldoutProvision{}, err
		}
		if !bound {
			if err := checkHoldoutFreshIntake(ctx, tx); err != nil {
				return HoldoutProvision{}, err
			}
		}
		p, err := lockHoldoutProvision(ctx, tx, attempt, revision)
		if err != nil {
			return HoldoutProvision{}, err
		}
		if p.Bound != bound || p.Stopping || p.ProcessStopped || p.Stopped ||
			p.Secret != HoldoutCreateSucceeded || p.Pod != HoldoutCreateSucceeded ||
			p.PodUID != e.PodUID || p.NodeName != e.NodeName || !p.matchesPlacement(placement) {
			return HoldoutProvision{}, ErrStateConflict
		}

		// Sample the database clock after acquiring the authority locks.
		const observationFence = `
			  AND a.deadline_at > observed.db_now AND $2::timestamptz >= a.created_at
			  AND $2::timestamptz <= observed.db_now AND $2::timestamptz > observed.db_now-interval '30 seconds'`
		var tag pgconn.CommandTag
		if bound {
			tag, err = tx.Exec(ctx, `WITH observed AS (SELECT clock_timestamp() AS db_now)
				UPDATE eval_holdout_attempts a SET profile_verified_at=$2 FROM observed
				WHERE a.id=$1 AND $2::timestamptz > a.profile_verified_at`+observationFence, attempt, e.ObservedAt)
		} else {
			tag, err = tx.Exec(ctx, `WITH observed AS (SELECT clock_timestamp() AS db_now)
				UPDATE eval_holdout_attempts a SET profile_verified_at=$2,pod_uid=$3,prepared_image_digest=$4,
				    local_image_id=CASE WHEN a.trial_id IS NOT NULL THEN $5::text END
				FROM observed WHERE a.id=$1`+observationFence, attempt, e.ObservedAt, e.PodUID, e.ImageDigest, e.LocalImageID)
		}
		if err != nil {
			return HoldoutProvision{}, err
		}
		if tag.RowsAffected() != 1 {
			return HoldoutProvision{}, ErrStateConflict
		}
		if bound {
			return p, nil
		}
		p.Bound = true
		return saveHoldoutProvision(ctx, tx, p)
	})
}

func (e HoldoutProfileEvidence) valid() bool {
	const MiB = 1024 * 1024
	return len(e.PodUID) <= 128 && holdoutIdentityPattern.MatchString(e.PodUID) &&
		holdoutIdentityPattern.MatchString(e.NodeName) && holdoutImagePattern.MatchString(e.ImageDigest) &&
		holdoutImagePattern.MatchString(e.LocalImageID) && e.ObservedAt.Year() >= 1 && e.ObservedAt.Year() <= 9999 &&
		e.Rootless && e.Preloaded && e.OuterCgroupEnforced && e.CgroupControlsHidden &&
		e.CPUMillis > 0 && e.CPUMillis <= 1000 && e.MemoryBytes > 0 && e.MemoryBytes <= 2048*MiB &&
		e.PIDs > 0 && e.PIDs <= 128 && e.ScratchBytes > 0 && e.ScratchBytes <= 512*MiB &&
		e.StageBytes > 0 && e.StageBytes <= 256*MiB
}

// StopHoldoutProvision revokes worker authority and retains both create
// barriers. Revision zero is valid only for an attempt with no provision row.
func (s *Service) StopHoldoutProvision(ctx context.Context, attempt uuid.UUID, revision int64) (HoldoutProvision, error) {
	if attempt == uuid.Nil || revision < 0 {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(ctx, s, func(ctx context.Context, tx pgx.Tx) (HoldoutProvision, error) {
		var hasCustody, cleaned, trial bool
		err := tx.QueryRow(ctx, `SELECT pod_uid IS NOT NULL OR join_token_hash IS NOT NULL OR profile_verified_at IS NOT NULL,
			teardown_confirmed_at IS NOT NULL, trial_id IS NOT NULL
			FROM eval_holdout_attempts WHERE id=$1 FOR UPDATE NOWAIT`, attempt).Scan(&hasCustody, &cleaned, &trial)
		attemptExists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return HoldoutProvision{}, err
		}
		if trial && !holdoutControllerAdmitsTrial(ctx) {
			return HoldoutProvision{}, ErrHoldoutUnavailable
		}
		p, err := lockHoldoutProvision(ctx, tx, attempt, revision)
		if errors.Is(err, ErrNotFound) && attemptExists {
			if revision != 0 {
				return HoldoutProvision{}, ErrRevisionConflict
			}
			if hasCustody || cleaned {
				return HoldoutProvision{}, ErrStateConflict
			}
			p, err = scanHoldoutProvision(tx.QueryRow(ctx, `INSERT INTO eval_holdout_provisions (attempt_id,namespace,stopping,trial)
				VALUES ($1,'',true,$2) RETURNING `+holdoutProvisionColumns, attempt, trial))
		}
		if err != nil {
			return HoldoutProvision{}, err
		}
		_, err = tx.Exec(ctx, `UPDATE eval_holdout_attempts SET
			state=CASE WHEN state='finished' THEN state ELSE 'revoked' END, join_token_hash=NULL
			WHERE id=$1 AND teardown_confirmed_at IS NULL`, attempt)
		if err != nil {
			return HoldoutProvision{}, err
		}
		if p.Stopping {
			return p, nil
		}
		p.Stopping = true
		return saveHoldoutProvision(ctx, tx, p)
	})
}

// RecordHoldoutProcessStopped persists exact termination evidence before the
// controller asks Kubernetes to remove a stopped Pod object.
func (s *Service) RecordHoldoutProcessStopped(ctx context.Context, attempt uuid.UUID, revision int64, podUID, nodeName string) (HoldoutProvision, error) {
	if attempt == uuid.Nil || revision <= 0 || len(podUID) > 128 ||
		!holdoutIdentityPattern.MatchString(podUID) || !holdoutIdentityPattern.MatchString(nodeName) {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(ctx, s, func(ctx context.Context, tx pgx.Tx) (HoldoutProvision, error) {
		p, err := lockHoldoutProvision(ctx, tx, attempt, revision)
		if err != nil {
			return HoldoutProvision{}, err
		}
		if !p.Stopping || p.Pod != HoldoutCreateSucceeded || p.PodUID != podUID ||
			(p.NodeName != "" && p.NodeName != nodeName) {
			return HoldoutProvision{}, ErrStateConflict
		}
		if p.ProcessStopped {
			return p, nil
		}
		p.NodeName, p.ProcessStopped = nodeName, true
		return saveHoldoutProvision(ctx, tx, p)
	})
}

func (s *Service) AcknowledgeHoldoutCleanup(ctx context.Context, attempt uuid.UUID, revision int64, e HoldoutCleanupEvidence) (HoldoutProvision, error) {
	if attempt == uuid.Nil || revision <= 0 {
		return HoldoutProvision{}, ErrInvalidRequest
	}
	return holdoutProvisionTx(ctx, s, func(ctx context.Context, tx pgx.Tx) (HoldoutProvision, error) {
		var runID *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT run_id FROM eval_holdout_attempts WHERE id=$1 FOR UPDATE NOWAIT`, attempt).Scan(&runID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return HoldoutProvision{}, err
		}
		p, err := lockHoldoutProvision(ctx, tx, attempt, revision)
		if err != nil {
			return HoldoutProvision{}, err
		}
		if !p.Stopping || p.Secret == HoldoutCreateOutstanding || p.Pod == HoldoutCreateOutstanding ||
			p.PodUID != e.PodUID || p.NodeName != e.NodeName || p.SecretUID != e.SecretUID ||
			(p.PodUID != "" && (!p.ProcessStopped || p.NodeName == "" || !e.PodTerminated || !e.VolumesRemoved)) ||
			(p.SecretUID != "" && !e.JoinRemoved) {
			return HoldoutProvision{}, ErrStateConflict
		}
		if p.Stopped {
			return p, nil
		}
		// Keep the trial launch history for settlement after live grants are cleared.
		_, err = tx.Exec(ctx, `UPDATE eval_holdout_attempts SET teardown_confirmed_at=clock_timestamp(),
			run_id=NULL,worker_id=NULL,pod_uid=NULL,claim_generation=NULL,join_token_hash=NULL,
			prepared_image_digest=NULL,profile_verified_at=NULL,bundle_released_at=NULL,bundle_validated_at=NULL,launch_reserved_at=NULL,
			artifact_verified_at=NULL,stage_verified_at=NULL,local_image_id=NULL
			WHERE id=$1 AND teardown_confirmed_at IS NULL`, attempt)
		if err != nil {
			return HoldoutProvision{}, err
		}
		if runID != nil {
			var locked uuid.UUID
			err := tx.QueryRow(ctx, `SELECT id FROM runs WHERE id=$1 AND kind='eval_holdout' FOR UPDATE NOWAIT`,
				*runID).Scan(&locked)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return HoldoutProvision{}, err
			}
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE runs SET
					status=CASE WHEN EXISTS (SELECT 1 FROM eval_holdout_results WHERE attempt_id=$2)
					        OR EXISTS (SELECT 1 FROM eval_holdout_attempts
					                   WHERE id=$2 AND trial_id IS NOT NULL AND state='finished')
					                 OR EXISTS (SELECT 1 FROM eval_trial_holdout_outcomes WHERE attempt_id=$2)
					            THEN 'completed' ELSE 'cancelled' END,
					finished_at=clock_timestamp() WHERE id=$1 AND status='queued'`, locked, attempt)
				if err != nil {
					return HoldoutProvision{}, err
				}
			}
		}
		p.Stopped = true
		return saveHoldoutProvision(ctx, tx, p)
	})
}
