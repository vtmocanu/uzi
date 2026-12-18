package handler

import (
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func (h *Handler) mountEvalRoutes(r chi.Router, forgeLimiter *mw.Limiter) {
	r.Group(func(r chi.Router) {
		r.Use(h.requireUser())
		r.Use(h.requireEvalService)
		r.Post("/evals", h.createEval)
		r.Get("/evals/publication/{repo}", h.getEvalPublicationPolicy)
		r.Put("/evals/publication/{repo}", h.configureEvalPublicationPolicy)
		r.With(forgeLimiter.PerUserMiddleware).Post("/evals/publication/verify-cleanup/{publication-id}", h.verifyEvalPublicationCleanup)
		r.Get("/evals", h.listEvals)
		r.Get("/evals/compare", h.compareEvals)
		r.Put("/evals/weights", h.setEvalWeights)
		r.Get("/evals/{id}/report", h.reportEval)
		r.Post("/evals/{id}/cancel", h.cancelEval)
		r.Post("/evals/{id}/extend", h.extendEval)
		r.Delete("/evals/{id}", h.deleteEval)
		r.Get("/evals/{id}", h.getEval)
		r.Post("/evals/{id}/confirm", h.confirmEval)
		r.Get("/evals/{id}/holdout", h.getEvalHoldout)
		r.Put("/evals/{id}/holdout", h.putEvalHoldout)
		r.Post("/evals/{id}/holdout/verify", h.verifyEvalHoldout)
		r.Get("/evals/{id}/trials/{trial}/patch", h.getEvalPatch)
	})
}

func (h *Handler) requireEvalService(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if h.evalSvc == nil {
			httpx.Error(w, http.StatusServiceUnavailable, "eval service unavailable")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) createEval(w http.ResponseWriter, r *http.Request) {
	var req evalsvc.CreateRequest
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.RespondDecodeError(w, err, "invalid eval request body")
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	view, err := h.evalSvc.Create(r.Context(), user.ID, req)
	writeEvalView(w, http.StatusCreated, view, err)
}

func (h *Handler) getEval(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	view, err := h.evalSvc.Get(r.Context(), user.ID, id)
	writeEvalView(w, http.StatusOK, view, err)
}

func (h *Handler) confirmEval(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	var req struct {
		Revision               int32 `json:"revision"`
		ConfirmGrading         bool  `json:"confirm_grading"`
		ConfirmPairwiseGrading bool  `json:"confirm_pairwise_grading,omitempty"`
		ConfirmCrossGrading    bool  `json:"confirm_cross_grading"`
	}
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.RespondDecodeError(w, err, "invalid eval confirmation body")
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	view, err := h.evalSvc.Confirm(r.Context(), user.ID, id, req.Revision, req.ConfirmGrading, req.ConfirmCrossGrading, req.ConfirmPairwiseGrading)
	if err == nil && view.Status == "draft" {
		httpx.JSON(w, http.StatusConflict, struct {
			evalsvc.View
			Error string `json:"error"`
		}{view, "publication admission changed. Review the refreshed summary before confirming its revision"})
		return
	}
	writeEvalView(w, http.StatusOK, view, err)
}

func (h *Handler) getEvalPatch(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	trialID, ok := httpx.PathUUID(w, r, "trial", "trial")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	patch, err := h.evalSvc.Patch(r.Context(), user.ID, id, trialID)
	if err != nil {
		writeEvalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="trial.patch"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(patch)
}

func (h *Handler) listEvals(w http.ResponseWriter, r *http.Request) {
	user, _ := mw.UserFromContext(r.Context())
	page, err := h.evalSvc.List(r.Context(), user.ID, r.URL.Query().Get("cursor"))
	if err != nil {
		writeEvalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, page)
}

func evalCompareSelector(query url.Values) ([]uuid.UUID, string, bool) {
	ids, hasIDs := query["ids"]
	fingerprints, hasFingerprint := query["fingerprint"]
	if hasIDs == hasFingerprint {
		return nil, "", false
	}
	if hasFingerprint {
		if len(fingerprints) != 1 || len(fingerprints[0]) != 64 {
			return nil, "", false
		}
		if _, err := hex.DecodeString(fingerprints[0]); err != nil {
			return nil, "", false
		}
		return nil, strings.ToLower(fingerprints[0]), true
	}
	if len(ids) != 1 || strings.Count(ids[0], ",") >= 50 {
		return nil, "", false
	}
	values := strings.Split(ids[0], ",")
	parsed := make([]uuid.UUID, 0, len(values))
	seen := make(map[uuid.UUID]bool, len(values))
	for _, value := range values {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil {
			return nil, "", false
		}
		if !seen[id] {
			seen[id] = true
			parsed = append(parsed, id)
		}
	}
	return parsed, "", true
}

func (h *Handler) setEvalWeights(w http.ResponseWriter, r *http.Request) {
	if credential, ok := mw.CLICredentialFromContext(r.Context()); ok && credential.Scope != clitoken.ScopeUser {
		httpx.Error(w, http.StatusForbidden, "eval weights require a user-scoped CLI token")
		return
	}
	var req apitypes.EvalWeightRequest
	if err := httpx.DecodeJSONStrictBounded(r, &req, 1024); err != nil {
		httpx.RespondDecodeError(w, err, "invalid eval weights")
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	if err := h.evalSvc.SetWeights(r.Context(), user.ID, req); err != nil {
		writeEvalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) compareEvals(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	ids, fingerprint, ok := evalCompareSelector(query)
	if err != nil || !ok {
		httpx.Error(w, http.StatusBadRequest, "provide up to 50 eval IDs or one SHA-256 fingerprint")
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	comparison, err := h.evalSvc.Compare(r.Context(), user.ID, ids, fingerprint)
	if err != nil {
		writeEvalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, comparison)
}

func (h *Handler) reportEval(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	report, err := h.evalSvc.Report(r.Context(), user.ID, id)
	if err != nil {
		writeEvalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, report)
}

func (h *Handler) cancelEval(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	view, err := h.evalSvc.Cancel(r.Context(), user.ID, id)
	writeEvalView(w, http.StatusOK, view, err)
}

// extendEval adds seconds to the trial time limit of a running eval's trials. A read-only token cannot write.
func (h *Handler) extendEval(w http.ResponseWriter, r *http.Request) {
	if credential, ok := mw.CLICredentialFromContext(r.Context()); ok && credential.Scope == clitoken.ScopeAdminRO {
		httpx.Error(w, http.StatusForbidden, "read-only credential")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	var req evalsvc.ExtendRequest
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.RespondDecodeError(w, err, "")
			return
		}
		httpx.ErrorReason(w, http.StatusBadRequest, "invalid eval extension body", evalsvc.ErrInvalidRequest.Error())
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	view, err := h.evalSvc.Extend(r.Context(), user.ID, id, req)
	writeEvalView(w, http.StatusOK, view, err)
}

func (h *Handler) deleteEval(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "id", "eval")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	if err := h.evalSvc.Delete(r.Context(), user.ID, id); err != nil {
		writeEvalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeEvalView(w http.ResponseWriter, status int, view evalsvc.View, err error) {
	if err != nil {
		writeEvalError(w, err)
		return
	}
	httpx.JSON(w, status, view)
}

// extendRefusalBody is the 409 body of an eval_extend_* refusal: the standard error and reason envelope, plus
// the limit that refused it and the room it leaves, in seconds, when the refusal has a limit.
type extendRefusalBody struct {
	Error        string `json:"error"`
	Reason       string `json:"reason"`
	LimitSeconds *int64 `json:"limit_seconds,omitempty"`
	RoomSeconds  *int64 `json:"room_seconds,omitempty"`
}

func writeEvalError(w http.ResponseWriter, err error) {
	var refusal *evalsvc.ExtendRefusal
	switch {
	case errors.As(err, &refusal):
		httpx.JSON(w, http.StatusConflict, extendRefusalBody{
			Error: refusal.Message, Reason: refusal.Reason, LimitSeconds: refusal.LimitSeconds, RoomSeconds: refusal.RoomSeconds,
		})
	case errors.Is(err, evalsvc.ErrNotFound):
		httpx.ErrorReason(w, http.StatusNotFound, "eval resource not found", evalsvc.ErrNotFound.Error())
	case errors.Is(err, evalsvc.ErrModelDefaultRequired):
		httpx.ErrorReason(w, http.StatusBadRequest, err.Error(), evalsvc.ErrModelDefaultRequired.Error())
	case errors.Is(err, evalsvc.ErrInvalidRequest):
		httpx.ErrorReason(w, http.StatusBadRequest, err.Error(), evalsvc.ErrInvalidRequest.Error())
	case errors.Is(err, evalsvc.ErrIssueTooLarge):
		httpx.ErrorReason(w, http.StatusBadRequest, "issue is too large to freeze", evalsvc.ErrIssueTooLarge.Error())
	case errors.Is(err, evalsvc.ErrIssueNotOpen):
		httpx.ErrorReason(w, http.StatusConflict, "issue is not open", evalsvc.ErrIssueNotOpen.Error())
	case errors.Is(err, evalsvc.ErrIdempotencyConflict):
		httpx.ErrorReason(w, http.StatusConflict, "idempotency key was already used for a different request", evalsvc.ErrIdempotencyConflict.Error())
	case errors.Is(err, evalsvc.ErrPairedAdmissionDisabled):
		httpx.ErrorReason(w, http.StatusConflict, "paired admission is not enabled on this instance", evalsvc.ErrPairedAdmissionDisabled.Error())
	case errors.Is(err, evalsvc.ErrStateConflict):
		httpx.ErrorReason(w, http.StatusConflict, "eval operation conflicts with its current state", "eval_state_conflict")
	case errors.Is(err, evalsvc.ErrHoldoutTeardown):
		httpx.ErrorReason(w, http.StatusConflict, "holdout cleanup is pending", evalsvc.ErrHoldoutTeardown.Error())
	case errors.Is(err, evalsvc.ErrHoldoutConfirm):
		httpx.ErrorReason(w, http.StatusConflict, "verify that the attached holdout fails on the pinned base before confirming", evalsvc.ErrHoldoutConfirm.Error())
	case errors.Is(err, evalsvc.ErrHoldoutDisabled), errors.Is(err, evalsvc.ErrHoldoutImageDenied):
		httpx.ErrorReason(w, http.StatusConflict, "holdout policy prevents confirmation", err.Error())
	case errors.Is(err, evalsvc.ErrHoldoutReupload):
		httpx.ErrorReason(w, http.StatusConflict, "upload the holdout manifest again", err.Error())
	case errors.Is(err, evalsvc.ErrPublicationPolicyConflict):
		httpx.ErrorReason(w, http.StatusConflict, "eval publication policy revision no longer matches", evalsvc.ErrPublicationPolicyConflict.Error())
	case errors.Is(err, evalsvc.ErrRevisionConflict):
		httpx.ErrorReason(w, http.StatusConflict, "eval revision no longer matches", evalsvc.ErrRevisionConflict.Error())
	case errors.Is(err, evalsvc.ErrAdmissionChanged):
		httpx.ErrorReason(w, http.StatusConflict, "eval admission has changed", evalsvc.ErrAdmissionChanged.Error())
	case errors.Is(store.MapNeverEnabled(err), store.ErrRepoNeverEnabled):
		writeNeverEnabled(w, err)
	case errors.Is(err, evalsvc.ErrCredentialUnavailable):
		httpx.ErrorReason(w, http.StatusUnprocessableEntity, "no usable credential for the selected harness", evalsvc.ErrCredentialUnavailable.Error())
	case errors.Is(err, evalsvc.ErrCredentialBinding):
		httpx.ErrorReason(w, http.StatusUnprocessableEntity, "eval credential binding unavailable", evalsvc.ErrCredentialBinding.Error())
	case errors.Is(err, evalsvc.ErrBaseLookupUnavailable):
		httpx.ErrorReason(w, http.StatusBadGateway, "could not verify the eval base commit", evalsvc.ErrBaseLookupUnavailable.Error())
	default:
		slog.Error("eval request failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

func (h *Handler) getEvalPublicationPolicy(w http.ResponseWriter, r *http.Request) {
	repo, ok := httpx.PathUUID(w, r, "repo", "repository")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	policy, err := h.evalSvc.GetPublicationPolicy(r.Context(), user.ID, repo)
	if err != nil {
		writeEvalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, policy)
}

func (h *Handler) configureEvalPublicationPolicy(w http.ResponseWriter, r *http.Request) {
	if credential, ok := mw.CLICredentialFromContext(r.Context()); ok && credential.Scope != clitoken.ScopeUser {
		httpx.Error(w, http.StatusForbidden, "eval publication policy requires a user-scoped CLI token")
		return
	}
	repo, ok := httpx.PathUUID(w, r, "repo", "repository")
	if !ok {
		return
	}
	var req struct {
		Revision       *int64                             `json:"revision"`
		DraftPREnabled *bool                              `json:"draft_pr_enabled"`
		ExpectedChecks []evalsvc.ExpectedPublicationCheck `json:"expected_checks"`
	}
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.RespondDecodeError(w, err, "invalid eval publication policy")
		return
	}
	if req.Revision == nil || req.DraftPREnabled == nil {
		writeEvalError(w, evalsvc.ErrInvalidRequest)
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	policy, err := h.evalSvc.ConfigurePublicationPolicy(r.Context(), user.ID, repo, *req.Revision, *req.DraftPREnabled, req.ExpectedChecks)
	if err != nil {
		writeEvalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, policy)
}

func (h *Handler) verifyEvalPublicationCleanup(w http.ResponseWriter, r *http.Request) {
	id, ok := httpx.PathUUID(w, r, "publication-id", "publication")
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	err := h.evalSvc.VerifyPublicationCleanup(r.Context(), user.ID, id, h.evalPublicationCredential)
	switch {
	case err == nil:
		httpx.JSON(w, http.StatusOK, map[string]string{"publication_id": id.String(), "stage": "released"})
	case errors.Is(err, pgx.ErrNoRows):
		httpx.Error(w, http.StatusNotFound, "eval publication not found")
	case errors.Is(err, evalsvc.ErrRevisionConflict):
		httpx.Error(w, http.StatusConflict, "eval publication changed during cleanup verification. Retry verification.")
	case errors.Is(err, evalsvc.ErrPublicationCleanupBusy):
		httpx.Error(w, http.StatusTooManyRequests, "eval publication cleanup verification is busy. Retry shortly.")
	case errors.Is(err, evalsvc.ErrPublicationCleanupUnverified):
		httpx.Error(w, http.StatusConflict, "eval publication cleanup could not be verified. Keep the forge connection and investigate the publication ID and ref with your forge administrator or support before retrying.")
	default:
		writeEvalError(w, err)
	}
}
