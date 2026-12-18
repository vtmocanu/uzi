package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4158: the retained same-gate handoff.
//
// A Claude lead reclaimed at a cross-checked human gate re-presents the SAME gate at the SAME
// revision while its claim is still `claimed`, then reports `running` only after a durable
// approval. Three server pieces back it, all negotiated by retained_gate_handoff_v1:
//
//   - S1  the claim field resume_gate_retainable: a server-proven fact that the gate is retainable.
//   - S2  require_no_switch_pending on the `running` report: a locked fence refusing a running
//     transition while a credential-switch stamp is pending at the claim's generation.
//   - S3  require_claimed_source on the awaiting_approval report: a retain-only fence that admits
//     the re-presentation only from `claimed` (or as the exact lost-ACK retry from the gate it
//     already re-presented), and refuses everything else with no write and no refusal count.

var (
	// ErrRetainedHandoffShape answers a flagged report whose key or field set is not exactly the
	// handoff's, or a flag sent by a worker that did not negotiate the capability (400).
	ErrRetainedHandoffShape = errors.New("retained handoff report shape is invalid")
	// ErrRunningSwitchPending answers a flagged `running` report refused because a credential
	// switch is pending at the claim's generation (409 switch_pending). Nothing was written.
	ErrRunningSwitchPending = errors.New("a credential switch is pending")
	// ErrRetainedHandoffRefused answers a flagged awaiting_approval report the retain-only fence
	// refused (409 retained_handoff_refused). Nothing was written and no refusal was counted.
	ErrRetainedHandoffRefused = errors.New("retained handoff refused")
)

// RetainedHandoffRefusalReason maps a handoff refusal to its 409 reason token.
func RetainedHandoffRefusalReason(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrRunningSwitchPending):
		return "switch_pending", true
	case errors.Is(err, ErrRetainedHandoffRefused):
		return "retained_handoff_refused", true
	default:
		return "", false
	}
}

const (
	wireKeyRequireNoSwitchPending = "require_no_switch_pending"
	wireKeyRequireClaimedSource   = "require_claimed_source"
)

// handoffWire is the exact wire body of the handoff's awaiting_approval re-presentation. Its JSON
// key set is the only one the S3 flag admits (plus optional milestones and size_class).
type handoffWire struct {
	Status               string       `json:"status"`
	ClaimGeneration      int64        `json:"claim_generation"`
	SessionID            string       `json:"session_id"`
	PresentationID       uuid.UUID    `json:"presentation_id"`
	PlanMd               string       `json:"plan_md"`
	Milestones           *[]Milestone `json:"milestones,omitempty"`
	RequiredCapabilities []string     `json:"required_capabilities"`
	RequiredTools        []string     `json:"required_tools"`
	SizeClass            *string      `json:"size_class,omitempty"`
	RequireClaimedSource bool         `json:"require_claimed_source"`
}

// handoffWireReport builds the handoff re-presentation from a claim payload: the delivered
// plan, session, presentation id and milestones exactly as delivered (absent, [] or a list) and
// the presented requirement set. It is pure. ok is false when the claim lacks an input the report
// cannot be built without. The worker's retainedHandoffReport builder is checked against the same
// cases in fixtures/retained-gate-handoff/wire-report.json.
func handoffWireReport(p *ClaimPayload) (handoffWire, bool) {
	if p == nil || p.SessionID == nil || p.PlanMd == nil || p.ResumeGatePresentationID == nil || p.ResumeGatePresented == nil {
		return handoffWire{}, false
	}
	w := handoffWire{
		Status:               "awaiting_approval",
		ClaimGeneration:      p.ClaimGeneration,
		SessionID:            *p.SessionID,
		PresentationID:       *p.ResumeGatePresentationID,
		PlanMd:               *p.PlanMd,
		RequiredCapabilities: slices.Clone(p.ResumeGatePresented.RequiredCapabilities),
		RequiredTools:        slices.Clone(p.ResumeGatePresented.RequiredTools),
		RequireClaimedSource: true,
	}
	if w.RequiredCapabilities == nil {
		w.RequiredCapabilities = []string{}
	}
	if w.RequiredTools == nil {
		w.RequiredTools = []string{}
	}
	if p.ResumeGatePresented.SizeClass != nil {
		sc := *p.ResumeGatePresented.SizeClass
		w.SizeClass = &sc
	}
	if p.Milestones != nil {
		ms := slices.Clone(p.Milestones)
		w.Milestones = &ms
	}
	return w, true
}

