package handler

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type planCrossCheckRequest struct {
	instructionFields       bool
	planFields              bool
	RepoInstructionsCommit  *string `json:"repo_instructions_commit,omitempty"`
	RepoInstructionsEnabled *bool   `json:"repo_instructions_enabled,omitempty"`
	RepoInstructionsText    string  `json:"repo_instructions_text,omitempty"`
	HeadCommit              string  `json:"head_commit"`
	ReasonClass             string  `json:"reason_class"`
	Round                   *int32  `json:"round"`
	Stage                   string  `json:"stage"`
	ClaimGeneration         *int64  `json:"claim_generation"`
	workersvc.PlanCrossCheckCandidate
}

// Presence, including false/empty/null, distinguishes code-only inputs from
// plan payloads. UTF-8 is checked before encoding/json can replace bad bytes.
func (req *planCrossCheckRequest) UnmarshalJSON(raw []byte) error {
	if !utf8.Valid(raw) {
		return workersvc.ErrCrossCheckRefused
	}
	if err := requireExactTopLevelKeys(raw, planCrossCheckKeys.get()); err != nil {
		return err
	}
	type wire planCrossCheckRequest
	var decoded wire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*req = planCrossCheckRequest(decoded)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, key := range []string{"repo_instructions_enabled", "repo_instructions_text", "repo_instructions_commit"} {
		if value, present := fields[key]; present {
			req.instructionFields = true
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return workersvc.ErrCrossCheckRefused
			}
		}
	}
	for _, key := range []string{"plan_md", "milestones", "planning_diff", "required_capabilities", "required_tools", "size_class", "candidate_identity_version", "semantic_candidate"} {
		if _, present := fields[key]; present {
			req.planFields = true
		}
	}
	return nil
}

type crossCheckVerdictRequest struct {
	Coverage        json.RawMessage `json:"coverage"`
	codeFields      bool
	planFields      bool
	ClaimGeneration *int64                            `json:"claim_generation"`
	Outcome         string                            `json:"outcome"`
	Findings        []workersvc.CodeCrossCheckFinding `json:"findings"`
	Verdict         string                            `json:"verdict"`
	ReasonClass     string                            `json:"reason_class"`
	Summary         string                            `json:"summary"`
	Items           []struct {
		File      string `json:"file"`
		Severity  string `json:"severity"`
		Summary   string `json:"summary"`
		Rationale string `json:"rationale"`
	} `json:"items"`
}

func (req *crossCheckVerdictRequest) UnmarshalJSON(raw []byte) error {
	if err := requireExactTopLevelKeys(raw, crossCheckVerdictKeys.get()); err != nil {
		return err
	}
	type wire crossCheckVerdictRequest
	var decoded wire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*req = crossCheckVerdictRequest(decoded)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, key := range []string{"outcome", "findings", "coverage"} {
		if _, ok := fields[key]; ok {
			req.codeFields = true
		}
	}
	for _, key := range []string{"verdict", "summary", "items"} {
		if _, ok := fields[key]; ok {
			req.planFields = true
		}
	}
	return nil
}

func crossCheckError(w http.ResponseWriter, err error) {
	if errors.Is(err, workersvc.ErrCrossCheckCandidateInvalid) {
		httpx.ErrorReason(w, http.StatusBadRequest, "invalid cross-check candidate", "candidate_invalid")
		return
	}
	if errors.Is(err, workersvc.ErrCrossCheckRefused) {
		reason := "cross_check_refused"
		switch {
		case errors.Is(err, workersvc.ErrCrossCheckInterrupted):
			reason = "interrupted"
		case errors.Is(err, workersvc.ErrCrossCheckRevisionsExhausted):
			reason = "revisions_exhausted"
		case errors.Is(err, workersvc.ErrCrossCheckUnavailable):
			reason = "checker_unavailable"
		}
		httpx.ErrorReason(w, http.StatusConflict, "cross-check refused", reason)
		return
	}
	httpx.Error(w, http.StatusInternalServerError, "cross-check failed")
}

