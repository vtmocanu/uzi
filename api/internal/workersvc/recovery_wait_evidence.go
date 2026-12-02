package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Diagnostics-only evidence of an adoption-refusal park (issue #4918). A retained_recovery_adoption_failed
// park with recovery_wait_detail secret_remediation_active or remediation_proof_unknown may carry a
// closed-set reason and one redacted finding record from the worker. The api stores it off the
// acknowledgement path and shows it to the run owner on the single-run read. Nothing reads it for a
// decision: the park transaction, its ACK, Resume, fresh-resume and every SQL fence are unchanged and
// recovery_wait_detail stays the only value they read. A path is never carried.

// The closed set of evidence reasons.
const (
	evidenceReasonFindingOnSource      = "finding_on_source"
	evidenceReasonRestrictedReachable  = "restricted_root_reachable"
	evidenceReasonRestrictedRelatedTip = "restricted_root_on_related_tip"
	evidenceReasonProofUnavailable     = "proof_unavailable"
)

const (
	evidenceDetectorGitleaksRule = "gitleaks_rule"
	evidenceDetectorExactValue   = "exact_value"
	evidenceRuleRunEnv           = "uzi-run-env"
	evidenceRuleProviderKey      = "uzi-provider-key"
	evidenceAttributionDetector  = "detector_commit"
)

// recoveryWaitEvidenceMaxRaw bounds each raw evidence field (the reason and the finding) in bytes.
const recoveryWaitEvidenceMaxRaw = 2048

// recoveryWaitEvidenceMaxMore is the largest "more" count a finding may carry.
const recoveryWaitEvidenceMaxMore = 999

// recoveryWaitEvidenceTimeout bounds the after-response write of one evidence record.
const recoveryWaitEvidenceTimeout = 2 * time.Second

// sqlStateSerializationFailure is the SQLSTATE of a serialization failure (40001).
const sqlStateSerializationFailure = "40001"

// The fixed drop codes. A violation logs one of these with the run id and nothing the worker sent.
const (
	evidenceDropDetailNotAccepted   = "detail_not_accepted"
	evidenceDropDetailAbsent        = "detail_absent"
	evidenceDropReasonAbsent        = "reason_absent"
	evidenceDropReasonOversize      = "reason_oversize"
	evidenceDropReasonNotString     = "reason_not_string"
	evidenceDropReasonUnknown       = "reason_unknown"
	evidenceDropPairing             = "pairing_mismatch"
	evidenceDropFindingNotAllowed   = "finding_not_allowed"
	evidenceDropFindingOversize     = "finding_oversize"
	evidenceDropFindingNull         = "finding_null"
	evidenceDropFindingNotObject    = "finding_not_object"
	evidenceDropFindingUnknownField = "finding_unknown_field"
	evidenceDropFindingMalformed    = "finding_malformed"
	evidenceDropCommit              = "finding_commit_invalid"
	evidenceDropDetectorGroup       = "finding_detector_group"
	evidenceDropDetector            = "finding_detector_invalid"
	evidenceDropRuleID              = "finding_rule_id_invalid"
	evidenceDropAttribution         = "finding_attribution_invalid"
	evidenceDropDetectorRule        = "finding_detector_rule_mismatch"
	evidenceDropAttributionDetector = "finding_attribution_detector_mismatch"
	evidenceDropVariable            = "finding_variable_invalid"
	evidenceDropVariableRule        = "finding_variable_rule_mismatch"
	evidenceDropMore                = "finding_more_invalid"
	evidenceDropMoreDetector        = "finding_more_without_detector"
	// The two scrub drops are partial: the reason stays (rule id) or the rest of the finding stays
	// (variable).
	evidenceDropRuleIDScrubbed   = "finding_rule_id_scrubbed"
	evidenceDropVariableScrubbed = "finding_variable_scrubbed"
	// A variable name containing an AWS access-key-id shape is omitted and the rest kept, like a
	// scrubbed variable but by its own deterministic check.
	evidenceDropVariableKeyShaped = "finding_variable_key_shaped"
)

// The worker-input grammars, mirrored by the rrwe_* CHECK constraints of migration
// 00594_run_recovery_wait_evidence.sql. Go's $ matches only at the end of the text, as PostgreSQL's
// does by default, so neither accepts a trailing newline.
var (
	evidenceCommitRE   = regexp.MustCompile(`^[0-9a-f]{12}$`)
	evidenceRuleIDRE   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	evidenceVariableRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	// evidenceAWSKeyIDRE finds an AWS access-key-id shape (a long-term AK-prefix or a temporary
	// AS-prefix key id, then IA and 16 upper-case letters or digits) anywhere in a name. It mirrors
	// the worker's AWS_KEY_ID_RE in agent/src/secret-finding-render.ts, widened to the temporary
	// prefix, and is built from fragments so no token-shaped literal sits in source. The scrub
	// (ScrubUntrustedText) has no AWS family, so scrubEvidenceFinding cannot catch it.
	evidenceAWSKeyIDRE = regexp.MustCompile("(?:AK|AS)" + "IA[A-Z0-9]{16}")
)

// RecoveryWaitEvidence is the validated evidence of one adoption-refusal park: a closed-set Reason
// and, for the three active classes, at most one Finding.
type RecoveryWaitEvidence struct {
	Reason  string
	Finding *RecoveryWaitFinding
}

// RecoveryWaitFinding is the validated redacted finding record. An empty string and a zero More
// mean absent. Detector, RuleID and Attribution are set together or all empty.
type RecoveryWaitFinding struct {
	Commit      string
	Detector    string
	RuleID      string
	Attribution string
	Variable    string
	More        int
}

// recoveryWaitFindingWire is the strict wire shape of recovery_detail_finding. A member sent as
// JSON null reads as absent; commit is required, so a null commit is refused.
type recoveryWaitFindingWire struct {
	Commit      *string `json:"commit"`
	Detector    *string `json:"detector"`
	RuleID      *string `json:"rule_id"`
	Attribution *string `json:"attribution"`
	Variable    *string `json:"variable"`
	More        *int    `json:"more"`
}

// evidenceDetailForReason is the one recovery_wait_detail a reason pairs with.
func evidenceDetailForReason(reason string) string {
	if reason == evidenceReasonProofUnavailable {
		return RecoveryDetailRemediationProofUnknown
	}
	return RecoveryDetailSecretRemediationActive
}

func validEvidenceReason(reason string) bool {
	switch reason {
	case evidenceReasonFindingOnSource, evidenceReasonRestrictedReachable, evidenceReasonRestrictedRelatedTip, evidenceReasonProofUnavailable:
		return true
	}
	return false
}

// recoveryWaitEvidenceOf validates the diagnostics-only evidence of a recovery_wait park request. It
// is pure and never refuses anything: a violation yields a fixed drop code, never the offending value.
//
//   - Both evidence fields absent: (nil, ""), the ordinary park without evidence.
//   - A violation of any rule: (nil, code), the whole evidence dropped.
//   - A finding whose rule id is changed by ScrubUntrustedText (token-shaped): the finding is dropped
//     and the reason kept, (reason-only evidence, code). A variable the scrub changes is omitted and
//     the rest of the finding kept, (evidence, code). A variable name containing an AWS access-key-id
//     shape is omitted the same way, under its own code.
//
// The rules mirror the rrwe_* CHECKs of the run_recovery_wait_evidence table and add what a CHECK
// cannot: the request must pass validateRecoveryDetail, the reason must pair with the detail, a
// finding must fit the strict wire shape and the grammar of every member must hold.
func recoveryWaitEvidenceOf(req StateRequest) (*RecoveryWaitEvidence, string) {
	if len(req.RecoveryDetailReason) == 0 && len(req.RecoveryDetailFinding) == 0 {
		return nil, ""
	}
	if err := validateRecoveryDetail(req); err != nil {
		return nil, evidenceDropDetailNotAccepted
	}
	if req.RecoveryDetail == nil {
		return nil, evidenceDropDetailAbsent
	}
	reason, code := parseEvidenceReason(req.RecoveryDetailReason)
	if code != "" {
		return nil, code
	}
	if evidenceDetailForReason(reason) != *req.RecoveryDetail {
		return nil, evidenceDropPairing
	}
	ev := &RecoveryWaitEvidence{Reason: reason}
	if len(req.RecoveryDetailFinding) == 0 {
		return ev, ""
	}
	if reason == evidenceReasonProofUnavailable {
		return nil, evidenceDropFindingNotAllowed
	}
	finding, code := parseEvidenceFinding(req.RecoveryDetailFinding)
	if code != "" {
		return nil, code
	}
	// The scrub phase runs last, after the structure is proven, so a value that is both malformed and
	// token-shaped is dropped whole.
	keep, code := scrubEvidenceFinding(finding)
	if keep {
		ev.Finding = finding
		if code == "" && evidenceAWSKeyIDRE.MatchString(finding.Variable) {
			finding.Variable = ""
			code = evidenceDropVariableKeyShaped
		}
	}
	return ev, code
}

// scrubEvidenceFinding is the last, defence-in-depth gate on the two free-text members of a
// structurally valid finding: a member ScrubUntrustedText rewrites is token-shaped. A rule id the
// scrub rewrites is untrusted free text, so the whole finding is dropped (keep false). A variable the
// scrub rewrites is only that name, so it is cleared from f and the rest is kept. The variable
// grammar admits no lowercase letter and no hyphen, which every pattern of the scrub requires, so the
// variable arm is not reached through recoveryWaitEvidenceOf today; it stays so a later widening of
// that grammar cannot let a token-shaped name through.
func scrubEvidenceFinding(f *RecoveryWaitFinding) (keep bool, code string) {
	if f.RuleID != "" && ScrubUntrustedText(f.RuleID) != f.RuleID {
		return false, evidenceDropRuleIDScrubbed
	}
	if f.Variable != "" && ScrubUntrustedText(f.Variable) != f.Variable {
		f.Variable = ""
		return true, evidenceDropVariableScrubbed
	}
	return true, ""
}

// parseEvidenceReason decodes the raw reason, which must be a JSON string naming one closed-set reason.
func parseEvidenceReason(raw json.RawMessage) (string, string) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0:
		return "", evidenceDropReasonAbsent
	case len(raw) > recoveryWaitEvidenceMaxRaw:
		return "", evidenceDropReasonOversize
	case raw[0] != '"':
		return "", evidenceDropReasonNotString
	}
	var reason string
	if err := json.Unmarshal(raw, &reason); err != nil {
		return "", evidenceDropReasonNotString
	}
	if !validEvidenceReason(reason) {
		return "", evidenceDropReasonUnknown
	}
	return reason, ""
}

