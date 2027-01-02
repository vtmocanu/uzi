package workersvc

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/schedtmpl"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5338: an issues-mode prompt run may proceed without a human when its automatic plan
// revisions run out. The server decides when it answers a status read (grantExhaustedProceed),
// records that grant on the plan-stage cross_checks row, and records that the run proceeded in the
// transaction that stores the checked plan (recordPlanProceeded). The verdict stays revise: this
// outcome is never an approval.

// planProceededOutcome and planProceededText are the activity message of a run that proceeded. The
// message never carries the checker's findings.
const (
	planProceededOutcome = "proceeded_on_exhausted"
	planProceededText    = "Plan cross-check: the automatic plan revisions ran out and the checker did not approve the plan. The run proceeded with the last checked plan without approval."
)

// grantExhaustedProceed reports whether a status read of cc tells the worker to proceed, and records
// the grant the first time. The caller holds lead's row lock in a READ COMMITTED transaction (q), has
// verified the live, unreleased claim and a claimed or running lead, and commits before answering.
//
// A recorded grant is returned again without re-reading the pause, the checkpoint attempts or the
// predicate: the plan write relies on the grant, so a later change must not withdraw it. It is not
// repeated once the plan write could no longer succeed (the run went to the human gate).
func grantExhaustedProceed(ctx context.Context, q *store.Queries, worker store.Worker, lead store.Run, cc store.CrossCheck) (bool, error) {
	if cc.ProceedGrantedAt.Valid {
		return cc.LeadClaimGeneration == lead.ClaimGeneration && lead.AutoApprove &&
			(!lead.PlanMd.Valid || cc.ProceededAt.Valid), nil
	}
	// A proceeded run could not honour a pause, so a pending one keeps the human gate.
	if lead.PlanMd.Valid || lead.PauseRequestedAt.Valid {
		return false, nil
	}
	ok, err := exhaustedReviseProceeds(ctx, q, worker, lead, cc)
	if err != nil || !ok {
		return false, err
	}
	// An attempt row, at any claim generation, is a publication that is unfinished or whose outcome
	// is unknown. A separate statement after the run row lock, so a row committed by the lock's
	// previous holder is seen.
	attempted, err := q.RunHasAnyCheckpointPublishAttempt(ctx, lead.ID)
	if err != nil || attempted {
		return false, err
	}
	granted, err := q.GrantPlanCrossCheckProceed(ctx, cc.ID)
	if err != nil {
		return false, err
	}
	return granted == 1, nil
}

// exhaustedReviseProceeds is the predicate for who may proceed. Every false condition answers false;
// a database error is returned. It reads through q, the caller's transaction, and does not lock the
// worker row (the run is already locked, and the lock order is workers before runs). It never reads
// the schedule.
func exhaustedReviseProceeds(ctx context.Context, q *store.Queries, worker store.Worker, lead store.Run, cc store.CrossCheck) (bool, error) {
	if lead.Kind != runkind.Prompt || !lead.OutputMode.Valid || lead.OutputMode.String != schedtmpl.OutputModeIssues ||
		!lead.AutoApprove || !lead.PlanCrossCheckRequired || lead.PlanCrossCheckGated {
		return false, nil
	}
	// An exhausted REVISE is necessarily the latest round: cross_checks_round_budget caps a round at
	// automatic_revision_limit + 1, and every round of a lead carries the same limit.
	if cc.Stage != "plan" || cc.Verdict != "revise" || !cc.AutomaticRoundsEnabled ||
		cc.Round < cc.AutomaticRevisionLimit+1 ||
		cc.LeadClaimGeneration != lead.ClaimGeneration || cc.InterruptedAt.Valid ||
		!completeCrossCheckFindings(cc.Findings) {
		return false, nil
	}
	if _, err := q.GetSemanticPlanning(ctx, lead.ID); err == nil {
		return false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	caps, err := q.GetPlanCrossCheckClaimingWorkerCaps(ctx, store.GetPlanCrossCheckClaimingWorkerCapsParams{
		LeadRunID: lead.ID, WorkerID: worker.ID, UserID: worker.UserID, ClaimGeneration: lead.ClaimGeneration,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !slices.Contains(caps, capability.IssuesModeProceedV1) {
		return false, nil
	}
	// Check and lock live custody until the first grant commits. An owner discard after the
	// grant is an explicit disposition and does not invalidate replay of the committed grant.
	return q.LockOpenPlanProceedHold(ctx, store.LockOpenPlanProceedHoldParams{
		RunID: lead.ID, UserID: worker.UserID, WorkerID: worker.ID, Generation: lead.ClaimGeneration,
	})
}

// completeCrossCheckFindings reports whether stored findings are valid and complete: they pass the
// verdict boundary (which also checks each severity), the summary is non-blank, there is at least one
// item, and every item has a non-blank file, summary and rationale. The normalizer turns a missing
// field into an empty string, so the non-blank tests catch that.
func completeCrossCheckFindings(raw []byte) bool {
	// jsonb renders with spaces; compact first so they do not count against the byte cap.
	var compact bytes.Buffer
	if json.Compact(&compact, raw) != nil {
		return false
	}
	normalized, err := NormalizeCrossCheckFindings("revise", "revise", compact.Bytes())
	if err != nil {
		return false
	}
	var findings struct {
		Summary string `json:"summary"`
		Items   []struct {
			File      string `json:"file"`
			Summary   string `json:"summary"`
			Rationale string `json:"rationale"`
		} `json:"items"`
	}
	if json.Unmarshal(normalized, &findings) != nil || strings.TrimSpace(findings.Summary) == "" || len(findings.Items) == 0 {
		return false
	}
	for _, item := range findings.Items {
		if strings.TrimSpace(item.File) == "" || strings.TrimSpace(item.Summary) == "" || strings.TrimSpace(item.Rationale) == "" {
			return false
		}
	}
	return true
}

// recordPlanProceeded stamps proceeded_at and appends the one activity message, in the transaction
// that just stored lead's plan through a granted REVISE. A nil payload means the row was already
// stamped (a retried report): nothing is appended.
func recordPlanProceeded(ctx context.Context, q *store.Queries, lead store.Run) (int32, []byte, error) {
	row, err := q.MarkPlanCrossCheckProceeded(ctx, lead.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}
	payload, err := json.Marshal(map[string]any{
		"text": planProceededText, "outcome": planProceededOutcome, "round": row.Round,
		"candidate_digest": hex.EncodeToString(row.CandidateDigest), "claim_generation": row.LeadClaimGeneration,
	})
	if err != nil {
		return 0, nil, err
	}
	seq, err := appendLockedLeadMessage(ctx, q, lead, "status", payload)
	if err != nil {
		return 0, nil, err
	}
	return seq, payload, nil
}
