package workersvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ClaimPlanCrossCheck carries the stored candidate only, plus the server-derived plan-only
// PlanRepoInstructionsEnabled and LeadKind fields that sit outside the candidate digest.
// Credentials stay in the existing child claim's worker-owned secret envelope, never in this model input.
type ClaimPlanCrossCheck struct {
	CoverageSupported       bool            `json:"coverage_supported,omitempty"`
	RepoInstructionsCommit  *string         `json:"repo_instructions_commit,omitempty"`
	GuidanceDigest          string          `json:"guidance_digest,omitempty"`
	RepoInstructionsEnabled *bool           `json:"repo_instructions_enabled,omitempty"`
	RepoInstructionsText    string          `json:"repo_instructions_text,omitempty"`
	RepoInstructionsDigest  string          `json:"repo_instructions_digest,omitempty"`
	CustomGuidanceApplied   *bool           `json:"custom_guidance_applied,omitempty"`
	HeadCommit              string          `json:"head_commit,omitempty"`
	CodeContext             json.RawMessage `json:"code_context,omitempty"`
	GuidanceSnapshot        string          `json:"guidance_snapshot,omitempty"`
	ModelSource             *string         `json:"model_source,omitempty"`
	EffortSource            *string         `json:"effort_source,omitempty"`
	Stage                   string          `json:"stage"`
	LeadRunID               string          `json:"lead_run_id"`
	Round                   int32           `json:"round"`
	CandidateDigest         string          `json:"candidate_digest"`
	DeadlineAt              time.Time       `json:"deadline_at"`
	// PlanRepoInstructionsEnabled is plan-only consent to deliver the repo's root CLAUDE.md; it
	// sits on this outer struct so PlanCrossCheckCandidate.Digest is unaffected. Never set for code.
	PlanRepoInstructionsEnabled *bool `json:"plan_repo_instructions_enabled,omitempty"`
	// LeadKind is server-derived from the locked lead row's runs.kind. It is set only to
	// "self_improve", only on plan-stage claims, and never from the lead's submission. It is
	// optional: MarshalCrossCheckClaim omits it when it does not fit the envelope. It sits on
	// this outer struct so PlanCrossCheckCandidate.Digest is unaffected.
	LeadKind string `json:"lead_kind,omitempty"`
	PlanCrossCheckCandidate
}

func crossCheckClaimInput(cc store.CrossCheck, semantic ...*apitypes.SemanticCandidate) (*ClaimPlanCrossCheck, error) {
	if cc.Round > 1 && (!cc.AutomaticRoundsEnabled || cc.Round > cc.AutomaticRevisionLimit+1) {
		return nil, ErrCrossCheckRefused
	}
	return crossCheckCandidateInput(cc, semantic...)
}