// cloneCandidateSlices gives a normalization call its own capability and tool slices, because
// NormalizePlanCrossCheckCandidate rewrites them in place.
func cloneCandidateSlices(c workersvc.PlanCrossCheckCandidate) workersvc.PlanCrossCheckCandidate {
	c.RequiredCapabilities = append([]string(nil), c.RequiredCapabilities...)
	c.RequiredTools = append([]string(nil), c.RequiredTools...)
	return c
}

func withEmptyMilestones(c workersvc.PlanCrossCheckCandidate) workersvc.PlanCrossCheckCandidate {
	c = cloneCandidateSlices(c)
	c.Milestones = json.RawMessage("[]")
	return c
}

// planCandidateInvalid reports whether a normalized plan candidate fails the boundary checks.
func planCandidateInvalid(c workersvc.PlanCrossCheckCandidate, normalizeErr error) bool {
	return normalizeErr != nil || c.PlanMd == "" || len(c.BaseCommit) != 40 ||
		strings.Trim(c.BaseCommit, "0123456789abcdefABCDEF") != "" ||
		(c.SizeClass != "s" && c.SizeClass != "m" && c.SizeClass != "l")
}

func (h *Handler) WorkerSubmitPlanCrossCheck(w http.ResponseWriter, r *http.Request) {
	worker, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req planCrossCheckRequest
	if err := httpx.DecodeJSONStrictBounded(r, &req, 8<<20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			httpx.ErrorReason(w, http.StatusRequestEntityTooLarge, "cross-check envelope exceeds limit", "envelope_too_large")
		} else {
			httpx.ErrorReason(w, http.StatusBadRequest, "invalid cross-check request", "candidate_invalid")
		}
		return
	}
	if req.Stage == "code" && req.ClaimGeneration != nil {
		if req.planFields || (req.Round != nil && *req.Round != 1) || req.PlanMd != "" || req.SizeClass != "" ||
			len(req.Milestones) != 0 || req.PlanningDiff != "" || len(req.RequiredCapabilities) != 0 || len(req.RequiredTools) != 0 {
			httpx.ErrorReason(w, http.StatusBadRequest, "invalid code cross-check request", "candidate_invalid")
			return
		}
		var cc store.CrossCheck
		var err error
		if req.ReasonClass != "" {
			if req.instructionFields || req.BaseCommit != "" || req.HeadCommit != "" || (req.ReasonClass != "snapshot_failed" && req.ReasonClass != "worker_unsupported") {
				httpx.Error(w, http.StatusBadRequest, "invalid pre-snapshot failure")
				return
			}
			cc, err = h.wsvc.RecordCodeCrossCheckFailure(r.Context(), worker, id, *req.ClaimGeneration, "", "", req.ReasonClass)
		} else {
			cc, err = h.wsvc.SubmitCodeCrossCheck(r.Context(), worker, id, *req.ClaimGeneration, req.BaseCommit, req.HeadCommit, workersvc.CodeCrossCheckInstructions{RepoInstructionsCommit: req.RepoInstructionsCommit, RepoInstructionsEnabled: req.RepoInstructionsEnabled, RepoInstructionsText: req.RepoInstructionsText})
		}
		if err != nil {
			crossCheckError(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, codeCrossCheckResponse(cc))
		return
	}
	if req.instructionFields || req.Stage != "plan" || req.ClaimGeneration == nil || req.HeadCommit != "" || req.ReasonClass != "" {
		httpx.ErrorReason(w, http.StatusBadRequest, "invalid cross-check request", "candidate_invalid")
		return
	}
	c := req.PlanCrossCheckCandidate
	if len(c.PlanMd) > 256*1024 || len(c.PlanningDiff) > 512*1024 || len(c.Milestones) > 256*1024 ||
		len(c.RequiredCapabilities) > 64 || len(c.RequiredTools) > 64 {
		httpx.ErrorReason(w, http.StatusBadRequest, "candidate exceeds limit", "candidate_too_large")
		return
	}
	// Today's path first: a candidate whose milestones normalize is passed on unchanged for every
	// lead kind. Only when it fails does the lead kind matter: a non-issue lead has no milestones
	// to check, so the candidate is re-validated with milestones dropped.
	full, fullErr := workersvc.NormalizePlanCrossCheckCandidate(cloneCandidateSlices(c))
	if planCandidateInvalid(full, fullErr) {
		pn, pErr := workersvc.NormalizePlanCrossCheckCandidate(withEmptyMilestones(c))
		if planCandidateInvalid(pn, pErr) {
			httpx.ErrorReason(w, http.StatusBadRequest, "invalid cross-check candidate", "candidate_invalid")
			return
		}
		if h.wsvc == nil {
			// No service to resolve the lead kind: keep today's rejection.
			httpx.ErrorReason(w, http.StatusBadRequest, "invalid cross-check candidate", "candidate_invalid")
			return
		}
		leadKind, kindErr := h.wsvc.PlanCrossCheckLeadKind(r.Context(), worker, id)
		if kindErr != nil && !errors.Is(kindErr, workersvc.ErrCrossCheckRefused) {
			crossCheckError(w, workersvc.ErrCrossCheckRefused)
			return
		}
		if kindErr != nil || leadKind == runkind.Issue {
			// Unowned (the service refuses ownership) or an issue lead: today's rejection.
			httpx.ErrorReason(w, http.StatusBadRequest, "invalid cross-check candidate", "candidate_invalid")
			return
		}
		// Keep the raw milestones so the service can derive the legacy retry identity.
		pn.Milestones = c.Milestones
		full = pn
	}
	c = full
	round := int32(1)
	if req.Round != nil {
		round = *req.Round
	}
	cc, err := h.wsvc.SubmitPlanCrossCheck(r.Context(), worker, id, *req.ClaimGeneration, c, round)
	if err != nil {
		crossCheckError(w, err)
		return
	}
	status, err := h.wsvc.PlanCrossCheckStatusWithReconciliation(r.Context(), worker, id, *req.ClaimGeneration, cc.Round)
	writeCrossCheckStatus(w, status, err)

}

