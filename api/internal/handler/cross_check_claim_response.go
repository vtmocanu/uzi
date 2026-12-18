package handler

import (
	"log/slog"
	"net/http"

	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Bound the checker body by its decoded kind before adding the transport marker.
// The service also checks this envelope before its fenced claim delivery commits.
func writeWorkerRunClaim(w http.ResponseWriter, payload *workersvc.ClaimPayload) {
	if payload != nil && payload.Kind != runkind.CrossCheck {
		httpx.JSON(w, http.StatusOK, payload)
		return
	}
	raw, leadKindOmitted, err := workersvc.MarshalCrossCheckClaimReport(payload)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "checker claim refused")
		return
	}
	if leadKindOmitted {
		// Only this response path reports the omission; the validation marshals stay silent.
		// Run ids, stage and a fixed reason only: never claim, candidate, issue or steering text.
		slog.Warn("cross-check claim encoded without lead_kind",
			"lead_run_id", payload.CrossCheck.LeadRunID, "checker_run_id", payload.RunID,
			"stage", payload.CrossCheck.Stage, "reason", "claim_size_limit")
	}
	if payload.CrossCheck.CandidateIdentityVersion == "semantic_v1" {
		w.Header().Set("X-Uzi-Candidate-Identity-Version", "semantic_v1")
	}
	if payload.CrossCheckOwnerSteering != nil {
		w.Header().Set("X-Uzi-Owner-Steering", "v1")
	}
	w.Header().Set("X-Uzi-Claim-Kind", "cross_check")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(raw); err != nil {
		// The response may already be committed. Never log its credential envelope.
		slog.Error("write checker claim response", "error", err)
	}
}