// parseEvidenceFinding strictly decodes and validates one finding record.
func parseEvidenceFinding(raw json.RawMessage) (*RecoveryWaitFinding, string) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) > recoveryWaitEvidenceMaxRaw:
		return nil, evidenceDropFindingOversize
	case bytes.Equal(raw, []byte("null")):
		return nil, evidenceDropFindingNull
	case len(raw) == 0 || raw[0] != '{':
		return nil, evidenceDropFindingNotObject
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w recoveryWaitFindingWire
	if err := dec.Decode(&w); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field") {
			return nil, evidenceDropFindingUnknownField
		}
		return nil, evidenceDropFindingMalformed
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, evidenceDropFindingMalformed
	}

	if w.Commit == nil || !evidenceCommitRE.MatchString(*w.Commit) {
		return nil, evidenceDropCommit
	}
	f := &RecoveryWaitFinding{Commit: *w.Commit}
	detector := w.Detector != nil
	if detector != (w.RuleID != nil) || detector != (w.Attribution != nil) {
		return nil, evidenceDropDetectorGroup
	}
	if detector {
		switch *w.Detector {
		case evidenceDetectorGitleaksRule, evidenceDetectorExactValue:
		default:
			return nil, evidenceDropDetector
		}
		if !evidenceRuleIDRE.MatchString(*w.RuleID) {
			return nil, evidenceDropRuleID
		}
		switch *w.Attribution {
		case "commit_hit", "object_history", "scanned_tip", "path_change", evidenceAttributionDetector:
		default:
			return nil, evidenceDropAttribution
		}
		exactRule := *w.RuleID == evidenceRuleRunEnv || *w.RuleID == evidenceRuleProviderKey
		if (*w.Detector == evidenceDetectorExactValue) != exactRule {
			return nil, evidenceDropDetectorRule
		}
		if (*w.Attribution == evidenceAttributionDetector) != (*w.Detector == evidenceDetectorGitleaksRule) {
			return nil, evidenceDropAttributionDetector
		}
		f.Detector, f.RuleID, f.Attribution = *w.Detector, *w.RuleID, *w.Attribution
	}
	if w.Variable != nil {
		if !evidenceVariableRE.MatchString(*w.Variable) {
			return nil, evidenceDropVariable
		}
		if !detector || *w.RuleID != evidenceRuleRunEnv {
			return nil, evidenceDropVariableRule
		}
		f.Variable = *w.Variable
	}
	if w.More != nil {
		if !detector {
			return nil, evidenceDropMoreDetector
		}
		if *w.More < 1 || *w.More > recoveryWaitEvidenceMaxMore {
			return nil, evidenceDropMore
		}
		f.More = *w.More
	}
	return f, ""
}

