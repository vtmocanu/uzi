package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4158: the retained same-gate handoff.
//
// A worker that reclaims a run parked at its plan gate may re-present that exact gate instead of
// planning again, but only when the server proves the re-present is a plain retain. Three additive,
// capability-gated (gate_retainable_v1) pieces carry that proof:
//
//   - the claim field resume_gate_retainable (gateRetainable, below);
//   - the opt-in `running` fence require_no_switch_pending: refused while a credential switch is
//     pending for the claim (ErrRunningSwitchPending);
//   - the opt-in re-present fence require_claimed_source: refused unless the locked row is still
//     claimed or awaiting_approval (ErrRepresentSourceNotClaimed) and unless the report classifies as
//     a retain of the stored gate (ErrRepresentNotRetainable).
//
// Every refusal is its own sentinel and never wraps an ErrGatePresentation* error, so
// GatePresentationRefusalReason never maps it and no refusal accounting runs.

// Refusal sentinels. The handler maps each to 409 {run, reason} through RepresentRefusalReason.
var (
	ErrRunningSwitchPending      = errors.New("a credential switch is pending for this claim")
	ErrRepresentSourceNotClaimed = errors.New("the gate re-present source is no longer claimed")
	ErrRepresentNotRetainable    = errors.New("the gate re-present is not a retain of the stored gate")
)

// RepresentRefusalReason maps a retained-handoff refusal to its 409 reason token.
func RepresentRefusalReason(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrRunningSwitchPending):
		return "running_switch_pending", true
	case errors.Is(err, ErrRepresentSourceNotClaimed):
		return "represent_source_not_claimed", true
	case errors.Is(err, ErrRepresentNotRetainable):
		return "represent_not_retainable", true
	default:
		return "", false
	}
}

// validateGateRetainableShape is the up-front shape check of the two opt-in flags.
func validateGateRetainableShape(req StateRequest) error {
	if req.RequireNoSwitchPending && (req.State != "running" || req.ClaimGeneration == nil || *req.ClaimGeneration <= 0) {
		return fmt.Errorf("%w: require_no_switch_pending requires running and positive claim_generation", ErrInvalidState)
	}
	if req.RequireClaimedSource {
		if req.State != "awaiting_approval" || req.ClaimGeneration == nil || *req.ClaimGeneration <= 0 || req.PresentationID == nil {
			return fmt.Errorf("%w: require_claimed_source requires awaiting_approval, positive claim_generation and presentation_id", ErrInvalidState)
		}
		if req.AdoptGateRevision != nil || req.ExpectedGateRevision != nil || req.RevisionInputID != nil {
			return fmt.Errorf("%w: require_claimed_source forbids adopt_gate_revision, expected_gate_revision and revision_input_id", ErrInvalidState)
		}
	}
	return nil
}

// gateReportFieldsFromApproval is what one awaiting_approval report contributes to the presented
// payload: the single construction both the live report and the claim's retainable derivation use.
// It reads approvalParams, not the pre-bind inferred values: for a gated run
// bindGatedAwaitingApproval rewrote them, and SetRunAwaitingApproval writes those, so the presented
// payload must describe the same requirements.
func gateReportFieldsFromApproval(p store.SetRunAwaitingApprovalParams, req StateRequest, semantic *apitypes.SemanticGatePresentation, witnessWorker *uuid.UUID) gateReportFields {
	var witnessGeneration *int64
	if witnessWorker != nil {
		witnessGeneration = req.ClaimGeneration
	}
	return gateReportFields{
		semantic:               semantic,
		checkpointWitness:      req.GateCheckpointWitness,
		witnessWorkerID:        witnessWorker,
		witnessClaimGeneration: witnessGeneration,
		planMd:                 p.PlanMd,
		milestones:             p.MilestonesCandidate,
		milestonesReported:     req.Milestones != nil,
		caps:                   p.InferredCapabilities,
		tools:                  p.InferredTools,
		sizeClass:              p.SizeClass,
	}
}