func (h *Handler) WorkerPlanCrossCheckStatus(w http.ResponseWriter, r *http.Request) {
	worker, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	round, e1 := strconv.ParseInt(chi.URLParam(r, "round"), 10, 32)
	gen, e2 := strconv.ParseInt(r.URL.Query().Get("claim_generation"), 10, 64)
	if e1 != nil || e2 != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check status request")
		return
	}
	status, err := h.wsvc.PlanCrossCheckStatusWithReconciliation(r.Context(), worker, id, gen, int32(round))
	writeCrossCheckStatus(w, status, err)
}

func writeCrossCheckStatus(w http.ResponseWriter, status workersvc.PlanCrossCheckStatusResult, err error) {
	if status.Parked && status.Reconciliation != nil && (err == nil || errors.Is(err, workersvc.ErrCrossCheckNoRow)) {
		httpx.JSON(w, http.StatusOK, struct {
			Result      string `json:"result"`
			Verdict     string `json:"verdict"`
			ReasonClass string `json:"reason_class"`
			*workersvc.LeadReconciliation
		}{"parked", status.Verdict, status.ReasonClass, status.Reconciliation})
		return
	}
	if errors.Is(err, workersvc.ErrCrossCheckNoRow) {
		httpx.JSON(w, http.StatusOK, planCrossCheckNoRowResponse{Result: "no_row", ReasonClass: "no_candidate", leadReconciliationResponse: reconciliationResponse(status.LeadLastSeq, status.Reconciliation)})
		return
	}
	if err != nil {
		crossCheckError(w, err)
		return
	}
	candidate := crossCheckResponse(status.CrossCheck, status.LeadLastSeq)
	if status.Candidate != nil {
		candidate.Candidate = *status.Candidate
		// PlanCrossCheckStatusWithReconciliation validated this immutable history snapshot.
		if status.Candidate.CandidateIdentityVersion == "semantic_v1" && status.Candidate.SemanticCandidate != nil {
			w.Header().Set("X-Uzi-Candidate-Identity-Version", "semantic_v1")
		}
	}
	candidate.leadReconciliationResponse = reconciliationResponse(status.LeadLastSeq, status.Reconciliation)
	candidate.ProceedOnExhausted = status.ProceedOnExhausted
	httpx.JSON(w, http.StatusOK, candidate)

}

