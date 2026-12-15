package evalsvc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: the owner of a running eval extends its per-trial wall limit. One READ COMMITTED transaction,
// written to the migration 00617 WRITER CONTRACT: settings admission, the held workers, the owner, the eval
// row, the usage and run rows of every running trial, then each trial row. It appends one ledger row, moves
// the locked stamped trials, runs the backstop and records one pending delivery per moved trial. The caller
// answers with Get, a REPEATABLE READ snapshot that includes the commit.

const (
	// minExtendSeconds is the run-extension floor.
	minExtendSeconds = 60
	// maxExtendKeyBytes bounds an idempotency key, matching the ledger's CHECK.
	maxExtendKeyBytes = 256
	// extendAttempts bounds the retry loop: a changed assignment, a deadlock, a serialization failure or a
	// lock timeout retries, and the last failure answers eval_extend_contended.
	extendAttempts = 3
)

// The eval_extend_* refusals. Every one is a 409.
const (
	ReasonExtendDisabled          = "eval_extend_disabled"
	ReasonExtendContended         = "eval_extend_contended"
	ReasonExtendWallExceeded      = "eval_extend_wall_exceeded"
	ReasonExtendDeadlinePassed    = "eval_extend_deadline_passed"
	ReasonExtendWorkerUnsupported = "eval_extend_worker_unsupported"
	ReasonExtendCapDisabled       = "eval_extend_cap_disabled"
	ReasonExtendOverCap           = "eval_extend_over_cap"
	ReasonExtendOverCeiling       = "eval_extend_over_ceiling"
	ReasonExtendOverTimerLimit    = "eval_extend_over_timer_limit"
)

// ExtendRefusal is a refused extension. Limit and Room, when set, name the limit that refused it and how many
// seconds of room it leaves, never below 0.
type ExtendRefusal struct {
	Reason       string
	Message      string
	LimitSeconds *int64
	RoomSeconds  *int64
}

func (e *ExtendRefusal) Error() string { return e.Reason + ": " + e.Message }

// Is matches any refusal with the same reason, so errors.Is(err, ErrExtendDisabled) holds for every
// disabled-refusal and a test can match a computed refusal by its reason.
func (e *ExtendRefusal) Is(target error) bool {
	t, ok := target.(*ExtendRefusal)
	return ok && t.Reason == e.Reason
}

var (
	// ErrExtendDisabled refuses an extension while the deployment rollout flag is off.
	ErrExtendDisabled = &ExtendRefusal{Reason: ReasonExtendDisabled, Message: "extending a running eval's trial time limit is not enabled on this instance"}
	// ErrExtendContended is the one ambiguous refusal: the retries ran out before the request could be
	// decided, so it may still be a replay of an extension that committed.
	ErrExtendContended = &ExtendRefusal{Reason: ReasonExtendContended, Message: "the eval is busy; retry the extension with the same idempotency key"}
)

func limitRefusal(reason, message string, limit, used int64) *ExtendRefusal {
	room := max(limit-used, 0)
	return &ExtendRefusal{Reason: reason, Message: message, LimitSeconds: &limit, RoomSeconds: &room}
}

// ExtendRequest is the body of an extension: how many seconds to add to every running trial's limit, and the
// key that makes a retry safe.
type ExtendRequest struct {
	Seconds        int64  `json:"seconds"`
	IdempotencyKey string `json:"idempotency_key"`
}

func normalizeExtend(req ExtendRequest) (int32, string, error) {
	if req.Seconds < minExtendSeconds || req.Seconds > math.MaxInt32 {
		return 0, "", fmt.Errorf("%w: seconds must be from %d to %d", ErrInvalidRequest, minExtendSeconds, math.MaxInt32)
	}
	key := req.IdempotencyKey
	if n := len(key); n < 1 || n > maxExtendKeyBytes || strings.ContainsRune(key, 0) || !utf8.ValidString(key) {
		return 0, "", fmt.Errorf("%w: idempotency_key must be from 1 to %d bytes of text", ErrInvalidRequest, maxExtendKeyBytes)
	}
	return int32(req.Seconds), key, nil
}

// extendHooks lets a test pause or fail an extension, or a view read, at one named point. They ride on the
// context, so a test scopes them to one call and nothing is shared between tests. Production never sets them.
type extendHooks struct {
	// begin runs at the start of each attempt, in its open transaction, with the attempt number from 1. An
	// error ends the attempt the way a database error would.
	begin func(ctx context.Context, attempt int) error
	// afterRefusals runs once every refusal has passed and before the first write.
	afterRefusals func(ctx context.Context, tx pgx.Tx) error
	// beforeCommit runs after the last write and before the commit.
	beforeCommit func(ctx context.Context, tx pgx.Tx) error
	// afterTrialViews runs inside loadView after the trial rows were read and before the ledger and the
	// delivery rows are.
	afterTrialViews func(ctx context.Context)
}