// crossCheckCandidateInput validates only wire shape and candidate identity.
// Stored-attempt admission additionally requires the immutable budget snapshot.
func crossCheckCandidateInput(cc store.CrossCheck, semantic ...*apitypes.SemanticCandidate) (*ClaimPlanCrossCheck, error) {
	if cc.Stage == "code" {
		if len(semantic) > 0 && semantic[0] != nil {
			return nil, ErrCrossCheckRefused
		}
		if cc.Round != 1 || !cc.HeadCommit.Valid || !cc.BaseCommit.Valid ||
			!validCodeSHA(cc.HeadCommit.String) || !validCodeSHA(cc.BaseCommit.String) ||
			len(cc.CandidateDigest) != 32 || !cc.DeadlineAt.Valid || len(cc.CodeContext) == 0 ||
			!json.Valid(cc.CodeContext) || !cc.GuidanceSnapshot.Valid {
			return nil, ErrCrossCheckRefused
		}
		guidanceHash := sha256.Sum256([]byte(cc.GuidanceSnapshot.String))
		instructionsHash := sha256.Sum256([]byte(cc.RepoInstructionsText.String))
		if cc.GuidanceText.Valid && cc.GuidanceText.String != cc.GuidanceSnapshot.String ||
			(len(cc.GuidanceDigest) != 0 && !bytes.Equal(guidanceHash[:], cc.GuidanceDigest)) ||
			(len(cc.RepoInstructionsDigest) != 0 && !bytes.Equal(instructionsHash[:], cc.RepoInstructionsDigest)) {
			return nil, ErrCrossCheckRefused
		}
		custom := cc.GuidanceSnapshot.String != ""
		digest, err := codeCandidateDigest(cc)
		if err != nil || !bytes.Equal(digest, cc.CandidateDigest) {
			return nil, ErrCrossCheckRefused
		}
		return &ClaimPlanCrossCheck{CoverageSupported: true, Stage: "code", LeadRunID: cc.LeadRunID.String(), Round: 1,
			CandidateDigest: hex.EncodeToString(cc.CandidateDigest), DeadlineAt: cc.DeadlineAt.Time,
			RepoInstructionsCommit: textPtr(cc.RepoInstructionsCommit), GuidanceDigest: hex.EncodeToString(guidanceHash[:]), RepoInstructionsEnabled: &cc.RepoInstructionsEnabled,
			RepoInstructionsText: cc.RepoInstructionsText.String, RepoInstructionsDigest: hex.EncodeToString(instructionsHash[:]), CustomGuidanceApplied: &custom,
			HeadCommit: cc.HeadCommit.String, CodeContext: cc.CodeContext, GuidanceSnapshot: cc.GuidanceSnapshot.String,
			PlanCrossCheckCandidate: PlanCrossCheckCandidate{BaseCommit: cc.BaseCommit.String, PlanMd: cc.PlanMd.String,
				Milestones: cc.Milestones, RequiredCapabilities: cc.RequiredCapabilities, RequiredTools: cc.RequiredTools, SizeClass: cc.SizeClass.String},
			ModelSource: textPtr(cc.CheckerModelSource), EffortSource: textPtr(cc.CheckerEffortSource)}, nil
	}
	c := PlanCrossCheckCandidate{PlanMd: cc.PlanMd.String, Milestones: cc.Milestones,
		RequiredCapabilities: cc.RequiredCapabilities, RequiredTools: cc.RequiredTools,
		SizeClass: cc.SizeClass.String, BaseCommit: cc.BaseCommit.String, PlanningDiff: cc.PlanningDiff.String}
	var milestones []json.RawMessage
	if cc.RepoInstructionsCommit.Valid || cc.Stage != "plan" || cc.Round < 1 || cc.Round > config.MaxPlanCrossCheckMaxRevisions+1 || !cc.PlanMd.Valid || len(c.PlanMd) == 0 || len(c.PlanMd) > 256*1024 ||
		len(c.Milestones) > 256*1024 || json.Unmarshal(c.Milestones, &milestones) != nil || milestones == nil || len(milestones) > 64 ||
		len(c.PlanningDiff) > 512*1024 || len(c.BaseCommit) != 40 || strings.Trim(c.BaseCommit, "0123456789abcdefABCDEF") != "" ||
		len(c.RequiredCapabilities) > 64 || len(c.RequiredTools) > 64 || !cc.DeadlineAt.Valid {
		return nil, ErrCrossCheckRefused
	}
	digest, err := c.Digest()
	if len(semantic) > 0 && semantic[0] != nil {
		c.CandidateIdentityVersion, c.SemanticCandidate = semanticIdentityVersion, semantic[0]
		err = validateSemanticCheckerCandidate(c, cc.CandidateDigest)
		digest = cc.CandidateDigest
	}
	if err != nil || !bytes.Equal(digest, cc.CandidateDigest) {
		return nil, ErrCrossCheckRefused
	}
	return &ClaimPlanCrossCheck{Stage: cc.Stage, LeadRunID: cc.LeadRunID.String(), Round: cc.Round,
		CandidateDigest: hex.EncodeToString(cc.CandidateDigest), DeadlineAt: cc.DeadlineAt.Time,
		PlanCrossCheckCandidate: c, ModelSource: textPtr(cc.CheckerModelSource), EffortSource: textPtr(cc.CheckerEffortSource)}, nil
}

