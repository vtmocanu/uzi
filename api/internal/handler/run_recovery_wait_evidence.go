package handler

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// overlayRecoveryWaitEvidence adds the diagnostics-only evidence of an adoption-refusal park (issue
// #4918) to the run owner's single-run detail: the closed-set reason and one redacted finding.
// It belongs only on RunDetail's owner branch (never runToDTO, a list, a summary or the Slack card),
// because GetRunForViewer admits admins and an admin who is not the owner sees nothing. It queries
// only while the run is parked with an active-remediation or proof-unknown detail, shows a row only
// for the run's current park episode, and binds the viewer in the query. A lookup error is logged
// with a fixed message and leaves the fields absent: it never fails the run read, and nothing
// decides anything from these fields.
func (h *Handler) overlayRecoveryWaitEvidence(ctx context.Context, viewerID uuid.UUID, run store.Run, dto *apitypes.RunDTO) {
	detail := recoveryWaitDetailDTO(run)
	if run.UserID != viewerID || detail == nil ||
		(*detail != workersvc.RecoveryDetailSecretRemediationActive && *detail != workersvc.RecoveryDetailRemediationProofUnknown) {
		return
	}
	reason, finding, err := h.wsvc.RecoveryWaitEvidenceForOwner(ctx, viewerID, run)
	if err != nil {
		slog.Warn("resolve recovery wait evidence", "run_id", run.ID)
		return
	}
	if reason == "" {
		return
	}
	dto.RecoveryWaitReason = &reason
	dto.RecoveryWaitFinding = finding
}