type extendHooksKey struct{}

func withExtendHooks(ctx context.Context, h *extendHooks) context.Context {
	return context.WithValue(ctx, extendHooksKey{}, h)
}

func hooksFrom(ctx context.Context) *extendHooks {
	h, _ := ctx.Value(extendHooksKey{}).(*extendHooks)
	return h
}

// Extend adds req.Seconds to the trial wall limit of every running trial of the eval and to the limit every
// later trial is stamped with, then returns the eval view. A repeat of an accepted request, by idempotency
// key, returns the view and writes nothing. See the refusals in extendOnce.
func (s *Service) Extend(ctx context.Context, owner, id uuid.UUID, req ExtendRequest) (View, error) {
	seconds, key, err := normalizeExtend(req)
	if err != nil {
		return View{}, err
	}
	for attempt := 1; attempt <= extendAttempts; attempt++ {
		err := s.extendOnce(ctx, owner, id, attempt, seconds, key)
		if retryableExtend(err) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return View{}, err
		}
		return s.Get(ctx, owner, id)
	}
	return View{}, ErrExtendContended
}

// retryableExtend reports a failure a fresh attempt can clear: an assignment that changed under the locks, a
// deadlock, a serialization failure or a lock timeout.
func retryableExtend(err error) bool {
	if errors.Is(err, errCancelClaimChanged) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40P01", "40001", "55P03":
			return true
		}
	}
	return false
}

// extendCap resolves the per-request extension cap from the settings rows the transaction read after its
// settings admission lock. No reader reads as 0: extending is off.
func (s *Service) extendCap(rows []store.AppSetting) (int, error) {
	if s.wallExtension.Settings == nil {
		return 0, nil
	}
	return s.wallExtension.Settings.RunExtensionCapSecondsFromRows(rows)
}

