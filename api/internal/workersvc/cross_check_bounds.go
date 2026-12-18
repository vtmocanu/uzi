package workersvc

import (
	"encoding/hex"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const crossCheckEnvelopeBytes = 2 * 1024 * 1024

func validateCrossCheckContext(title, body string) error {
	if len(title) > 4096 || len(body) > 262144 || !utf8.ValidString(title) || !utf8.ValidString(body) {
		return ErrCrossCheckRefused
	}
	return nil
}

// ValidateCrossCheckClaim validates the decoded kind, independently of transport
// markers. Ordinary claims retain their existing validation and encoding behavior.
func ValidateCrossCheckClaim(payload *ClaimPayload) error {
	if payload == nil {
		return ErrCrossCheckRefused
	}
	if payload.Kind != runkind.CrossCheck {
		if payload.CrossCheckOwnerSteering != nil {
			return ErrCrossCheckRefused
		}
		return nil
	}
	if err := validateCrossCheckContext(payload.IssueTitle, payload.IssueDescription); err != nil {
		return err
	}
	input := payload.CrossCheck
	if input == nil {
		return ErrCrossCheckRefused
	}
	leadID, err := uuid.Parse(input.LeadRunID)
	if err != nil || leadID == uuid.Nil || input.LeadRunID == payload.RunID || !input.DeadlineAt.After(time.Time{}) {
		return ErrCrossCheckRefused
	}
	digest, err := hex.DecodeString(input.CandidateDigest)
	if err != nil || len(digest) != 32 {
		return ErrCrossCheckRefused
	}
	// lead_kind is plan-stage only and only ever "self_improve"; anything else is refused.
	if input.LeadKind != "" && (input.Stage != "plan" || input.LeadKind != runkind.SelfImprove) {
		return ErrCrossCheckRefused
	}
	var guidanceDigest, instructionsDigest []byte
	instructionsEnabled := false
	if input.Stage == "code" {
		if input.PlanRepoInstructionsEnabled != nil {
			return ErrCrossCheckRefused
		}
		if input.RepoInstructionsEnabled != nil {
			instructionsEnabled = *input.RepoInstructionsEnabled
		}
		if input.GuidanceDigest != "" {
			guidanceDigest, err = hex.DecodeString(input.GuidanceDigest)
			if err != nil || len(guidanceDigest) != 32 {
				return ErrCrossCheckRefused
			}
		}
		if input.RepoInstructionsDigest != "" {
			instructionsDigest, err = hex.DecodeString(input.RepoInstructionsDigest)
			if err != nil || len(instructionsDigest) != 32 {
				return ErrCrossCheckRefused
			}
		}
		if input.CustomGuidanceApplied != nil && *input.CustomGuidanceApplied != (input.GuidanceSnapshot != "") {
			return ErrCrossCheckRefused
		}
	} else if input.CoverageSupported || input.RepoInstructionsCommit != nil || input.RepoInstructionsEnabled != nil || input.CustomGuidanceApplied != nil ||
		input.GuidanceDigest != "" || input.RepoInstructionsDigest != "" || input.RepoInstructionsText != "" {
		return ErrCrossCheckRefused
	}
	if payload.IssueComments != nil && input.Stage != "plan" {
		return ErrCrossCheckRefused
	}
	if payload.CrossCheckOwnerSteering != nil {
		if input.Stage != "plan" || verifyOwnerSteering(payload.CrossCheckOwnerSteering) != nil {
			return ErrCrossCheckRefused
		}
	}
	if input.CandidateIdentityVersion != "" || input.SemanticCandidate != nil {
		if input.Stage != "plan" || validateSemanticCheckerCandidate(input.PlanCrossCheckCandidate, digest) != nil {
			return ErrCrossCheckRefused
		}
	}
	_, err = crossCheckCandidateInput(store.CrossCheck{
		Stage: input.Stage, Round: input.Round, LeadRunID: leadID,
		HeadCommit:  pgtype.Text{String: input.HeadCommit, Valid: input.HeadCommit != ""},
		CodeContext: input.CodeContext, GuidanceSnapshot: pgtype.Text{String: input.GuidanceSnapshot, Valid: true},
		GuidanceText: pgtype.Text{String: input.GuidanceSnapshot, Valid: true}, GuidanceDigest: guidanceDigest,
		RepoInstructionsEnabled: instructionsEnabled, RepoInstructionsText: pgtype.Text{String: input.RepoInstructionsText, Valid: true},
		RepoInstructionsCommit: pgconv.TextPtr(input.RepoInstructionsCommit), RepoInstructionsDigest: instructionsDigest,
		PlanMd: pgtype.Text{String: input.PlanMd, Valid: true}, Milestones: input.Milestones,
		RequiredCapabilities: input.RequiredCapabilities, RequiredTools: input.RequiredTools,
		SizeClass:       pgtype.Text{String: input.SizeClass, Valid: true},
		BaseCommit:      pgtype.Text{String: input.BaseCommit, Valid: true},
		PlanningDiff:    pgtype.Text{String: input.PlanningDiff, Valid: true},
		CandidateDigest: digest, DeadlineAt: pgtype.Timestamptz{Time: input.DeadlineAt, Valid: true},
	}, input.SemanticCandidate)
	return err
}

// MarshalCrossCheckClaim returns the exact JSON encoder representation, including
// its newline, for the handler to write unchanged. Errors never include payload
// bytes. The checker limit counts HTML escaping and applies without a marker. For a
// checker claim, the optional issue comments and lead_kind ride along only when the result
// still fits under the limit, and the owner steering only within its own growth bound.
// The validation callers use this form; only the response path needs the omission report.
func MarshalCrossCheckClaim(payload *ClaimPayload) ([]byte, error) {
	raw, _, err := MarshalCrossCheckClaimReport(payload)
	return raw, err
}

// MarshalCrossCheckClaimReport is MarshalCrossCheckClaim plus whether a requested lead_kind was
// left off because the claim carrying it encoded at or above the envelope limit. It never logs:
// the claim is marshalled for validation as well as for the response, so only the response
// path reports the omission (#5184). Every error return carries false.
func MarshalCrossCheckClaimReport(payload *ClaimPayload) ([]byte, bool, error) {
	if err := ValidateCrossCheckClaim(payload); err != nil {
		return nil, false, err
	}
	// For a checker claim the envelope limit is evaluated on the payload WITHOUT the steering
	// field, the issue comments or lead_kind, so a claim's accept/refuse decision never depends on
	// whether they ride along.
	// Steering growth is bounded separately by ownerSteeringWireMaxBytes; comments are kept only
	// when the result still fits under the limit. lead_kind is attached last, only when the result
	// (with any kept comments) still fits under that same limit: the worker's readCrossCheckText
	// in agent/src/client.ts caps the body at the limit, plus the steering allowance only when the
	// steering marker is sent, so lead_kind is never sent past the limit. Steering carries lead_kind
	// only when it was attached. A shallow copy keeps the caller's payload intact, and the checker
	// input is copied too so lead_kind can be toggled without touching the caller's CrossCheck.
	cp := *payload
	steering := payload.CrossCheckOwnerSteering
	comments := payload.IssueComments
	cp.CrossCheckOwnerSteering = nil
	var checkerInput *ClaimPlanCrossCheck
	leadKind := ""
	leadKindOmitted := false
	if payload.Kind == runkind.CrossCheck {
		// Only a checker claim decides whether its comments fit; ordinary claims keep them as before.
		cp.IssueComments = nil
		// ValidateCrossCheckClaim has verified payload.CrossCheck is non-nil for this kind.
		input := *payload.CrossCheck
		leadKind, input.LeadKind = input.LeadKind, ""
		checkerInput = &input
		cp.CrossCheck = checkerInput
	}
	raw, err := json.Marshal(&cp)
	if err != nil {
		if payload.Kind == runkind.CrossCheck {
			return nil, false, ErrCrossCheckRefused
		}
		return nil, false, err
	}
	if payload.Kind == runkind.CrossCheck {
		limit := crossCheckEnvelopeBytes
		// ValidateCrossCheckClaim has verified the complete candidate and digest.
		if payload.CrossCheck.CandidateIdentityVersion == semanticIdentityVersion && payload.CrossCheck.SemanticCandidate != nil {
			limit = 64 << 20
		}
		if len(raw) >= limit {
			return nil, false, ErrCrossCheckRefused
		}
		withComments := false
		if comments != nil {
			cp.IssueComments = comments
			if wc, err := json.Marshal(&cp); err == nil && len(wc) < limit {
				raw, withComments = wc, true
			}
			cp.IssueComments = nil
		}
		if leadKind != "" {
			checkerInput.LeadKind = leadKind
			if withComments {
				cp.IssueComments = comments
			}
			wl, err := json.Marshal(&cp)
			switch {
			case err == nil && len(wl) < limit:
				raw = wl
			case err == nil:
				// Too large: not attached. Clear it again so the steering marshal below stays
				// without it, and report the size omission to the caller.
				checkerInput.LeadKind = ""
				leadKindOmitted = true
			default:
				// Not attached on an encode error either (unreachable: the same struct already
				// encoded without this plain string field). Same fallback, but not a size omission.
				checkerInput.LeadKind = ""
			}
			cp.IssueComments = nil
		}
		if steering != nil {
			// checkerInput.LeadKind is non-empty only when lead_kind was attached above, so this
			// marshal carries it exactly as it carries comments: only if it was attached.
			cp.CrossCheckOwnerSteering = steering
			if withComments {
				cp.IssueComments = comments
			}
			with, err := json.Marshal(&cp)
			if err != nil || len(with)-len(raw) > ownerSteeringWireMaxBytes {
				return nil, false, ErrCrossCheckRefused
			}
			raw = with
		}
	}
	return append(raw, '\n'), leadKindOmitted, nil
}

// Preserve a successful mint's identity when a later checker guard refuses the
// payload; finishRunClaim must settle that exact capability rather than the snapshot.
func crossCheckAssemblyError(payload *ClaimPayload, err error) error {
	if payload != nil && payload.Secrets.Codex != nil {
		epoch, secret, ok := parseCodexCapability(payload.Secrets.Codex.Capability)
		if ok {
			return &codexMintedClaimError{cause: err, epoch: epoch, hash: hashCodexCapability(secret)}
		}
	}
	return err
}
