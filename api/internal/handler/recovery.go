package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/recovery"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// recoveryManifestHeader carries the RecoveryUploadManifest as compact JSON on the
// streaming upload request, so the bundle bytes are the pure octet-stream body and the
// manifest never has to be interleaved with them.
const recoveryManifestHeader = "X-Uzi-Recovery-Manifest"

// PRD #1296 M2 handlers (D2/D4/D6/D7). Worker-facing archive ops mount under the worker
// Bearer group (reserve/upload/status/release), authorized by the caller's worker identity
// against the capture's/hold's immutable original_worker_id; owner-facing ops mount under
// the RequireUser /runs group and each resolves ownership through h.wsvc.GetRun (owner-only,
// admin refused) exactly like ListRunInputs, then the recovery service's own owner-scoped
// queries.

// mapRecoveryError writes the HTTP status for a recovery service sentinel that occurred
// BEFORE any response body was written. Each body carries a stable machine-readable
// "reason" beside "error" (issue #1995: the worker classifies upload failures by it); the
// {"error"} envelope is a strict subset, so existing clients are unaffected.
func mapRecoveryError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, recovery.ErrBadRequest):
		httpx.ErrorReason(w, http.StatusBadRequest, "invalid recovery request", "bad_request")
	case errors.Is(err, recovery.ErrNotAuthorized):
		httpx.ErrorReason(w, http.StatusForbidden, "not authorized for this capture", "not_authorized")
	case errors.Is(err, recovery.ErrAmbiguous):
		// PRD #1349 M4: a v1/no-generation worker holds more than one open hold, so the
		// server refuses to guess which generation the capture/release covers. The worker
		// (or owner) must name the exact generation; the holds stay open (fail closed).
		httpx.ErrorReason(w, http.StatusConflict, "ambiguous open custody generation; name the generation", "ambiguous_generation")
	case errors.Is(err, recovery.ErrCaptureNotFound):
		httpx.ErrorReason(w, http.StatusNotFound, "capture not found", "capture_not_found")
	case errors.Is(err, recovery.ErrNotAvailable):
		httpx.ErrorReason(w, http.StatusConflict, "capture is not available", "not_available")
	case errors.Is(err, recovery.ErrOversize):
		httpx.ErrorReason(w, http.StatusRequestEntityTooLarge, "bundle exceeds the maximum size", "oversize")
	case errors.Is(err, recovery.ErrManifestConflict):
		httpx.ErrorReason(w, http.StatusConflict, "a different manifest is already bound for this capture", "manifest_conflict")
	case errors.Is(err, recovery.ErrPrerequisitePinMissing):
		httpx.ErrorReason(w, http.StatusConflict, "the prerequisite closure pin is missing", "prerequisite_pin_missing")
	case errors.Is(err, recovery.ErrPrerequisitePinForeign):
		httpx.ErrorReason(w, http.StatusConflict, "the prerequisite closure pin is foreign", "prerequisite_pin_foreign")
	case errors.Is(err, recovery.ErrPrerequisitePinUnavailable):
		httpx.ErrorReason(w, http.StatusServiceUnavailable, "the prerequisite closure pin is unavailable; retry shortly", "prerequisite_pin_unavailable")
	case errors.Is(err, recovery.ErrQuota):
		httpx.ErrorReason(w, http.StatusInsufficientStorage, "storage quota exceeded", "quota")
	case errors.Is(err, recovery.ErrIntegrity):
		httpx.ErrorReason(w, http.StatusUnprocessableEntity, "archive integrity check failed", "integrity")
	case errors.Is(err, recovery.ErrBusy):
		httpx.ErrorReason(w, http.StatusServiceUnavailable, "too many concurrent transfers; retry shortly", "busy")
	default:
		httpx.ErrorReason(w, http.StatusInternalServerError, "internal error", "internal")
	}
}

