package handler

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func (h *Handler) holdoutWorkerArtifact(w http.ResponseWriter, r *http.Request) {
	id, ok := h.holdoutWorkerIdentity(w, r, false)
	if !ok {
		return
	}
	var source holdoutFetchSource
	patch, err := h.evalSvc.FetchTrialHoldoutArtifact(r.Context(), id, func(ctx context.Context, q *store.Queries, run uuid.UUID) error {
		var sourceErr error
		source, sourceErr = h.holdoutSource(ctx, q, run)
		return sourceErr
	})
	if err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Uzi-Holdout-Repo", source.RepoURL)
	w.Header().Set("X-Uzi-Holdout-Authorization", source.Authorization)
	_, _ = w.Write(patch)
}

func (h *Handler) holdoutWorkerArtifactVerified(w http.ResponseWriter, r *http.Request) {
	h.holdoutWorkerStageProof(w, r, false)
}

func (h *Handler) holdoutWorkerStageVerified(w http.ResponseWriter, r *http.Request) {
	h.holdoutWorkerStageProof(w, r, true)
}

func (h *Handler) holdoutWorkerStageProof(w http.ResponseWriter, r *http.Request, stage bool) {
	id, ok := h.holdoutWorkerIdentity(w, r, false)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var proof evalsvc.TrialHoldoutProof
	if err := httpx.DecodeJSONStrict(r, &proof); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid holdout proof")
		return
	}
	if err := h.evalSvc.VerifyTrialHoldoutStage(r.Context(), id, proof, stage); err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