// request is the StateRequest the decoder produces for the wire body.
func (w handoffWire) request() StateRequest {
	gen, sid, pid, plan := w.ClaimGeneration, w.SessionID, w.PresentationID, w.PlanMd
	caps, tools := slices.Clone(w.RequiredCapabilities), slices.Clone(w.RequiredTools)
	req := StateRequest{
		State:                w.Status,
		ClaimGeneration:      &gen,
		SessionID:            &sid,
		PresentationID:       &pid,
		PlanMd:               &plan,
		RequiredCapabilities: &caps,
		RequiredTools:        &tools,
		SizeClass:            w.SizeClass,
		RequireClaimedSource: w.RequireClaimedSource,
	}
	if w.Milestones != nil {
		ms := slices.Clone(*w.Milestones)
		req.Milestones = &ms
	}
	return req
}

// ValidateRetainedHandoffKeys is the exact-key shape check of a raw state body (the decoder calls
// it with the top-level field map). A body carrying neither flag is not its concern. A flagged
// body must carry exactly the handoff's keys, spelled exactly: S2 is status, claim_generation and
// require_no_switch_pending plus an optional session_id; S3 is the handoffWire key set, where
// milestones and size_class are the only optional keys. A flag must be the literal true, and
// neither flag may ride with the other.
func ValidateRetainedHandoffKeys(fields map[string]json.RawMessage) error {
	s2, s3 := false, false
	for key := range fields {
		switch {
		case strings.EqualFold(key, wireKeyRequireNoSwitchPending):
			if key != wireKeyRequireNoSwitchPending {
				return ErrRetainedHandoffShape
			}
			s2 = true
		case strings.EqualFold(key, wireKeyRequireClaimedSource):
			if key != wireKeyRequireClaimedSource {
				return ErrRetainedHandoffShape
			}
			s3 = true
		}
	}
	if !s2 && !s3 {
		return nil
	}
	if s2 && s3 {
		return ErrRetainedHandoffShape
	}
	required, optional := []string{"status", "claim_generation", wireKeyRequireNoSwitchPending}, []string{"session_id"}
	flag := wireKeyRequireNoSwitchPending
	if s3 {
		required = []string{"status", "claim_generation", "session_id", "presentation_id", "plan_md", "required_capabilities", "required_tools", wireKeyRequireClaimedSource}
		optional = []string{"milestones", "size_class"}
		flag = wireKeyRequireClaimedSource
	}
	for _, key := range required {
		value, ok := fields[key]
		if !ok || isJSONNull(value) {
			return ErrRetainedHandoffShape
		}
	}
	for key, value := range fields {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			return ErrRetainedHandoffShape
		}
		if slices.Contains(optional, key) && isJSONNull(value) {
			return ErrRetainedHandoffShape
		}
	}
	if !bytes.Equal(bytes.TrimSpace(fields[flag]), []byte("true")) {
		return ErrRetainedHandoffShape
	}
	return nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// validateRetainedHandoffShape is the struct-level twin of ValidateRetainedHandoffKeys, run where
// the typed request is first seen (the report validator block and the setState prologue) so a
// caller that never went through the HTTP decoder cannot slip an extra field past the fence. It
// also refuses a flag from a worker that did not negotiate retained_gate_handoff_v1.
func validateRetainedHandoffShape(wkr store.Worker, req StateRequest) error {
	if !req.RequireNoSwitchPending && !req.RequireClaimedSource {
		return nil
	}
	if req.RequireNoSwitchPending == req.RequireClaimedSource ||
		!slices.Contains(wkr.ProtocolCapabilities, capability.RetainedGateHandoffV1) ||
		req.ClaimGeneration == nil || *req.ClaimGeneration <= 0 {
		return ErrRetainedHandoffShape
	}
	rest := req
	rest.ClaimGeneration = nil
	if req.RequireNoSwitchPending {
		if req.State != "running" {
			return ErrRetainedHandoffShape
		}
		rest.State, rest.RequireNoSwitchPending, rest.SessionID = "", false, nil
	} else {
		blank := func(p *string) bool { return p == nil || strings.TrimSpace(*p) == "" }
		if req.State != "awaiting_approval" || blank(req.SessionID) || req.PresentationID == nil || req.PlanMd == nil ||
			req.RequiredCapabilities == nil || req.RequiredTools == nil {
			return ErrRetainedHandoffShape
		}
		rest.State, rest.RequireClaimedSource, rest.SessionID, rest.PresentationID, rest.PlanMd = "", false, nil, nil, nil
		rest.Milestones, rest.RequiredCapabilities, rest.RequiredTools, rest.SizeClass = nil, nil, nil, nil
	}
	if !reflect.DeepEqual(rest, StateRequest{}) {
		return ErrRetainedHandoffShape
	}
	return nil
}