// singleFamilyCheckerCustody is the checker's credential custody rule (PRD #2149 D3,
// PRD #2460): a child holds only its OWN family's credential. A codex child carries no
// Anthropic token and EXACTLY ONE Codex credential source: the vendor Codex block, or (PRD
// #4574 M2) a provider binding whose engine is codex. A claude child carries no Codex
// credentials and EXACTLY ONE Claude credential source: the Anthropic token, or (PRD #4322 M2)
// a provider binding whose engine is claude. Any other harness, or a child holding both or
// neither, is refused, so a checker can never act as the lead's family.
func singleFamilyCheckerCustody(harness string, payload *ClaimPayload) bool {
	switch harness {
	case string(HarnessCodex):
		if payload.Secrets.AnthropicOAuthToken != "" || (payload.Secrets.Provider != nil && payload.Secrets.Provider.Engine != harnessCodex) {
			return false
		}
		return (payload.Secrets.Codex != nil) != (payload.Secrets.Provider != nil)
	case string(HarnessClaude):
		if payload.Secrets.Codex != nil || (payload.Secrets.Provider != nil && payload.Secrets.Provider.Engine != harnessClaude) {
			return false
		}
		return (payload.Secrets.AnthropicOAuthToken != "") != (payload.Secrets.Provider != nil)
	}
	return false
}

