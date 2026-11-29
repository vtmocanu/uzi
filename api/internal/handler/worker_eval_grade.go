package handler

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func (h *Handler) evalGradeRequest(w http.ResponseWriter, r *http.Request) (store.Worker, uuid.UUID, int64, bool) {
	worker, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return worker, uuid.Nil, 0, false
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return worker, uuid.Nil, 0, false
	}
	headers := r.Header.Values("X-Eval-Claim-Generation")
	if len(headers) != 1 {
		httpx.Error(w, http.StatusBadRequest, "grade claim generation is required")
		return worker, uuid.Nil, 0, false
	}
	generation, err := strconv.ParseInt(headers[0], 10, 64)
	if err != nil || generation <= 0 {
		httpx.Error(w, http.StatusBadRequest, "invalid grade claim generation")
		return worker, uuid.Nil, 0, false
	}
	if h.evalSvc == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "eval grading is unavailable")
		return worker, uuid.Nil, 0, false
	}
	return worker, id, generation, true
}

func (h *Handler) workerEvalGradeInput(w http.ResponseWriter, r *http.Request) {
	worker, id, generation, ok := h.evalGradeRequest(w, r)
	if !ok {
		return
	}
	input, err := h.evalSvc.ReadGradeInput(r.Context(), worker, id, generation)
	if err != nil {
		writeEvalGradeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, input)
}

func (h *Handler) workerEvalGradeResult(w http.ResponseWriter, r *http.Request) {
	worker, id, generation, ok := h.evalGradeRequest(w, r)
	if !ok {
		return
	}
	body := http.MaxBytesReader(w, r.Body, evalgrade.MaxResultBytes)
	raw, err := io.ReadAll(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if !errors.As(err, &tooLarge) {
			httpx.Error(w, http.StatusBadRequest, "could not read grading result")
			return
		}
		// Treat a too-large authorized body as malformed. No bytes from the
		// oversized prefix may enter the result decoder.
		raw = nil
	}
	if err := h.evalSvc.IngestGradeResult(r.Context(), worker, id, generation, raw); err != nil {
		writeEvalGradeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeEvalGradeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, evalsvc.ErrCredentialUnavailable):
		httpx.Error(w, http.StatusUnprocessableEntity, "eval reviewer is unavailable")
	case errors.Is(err, evalsvc.ErrNotFound):
		httpx.Error(w, http.StatusNotFound, "eval grade not found")
	case errors.Is(err, evalsvc.ErrStaleClaim), errors.Is(err, evalsvc.ErrArtifactConflict):
		httpx.Error(w, http.StatusConflict, "eval grade claim or artifact is stale")
	default:
		httpx.Error(w, http.StatusInternalServerError, "could not process eval grade")
	}
}

// A grader has a narrow protocol even if it presents an ordinary worker token.
// Unknown or foreign runs still go through the endpoint's normal ownership check.
func (h *Handler) workerEvalGradeRouteGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if route := chi.RouteContext(r.Context()); route != nil && route.RoutePath != "" {
			path = route.RoutePath
		}
		tail, scoped := strings.CutPrefix(path, "/runs/")
		idText, operation, ok := strings.Cut(tail, "/")
		id, err := uuid.Parse(idText)
		if !scoped || !ok || err != nil || h.q == nil {
			next.ServeHTTP(w, r)
			return
		}
		switch r.Method + " " + operation {
		case "GET eval-grade-input", "POST eval-grade-result", "POST messages", "POST codex/release":
			next.ServeHTTP(w, r)
			return
		}
		worker, ok := mw.WorkerFromContext(r.Context())
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		run, err := h.q.GetRunByIDForUser(r.Context(), store.GetRunByIDForUserParams{ID: id, UserID: worker.UserID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusInternalServerError, "could not verify worker route authority")
			return
		}
		if run.Kind == runkind.EvalGrade {
			httpx.Error(w, http.StatusForbidden, "this route is not available to eval grades")
			return
		}
		next.ServeHTTP(w, r)
	})
}
