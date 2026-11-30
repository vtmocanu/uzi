package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/recovery"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const evalForgeWriteRefused = "eval_forge_write_refused"

type evalRouteScope uint8

const (
	evalWorkerRun evalRouteScope = iota
	evalOwnerTarget
	evalHeldPublication
	evalTerminalPreservation
	evalArchiveCapture
)

func (h *Handler) refuseEvalTrialRuns(next http.Handler) http.Handler {
	return h.refuseEvalTrials(evalWorkerRun, next)
}

func (h *Handler) refuseEvalTrialTargets(next http.Handler) http.Handler {
	return h.refuseEvalTrials(evalOwnerTarget, next)
}

func (h *Handler) refuseEvalTrialHeldPublication(next http.Handler) http.Handler {
	return h.refuseEvalTrials(evalHeldPublication, next)
}

func (h *Handler) refuseEvalTrialTerminalPreservation(next http.Handler) http.Handler {
	return h.refuseEvalTrials(evalTerminalPreservation, next)
}

func (h *Handler) refuseEvalTrialArchiveRedundancy(next http.Handler) http.Handler {
	return h.refuseEvalTrials(evalArchiveCapture, next)
}

func (h *Handler) refuseEvalTrials(scope evalRouteScope, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		worker, authenticated := mw.WorkerFromContext(r.Context())
		id, err := uuid.Parse(chi.URLParam(r, "id"))
		if authenticated && err == nil && h.refuseEvalTrial(w, r, worker, id, scope) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

type evalRouteQueries interface {
	GetRunOwnedByWorker(context.Context, store.GetRunOwnedByWorkerParams) (store.Run, error)
	GetRunByIDForUser(context.Context, store.GetRunByIDForUserParams) (store.Run, error)
	GetHeldPublicationHold(context.Context, store.GetHeldPublicationHoldParams) (store.RecoveryCustodyHold, error)
	HasOpenGuardedHoldForWorker(context.Context, store.HasOpenGuardedHoldForWorkerParams) (bool, error)
	GetCaptureForOwner(context.Context, store.GetCaptureForOwnerParams) (store.RecoveryCapture, error)
}

// evalTrialForRoute bounds the kind check to the route's authority. Held publication
// V2 and terminal preservation can act through custody after worker_id changes.
func evalTrialForRoute(q evalRouteQueries, r *http.Request, worker store.Worker, id uuid.UUID, scope evalRouteScope) (bool, error) {
	ctx := r.Context()
	if scope == evalWorkerRun || (scope == evalHeldPublication &&
		!slices.Contains(worker.ProtocolCapabilities, capability.RecoveryHeldPublicationV2)) {
		run, err := q.GetRunOwnedByWorker(ctx, store.GetRunOwnedByWorkerParams{ID: id, WorkerID: pgconv.UUID(worker.ID)})
		return run.Kind == runkind.EvalTrial || run.Kind == runkind.EvalGrade, err
	}
	run, err := q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: id, UserID: worker.UserID})
	if err != nil || (run.Kind != runkind.EvalTrial && run.Kind != runkind.EvalGrade) {
		return false, err
	}
	switch scope {
	case evalHeldPublication:
		if run.WorkerID == pgconv.UUID(worker.ID) {
			return true, nil
		}
		gen, err := strconv.ParseInt(r.Header.Get("X-Uzi-Held-Generation"), 10, 64)
		if err != nil || gen <= 0 {
			return false, nil
		}
		return evalHeldByWorker(q, ctx, worker, id, gen)
	case evalTerminalPreservation:
		if run.WorkerID == pgconv.UUID(worker.ID) {
			return true, nil
		}
		return q.HasOpenGuardedHoldForWorker(ctx, store.HasOpenGuardedHoldForWorkerParams{
			RunID: id, UserID: worker.UserID, WorkerID: worker.ID,
		})
	case evalArchiveCapture:
		captureID, err := uuid.Parse(chi.URLParam(r, "captureID"))
		if err != nil {
			return false, nil
		}
		capture, err := q.GetCaptureForOwner(ctx, store.GetCaptureForOwnerParams{ID: captureID, RunID: id, UserID: worker.UserID})
		return capture.OriginalWorkerID == pgconv.UUID(worker.ID), err
	default:
		return true, nil
	}
}

func evalHeldByWorker(q evalRouteQueries, ctx context.Context, worker store.Worker, id uuid.UUID, generation int64) (bool, error) {
	_, err := q.GetHeldPublicationHold(ctx, store.GetHeldPublicationHoldParams{
		RunID: id, UserID: worker.UserID, WorkerID: worker.ID, Generation: generation,
	})
	return err == nil, err
}

func (h *Handler) refuseEvalTrial(w http.ResponseWriter, r *http.Request, worker store.Worker, id uuid.UUID, scope evalRouteScope) bool {
	isEval, err := evalTrialForRoute(h.q, r, worker, id, scope)
	return writeEvalRefusal(w, isEval, err)
}

func writeEvalRefusal(w http.ResponseWriter, isEval bool, err error) bool {
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		slog.Error("eval route refusal lookup", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return true
	}
	if isEval {
		httpx.ErrorReason(w, http.StatusForbidden, "this route is not available for eval trials", evalForgeWriteRefused)
	}
	return isEval
}

// A full archive stays inside the API. Thin archives can start prerequisite
// verification, and both thin-archive and held-publication release can query the forge.
func evalTrialArchiveRelease(q evalRouteQueries, ctx context.Context, worker store.Worker, id uuid.UUID, req apitypes.RecoveryReleaseRequest) (bool, error) {
	final := req.FinalDisposition
	if final == nil || (final.Kind != recovery.FinalKindHeldPublication && final.Kind != "archive") {
		return false, nil
	}
	run, err := q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: id, UserID: worker.UserID})
	if err != nil || (run.Kind != runkind.EvalTrial && run.Kind != runkind.EvalGrade) {
		return false, err
	}
	if final.Kind == recovery.FinalKindHeldPublication {
		if req.Generation == nil || *req.Generation <= 0 {
			return false, nil
		}
		return evalHeldByWorker(q, ctx, worker, id, *req.Generation)
	}
	captureID, err := uuid.Parse(final.CaptureID)
	if err != nil {
		return false, nil
	}
	capture, err := q.GetCaptureForOwner(ctx, store.GetCaptureForOwnerParams{ID: captureID, RunID: id, UserID: worker.UserID})
	return capture.OriginalWorkerID == pgconv.UUID(worker.ID) && len(capture.PrerequisiteShas) != 0, err
}