// WorkerRecoveryReserve reserves (or idempotently re-reserves) a capture under the run's
// open custody hold held by the authenticated worker.
func (h *Handler) WorkerRecoveryReserve(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req apitypes.RecoveryReserveRequest
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid reserve request")
		return
	}
	// The path {id} is the sole run identity; a body run_id, if present, must match it.
	if req.RunID != "" && req.RunID != runID.String() {
		httpx.Error(w, http.StatusBadRequest, "run id mismatch")
		return
	}
	res, err := h.recovery().Reserve(r.Context(), wkr, runID, req)
	if err != nil {
		mapRecoveryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerRecoveryReconcile atomically fences an unaccepted unavailable archive.
func (h *Handler) WorkerRecoveryReconcile(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	captureID, ok := httpx.PathUUID(w, r, "captureID", "capture")
	if !ok {
		return
	}
	var wire struct {
		apitypes.RecoveryReconcileRequest
		ByteSize *int64 `json:"byte_size"`
	}
	if err := httpx.DecodeJSONStrict(r, &wire); err != nil || wire.ByteSize == nil {
		httpx.Error(w, http.StatusBadRequest, "invalid reconcile request")
		return
	}
	wire.RecoveryReconcileRequest.ByteSize = *wire.ByteSize
	res, err := h.recovery().Reconcile(r.Context(), wkr, runID, captureID, wire.RecoveryReconcileRequest)
	if err != nil {
		mapRecoveryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerRecoveryUpload streams one octet-stream bundle into encrypted chunks and marks the
// capture ready in one transaction. The body is wrapped in http.MaxBytesReader so an
// over-cap body ERRORS (413) rather than being silently truncated.
func (h *Handler) WorkerRecoveryUpload(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	captureID, ok := httpx.PathUUID(w, r, "captureID", "capture")
	if !ok {
		return
	}
	raw := r.Header.Get(recoveryManifestHeader)
	if raw == "" {
		httpx.Error(w, http.StatusBadRequest, "missing recovery manifest header")
		return
	}
	var manifest apitypes.RecoveryUploadManifest
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid recovery manifest header")
		return
	}
	if len(manifest.PrerequisiteShas) != 0 && h.refuseEvalTrial(w, r, wkr, runID, evalArchiveCapture) {
		return
	}
	// Cap the ACTUAL streamed bytes: MaxBytesReader errors past the ceiling (io.LimitReader
	// would truncate). The service also verifies actual length == manifest size + checksum.
	body := http.MaxBytesReader(w, r.Body, h.cfg.RecoveryMaxBundleBytes)
	res, err := h.recovery().Upload(r.Context(), wkr, runID, captureID, manifest, body)
	if err != nil {
		mapRecoveryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerRecoveryStatus returns the worker's by-id status poll of a capture.
func (h *Handler) WorkerRecoveryStatus(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	captureID, ok := httpx.PathUUID(w, r, "captureID", "capture")
	if !ok {
		return
	}
	res, err := h.recovery().Status(r.Context(), wkr, runID, captureID)
	if err != nil {
		mapRecoveryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerListRecoveryHolds returns the caller worker's own open custody holds on the run — the
// post-clone generation-exact inventory (PRD #1349 M1, D3).
func (h *Handler) WorkerListRecoveryHolds(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	if values, requested := r.URL.Query()["generation"]; requested && (slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryHeldPublicationV2) || slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryBindinglessClosedV1)) {
		// The additive read is capability gated, but not governed by the write switch.
		response := apitypes.RecoveryExactHoldsResponse{RunID: runID.String(), Holds: []apitypes.RecoveryHoldDTO{}}
		if len(values) == 1 {
			generation, err := strconv.ParseInt(values[0], 10, 64)
			if err == nil && generation > 0 && strconv.FormatInt(generation, 10) == values[0] {
				response.ExactHold, err = h.recovery().ObserveExactHold(r.Context(), wkr, runID, generation)
				if err != nil {
					mapRecoveryError(w, err)
					return
				}
			}
		}
		if slices.Contains(wkr.ProtocolCapabilities, capability.RecoveryBindinglessClosedV1) {
			// Registration negotiation alone cannot identify an older API instance serving
			// this read during a mixed-version rollout. Echo the explicit guarantee;
			// clients must require both it and the negotiated feature, never JSON shape.
			w.Header().Set("Uzi-Recovery-Observation", capability.RecoveryBindinglessClosedV1)
		}
		httpx.JSON(w, http.StatusOK, response)
		return
	}
	res, err := h.recovery().ListHoldsForWorkerRun(r.Context(), wkr, runID)
	if err != nil {
		mapRecoveryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerSettleRecoveryHold asks the api to release ONE older-generation custody hold on a run
// the caller worker completed, on the api's OWN forge ancestry proof (issue #1582 M1). The body
// carries candidate SHAs only; it is decoded STRICTLY, so any extra field (a worker-asserted
// "ancestry" verdict included) is a 400 and never reaches the service. A malformed SHA or
// generation is a 400; a run of another owner is a 404 (the worker-endpoint convention). Every
// eligibility or proof outcome is a 200 with Outcome released|retained and a bounded Reason.
func (h *Handler) WorkerSettleRecoveryHold(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	holdID, ok := httpx.PathUUID(w, r, "holdID", "hold")
	if !ok {
		return
	}
	var req apitypes.RecoverySettleRequest
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid settle request")
		return
	}
	res, err := h.wsvc.SettlePredecessorHold(r.Context(), wkr, runID, holdID, req)
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrInvalidSettleRequest):
			httpx.Error(w, http.StatusBadRequest, "invalid settle request")
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		default:
			slog.Error("recovery settle", "run", runID.String(), "hold", holdID.String(), "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerSettleRecoveryHoldLive asks the api to release ONE older-generation custody hold while
// the same-worker SUCCESSOR generation of the run is still LIVE (issue #1751 M2), on the api's
// OWN forge proof against the target the successor published (its checkpoint ref or its run
// branch). The body is decoded STRICTLY exactly like WorkerSettleRecoveryHold, with the same
// error mapping: a malformed SHA, generation or target is a 400; a run of another owner is a
// 404; every eligibility or proof outcome is a 200 with Outcome released|retained.
func (h *Handler) WorkerSettleRecoveryHoldLive(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	holdID, ok := httpx.PathUUID(w, r, "holdID", "hold")
	if !ok {
		return
	}
	var req apitypes.RecoveryLiveSettleRequest
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid settle request")
		return
	}
	res, err := h.wsvc.SettlePredecessorHoldLive(r.Context(), wkr, runID, holdID, req)
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrInvalidSettleRequest):
			httpx.Error(w, http.StatusBadRequest, "invalid settle request")
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		default:
			slog.Error("recovery live settle", "run", runID.String(), "hold", holdID.String(), "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerRecoveryRelease releases the caller worker's open custody holds on the run.
func (h *Handler) WorkerRecoveryRelease(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	// PRD #1349 M4: a v2 worker names its exact claim generation in the body so only that
	// generation's hold settles; a v1 worker sends no body (empty → io.EOF → Generation nil
	// → the server resolves a single open hold or, on ambiguity, retains). An empty body is
	// the backward-compatible v1 path, so io.EOF is not an error here.
	var req apitypes.RecoveryReleaseRequest
	if err := httpx.DecodeJSONStrict(r, &req); err != nil && !errors.Is(err, io.EOF) {
		httpx.Error(w, http.StatusBadRequest, "invalid release request")
		return
	}
	isEval, err := evalTrialArchiveRelease(h.q, r.Context(), wkr, runID, req)
	if writeEvalRefusal(w, isEval, err) {
		return
	}
	res, err := h.recovery().Release(r.Context(), wkr, runID, req)
	if err != nil {
		mapRecoveryError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// ListRecoveryArchives returns the owner-scoped recovery summary + captures for a run.
func (h *Handler) ListRecoveryArchives(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	// Owner-or-404, ignoring IsAdmin (mirrors ListRunInputs): an admin viewing a foreign
	// run is refused unless the admin run debug predicate holds (see
	// adminRunDebugForeignRun). GetRun (not GetRunForViewer) is the owner authorization seam.
	ownerID := user.ID
	var (
		debugActor store.User
		debugToken uuid.UUID
		debug      bool
	)
	if _, err := h.wsvc.GetRun(r.Context(), user.ID, runID); err != nil {
		if !errors.Is(err, workersvc.ErrRunNotFound) {
			slog.Error("recovery archives: get run", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		run, actor, tokenID, ok := h.adminRunDebugForeignRun(w, r, runID, "recovery archives")
		if !ok {
			return
		}
		ownerID, debugActor, debugToken, debug = run.UserID, actor, tokenID, true
	}
	summary, err := h.recovery().Summary(r.Context(), ownerID, runID)
	if err != nil {
		slog.Error("recovery archives: summary", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if debug {
		auditRunDebugRead(r, debugActor, debugToken, adminRunDebugRouteArchives, runID, ownerID)
		summary.AdminDebugRead = true
	}
	httpx.JSON(w, http.StatusOK, summary)
}

// DownloadRecoveryArchive streams the decrypted bundle bytes of one owner-owned capture.
func (h *Handler) DownloadRecoveryArchive(w http.ResponseWriter, r *http.Request) {
	svc := h.recovery()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(svc.RequestDeadline()))
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	captureID, ok := httpx.PathUUID(w, r, "captureID", "capture")
	if !ok {
		return
	}
	if _, err := h.wsvc.GetRun(r.Context(), user.ID, runID); err != nil {
		if errors.Is(err, workersvc.ErrRunNotFound) {
			httpx.Error(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("recovery download: get run", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	err := svc.Download(r.Context(), w, user.ID, runID, captureID)
	if err == nil {
		return
	}
	if errors.Is(err, recovery.ErrStreamAborted) {
		// The 200 response already began; the body is incomplete and the client detects
		// the short read. We cannot rewrite the status — only record the abort.
		slog.Error("recovery download aborted mid-stream",
			"run_id", runID.String(), "capture_id", captureID.String(), "user_id", user.ID.String())
		return
	}
	mapRecoveryError(w, err)
}

// DiscardRecoveryArchive marks one owner-owned capture discarded and deletes its bytes.
func (h *Handler) DiscardRecoveryArchive(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	captureID, ok := httpx.PathUUID(w, r, "captureID", "capture")
	if !ok {
		return
	}
	if _, err := h.wsvc.GetRun(r.Context(), user.ID, runID); err != nil {
		if errors.Is(err, workersvc.ErrRunNotFound) {
			httpx.Error(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("recovery discard: get run", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	discarded, err := h.recovery().Discard(r.Context(), user.ID, runID, captureID)
	if errors.Is(err, recovery.ErrCaptureInFreshResume) {
		httpx.Error(w, http.StatusConflict, "fresh_resume_in_progress")
		return
	}
	if err != nil {
		slog.Error("recovery discard", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !discarded {
		httpx.Error(w, http.StatusNotFound, "capture not found")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"discarded": true})
}

// ListRecoveryHolds returns the caller's owner-wide custody holds + aggregate (PRD #1349 M5,
// D7). It is owner-scoped in SQL by the caller's user id (no run scope, no GetRun gate) — the
// board alert and Workers surface read the whole list, and `uzi run recovery` narrows by run
// client-side. Mounted under RequireUser so a session cookie OR a uzc_/uza_ CLI Bearer reach it.
// An optional ?state=open filter (PRD #1371) bounds the list to live custody for the web hot
// poll; absent state returns all rows (the CLI's all-states contract). The aggregate is always
// owner-wide, independent of the filter. Optional ?user=<uuid> or ?run=<uuid> (never both)
// scope the list to another owner or to one run's holds; another owner's data is served only
// when the admin run debug predicate holds, otherwise 404 (see listRecoveryHoldsScoped).
func (h *Handler) ListRecoveryHolds(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	// Bound per consumer (PRD #1371): the web sends ?state=open to drop resolved history from
	// the hot poll; absent state returns all rows (the CLI's all-states contract via
	// `uzi run recovery`). Strict allowlist — anything but absent/open is a 400, so arbitrary
	// state filtering is never exposed.
	openOnly := false
	switch r.URL.Query().Get("state") {
	case "":
	case "open":
		openOnly = true
	default:
		httpx.Error(w, http.StatusBadRequest, "invalid state filter; only 'open' is supported")
		return
	}
	q := r.URL.Query()
	userParam, runParam := q.Get("user"), q.Get("run")
	if userParam != "" && runParam != "" {
		httpx.Error(w, http.StatusBadRequest, "set only one of user or run")
		return
	}
	if userParam == "" && runParam == "" {
		holds, err := h.recovery().ListHoldsForOwner(r.Context(), user.ID, openOnly)
		if err != nil {
			slog.Error("recovery holds: list", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		httpx.JSON(w, http.StatusOK, holds)
		return
	}
	h.listRecoveryHoldsScoped(w, r, user, userParam, runParam, openOnly)
}

// listRecoveryHoldsScoped serves ListRecoveryHolds for a ?user= or ?run= scope (exactly
// one is non-empty). The caller's own user or own run is always allowed and unaudited;
// another owner's holds need the admin run debug predicate and are audited once after the
// read succeeds. Anything the predicate refuses is the same 404 as an unknown id.
func (h *Handler) listRecoveryHoldsScoped(w http.ResponseWriter, r *http.Request, user store.User, userParam, runParam string, openOnly bool) {
	ctx := r.Context()
	owner := user.ID
	var (
		runFilter  string
		debugRun   uuid.UUID
		debugActor store.User
		debugToken uuid.UUID
		debug      bool
	)
	if userParam != "" {
		target, err := uuid.Parse(userParam)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid user id")
			return
		}
		if target != user.ID {
			actor, tokenID, allowed := h.adminRunDebugActor(r)
			if !allowed {
				httpx.Error(w, http.StatusNotFound, "not found")
				return
			}
			if _, err := h.q.GetUserByID(ctx, target); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					httpx.Error(w, http.StatusNotFound, "not found")
					return
				}
				slog.Error("recovery holds: admin debug get user", "error", err)
				httpx.Error(w, http.StatusInternalServerError, "internal error")
				return
			}
			owner, debugActor, debugToken, debug = target, actor, tokenID, true
		}
	} else {
		runID, err := uuid.Parse(runParam)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid run id")
			return
		}
		runFilter = runID.String()
		if _, err := h.wsvc.GetRun(ctx, user.ID, runID); err != nil {
			if !errors.Is(err, workersvc.ErrRunNotFound) {
				slog.Error("recovery holds: get run", "error", err)
				httpx.Error(w, http.StatusInternalServerError, "internal error")
				return
			}
			actor, tokenID, allowed := h.adminRunDebugActor(r)
			if !allowed {
				httpx.Error(w, http.StatusNotFound, "not found")
				return
			}
			run, err := h.wsvc.GetRunForViewer(ctx, actor.ID, true, runID)
			if err != nil {
				if errors.Is(err, workersvc.ErrRunNotFound) {
					httpx.Error(w, http.StatusNotFound, "not found")
					return
				}
				slog.Error("recovery holds: admin debug get run", "error", err)
				httpx.Error(w, http.StatusInternalServerError, "internal error")
				return
			}
			owner, debugRun, debugActor, debugToken, debug = run.UserID, runID, actor, tokenID, true
		}
	}
	holds, err := h.recovery().ListHoldsForOwner(ctx, owner, openOnly)
	if err != nil {
		slog.Error("recovery holds: list", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	holds.OwnerID = owner.String()
	if runFilter != "" {
		kept := make([]apitypes.RecoveryCustodyHoldDTO, 0, len(holds.Holds))
		for _, hold := range holds.Holds {
			if hold.RunID == runFilter {
				kept = append(kept, hold)
			}
		}
		holds.Holds = kept
	}
	if debug {
		if debugRun != uuid.Nil {
			auditHoldsRunDebugRead(r, debugActor, debugToken, adminRunDebugRouteHolds, owner, debugRun)
		} else {
			auditHoldsDebugRead(r, debugActor, debugToken, adminRunDebugRouteHolds, owner)
		}
	}
	httpx.JSON(w, http.StatusOK, holds)
}

// DiscardRecoveryHold discards ONE owner-owned open custody hold (PRD #1349 M5, D7/D9). It is
// the ONE mutating disposition of a held source and the ONLY mutating form of this route:
//  1. ?confirm=discard is validated BEFORE any SQL — a missing/different value is a fail-fast
//     400 with NO mutation, so an accidental DELETE can never destroy a possible only copy.
//  2. run + hold ids are parsed from the path.
//  3. ownership is strict owner-or-404 via h.wsvc.GetRun (admin refused, GetRun not
//     GetRunForViewer), exactly like DiscardRecoveryArchive.
//  4. the service runs the locked discard transaction (SQL re-verifies owner + open state).
//
// An available archive is NEVER deleted here (that is the separate DiscardRecoveryArchive
// choice); a foreign/absent/non-open hold returns {discarded:false} as a 404.
func (h *Handler) DiscardRecoveryHold(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	// D7/D9: the explicit confirmation gate, BEFORE any SQL — this is the only mutating form,
	// so a missing or different value fails fast with no mutation.
	if r.URL.Query().Get("confirm") != "discard" {
		httpx.Error(w, http.StatusBadRequest, "hold discard requires ?confirm=discard")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	holdID, ok := httpx.PathUUID(w, r, "holdID", "hold")
	if !ok {
		return
	}
	// Strict owner-or-404, ignoring IsAdmin (mirrors DiscardRecoveryArchive): an admin acting
	// on a foreign run is refused. GetRun (not GetRunForViewer) is the authorization seam.
	if _, err := h.wsvc.GetRun(r.Context(), user.ID, runID); err != nil {
		if errors.Is(err, workersvc.ErrRunNotFound) {
			httpx.Error(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("recovery hold discard: get run", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	discarded, err := h.recovery().DiscardHold(r.Context(), user.ID, runID, holdID)
	if err != nil {
		slog.Error("recovery hold discard", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !discarded {
		httpx.Error(w, http.StatusNotFound, "custody hold not found")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]bool{"discarded": true})
}

// WorkerRecoveryArchiveRedundancy answers a worker's claim that a completed run's archive is
// already redundant with the published branch (issue #2625). The body is decoded strictly under an
// explicit cap; a malformed claim is a 400, a run or capture of another worker is a retained
// answer, and every proof outcome is a 200 with outcome expired|retained and one bounded reason.
func (h *Handler) WorkerRecoveryArchiveRedundancy(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	captureID, ok := httpx.PathUUID(w, r, "captureID", "capture")
	if !ok {
		return
	}
	var req apitypes.RecoveryArchiveRedundancyRequest
	if err := httpx.DecodeJSONStrictBounded(r, &req, workersvc.RedundancyRequestMaxBytes); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid redundancy request")
		return
	}
	res, err := h.wsvc.ProveArchiveRedundancy(r.Context(), wkr, runID, captureID, req)
	if err != nil {
		if errors.Is(err, workersvc.ErrInvalidRedundancyRequest) {
			httpx.Error(w, http.StatusBadRequest, "invalid redundancy request")
			return
		}
		slog.Error("recovery archive redundancy", "run", runID.String(), "capture", captureID.String(), "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}
