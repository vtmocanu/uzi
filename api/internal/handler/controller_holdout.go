package handler

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
)

const holdoutControllerCapabilityHeader = "X-Uzi-Holdout-Profile"

func (h *Handler) holdoutControllerProfile(w http.ResponseWriter, r *http.Request) (string, bool) {
	values := r.Header.Values(holdoutControllerCapabilityHeader)
	if len(values) != 1 || (values[0] != evalsvc.HoldoutPlacementProfile && values[0] != evalsvc.HoldoutTrialProfile) || h.evalSvc == nil {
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

func (h *Handler) controllerHoldoutProvision(w http.ResponseWriter, r *http.Request) {
	profile, ok := h.holdoutControllerProfile(w, r)
	if !ok {
		return
	}
	attempt, ok := httpx.PathUUID(w, r, "attemptID", "attempt")
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		provision, err := h.evalSvc.LoadHoldoutProvision(evalsvc.WithHoldoutControllerProfile(r.Context(), profile), attempt)
		writeHoldoutControl(w, provision, err)
		return
	}
	var req struct {
		Namespace string `json:"namespace"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid holdout provision request")
		return
	}
	provision, err := h.evalSvc.ReserveHoldoutProvision(r.Context(), attempt, profile, req.Namespace)
	writeHoldoutControl(w, provision, err)
}

func (h *Handler) controllerHoldoutTransition(w http.ResponseWriter, r *http.Request) {
	profile, ok := h.holdoutControllerProfile(w, r)
	if !ok {
		return
	}
	attempt, ok := httpx.PathUUID(w, r, "attemptID", "attempt")
	if !ok {
		return
	}
	var req struct {
		Action      string                           `json:"action"`
		Revision    int64                            `json:"revision"`
		Resource    evalsvc.HoldoutProvisionResource `json:"resource,omitempty"`
		Observation evalsvc.HoldoutCreateObservation `json:"observation,omitempty"`
		Profile     evalsvc.HoldoutProfileEvidence   `json:"profile,omitempty"`
		Cleanup     evalsvc.HoldoutCleanupEvidence   `json:"cleanup,omitempty"`
		PodUID      string                           `json:"pod_uid,omitempty"`
		NodeName    string                           `json:"node_name,omitempty"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid holdout transition request")
		return
	}
	ctx := evalsvc.WithHoldoutControllerProfile(r.Context(), profile)
	var out evalsvc.HoldoutProvision
	var err error
	switch req.Action {
	case "authorize":
		auth, err := h.evalSvc.AuthorizeHoldoutCreate(ctx, attempt, req.Revision, req.Resource)
		writeHoldoutControl(w, auth, err)
		return
	case "observe":
		out, err = h.evalSvc.ObserveHoldoutCreate(ctx, attempt, req.Revision, req.Observation)
	case "bind":
		out, err = h.evalSvc.BindHoldoutPod(ctx, attempt, req.Revision, req.Profile)
	case "stop":
		out, err = h.evalSvc.StopHoldoutProvision(ctx, attempt, req.Revision)
	case "process_stopped":
		out, err = h.evalSvc.RecordHoldoutProcessStopped(ctx, attempt, req.Revision, req.PodUID, req.NodeName)
	case "cleanup":
		out, err = h.evalSvc.AcknowledgeHoldoutCleanup(ctx, attempt, req.Revision, req.Cleanup)
	default:
		err = evalsvc.ErrInvalidRequest
	}
	writeHoldoutControl(w, out, err)
}

func writeHoldoutControl(w http.ResponseWriter, value any, err error) {
	switch {
	case err == nil:
		httpx.JSON(w, http.StatusOK, value)
	case errors.Is(err, evalsvc.ErrHoldoutProvisionUnavailable):
		httpx.Error(w, http.StatusServiceUnavailable, "holdout provision unavailable")
	case errors.Is(err, evalsvc.ErrRevisionConflict):
		httpx.Error(w, http.StatusConflict, "holdout provision revision changed")
	default:
		writeHoldoutError(w, err)
	}
}