// gateCandidateMilestones is the milestone list an awaiting_approval gate resume delivers: the
// stored candidate when it decodes and validates (including []), else nil. decodeErr is set only
// for an undecodable candidate.
func gateCandidateMilestones(run store.Run) (ms []Milestone, decodeErr error) {
	if len(run.MilestonesCandidate) == 0 {
		return nil, nil
	}
	cand, err := DecodeMilestones(run.MilestonesCandidate)
	if err != nil {
		return nil, err
	}
	if _, valid := validateMilestones(cand); !valid {
		return nil, nil
	}
	return cand, nil
}

// gateRetainableReader is the single read gateRetainable makes.
type gateRetainableReader interface {
	GetRunGatePresentationRevision(ctx context.Context, arg store.GetRunGatePresentationRevisionParams) (int64, error)
}

// noReadGateStore is the Store classifyGateReport receives from gateRetainable. A report naming
// the current presentation id classifies without reading, so any read means the id was not the
// current one, which is not a retain.
type noReadGateStore struct{ Store }

func (noReadGateStore) RunGatePresentationExists(context.Context, store.RunGatePresentationExistsParams) (bool, error) {
	return false, errors.New("gate retainable derivation reads nothing beyond the presentation revision")
}

// handoffGateReport is the Go mirror of the report the worker's retained handoff sends for a gate
// resume claim: plan_md, the delivered milestones (when the claim carried a list), the persisted
// presentation id, and the requirement fields of agent presentedReportFields (size_class,
// required_capabilities, required_tools, each only when non-empty). It carries no candidate_digest,
// witness or revise count, and no adopt_gate_revision.
func handoffGateReport(run store.Run, payload *ClaimPayload, id uuid.UUID) StateRequest {
	gen := run.ClaimGeneration
	req := StateRequest{State: "awaiting_approval", PlanMd: payload.PlanMd, PresentationID: &id, ClaimGeneration: &gen}
	if payload.Milestones != nil {
		ms := payload.Milestones
		req.Milestones = &ms
	}
	if p := payload.ResumeGatePresented; p != nil {
		if p.SizeClass != nil && *p.SizeClass != "" {
			size := *p.SizeClass
			req.SizeClass = &size
		}
		if len(p.RequiredCapabilities) > 0 {
			caps := slices.Clone(p.RequiredCapabilities)
			req.RequiredCapabilities = &caps
		}
		if len(p.RequiredTools) > 0 {
			tools := slices.Clone(p.RequiredTools)
			req.RequiredTools = &tools
		}
	}
	if req.RequiredCapabilities != nil {
		// The same policy setStateWithTx applies before it builds the approval parameters.
		caps := applyInferredCapabilityPolicy(run, *req.RequiredCapabilities)
		req.RequiredCapabilities = &caps
	}
	return req
}

func canonicalMilestoneList(ms []Milestone) (json.RawMessage, error) {
	if ms == nil {
		return canonicalRawJSON(nil)
	}
	raw, err := json.Marshal(ms)
	if err != nil {
		return nil, err
	}
	return canonicalRawJSON(raw)
}