// admitRetainedHandoff is the S3 fence, evaluated under the run-row lock immediately after the
// report is classified. It admits only the re-presentation of the CURRENT presentation (class
// retain, no refusal) onto this worker's unreleased claim at the reported generation, from
// `claimed`, or from `awaiting_approval` as the exact retry of a lost ACK. Anything else,
// including an untracked or unclassified report, fails closed.
func admitRetainedHandoff(owned store.Run, req StateRequest, tracked bool, d gateDecision) error {
	if !tracked || d.class != gateClassRetain || d.refusal != nil || planningWallNeedsFreshSession(owned) ||
		req.ClaimGeneration == nil || owned.ClaimGeneration != *req.ClaimGeneration || owned.ClaimReleasedAt.Valid ||
		req.PresentationID == nil || !owned.GatePresentationID.Valid || uuid.UUID(owned.GatePresentationID.Bytes) != *req.PresentationID ||
		// The gate digest excludes the session, so a same-id report could otherwise retain the gate
		// while SetRunAwaitingApproval writes a different session: require the locked session.
		req.SessionID == nil || !owned.SessionID.Valid || owned.SessionID.String == "" || *req.SessionID != owned.SessionID.String {
		return ErrRetainedHandoffRefused
	}
	switch owned.Status {
	case "claimed", "awaiting_approval":
		return nil
	default:
		return ErrRetainedHandoffRefused
	}
}

// retainedGateRetainable is S1: whether the claim being finished offers a gate the handoff may
// re-present. It runs inside finishRunClaimTx after the final run lock, in a savepoint it always
// rolls back: it only reads, and any error (or the absence of a transaction) is "not retainable",
// never a failed claim. It returns true only when every predicate holds against the LOCKED row
// and the real report path (handoffWireReport, the shared gate-field builder and
// classifyGateReport) classifies the handoff body as a retain with no refusal.
func (s *Service) retainedGateRetainable(ctx context.Context, live pgxClaimFinishTx, locked store.Run, payload *ClaimPayload, workerID uuid.UUID) (ok bool) {
	if payload == nil || payload.ResumePhase != "awaiting_approval" || payload.PlanApproved ||
		locked.Status != "claimed" || locked.AutoApprove || locked.Harness != harnessClaude ||
		(!locked.PlanCrossCheckGated && !locked.PlanCrossCheckRequired) ||
		locked.GateRevision <= 0 || payload.ResumeGateRevision != locked.GateRevision {
		return false
	}
	sp, err := live.tx.Begin(ctx)
	if err != nil {
		return false
	}
	defer func() {
		// A savepoint rollback leaves the claim transaction exactly as it was; it also clears an
		// aborted-statement state if a read failed inside the savepoint.
		if rerr := sp.Rollback(ctx); rerr != nil && !errors.Is(rerr, pgx.ErrTxClosed) {
			slog.Warn("retained gate handoff probe rollback failed", "run", locked.ID, "error", rerr)
			ok = false
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("retained gate handoff probe panicked", "run", locked.ID, "panic", r)
			ok = false
		}
	}()
	q := store.New(sp)
	good, err := s.retainedGateRetainableIn(ctx, q, locked, payload, workerID)
	if err != nil {
		slog.Warn("retained gate handoff probe failed", "run", locked.ID, "error", err)
		return false
	}
	return good
}

