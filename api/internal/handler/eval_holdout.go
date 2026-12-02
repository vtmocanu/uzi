package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
)

func holdoutEvalID(w http.ResponseWriter, r *http.Request, write bool) (uuid.UUID, bool) {
	if credential, ok := mw.CLICredentialFromContext(r.Context()); write && ok && credential.Scope == clitoken.ScopeAdminRO {
		httpx.Error(w, http.StatusForbidden, "read-only credential")
		return uuid.Nil, false
	}
	return httpx.PathUUID(w, r, "id", "eval")
}

func (h *Handler) putEvalHoldout(w http.ResponseWriter, r *http.Request) {
	id, ok := holdoutEvalID(w, r, true)
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	body := http.MaxBytesReader(w, r.Body, evalholdout.MaxBundleBytes)
	defer func() { _ = body.Close() }()
	out, err := h.evalSvc.PutHoldout(r.Context(), user.ID, id, body, h.box)
	if err != nil {
		writeHoldoutError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) getEvalHoldout(w http.ResponseWriter, r *http.Request) {
	id, ok := holdoutEvalID(w, r, false)
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	attempt := uuid.Nil
	if raw := r.URL.Query().Get("attempt"); raw != "" {
		var err error
		attempt, err = uuid.Parse(raw)
		if err != nil || attempt == uuid.Nil || attempt.String() != raw {
			httpx.Error(w, http.StatusBadRequest, "invalid holdout attempt identity")
			return
		}
	}
	out, err := h.evalSvc.GetHoldoutAttempt(r.Context(), user.ID, id, attempt)
	if err != nil {
		writeHoldoutError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, out)
}

func (h *Handler) verifyEvalHoldout(w http.ResponseWriter, r *http.Request) {
	id, ok := holdoutEvalID(w, r, true)
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	if !h.cfg.WorkerHostingEnabled {
		writeHoldoutError(w, evalsvc.ErrHoldoutUnavailable)
		return
	}
	out, err := h.evalSvc.RequestHoldoutVerification(r.Context(), user.ID, id)
	if err != nil {
		writeHoldoutError(w, err)
		return
	}
	httpx.JSON(w, http.StatusAccepted, out)
}

func (h *Handler) listHoldoutImages(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.pool == nil {
		writeHoldoutError(w, evalsvc.ErrHoldoutUnavailable)
		return
	}
	digests, err := evalsvc.ListHoldoutImages(r.Context(), h.pool)
	if err != nil {
		writeHoldoutError(w, err)
		return
	}
	if digests == nil {
		digests = []string{}
	}
	httpx.JSON(w, http.StatusOK, struct {
		Digests []string `json:"digests"`
	}{Digests: digests})
}

func (h *Handler) setHoldoutImage(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		writeHoldoutError(w, evalsvc.ErrHoldoutUnavailable)
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	if err := evalsvc.SetHoldoutImage(r.Context(), h.pool, user.ID, chi.URLParam(r, "digest"), r.Method == http.MethodPut); err != nil {
		writeHoldoutError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeHoldoutError(w http.ResponseWriter, err error) {
	var invalid evalholdout.Failure
	switch {
	case errors.Is(err, evalholdout.ErrTooLarge):
		httpx.ErrorReason(w, http.StatusRequestEntityTooLarge, "holdout manifest is too large", err.Error())
	case errors.As(err, &invalid):
		httpx.ErrorReason(w, http.StatusBadRequest, "invalid holdout manifest", invalid.Error())
	case errors.Is(err, evalsvc.ErrHoldoutDisabled), errors.Is(err, evalsvc.ErrHoldoutUnavailable):
		httpx.ErrorReason(w, http.StatusServiceUnavailable, "holdout verification is unavailable", err.Error())
	case errors.Is(err, evalsvc.ErrHoldoutImageDenied), errors.Is(err, evalsvc.ErrHoldoutTeardown):
		httpx.ErrorReason(w, http.StatusConflict, "holdout policy prevents this operation", err.Error())
	case errors.Is(err, evalsvc.ErrHoldoutReupload):
		httpx.ErrorReason(w, http.StatusConflict, "upload the holdout manifest again", err.Error())
	case errors.Is(err, evalsvc.ErrHoldoutAttemptsExhausted):
		httpx.ErrorReason(w, http.StatusConflict, "holdout verification attempt limit reached for this version", err.Error())
	case errors.Is(err, evalsvc.ErrHoldoutPlacementBusy):
		httpx.ErrorReason(w, http.StatusConflict, "holdout placement is busy", err.Error())
	case errors.Is(err, evalsvc.ErrHoldoutIntakePaused):
		httpx.ErrorReason(w, http.StatusConflict, "instance intake is paused", err.Error())
	case errors.Is(err, evalsvc.ErrNotFound), errors.Is(err, evalsvc.ErrInvalidRequest),
		errors.Is(err, evalsvc.ErrStateConflict), errors.Is(err, evalsvc.ErrAdmissionChanged):
		writeEvalError(w, err)
	default:
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}