// gateRetainable reports whether the claim's gate resume may be re-presented as a plain retain.
// It is true only on positive proof of every condition below, derived from the run row and the
// payload being delivered; (false, nil) is a negative proof and (false, err) an unreadable one.
// The caller treats both as false and never fails the claim on it.
//
//   - the row and the payload agree on an awaiting_approval gate resume at a positive revision
//     with a persisted presentation id, for an unapproved, non-autopilot, non-seeded plan;
//   - the stored snapshot is complete (a plan_md), its canonical digest equals the stored non-empty
//     digest, and the presentation id was published at exactly the stored revision;
//   - the snapshot carries no witness, no revise count and no semantic presentation, and the
//     payload carries no semantic enrollment;
//   - the delivered plan_md, milestones and presented requirements equal the snapshot, and the
//     plan_md and milestones also equal the row's own columns, so no mutable-row rewrite is mixed in;
//   - the real classifier, run on the report the worker's handoff sends, answers retain.
func gateRetainable(ctx context.Context, q gateRetainableReader, run store.Run, payload *ClaimPayload) (bool, error) {
	if payload == nil || payload.ResumePhase != "awaiting_approval" || payload.PlanApproved ||
		run.AutoApprove || run.PlanSource == planSourceSeeded ||
		resumePhaseFor(run, payload.PlanApproved) != "awaiting_approval" {
		return false, nil
	}
	if payload.SemanticPlanning != nil {
		return false, nil
	}
	if run.GateRevision <= 0 || payload.ResumeGateRevision != run.GateRevision ||
		!run.GatePresentationID.Valid || payload.ResumeGatePresentationID == nil ||
		uuid.UUID(run.GatePresentationID.Bytes) != *payload.ResumeGatePresentationID {
		return false, nil
	}
	id := *payload.ResumeGatePresentationID
	snap, ok, err := decodeGatePresentedPayload(run.GatePresentedPayload)
	if err != nil {
		return false, err
	}
	if !ok || snap.PlanMd == nil {
		return false, nil // no snapshot, JSON null, {} or an incomplete one
	}
	if snap.Semantic != nil || snap.CheckpointWitness != nil || snap.WitnessWorkerID != nil ||
		snap.WitnessClaimGeneration != nil || snap.ReviseCount != nil {
		return false, nil
	}
	_, sum, err := snap.digest()
	if err != nil {
		return false, err
	}
	if len(run.GatePayloadDigest) == 0 || !bytes.Equal(sum, run.GatePayloadDigest) {
		return false, nil
	}
	rev, err := q.GetRunGatePresentationRevision(ctx, store.GetRunGatePresentationRevisionParams{RunID: run.ID, PresentationID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // an unpublished id is a plain negative
	}
	if err != nil {
		return false, err
	}
	if rev != run.GateRevision {
		return false, nil
	}
	rowPlan := textPtr(run.PlanMd)
	if payload.PlanMd == nil || rowPlan == nil || *payload.PlanMd != *snap.PlanMd || *rowPlan != *snap.PlanMd {
		return false, nil
	}
	rowMilestones, err := gateCandidateMilestones(run)
	if err != nil {
		return false, err
	}
	want, err := canonicalRawJSON(snap.Milestones)
	if err != nil {
		return false, err
	}
	for _, ms := range [][]Milestone{payload.Milestones, rowMilestones} {
		got, err := canonicalMilestoneList(ms)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(got, want) {
			return false, nil
		}
	}
	if payload.ResumeGatePresented == nil || !reflect.DeepEqual(payload.ResumeGatePresented, snap.requirements()) {
		return false, nil
	}

	req := handoffGateReport(run, payload, id)
	params := store.SetRunAwaitingApprovalParams{
		PlanMd:              stripNULParam(req.PlanMd),
		MilestonesCandidate: reportPlanMilestonesParam(run, req),
	}
	params.InferredCapabilities, params.InferredTools, params.SizeClass = inferredRequirementParams(req)
	decision, err := classifyGateReport(ctx, noReadGateStore{}, run, req, gateReportFieldsFromApproval(params, req, nil, nil))
	if err != nil {
		return false, err
	}
	return decision.refusal == nil && decision.class == gateClassRetain, nil
}

// provisionalGateRetainable is the claim assembly's value, set on the payload of a worker that
// advertises gate_retainable_v1. Any error is false, logged, and never fails the claim. It is only
// provisional: finishRunClaimTx recomputes it from the locked row.
func (s *Service) provisionalGateRetainable(ctx context.Context, wkr store.Worker, run store.Run, payload *ClaimPayload) {
	if !slices.Contains(wkr.ProtocolCapabilities, capability.GateRetainableV1) {
		return
	}
	retainable, err := gateRetainable(ctx, s.q, run, payload)
	if err != nil {
		slog.Warn("workersvc: gate retainable derivation", "run_id", run.ID, "error", err)
		retainable = false
	}
	payload.ResumeGateRetainable = &retainable
}