// queueRecoveryWaitEvidence enqueues the after-response write of the evidence an APPLIED
// adoption-failed park carried. It runs after the park transaction committed and can neither fail
// nor delay it: validation never errors, a violation only logs its fixed code, and the write is a
// job that Service.afterResponse hands to the background seam once the response was written. stamp
// is the park's own episode, the RETURNING row's recovery_wait_count after the park's +1, never
// the count read before the update.
func (s *Service) queueRecoveryWaitEvidence(ctx context.Context, req StateRequest, parked store.Run) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("recovery wait evidence: enqueue panicked", "run", parked.ID)
		}
	}()
	if req.RecoveryCause == nil || *req.RecoveryCause != recoveryCauseRetainedRecoveryAdoptionFailed {
		return
	}
	ev, drop := recoveryWaitEvidenceOf(req)
	if drop != "" {
		slog.Warn("recovery wait evidence: dropped", "run", parked.ID, "code", drop)
	}
	if ev == nil {
		return
	}
	runID, stamp := parked.ID, parked.RecoveryWaitCount
	s.afterResponse(ctx, func() { s.storeRecoveryWaitEvidence(ctx, runID, stamp, *ev) })
}

// storeRecoveryWaitEvidence is the job: one guarded upsert on the pool, never the park's
// transaction, under its own timeout that survives the request's cancellation. A failure, a timeout
// and a no-op (0 rows: the run moved on or the pairing no longer holds) only log a fixed message
// with the run id; so does a 40001 serialization failure (see below). It is never retried.
func (s *Service) storeRecoveryWaitEvidence(base context.Context, runID uuid.UUID, stamp int32, ev RecoveryWaitEvidence) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("recovery wait evidence: write panicked", "run", runID)
		}
	}()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(base), recoveryWaitEvidenceTimeout)
	defer cancel()
	params := store.UpsertRunRecoveryWaitEvidenceParams{RunID: runID, Stamp: stamp, Reason: ev.Reason}
	if f := ev.Finding; f != nil {
		params.FindingCommit = pgtype.Text{String: f.Commit, Valid: true}
		params.FindingDetector = pgconv.TextOrNull(f.Detector)
		params.FindingRuleID = pgconv.TextOrNull(f.RuleID)
		params.FindingAttribution = pgconv.TextOrNull(f.Attribution)
		params.FindingVariable = pgconv.TextOrNull(f.Variable)
		if f.More > 0 {
			params.FindingMore = pgconv.Int4Ptr(&f.More)
		}
	}
	rows, err := s.q.UpsertRunRecoveryWaitEvidence(ctx, params)
	var pgErr *pgconn.PgError
	switch {
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		slog.Warn("recovery wait evidence: write timed out", "run", runID)
	case err != nil && errors.As(err, &pgErr) && pgErr.Code == sqlStateSerializationFailure:
		// Only under a REPEATABLE READ or SERIALIZABLE default, e.g. a concurrent writer locked the run
		// row (whether or not it moved the park) or wrote this evidence row first. Nothing was written:
		// the run keeps what the concurrent writer left, and a park that is still current shows the
		// owner the fallback, the outcome D11 accepts for a lost write.
		slog.Info("recovery wait evidence: write was a no-op (serialization failure)", "run", runID)
	case err != nil:
		slog.Warn("recovery wait evidence: write failed", "run", runID)
	case rows == 0:
		slog.Info("recovery wait evidence: write was a no-op (stale or unpaired)", "run", runID)
	}
}

