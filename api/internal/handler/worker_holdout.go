package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/jointoken"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func (h *Handler) mountHoldoutWorkerRoutes(r chi.Router) {
	if !h.cfg.WorkerHostingEnabled {
		return
	}
	r.Route("/holdout-worker/{attemptID}", func(r chi.Router) {
		r.Post("/claim", h.holdoutWorkerClaim)
		r.Get("/artifact", h.holdoutWorkerArtifact)
		r.Post("/artifact-verified", h.holdoutWorkerArtifactVerified)
		r.Post("/stage-verified", h.holdoutWorkerStageVerified)
		r.Get("/bundle", h.holdoutWorkerBundle)
		r.Post("/launch", h.holdoutWorkerLaunch)
		r.Post("/result", h.holdoutWorkerResult)
	})
}

func (h *Handler) holdoutWorkerIdentity(w http.ResponseWriter, r *http.Request, fresh bool) (evalsvc.HoldoutCustodyIdentity, bool) {
	w.Header().Set("Cache-Control", "no-store")
	token, ok := jointoken.FromAuthorizationHeader(r.Header.Get("Authorization"))
	if !ok || len(token) > 128 || h.evalSvc == nil || h.pool == nil {
		httpx.Error(w, http.StatusUnauthorized, "holdout worker authentication required")
		return evalsvc.HoldoutCustodyIdentity{}, false
	}
	id, err := uuid.Parse(chi.URLParam(r, "attemptID"))
	runID, runErr := uuid.Parse(r.Header.Get("X-Uzi-Holdout-Run"))
	workerID, workerErr := uuid.Parse(r.Header.Get("X-Uzi-Holdout-Worker"))
	podUID := r.Header.Get("X-Uzi-Holdout-Pod")
	image := r.Header.Get("X-Uzi-Holdout-Image")
	protocol := r.Header.Values("X-Uzi-Holdout-Protocol")
	trial := len(protocol) == 1 && protocol[0] == evalsvc.HoldoutTrialProfile
	if len(protocol) != 0 && !trial {
		httpx.Error(w, http.StatusUnauthorized, "holdout worker authentication required")
		return evalsvc.HoldoutCustodyIdentity{}, false
	}
	var generation int64
	var generationErr error
	if raw := r.Header.Get("X-Uzi-Holdout-Generation"); raw != "" {
		generation, generationErr = strconv.ParseInt(raw, 10, 64)
	}
	if err != nil || runErr != nil || workerErr != nil || generationErr != nil || podUID == "" || len(podUID) > 128 ||
		(fresh && generation != 0) || (!fresh && generation <= 0) {
		httpx.Error(w, http.StatusUnauthorized, "holdout worker authentication required")
		return evalsvc.HoldoutCustodyIdentity{}, false
	}

	hash := sha256.Sum256([]byte(token))
	// Snapshot authentication prevents ordinary tokens and invalid identities
	// from reaching lifecycle locks. Custody is checked again in the locked
	// transaction before issuing or accepting anything.
	var authenticated bool
	err = h.pool.QueryRow(r.Context(), `SELECT EXISTS (
		SELECT 1 FROM eval_holdout_attempts WHERE id=$1 AND run_id=$2 AND worker_id=$3
		  AND pod_uid=$4 AND join_token_hash=$5 AND (trial_id IS NOT NULL)=$6)`, id, runID, workerID, podUID, hash[:], trial).Scan(&authenticated)
	if err != nil {
		httpx.Error(w, http.StatusServiceUnavailable, "holdout worker authentication unavailable")
		return evalsvc.HoldoutCustodyIdentity{}, false
	}
	if !authenticated {
		httpx.Error(w, http.StatusUnauthorized, "holdout worker authentication required")
		return evalsvc.HoldoutCustodyIdentity{}, false
	}
	return evalsvc.HoldoutCustodyIdentity{
		AttemptID: id, RunID: runID, WorkerID: workerID, PodUID: podUID,
		JoinTokenHash: hash, ImageDigest: image, ClaimGeneration: generation, Trial: trial,
	}, true
}

func (h *Handler) holdoutWorkerClaim(w http.ResponseWriter, r *http.Request) {
	id, ok := h.holdoutWorkerIdentity(w, r, true)
	if !ok {
		return
	}
	claim, err := h.evalSvc.ClaimHoldout(r.Context(), id)
	if err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	if id.Trial {
		httpx.JSON(w, http.StatusOK, claim)
		return
	}
	source, err := h.holdoutSource(r.Context(), h.q, claim.RunID)
	if err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, struct {
		evalsvc.HoldoutClaim
		Source holdoutFetchSource `json:"source"`
	}{HoldoutClaim: claim, Source: source})
}

