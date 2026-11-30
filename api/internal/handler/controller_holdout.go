package handler

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
)

const holdoutControllerCapabilityHeader = "X-Uzi-Holdout-Profile"

func (h *Handler) holdoutControllerProfile(w http.ResponseWriter, r *http.Request) (string, bool) {
	values := r.Header.Values(holdoutControllerCapabilityHeader)
	if len(values) != 1 || values[0] != evalsvc.HoldoutPlacementProfile || h.evalSvc == nil {
		httpx.Error(w, http.StatusNotFound, "holdout controller profile unavailable")
		return "", false
	}
	w.Header().Set("Cache-Control", "no-store")
	return values[0], true
}

func (h *Handler) controllerHoldoutWork(w http.ResponseWriter, r *http.Request) {
	profile, ok := h.holdoutControllerProfile(w, r)
	if !ok {
		return
	}
	after := uuid.Nil
	if raw := r.URL.Query().Get("after"); raw != "" {
		var err error
		after, err = uuid.Parse(raw)
		if err != nil || after.String() != raw {
			httpx.Error(w, http.StatusBadRequest, "invalid holdout work cursor")
			return
		}
	}
	work, err := h.evalSvc.ListHoldoutControllerWork(r.Context(), profile, after)
	if err != nil {
		writeHoldoutError(w, err)
		return
	}
	if work == nil {
		work = []evalsvc.HoldoutControllerWork{}
	}
	httpx.JSON(w, http.StatusOK, work)
}

func (h *Handler) controllerHoldoutReserve(w http.ResponseWriter, r *http.Request) {
	profile, ok := h.holdoutControllerProfile(w, r)
	if !ok {
		return
	}
	id, ok := httpx.PathUUID(w, r, "attemptID", "attempt")
	if !ok {
		return
	}
	placement, err := h.evalSvc.ReserveHoldoutPlacement(r.Context(), id, profile)
	if err != nil {
		writeHoldoutError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, placement)
}