func (s *Service) assemblePlanCrossCheckInput(ctx context.Context, worker store.Worker, run store.Run, payload *ClaimPayload, resolutions ...*agenttmpl.CrossCheckResolution) error {
	if validateCrossCheckContext(run.IssueTitle, run.IssueDescription) != nil ||
		validateCrossCheckContext(payload.IssueTitle, payload.IssueDescription) != nil {
		return ErrCrossCheckRefused
	}
	if s.txBeginner == nil || run.UserID != worker.UserID || !run.ReportOnly || !singleFamilyCheckerCustody(run.Harness, payload) {
		return ErrCrossCheckRefused
	}
	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	persisted, err := q.GetCrossCheckByChild(ctx, pgconv.UUID(run.ID))
	if err != nil {
		return ErrCrossCheckRefused
	}
	var lead store.Run
	if persisted.Stage == "code" {
		lead, err = q.LockCodeCrossCheckLeadForVerdict(ctx, store.LockCodeCrossCheckLeadForVerdictParams{
			ChildID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration})
	} else {
		lead, err = q.LockPlanCrossCheckLeadForVerdict(ctx, store.LockPlanCrossCheckLeadForVerdictParams{
			ChildID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCrossCheckRefused
	}
	if err != nil {
		return err
	}
	locked, err := q.GetRunOwnedByWorkerForUpdate(ctx, store.GetRunOwnedByWorkerForUpdateParams{
		ID: run.ID, WorkerID: pgconv.UUID(worker.ID)})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCrossCheckRefused
	}
	if err != nil {
		return err
	}
	if validateCrossCheckContext(locked.IssueTitle, locked.IssueDescription) != nil {
		return ErrCrossCheckRefused
	}
	var modelSource, effortSource *string
	if len(resolutions) > 0 && resolutions[0] != nil {
		modelSource, effortSource = &resolutions[0].ModelSource, &resolutions[0].EffortSource
	}
	// PRD #4574 M2: the same-model guard runs under the lead verdict lock, after the checker's
	// config and provider binding are assembled and before the claim is recorded. A refusal rolls
	// this transaction back and settles through finishRunClaimTx's errCheckerPinUnavailable arm.
	var resolution *agenttmpl.CrossCheckResolution
	if len(resolutions) > 0 {
		resolution = resolutions[0]
	}
	if err := checkSameModel(ctx, q, lead, run, persisted, payload, resolution); err != nil {
		return err
	}
	var cc store.CrossCheck
	if persisted.Stage == "code" {
		cc, err = q.RecordCodeCrossCheckClaim(ctx, store.RecordCodeCrossCheckClaimParams{
			ChildID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration,
			CheckerModel: pgconv.TextPtr(payload.Config.DefaultModel), CheckerEffort: pgconv.TextPtr(payload.Config.DefaultEffort),
			CheckerModelSource: pgconv.TextPtr(modelSource), CheckerEffortSource: pgconv.TextPtr(effortSource)})
	} else {
		cc, err = q.RecordPlanCrossCheckClaim(ctx, store.RecordPlanCrossCheckClaimParams{
			ChildID: run.ID, WorkerID: pgconv.UUID(worker.ID), ClaimGeneration: run.ClaimGeneration,
			CheckerModel: pgconv.TextPtr(payload.Config.DefaultModel), CheckerEffort: pgconv.TextPtr(payload.Config.DefaultEffort),
			CheckerModelSource: pgconv.TextPtr(modelSource), CheckerEffortSource: pgconv.TextPtr(effortSource)})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCrossCheckRefused
	}
	if err != nil {
		return err
	}
	var semantic *apitypes.SemanticCandidate
	if cc.Stage == "plan" {
		semantic, err = rehydrateSemanticChecker(ctx, q, cc)
		if err != nil {
			return err
		}
	}
	input, err := crossCheckClaimInput(cc, semantic)
	if err != nil {
		return err
	}
	var steering *ClaimOwnerSteering
	if cc.Stage == "plan" {
		// Plan-only consent for the repo's root CLAUDE.md, read when the child is claimed (code
		// checks freeze theirs at creation). A missing repo row means no consent, not a refusal.
		consent := false
		if locked.RepoID.Valid {
			consent, err = q.GetPlanCrossCheckRepoInstructionsConsent(ctx, store.GetPlanCrossCheckRepoInstructionsConsentParams{
				RepoID: uuid.UUID(locked.RepoID.Bytes), UserID: locked.UserID})
			if errors.Is(err, pgx.ErrNoRows) {
				consent, err = false, nil
			}
			if err != nil {
				return err
			}
		}
		input.PlanRepoInstructionsEnabled = &consent
		// lead is the row LockPlanCrossCheckLeadForVerdict locked for this child; it need not
		// run on the claiming worker, so its kind is read here rather than through the
		// worker-owned PlanCrossCheckLeadKind lookup.
		if lead.Kind == runkind.SelfImprove {
			input.LeadKind = runkind.SelfImprove
		}
		// The lead's frozen issue-comment snapshot rides the plan checker claim only.
		payload.IssueComments = replayIssueComments(lead.ID, lead.IssueComments)
		// Issue #3841: a round frozen with owner steering delivers those exact bytes. No row is a
		// legacy round and carries no field; a row that fails its size, UTF-8 or digest check
		// refuses the claim rather than deliver corrupted steering. The digest is an integrity
		// check against corruption, not tamper-proofing: it is stored in the same row as the snapshot.
		row, e := q.GetOwnerSteering(ctx, cc.ID)
		if e != nil && !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if e == nil {
			steering = &ClaimOwnerSteering{Snapshot: row.Snapshot, Digest: hex.EncodeToString(row.Digest)}
			if verifyOwnerSteering(steering) != nil {
				return ErrCrossCheckRefused
			}
		}
	}
	payload.CrossCheck = input
	payload.CrossCheckOwnerSteering = steering
	if _, err := MarshalCrossCheckClaim(payload); err != nil {
		payload.CrossCheck = nil
		payload.CrossCheckOwnerSteering = nil
		payload.IssueComments = nil
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	payload.CrossCheck = input
	payload.CrossCheckOwnerSteering = steering
	return nil
}
