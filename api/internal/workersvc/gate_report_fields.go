package workersvc

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// awaitingApprovalGate is what one awaiting_approval report contributes before the gate
// classification: the SetRunAwaitingApproval parameters (already bound for a gated lane), the
// semantic presentation the report resolved, and the presented-payload inputs describing exactly
// what those parameters write. The witness fields of fields are left for the caller.
type awaitingApprovalGate struct {
	params   store.SetRunAwaitingApprovalParams
	semantic *apitypes.SemanticGatePresentation
	fields   gateReportFields
}

// awaitingApprovalGateFields builds an awaiting_approval report's write parameters and its
// presented-payload inputs against the locked run row. It is the extraction of setStateWithTx's
// awaiting_approval arm, shared by the live report and the retained-handoff claim probe (issue
// #4158) so the probe classifies the byte-identical inputs the live report would. It writes nothing.
func awaitingApprovalGateFields(ctx context.Context, q Store, owned store.Run, wkr store.Worker, req StateRequest, stateClaimGeneration *int64, sessionID pgtype.Text, runID uuid.UUID) (awaitingApprovalGate, error) {
	// PRD #84 M4 4b: the plan-time INFERRED requirement set also rides this report. Each array is a
	// tri-state pointer, see inferredRequirementParams.
	inferredCaps, inferredTools, sizeClass := inferredRequirementParams(req)
	approvalParams := store.SetRunAwaitingApprovalParams{
		PlanCrossCheckGateReason:  pgconv.TextPtr(req.PlanCrossCheckGateReason),
		PlanCrossCheckDiffRefusal: pgconv.TextOrNull(req.PlanCrossCheckDiffRefusal),
		ClaimGeneration:           pgconv.Int8Ptr(stateClaimGeneration),
		PlanMd:                    stripNULParam(req.PlanMd), SessionID: sessionID, ID: runID, WorkerID: pgconv.UUID(wkr.ID),
		// Issue #1626: an interlocked run's FIRST plan-bearing report with no milestones is the
		// explicit `[]` (planMilestonesParam), so the approve freeze builds a criteria:[]
		// contract. `owned` predates this report's plan_md write, which is what lets
		// planMilestonesParam tell a first report (stored plan_md NULL) from a later one. A
		// milestone-less re-presentation of the SAME plan (a gate reclaim) keeps a stored
		// candidate unchanged, a revise round with a DIFFERENT plan and no milestones resets a
		// non-empty candidate to `[]` (no superseded criteria freeze), and after a REJECTED list
		// (stored candidate NULL beside a stored plan_md) it stays NULL: nothing freezes and the
		// run holds at finalize.
		MilestonesCandidate:         reportPlanMilestonesParam(owned, req),
		InferredCapabilities:        inferredCaps,
		CapabilityInferenceEvidence: capabilityEvidenceParam(req),
		InferredTools:               inferredTools,
		SizeClass:                   sizeClass,
		PlanChangedFiles:            planChangedFilesParam(req.PlanChangedFiles),
	}
	var semanticPresentation *apitypes.SemanticGatePresentation
	if txq, ok := q.(*store.Queries); ok {
		var err error
		semanticPresentation, err = semanticGateReport(ctx, txq, owned, req)
		if err != nil {
			return awaitingApprovalGate{}, err
		}
	}
	if owned.PlanCrossCheckGated {
		// PRD #3708: set only after validation. The digest binds a "passed" gate to the
		// exact candidate the checker approved; both are inputs, never grants.
		approvalParams.ServerGateReason = gatedServerGateReason(owned, wkr, req)
		bindGatedAwaitingApproval(owned, req, semanticPresentation != nil, &approvalParams)
	}
	return awaitingApprovalGate{
		params:   approvalParams,
		semantic: semanticPresentation,
		fields: gateReportFields{
			semantic:           semanticPresentation,
			planMd:             approvalParams.PlanMd,
			milestones:         approvalParams.MilestonesCandidate,
			milestonesReported: req.Milestones != nil,
			// approvalParams, not the pre-bind inferred values: for a gated run
			// bindGatedAwaitingApproval rewrote them, and SetRunAwaitingApproval writes
			// those, so the presented payload must describe the same requirements.
			caps:      approvalParams.InferredCapabilities,
			tools:     approvalParams.InferredTools,
			sizeClass: approvalParams.SizeClass,
		},
	}, nil
}
