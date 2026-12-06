package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretscrub"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const evalArtifactBodyLimit = 4 << 20
const evalPublicationScanProofLimit = 3 + 36 + 1 + 19 + 1 + 64 // v1:<uuid>:<int64>:<sha256>

// Share capacity across listeners and hold it from the first body read through ingest.
var evalArtifactSlots = make(chan struct{}, 4)

var errEvalArtifactReadTimeout = errors.New("eval artifact body read timed out")

type evalArtifactRoute struct {
	db     store.DBTX
	ingest func(context.Context, store.Worker, uuid.UUID, evalsvc.ArtifactUpload) (evalsvc.ArtifactReceipt, error)
}

func (a *evalArtifactRoute) serveHTTP(w http.ResponseWriter, r *http.Request) {
	worker, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	if a == nil {
		httpx.Error(w, http.StatusServiceUnavailable, "eval artifact upload unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, err := decodeEvalArtifactHeaders(r.Header)
	if err == nil {
		err = a.checkClaim(ctx, worker, runID, req.ClaimGeneration)
	}
	if err != nil {
		writeEvalArtifactError(w, runID, err)
		return
	}
	select {
	case evalArtifactSlots <- struct{}{}:
		defer func() { <-evalArtifactSlots }()
	default:
		w.Header().Set("Retry-After", "1")
		httpx.ErrorReason(w, http.StatusServiceUnavailable, "eval artifact uploads are busy", "busy")
		return
	}

	if err := readEvalArtifactBody(w, r, &req); err != nil {
		writeEvalArtifactError(w, runID, err)
		return
	}
	receipt, err := a.ingest(ctx, worker, runID, req)
	if err != nil {
		writeEvalArtifactError(w, runID, err)
		return
	}
	httpx.JSON(w, http.StatusOK, receipt)
}

// Read only eligibility fields. The ingest transaction rechecks authority and
// decides whether a replay matches the frozen digest.
func (a *evalArtifactRoute) checkClaim(ctx context.Context, worker store.Worker, runID uuid.UUID, generation int64) error {
	const query = `-- name: CheckEvalArtifactClaim :one
SELECT r.claim_generation = $4 AND r.claim_generation >= 1 AND
    CASE WHEN t.artifact_receipt_id IS NOT NULL
         THEN t.artifact_worker_id = $3 AND t.artifact_claim_generation = $4
         ELSE e.status = 'running' AND t.status = 'running' AND r.status = 'running'
            AND r.claim_released_at IS NULL AND r.stop_kind IS NULL
            AND r.pause_requested_at IS NULL AND r.credential_switch_requested_at IS NULL
    END
FROM runs r JOIN eval_trials t ON t.run_id = r.id JOIN evals e ON e.id = t.eval_id
WHERE r.id = $1 AND r.user_id = $2 AND e.owner_user_id = $2
    AND r.worker_id = $3 AND r.kind = $5 AND r.repo_id = e.repo_id
    AND r.report_only AND r.issue_iid IS NULL AND t.base_sha = e.base_sha
    AND (r.egress_profile_id IS NOT NULL) = $6`
	if worker.Ephemeral && worker.EphemeralRunID != pgconv.UUID(runID) {
		return evalsvc.ErrNotFound
	}
	var eligible bool
	err := a.db.QueryRow(ctx, query, runID, worker.UserID, worker.ID, generation, runkind.EvalTrial, worker.IsolatedLane).Scan(&eligible)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return evalsvc.ErrNotFound
	case err != nil:
		return err
	case !eligible:
		return evalsvc.ErrStaleClaim
	default:
		return nil
	}
}

func decodeEvalArtifactHeaders(h http.Header) (evalsvc.ArtifactUpload, error) {
	var req evalsvc.ArtifactUpload
	contentType := h.Values("Content-Type")
	if len(contentType) != 1 || contentType[0] != "application/octet-stream" {
		return req, evalsvc.ErrInvalidRequest
	}
	for _, field := range []struct {
		name string
		dst  *int64
	}{
		{"X-Eval-Claim-Generation", &req.ClaimGeneration},
		{"X-Eval-Patch-Size", &req.PatchSize},
		{"X-Eval-Pack-Size", &req.PackSize},
	} {
		values := h.Values(field.name)
		if len(values) != 1 {
			return req, evalsvc.ErrInvalidRequest
		}
		n, err := strconv.ParseUint(values[0], 10, 63)
		if err != nil {
			return req, evalsvc.ErrInvalidRequest
		}
		*field.dst = int64(n)
	}
	if req.ClaimGeneration == 0 {
		return req, evalsvc.ErrInvalidRequest
	}
	if values := h.Values("X-Eval-Outcome"); len(values) != 0 {
		if len(values) != 1 || values[0] != evalsvc.ArtifactDiffTooLarge {
			return req, evalsvc.ErrInvalidRequest
		}
		req.Outcome = values[0]
	}
	// Proof is optional metadata. An unusable header cannot invalidate the local artifact.
	if values := h.Values("X-Eval-Publication-Scan"); len(values) == 1 && len(values[0]) <= evalPublicationScanProofLimit {
		req.PublicationScanProof = values[0]
	}
	oversized := req.PatchSize > evalartifact.MaxPatchBytes || req.PackSize > evalartifact.MaxPackBytes
	for _, field := range []struct {
		name string
		dst  *string
	}{
		{"X-Eval-Base-Sha", &req.BaseSHA},
		{"X-Eval-Head-Sha", &req.HeadSHA},
		{"X-Eval-Tree-Sha", &req.TreeSHA},
		{"X-Eval-Neutral-Sha", &req.NeutralSHA},
	} {
		values := h.Values(field.name)
		if req.Outcome != "" {
			if len(values) != 0 {
				return req, evalsvc.ErrInvalidRequest
			}
			continue
		}
		if len(values) != 1 || values[0] == "" {
			return req, evalsvc.ErrInvalidRequest
		}
		*field.dst = values[0]
	}
	switch {
	case req.Outcome == "" && oversized:
		return req, evalartifact.ErrTooLarge
	case req.Outcome != "" && !oversized:
		return req, evalsvc.ErrInvalidRequest
	default:
		return req, nil
	}
}

func readEvalArtifactBody(w http.ResponseWriter, r *http.Request, req *evalsvc.ArtifactUpload) error {
	var expected int64
	if req.Outcome == "" {
		// The decoder caps each field before they can be added.
		expected = req.PatchSize + req.PackSize
	}
	if r.ContentLength > evalArtifactBodyLimit {
		return evalartifact.ErrTooLarge
	}
	if r.ContentLength >= 0 && r.ContentLength != expected {
		return evalsvc.ErrInvalidRequest
	}
	r.Body = http.MaxBytesReader(w, r.Body, evalArtifactBodyLimit)
	// The extra byte distinguishes exact EOF from trailing data without draining
	// an incorrectly framed request.
	payload, err := io.ReadAll(io.LimitReader(r.Body, expected+1))
	if err != nil {
		var tooLarge *http.MaxBytesError
		var netErr net.Error
		if errors.As(err, &tooLarge) {
			return err
		}
		if errors.As(err, &netErr) && netErr.Timeout() {
			return errEvalArtifactReadTimeout
		}
		return evalsvc.ErrInvalidRequest
	}
	if int64(len(payload)) != expected {
		return evalsvc.ErrInvalidRequest
	}
	if req.Outcome == "" {
		req.Patch = payload[:req.PatchSize:req.PatchSize]
		req.Pack = payload[req.PatchSize:]
	}
	return nil
}

func writeEvalArtifactError(w http.ResponseWriter, runID uuid.UUID, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, evalsvc.ErrNotFound):
		httpx.ErrorReason(w, http.StatusNotFound, "eval trial not found for this worker", evalsvc.ErrNotFound.Error())
	case errors.Is(err, evalsvc.ErrStaleClaim):
		httpx.ErrorReason(w, http.StatusConflict, "eval trial claim is stale", evalsvc.ErrStaleClaim.Error())
	case errors.Is(err, evalsvc.ErrArtifactConflict):
		httpx.ErrorReason(w, http.StatusConflict, "eval artifact conflicts with the trial", evalsvc.ErrArtifactConflict.Error())
	case errors.Is(err, evalsvc.ErrTrialDeadline):
		httpx.ErrorReason(w, http.StatusConflict, "eval trial deadline expired", evalsvc.ErrTrialDeadline.Error())
	case errors.Is(err, evalartifact.ErrTooLarge), errors.As(err, &tooLarge):
		httpx.ErrorReason(w, http.StatusRequestEntityTooLarge, "eval artifact exceeds size limits", "eval_artifact_too_large")
	case errors.Is(err, evalsvc.ErrInvalidRequest), errors.Is(err, evalartifact.ErrInvalid):
		httpx.ErrorReason(w, http.StatusBadRequest, "invalid eval artifact", evalsvc.ErrInvalidRequest.Error())
	case errors.Is(err, errEvalArtifactReadTimeout):
		httpx.Error(w, http.StatusRequestTimeout, "eval artifact upload timed out")
	default:
		slog.Error("eval artifact upload failed", "run_id", runID, "error", secretscrub.Scrub(err.Error()))
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}