func (h *Handler) WorkerCrossCheckVerdict(w http.ResponseWriter, r *http.Request) {
	worker, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	rawBody, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	r.Body = io.NopCloser(bytes.NewReader(rawBody))
	var req crossCheckVerdictRequest
	if readErr != nil || httpx.DecodeJSONStrictBounded(r, &req, 256<<10) != nil || req.ClaimGeneration == nil {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check verdict")
		return
	}
	if req.codeFields && req.planFields || (!req.codeFields && req.Verdict != "approve" && req.Verdict != "revise" && req.Verdict != "block" && req.Verdict != "failed") {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check verdict")
		return
	}
	persisted, lookupErr := h.q.GetCrossCheckByChild(r.Context(), pgconv.UUID(id))
	if lookupErr != nil {
		httpx.Error(w, http.StatusConflict, "cross-check refused")
		return
	}
	if persisted.Stage == "code" {
		if req.planFields || !req.codeFields {
			httpx.Error(w, http.StatusBadRequest, "invalid code cross-check verdict")
			return
		}
		_, err := h.wsvc.DecideCodeCrossCheck(r.Context(), worker, id, *req.ClaimGeneration, req.Outcome, req.ReasonClass, req.Findings, req.Coverage)
		if err != nil {
			crossCheckError(w, err)
			return
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"status": "ok"})
		return
	}
	if len(rawBody) > 64<<10 || req.codeFields || len(req.Items) > 20 || len(req.Summary) > 4*1024 ||
		(req.Verdict != "approve" && req.Verdict != "revise" && req.Verdict != "block" && req.Verdict != "failed") {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check verdict")
		return
	}
	raw, err := json.Marshal(map[string]any{"summary": req.Summary, "items": req.Items})
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check findings")
		return
	}
	findings, err := workersvc.NormalizeCrossCheckFindings(req.Verdict, req.ReasonClass, raw)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check reason or findings")
		return
	}
	_, err = h.wsvc.DecidePlanCrossCheck(r.Context(), worker, id, *req.ClaimGeneration, req.Verdict, req.ReasonClass, findings)
	if err != nil {
		crossCheckError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// leadReconciliationResponse owns the cursor; the optional proof details exclude
// that field so encoding/json cannot shadow it through anonymous embedding.
type leadReconciliationResponse struct {
	LeadLastSeq int32 `json:"lead_last_seq"`
	*LeadReconciliationDetails
}

// LeadReconciliationDetails contains optional wire proof fields other than the cursor.
type LeadReconciliationDetails struct {
	ClaimGeneration       int64      `json:"claim_generation"`
	PlanCrossCheckSettled bool       `json:"plan_cross_check_settled"`
	GatePresentationID    *uuid.UUID `json:"gate_presentation_id,omitempty"`
	GateRevision          int64      `json:"gate_revision"`
	GatePayloadDigest     string     `json:"gate_payload_digest,omitempty"`
	CurrentPlanSHA256     string     `json:"current_plan_sha256"`
}

func reconciliationResponse(seq int32, proof *workersvc.LeadReconciliation) leadReconciliationResponse {
	response := leadReconciliationResponse{LeadLastSeq: seq}
	if proof != nil {
		response.LeadLastSeq = proof.LeadLastSeq
		response.LeadReconciliationDetails = &LeadReconciliationDetails{
			ClaimGeneration: proof.ClaimGeneration, PlanCrossCheckSettled: proof.PlanCrossCheckSettled,
			GatePresentationID: proof.GatePresentationID, GateRevision: proof.GateRevision,
			GatePayloadDigest: proof.GatePayloadDigest, CurrentPlanSHA256: proof.CurrentPlanSHA256,
		}
	}
	return response
}

type workerReconciledStateAck struct {
	RevisionInputID            *int64   `json:"revision_input_id,omitempty"`
	SupersededRevisionInputIDs *[]int64 `json:"superseded_revision_input_ids,omitempty"`
	Run                        any      `json:"run"`
	CredentialSwitch           any      `json:"credential_switch,omitempty"`
	Disposition                any      `json:"disposition,omitempty"`
	// Issue #4257: the checkpoint_publication outcome and the registration evidence the plain ACK
	// carries; a plan-cross-check run answers this reconciled shape and must not lose them.
	CheckpointPublication string `json:"checkpoint_publication,omitempty"`
	RegistrationEvidence  string `json:"registration_evidence,omitempty"`
	leadReconciliationResponse
}

type planCrossCheckNoRowResponse struct {
	Result      string `json:"result"`
	ReasonClass string `json:"reason_class"`
	leadReconciliationResponse
}

type planCrossCheckCandidateResponse struct {
	Result                 string                            `json:"result"`
	AutomaticRevisionLimit int32                             `json:"automatic_revision_limit"`
	AutomaticRoundsEnabled bool                              `json:"automatic_rounds_enabled"`
	Round                  int32                             `json:"round"`
	CheckerRunID           *string                           `json:"checker_run_id"`
	CandidateDigest        string                            `json:"candidate_digest"`
	CandidateGeneration    int64                             `json:"candidate_generation"`
	Candidate              workersvc.PlanCrossCheckCandidate `json:"candidate"`
	Verdict                string                            `json:"verdict"`
	ReasonClass            string                            `json:"reason_class"`
	Findings               json.RawMessage                   `json:"findings"`
	DeadlineAt             time.Time                         `json:"deadline_at"`
	// ProceedOnExhausted (issue #5338) is present only when the server granted the proceed answer.
	ProceedOnExhausted bool `json:"proceed_on_exhausted,omitempty"`
	leadReconciliationResponse
}

// crossCheckResponse publishes the canonical stored candidate and server digest.
func crossCheckResponse(cc store.CrossCheck, lastSeq int32) planCrossCheckCandidateResponse {
	var childID *string
	if cc.CheckerRunID.Valid {
		value := uuid.UUID(cc.CheckerRunID.Bytes).String()
		childID = &value
	}
	return planCrossCheckCandidateResponse{
		Result: "candidate", Round: cc.Round, AutomaticRevisionLimit: cc.AutomaticRevisionLimit, AutomaticRoundsEnabled: cc.AutomaticRoundsEnabled, CheckerRunID: childID,
		CandidateDigest: hex.EncodeToString(cc.CandidateDigest), CandidateGeneration: cc.LeadClaimGeneration,
		Candidate: workersvc.PlanCrossCheckCandidate{PlanMd: cc.PlanMd.String, Milestones: json.RawMessage(cc.Milestones),
			RequiredCapabilities: cc.RequiredCapabilities, RequiredTools: cc.RequiredTools, SizeClass: cc.SizeClass.String,
			BaseCommit: cc.BaseCommit.String, PlanningDiff: cc.PlanningDiff.String},
		Verdict: cc.Verdict, ReasonClass: cc.ReasonClass.String, Findings: json.RawMessage(cc.Findings),
		DeadlineAt: cc.DeadlineAt.Time, leadReconciliationResponse: reconciliationResponse(lastSeq, nil),
	}
}

func (h *Handler) WorkerLatestPlanCrossCheck(w http.ResponseWriter, r *http.Request) {
	worker, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	generation, err := strconv.ParseInt(r.URL.Query().Get("claim_generation"), 10, 64)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid cross-check metadata request")
		return
	}
	metadata, err := h.wsvc.LatestPlanCrossCheck(r.Context(), worker, id, generation)
	if err != nil {
		crossCheckError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, metadata)
}
