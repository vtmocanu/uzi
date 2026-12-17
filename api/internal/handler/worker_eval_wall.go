package handler

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// maxEvalWallAckBodyBytes bounds the acknowledgement: a generation, a nonce and two RFC3339 times.
const maxEvalWallAckBodyBytes = 4 << 10

// writeEvalWallError answers a failed eval-wall call. A held claim the worker no longer has, whatever the cause
// (superseded or released generation, another worker's run or token, a stale registration, a run that is not an
// eval trial, a trial that is not running or never stamped), is 409 stale_claim: the worker stops arming and
// acknowledging for that claim. A malformed request or an impossible deadline is a 400 with its own reason.
func writeEvalWallError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workersvc.ErrStaleClaim):
		httpx.ErrorReason(w, http.StatusConflict, "eval wall claim is stale", "stale_claim")
	case errors.Is(err, workersvc.ErrEvalWallGenerationInvalid):
		httpx.ErrorReason(w, http.StatusBadRequest, "positive claim_generation required", "claim_generation_required")
	case errors.Is(err, workersvc.ErrEvalWallDeadlineInvalid):
		httpx.ErrorReason(w, http.StatusBadRequest, "deadline must be an RFC3339 time", "invalid_deadline")
	case errors.Is(err, workersvc.ErrEvalWallDeadlineLate):
		httpx.ErrorReason(w, http.StatusBadRequest, "deadline is later than the trial's current deadline", "deadline_later_than_current")
	case errors.Is(err, workersvc.ErrEvalWallRefusedOrder):
		httpx.ErrorReason(w, http.StatusBadRequest, "refused_deadline_at must be later than armed_deadline_at", "refused_not_after_armed")
	default:
		slog.Error("worker eval wall", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

// WorkerRunEvalWallGet is GET /api/worker/runs/{id}/eval-wall?claim_generation=N&register_nonce=R (issue #5142):
// the worker's read of its eval trial's current wall deadline.
//
// 200 {"deadline_at": "<RFC3339Nano UTC>", "claim_generation": N, "ack_requested": <bool>} for a held, stamped
// eval trial claim of this worker at generation N; deadline_at is byte-identical to the claim payload's
// eval_trial.wall_deadline_at for the same instant, so the worker echoes it back as armed_deadline_at.
// ack_requested is true while an owner extension is waiting for this claim's acknowledgement. 409
// {"error", "reason":"stale_claim"} for anything else; 400 for a missing or non-positive claim_generation. The
// read takes no lock.
func (h *Handler) WorkerRunEvalWallGet(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	generation, err := strconv.ParseInt(r.URL.Query().Get("claim_generation"), 10, 64)
	if err != nil || generation <= 0 {
		httpx.ErrorReason(w, http.StatusBadRequest, "positive claim_generation required", "claim_generation_required")
		return
	}
	state, err := h.wsvc.ReadEvalWall(r.Context(), wkr, runID, generation, r.URL.Query().Get("register_nonce"))
	if err != nil {
		writeEvalWallError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, state)
}

// WorkerRunEvalWallAck is POST /api/worker/runs/{id}/eval-wall (issue #5142): the worker reports the deadline it
// armed and, when it declined a later one, the deadline it refused.
//
// Body (strict, unknown fields refused): {"claim_generation": N, "register_nonce": "R",
// "armed_deadline_at": "<the exact deadline_at string it read>", "refused_deadline_at": "<optional>"}.
// 204 with no body on success (a replay changes nothing); 409 {"error", "reason":"stale_claim"} for a claim the
// worker no longer holds; 400 for a malformed body, an armed or refused deadline later than the trial's current
// one, or a refused deadline that is not later than the armed one.
func (h *Handler) WorkerRunEvalWallAck(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var body workersvc.EvalWallAckRequest
	if err := httpx.DecodeJSONStrictBounded(r, &body, maxEvalWallAckBodyBytes); err != nil {
		httpx.RespondDecodeError(w, err, "invalid request body")
		return
	}
	if err := h.wsvc.AckEvalWall(r.Context(), wkr, runID, body); err != nil {
		writeEvalWallError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