func (s *Service) retainedGateRetainableIn(ctx context.Context, q *store.Queries, locked store.Run, payload *ClaimPayload, workerID uuid.UUID) (bool, error) {
	wkr, err := q.GetWorkerByID(ctx, workerID)
	if err != nil {
		return false, err
	}
	if !slices.Contains(wkr.ProtocolCapabilities, capability.RetainedGateHandoffV1) {
		return false, nil
	}
	// Phase, checked a second time against the locked row with a fresh claim-context read.
	rc, err := q.GetRunClaimContext(ctx, locked.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	planApproved := locked.AutoApprove || rc.HumanPlanApproved || locked.PlanSource == planSourceSeeded
	if planApproved || resumePhaseFor(locked, planApproved) != "awaiting_approval" {
		return false, nil
	}
	// Exact session: the delivered session is the locked one, and not the latest reconciliation
	// predecessor (which a recovery claim withholds from the lead).
	if planningWallNeedsFreshSession(locked) || payload.SessionID == nil || strings.TrimSpace(*payload.SessionID) == "" ||
		!locked.SessionID.Valid || *payload.SessionID != locked.SessionID.String {
		return false, nil
	}
	rows, err := q.LatestRunMilestoneReconciliationSession(ctx, locked.ID)
	if err != nil {
		return false, err
	}
	if len(rows) > 0 {
		if len(rows) != 1 || len(bytes.TrimSpace(rows[0])) == 0 {
			return false, nil
		}
		var predecessor *string
		if err := json.Unmarshal(rows[0], &predecessor); err != nil {
			return false, nil
		}
		if predecessor != nil && *predecessor == *payload.SessionID {
			return false, nil
		}
	}
	// Revision and id.
	if !locked.GatePresentationID.Valid || payload.ResumeGatePresentationID == nil ||
		uuid.UUID(locked.GatePresentationID.Bytes) != *payload.ResumeGatePresentationID {
		return false, nil
	}
	// Snapshot.
	snap, hasSnap, err := decodeGatePresentedPayload(locked.GatePresentedPayload)
	if err != nil || !hasSnap || snap.PlanMd == nil || *snap.PlanMd == "" {
		return false, nil
	}
	_, sum, err := snap.digest()
	if err != nil || len(locked.GatePayloadDigest) == 0 || !bytes.Equal(sum, locked.GatePayloadDigest) {
		return false, nil
	}
	// History: the presentation id was published at exactly this revision.
	rev, err := q.GetRunGatePresentationRevision(ctx, store.GetRunGatePresentationRevisionParams{
		RunID: locked.ID, PresentationID: *payload.ResumeGatePresentationID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if rev != locked.GateRevision {
		return false, nil
	}
	// Excluded shapes: semantic planning, witnessed or revised presentations.
	if _, err := q.GetSemanticPlanning(ctx, locked.ID); err == nil {
		return false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if snap.Semantic != nil || snap.CheckpointWitness != nil || snap.WitnessWorkerID != nil ||
		snap.WitnessClaimGeneration != nil || snap.ReviseCount != nil {
		return false, nil
	}
	// Exact content: plan, requirements and milestones, the locked candidate and the delivered
	// list each independently canonical-equal to the presented snapshot.
	if payload.PlanMd == nil || *payload.PlanMd != *snap.PlanMd || !locked.PlanMd.Valid || locked.PlanMd.String != *snap.PlanMd {
		return false, nil
	}
	if payload.ResumeGatePresented == nil || !reflect.DeepEqual(payload.ResumeGatePresented, snap.requirements()) {
		return false, nil
	}
	want, err := canonicalRawJSON(snap.Milestones)
	if err != nil {
		return false, nil
	}
	lockedMs, err := canonicalRawJSON(json.RawMessage(locked.MilestonesCandidate))
	if err != nil || !bytes.Equal(lockedMs, want) {
		return false, nil
	}
	deliveredRaw := json.RawMessage("null")
	if payload.Milestones != nil {
		if deliveredRaw, err = json.Marshal(payload.Milestones); err != nil {
			return false, nil
		}
	}
	delivered, err := canonicalRawJSON(deliveredRaw)
	if err != nil || !bytes.Equal(delivered, want) {
		return false, nil
	}
	// The real report path.
	wire, built := handoffWireReport(payload)
	if !built {
		return false, nil
	}
	req := wire.request()
	if err := validateRetainedHandoffShape(wkr, req); err != nil {
		return false, nil
	}
	caps := applyInferredCapabilityPolicy(locked, *req.RequiredCapabilities)
	req.RequiredCapabilities = &caps
	if err := s.validatePlanCrossCheckGateReason(ctx, q, wkr, locked, req, true); err != nil {
		return false, nil
	}
	gate, err := awaitingApprovalGateFields(ctx, q, locked, wkr, req, req.ClaimGeneration, stripNULParam(req.SessionID), locked.ID)
	if err != nil {
		return false, nil
	}
	decision, err := classifyGateReport(ctx, q, locked, req, gate.fields)
	if err != nil {
		return false, err
	}
	return decision.class == gateClassRetain && decision.refusal == nil, nil
}
