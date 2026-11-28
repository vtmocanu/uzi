package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// CheckpointCoordinates is an immutable server-authorized pair. Provenance is
// the validated path of at most 64 actual run rows, starting with RunID.
type CheckpointCoordinates struct {
	Version       int         `json:"version"`
	WorkBranch    string      `json:"work_branch"`
	CheckpointKey string      `json:"checkpoint_key"`
	RunID         uuid.UUID   `json:"run_id"`
	UserID        uuid.UUID   `json:"user_id"`
	RepoID        uuid.UUID   `json:"repo_id"`
	Kind          string      `json:"kind"`
	IssueIID      *int64      `json:"issue_iid"`
	Provenance    []uuid.UUID `json:"provenance"`
}

func frozenCheckpointCoordinates(run store.Run) (*CheckpointCoordinates, error) {
	if len(run.CheckpointCoordinates) == 0 {
		return nil, nil
	}
	var pair CheckpointCoordinates
	if err := json.Unmarshal(run.CheckpointCoordinates, &pair); err != nil {
		return nil, err
	}
	if pair.Version != 1 || pair.RunID != run.ID || pair.UserID != run.UserID ||
		!run.RepoID.Valid || pair.RepoID != uuid.UUID(run.RepoID.Bytes) || pair.Kind != run.Kind ||
		pair.WorkBranch == "" || pair.CheckpointKey == "" ||
		len(pair.Provenance) == 0 || len(pair.Provenance) > 64 || pair.Provenance[0] != run.ID ||
		(run.Branch.Valid && run.Branch.String != pair.WorkBranch) ||
		(run.IssueIid.Valid != (pair.IssueIID != nil)) ||
		(pair.IssueIID != nil && *pair.IssueIID != run.IssueIid.Int64) {
		return nil, fmt.Errorf("checkpoint coordinates do not match run %s", run.ID)
	}
	return &pair, nil
}

// claimCheckpointRun owns a savepoint for each of three attempts. Lineage lock
// contention or drift rolls back custody, enrollment and the claim together.
// Exhaustion returns idle so another normal admission can try later.
//
// Issue #4602: an idle precheck runs first, on the caller's transaction and before any
// savepoint. HasQueuedRunForUser tests exact top-level conjuncts of ClaimRun's target, so
// false means ClaimRun would claim nothing at the precheck's statement snapshot; the poll is then idle without
// planning or executing ClaimRun. Nothing is cached between polls, and a true result admits
// nothing by itself: ClaimRun below remains the authoritative claim.
func (s *Service) claimCheckpointRun(ctx context.Context, tx pgx.Tx, params store.ClaimRunParams) (store.Run, error) {
	queued, err := store.New(tx).HasQueuedRunForUser(ctx, params.UserID)
	if err != nil {
		return store.Run{}, err
	}
	if !queued {
		return store.Run{}, pgx.ErrNoRows
	}
	for attempt := 0; attempt < 3; attempt++ {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return store.Run{}, err
		}
		q := store.New(sp)
		if err = optInRunFences(ctx, q, uuid.UUID(params.WorkerID.Bytes), true); err != nil {
			_ = sp.Rollback(ctx)
			return store.Run{}, err
		}
		run, err := q.ClaimRun(ctx, params)
		if err == nil {
			run, err = expireCodexSwitchOnFreshClaim(ctx, q, run)
		}
		if err == nil && run.Kind == runkind.EvalTrial {
			if run.ClaimGeneration != 1 {
				_ = sp.Rollback(ctx)
				return store.Run{}, pgx.ErrNoRows
			}
			// Admission and the first wall stamp commit together, before the worker
			// can start checkout. The store preserves an existing deadline.
			_, err = q.StampEvalTrialDeadline(ctx, pgconv.UUID(run.ID))
			if errors.Is(err, pgx.ErrNoRows) {
				err = fmt.Errorf("stamp eval trial deadline for run %s: no active trial", run.ID)
			}
		}
		if err == nil && run.Kind == "task" {
			run.CheckpointCoordinates, err = q.EnrollCheckpointCoordinates(ctx, store.EnrollCheckpointCoordinatesParams{
				RunID: run.ID, WorkerID: uuid.UUID(params.WorkerID.Bytes), Generation: run.ClaimGeneration,
			})
		}
		if err == nil {
			if err = sp.Commit(ctx); err != nil {
				return store.Run{}, err
			}
			return run, nil
		}
		if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
			return store.Run{}, rollbackErr
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40001") {
			continue
		}
		return store.Run{}, err
	}
	return store.Run{}, pgx.ErrNoRows
}

func checkpointCoordinatesForWorker(worker store.Worker, run store.Run) (*CheckpointCoordinates, error) {
	pair, err := frozenCheckpointCoordinates(run)
	if err != nil {
		return nil, err
	}
	if pair != nil && !slices.Contains(worker.ProtocolCapabilities, capability.TaskCheckpointCoordinatesV1) {
		return nil, fmt.Errorf("worker cannot consume enrolled checkpoint coordinates")
	}
	return pair, nil
}

// publicationCoordinates consumes only enrolled task descriptors. Legacy issue,
// self-improvement and prompt runs retain their server-derived, single-branch contract.
func publicationCoordinates(run store.Run) (*CheckpointCoordinates, error) {
	pair, err := frozenCheckpointCoordinates(run)
	if err != nil || pair != nil {
		return pair, err
	}
	if run.Kind == "task" {
		return nil, nil
	}
	branch, ok := checkpointBranch(run.Kind, run.ID, run.IssueIid)
	if !ok {
		return nil, nil
	}
	return &CheckpointCoordinates{WorkBranch: branch, CheckpointKey: branch}, nil
}

// retentionCoordinates adapts the historical retention API, whose branch field
// names a checkpoint key. Tasks must be read in full to validate enrollment.
func (s *Service) retentionCoordinates(ctx context.Context, runID uuid.UUID, kind string, iid pgtype.Int8) (*CheckpointCoordinates, error) {
	run := store.Run{ID: runID, Kind: kind, IssueIid: iid}
	if kind == "task" {
		var err error
		run, err = s.q.GetRunByID(ctx, runID)
		if err != nil {
			return nil, err
		}
	}
	return publicationCoordinates(run)
}