func (s *Service) extendOnce(ctx context.Context, owner, id uuid.UUID, attempt int, seconds int32, key string) error {
	hooks := hooksFrom(ctx)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	if hooks != nil && hooks.begin != nil {
		if err := hooks.begin(ctx, attempt); err != nil {
			return err
		}
	}

	// 1. Settings admission, then the cap from this transaction's own settings rows. A cap that cannot be
	// resolved matters only to a request that reaches the cap refusal, so the error waits for it.
	if err := store.LockSettingsAdmission(ctx, tx); err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	settingRows, err := q.ListAppSettings(ctx)
	if err != nil {
		return err
	}
	capSeconds, capErr := s.extendCap(settingRows)

	// 2. The workers of the eval's running trials, in ID order, before the owner and the eval.
	observed, workers, err := lockAssignedWorkers(ctx, tx, q, trialAssignments, owner, id)
	if err != nil {
		return err
	}

	// 3. The owner, then the eval (a non-owner finds no row).
	if err := q.LockEvalOwner(ctx, owner); err != nil {
		return err
	}
	row, err := q.LockEvalForOwner(ctx, store.LockEvalForOwnerParams{ID: id, OwnerUserID: owner})
	if err != nil {
		return mapNotFound(err)
	}

	// 4. The locked replay. It wins over every refusal below.
	prior, err := q.GetEvalWallExtensionByKey(ctx, store.GetEvalWallExtensionByKeyParams{EvalID: id, IdempotencyKey: key})
	switch {
	case err == nil:
		if prior.Seconds != seconds {
			return ErrIdempotencyConflict
		}
		return nil
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}

	// 5. The rollout flag, then the eval's state. A grading eval has no trial left to extend.
	if !s.wallExtension.Enabled {
		return ErrExtendDisabled
	}
	if row.Status != "running" {
		return ErrStateConflict
	}

	// 6. The usage and run rows in ID order, rechecking the assignments the workers were locked for.
	runs, err := lockAssignedRuns(ctx, tx, q, trialAssignments, owner, row, observed)
	if err != nil {
		return err
	}

	// 7. Each running trial row, then every trial of the eval and the database clock, read once.
	locked := make(map[uuid.UUID]bool, len(runs))
	lockedIDs := make([]uuid.UUID, 0, len(runs))
	for _, run := range runs {
		trial, err := q.LockEvalTrialByRun(ctx, pgconv.UUID(run.ID))
		if err != nil {
			return err
		}
		locked[trial.ID] = true
		lockedIDs = append(lockedIDs, trial.ID)
	}
	states, err := q.ListEvalTrialWallStates(ctx, id)
	if err != nil {
		return err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	total, err := q.SumEvalWallExtensionSeconds(ctx, id)
	if err != nil {
		return err
	}
	current := int64(row.TrialWallSeconds) + total

	// 8. The refusals, in order. The first that applies answers.
	wallExceeded, expired, stamped := false, false, 0
	for _, st := range states {
		switch st.Status {
		case "failed":
			wallExceeded = wallExceeded || (st.FailureReason.Valid && st.FailureReason.String == "wall_exceeded")
		case "running":
			if !locked[st.ID] {
				// A running trial the locks do not cover: the assignments moved after they were read.
				return errCancelClaimChanged
			}
			if st.WallDeadlineAt.Valid {
				stamped++
				expired = expired || !st.WallDeadlineAt.Time.After(now)
			}
		}
	}
	if wallExceeded {
		return limitRefusal(ReasonExtendWallExceeded,
			fmt.Sprintf("a trial already failed at its %d-second time limit, which can no longer be extended", current), current, current)
	}
	if expired {
		return limitRefusal(ReasonExtendDeadlinePassed,
			fmt.Sprintf("a running trial is already past its %d-second time limit, so the limit can no longer be extended", current), current, current)
	}
	for _, run := range runs {
		if !heldClaim(run) {
			continue
		}
		worker, ok := workers[uuid.UUID(run.WorkerID.Bytes)]
		if !run.WorkerID.Valid || !ok || !slices.Contains(worker.ProtocolCapabilities, capability.EvalWallExtendV1) {
			return &ExtendRefusal{
				Reason:  ReasonExtendWorkerUnsupported,
				Message: "a worker running a trial does not support extending its time limit; wait for the trial to finish on a worker that does, or cancel the eval",
			}
		}
	}
	if capErr != nil {
		return capErr
	}
	if capSeconds <= 0 {
		return limitRefusal(ReasonExtendCapDisabled, "extending an eval's trial time limit is turned off: the per-request extension cap is 0", 0, 0)
	}
	if int64(seconds) > int64(capSeconds) {
		return limitRefusal(ReasonExtendOverCap,
			fmt.Sprintf("%d seconds is over the per-request extension cap of %d seconds", seconds, capSeconds), int64(capSeconds), 0)
	}
	after := current + int64(seconds)
	if ceiling := int64(s.wallExtension.WallCeiling / time.Second); after > ceiling {
		return limitRefusal(ReasonExtendOverCeiling,
			fmt.Sprintf("a %d-second time limit is over the instance wall ceiling of %d seconds", after, ceiling), ceiling, current)
	}
	if after > workerTimerMaxWallSeconds {
		return limitRefusal(ReasonExtendOverTimerLimit,
			fmt.Sprintf("a %d-second time limit is over the longest a worker can time, %d seconds", after, int64(workerTimerMaxWallSeconds)), workerTimerMaxWallSeconds, current)
	}
	if hooks != nil && hooks.afterRefusals != nil {
		if err := hooks.afterRefusals(ctx, tx); err != nil {
			return err
		}
	}

	// 9. The writes: the ledger row, the deadline move and its backstop, then one pending delivery per moved trial.
	ext, err := q.CreateEvalWallExtension(ctx, store.CreateEvalWallExtensionParams{
		EvalID: id, Seconds: seconds, WallSecondsAfter: int32(after), IdempotencyKey: key, CreatedBy: owner, //nolint:gosec // G115: after <= workerTimerMaxWallSeconds (2,073,600), refused above.
	})
	if err != nil {
		return err
	}
	moved, err := q.ExtendEvalTrialWalls(ctx, store.ExtendEvalTrialWallsParams{Seconds: seconds, EvalID: id, LockedTrialIds: lockedIDs})
	if err != nil {
		return err
	}
	if len(moved) != stamped {
		// A deadline passed between the refusal read and the move: the transaction rolls back whole.
		return limitRefusal(ReasonExtendDeadlinePassed,
			fmt.Sprintf("a running trial passed its %d-second time limit while the extension was applied, so nothing was extended", current), current, current)
	}
	if err := q.BackstopEvalTrialWalls(ctx, id); err != nil {
		return err
	}
	if len(moved) > 0 {
		movedIDs := make([]uuid.UUID, 0, len(moved))
		for _, m := range moved {
			movedIDs = append(movedIDs, m.ID)
		}
		if err := q.CreateEvalWallExtensionDeliveries(ctx, store.CreateEvalWallExtensionDeliveriesParams{
			ExtensionID: ext.ID, EvalID: id, TrialIds: movedIDs,
		}); err != nil {
			return err
		}
	}
	if hooks != nil && hooks.beforeCommit != nil {
		if err := hooks.beforeCommit(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// heldClaim reports a run a worker holds: claimed, running or in a limit wait, on an unreleased, unstopped claim.
func heldClaim(run store.Run) bool {
	switch run.Status {
	case "claimed", "running", "limit_wait":
		return run.ClaimGeneration >= 1 && !run.ClaimReleasedAt.Valid && !run.StopKind.Valid
	}
	return false
}