type holdoutFetchSource struct {
	RepoURL       string `json:"repo_url"`
	Authorization string `json:"authorization"`
}

// Resolve only the registered repository behind this committed claim. The
// acquisition helper accepts HTTPS and rejects redirects.
func (h *Handler) holdoutSource(ctx context.Context, q *store.Queries, runID uuid.UUID) (holdoutFetchSource, error) {
	rc, err := q.GetRunClaimContext(ctx, runID)
	if err != nil || h.box == nil || !h.cfg.ForgeBaseURLAllowed(rc.BaseUrl) {
		return holdoutFetchSource{}, evalsvc.ErrHoldoutUnavailable
	}
	base, baseErr := url.Parse(rc.BaseUrl)
	repo, repoErr := url.Parse(rc.RepoWebUrl)
	if baseErr != nil || repoErr != nil || repo.Scheme != "https" || base.Scheme != "https" ||
		!strings.EqualFold(repo.Host, base.Host) || repo.User != nil || repo.RawQuery != "" ||
		repo.ForceQuery || repo.Fragment != "" || path.Clean(repo.Path) != repo.Path ||
		!strings.HasPrefix(repo.Path, strings.TrimSuffix(base.Path, "/")+"/") ||
		rc.BotUsername == "" || strings.Contains(rc.BotUsername, ":") {
		return holdoutFetchSource{}, evalsvc.ErrHoldoutUnavailable
	}
	pat, err := h.box.Open(rc.TokenCiphertext)
	if err != nil || len(pat) == 0 {
		return holdoutFetchSource{}, evalsvc.ErrHoldoutUnavailable
	}
	repo.Path += ".git"
	repo.RawPath = ""
	return holdoutFetchSource{
		RepoURL:       repo.String(),
		Authorization: "Basic " + base64.StdEncoding.EncodeToString([]byte(rc.BotUsername+":"+string(pat))),
	}, nil
}

func (h *Handler) holdoutWorkerBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := h.holdoutWorkerIdentity(w, r, false)
	if !ok {
		return
	}
	plain, err := h.evalSvc.ReleaseHoldoutBundle(r.Context(), id, h.box)
	if err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(plain)
}

func (h *Handler) holdoutWorkerLaunch(w http.ResponseWriter, r *http.Request) {
	id, ok := h.holdoutWorkerIdentity(w, r, false)
	if !ok {
		return
	}
	if id.Trial {
		image, err := h.evalSvc.ReserveTrialHoldoutLaunch(r.Context(), id)
		if err != nil {
			writeHoldoutWorkerError(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, struct {
			LocalImageID string `json:"local_image_id"`
		}{LocalImageID: image})
		return
	}
	if err := h.evalSvc.ReserveHoldoutLaunch(r.Context(), id); err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) holdoutWorkerResult(w http.ResponseWriter, r *http.Request) {
	id, ok := h.holdoutWorkerIdentity(w, r, false)
	if !ok {
		return
	}
	var result struct {
		evalsvc.HoldoutVerificationResult
		ElapsedMS *int32 `json:"elapsed_ms"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := httpx.DecodeJSONStrict(r, &result); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.Error(w, http.StatusRequestEntityTooLarge, "holdout result exceeds size limit")
		} else {
			httpx.Error(w, http.StatusBadRequest, "invalid holdout result")
		}
		return
	}
	if result.ElapsedMS == nil {
		httpx.Error(w, http.StatusBadRequest, "holdout result requires elapsed time")
		return
	}
	result.HoldoutVerificationResult.ElapsedMS = *result.ElapsedMS
	finish := h.evalSvc.FinishHoldoutVerification
	if id.Trial {
		finish = h.evalSvc.FinishTrialHoldout
	}
	if err := finish(r.Context(), id, result.HoldoutVerificationResult); err != nil {
		writeHoldoutWorkerError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeHoldoutWorkerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, evalsvc.ErrInvalidRequest):
		httpx.Error(w, http.StatusBadRequest, "invalid holdout worker request")
	case errors.Is(err, evalsvc.ErrHoldoutDisabled), errors.Is(err, evalsvc.ErrHoldoutUnavailable):
		httpx.Error(w, http.StatusServiceUnavailable, "holdout worker operation unavailable")
	case errors.Is(err, evalsvc.ErrHoldoutIntakePaused):
		httpx.ErrorReason(w, http.StatusConflict, "instance intake is paused", "instance_intake_paused")
	case errors.Is(err, evalsvc.ErrHoldoutPlacementBusy):
		httpx.ErrorReason(w, http.StatusConflict, "holdout placement is busy", "holdout_placement_busy")
	default:
		httpx.Error(w, http.StatusConflict, "holdout custody refused")
	}
}