// RecoveryWaitEvidenceForOwner reads the stored evidence of run for its owner. It returns the reason
// and finding to show, or "" and nil when there is nothing to show: no row, a row of another park
// episode (its stamp is not the run's current recovery_wait_count), a run that is not parked at
// retained_recovery_adoption_failed with an active-remediation or proof-unknown detail, or a
// reason that does not pair with that detail. The read is bound to viewerID through the run, so a
// caller that is not the owner gets nothing. A lookup error is returned for the caller to log;
// it must never fail the run read.
func (s *Service) RecoveryWaitEvidenceForOwner(ctx context.Context, viewerID uuid.UUID, run store.Run) (string, *apitypes.RecoveryWaitFindingDTO, error) {
	if run.UserID != viewerID || run.Status != "recovery_wait" || !run.RecoveryWaitCause.Valid ||
		run.RecoveryWaitCause.String != recoveryCauseRetainedRecoveryAdoptionFailed || !run.RecoveryWaitDetail.Valid {
		return "", nil, nil
	}
	switch run.RecoveryWaitDetail.String {
	case RecoveryDetailSecretRemediationActive, RecoveryDetailRemediationProofUnknown:
	default:
		return "", nil, nil
	}
	row, err := s.q.GetRunRecoveryWaitEvidence(ctx, store.GetRunRecoveryWaitEvidenceParams{RunID: run.ID, ViewerID: viewerID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("read recovery wait evidence: %w", err)
	}
	// Load-bearing, do not remove: the upsert guard sees only its own snapshot, so this stamp and
	// pairing check is what hides another episode's row.
	if row.RecoveryWaitCount != run.RecoveryWaitCount || !validEvidenceReason(row.Reason) ||
		evidenceDetailForReason(row.Reason) != run.RecoveryWaitDetail.String {
		return "", nil, nil
	}
	if !row.FindingCommit.Valid {
		return row.Reason, nil, nil
	}
	finding := &apitypes.RecoveryWaitFindingDTO{
		Commit:      row.FindingCommit.String,
		Detector:    textPtr(row.FindingDetector),
		RuleID:      textPtr(row.FindingRuleID),
		Attribution: textPtr(row.FindingAttribution),
		Variable:    textPtr(row.FindingVariable),
	}
	if row.FindingMore.Valid {
		more := int(row.FindingMore.Int32)
		finding.More = &more
	}
	return row.Reason, finding, nil
}
