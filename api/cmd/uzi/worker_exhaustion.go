package main

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

const workerRequeueExhaustedCause = "worker_requeue_exhausted"

func isWorkerRecoveryExhausted(r apitypes.RunDTO) bool {
	return r.Status == statusRecoveryWait && strOr(r.RecoveryWaitCause, "") == workerRequeueExhaustedCause
}

func workerRecoveryAllowance(r apitypes.RunDTO) string {
	allowance := "automatic requeue allowance unknown"
	if w := r.WorkerRecovery; w != nil {
		allowance = fmt.Sprintf("%d of %d automatic requeues used · %d remaining · episode %d", w.EpisodeUsed, w.AutomaticRequeueLimit, w.EpisodeRemaining, w.Episode)
	}
	return fmt.Sprintf("%s · lifetime charged count %d", allowance, r.RequeueCount)
}

func workerExhaustionLine(r apitypes.RunDTO) string {
	if isRecoveryDecisionPark(r) {
		return recoveryDecisionLine(r)
	}
	if isMemoryHold(r) {
		return memoryHoldLine(r)
	}
	if !isWorkerRecoveryExhausted(r) {
		return ""
	}
	id := cellText(r.ID)
	return "worker recovery exhausted · " + workerRecoveryAllowance(r) +
		" · owner Resume: uzi run resume " + id + "; Cancel: uzi run cancel " + id +
		" · no automatic resume; only owner Resume starts a fresh allowance" +
		freshResumeHintSuffix(r)
}

// workerExhaustionEvidence describes the server's historical observation, never
// current availability or an entitlement to export.
func workerExhaustionEvidence(r apitypes.RunDTO) []string {
	if isMemoryHold(r) {
		return []string{"Source/archive availability and latest local edits are unverified. Historical checkpoints and captures do not verify current availability or latest edits."}
	}
	if !isWorkerRecoveryExhausted(r) && !isRecoveryDecisionPark(r) {
		return nil
	}
	if r.WorkerRecovery == nil || r.WorkerRecovery.Evidence == nil {
		if isRecoveryDecisionPark(r) {
			return []string{"Recovery evidence unavailable or unknown. Source/archive availability and latest local edits are unverified."}
		}
		return []string{"Recovery evidence unavailable or unknown."}
	}
	e := r.WorkerRecovery.Evidence
	var lines []string
	if isRecoveryDecisionPark(r) {
		lines = append(lines, "Historical evidence: source/archive availability and latest local edits are unverified.")
	}
	if e.CheckpointTip != nil && *e.CheckpointTip != "" {
		when := " before this hold"
		if isRecoveryDecisionPark(r) {
			when = ""
		}
		lines = append(lines, "The server recorded checkpoint "+cellText(*e.CheckpointTip)+when+". Current availability and the latest local edits are not verified.")
	}
	if e.AvailableCapture {
		stamp := "an unknown time"
		if !e.RecordedAt.IsZero() {
			stamp = e.RecordedAt.UTC().Format(time.RFC3339)
		}
		lines = append(lines, "A recovery capture was recorded as available at "+stamp+". It may later expire or be discarded; it may not contain the latest local edits.")
	}
	var uncertain []string
	if e.PublicationUncertain {
		uncertain = append(uncertain, "publication pending or uncertain")
	}
	if e.CaptureUncertain {
		uncertain = append(uncertain, "capture pending or uncertain")
	}
	if e.CustodyUncertain {
		uncertain = append(uncertain, "retained source custody uncertain")
	}
	if e.Unknown || (len(lines) == 0 && len(uncertain) == 0) {
		uncertain = append(uncertain, "evidence unavailable or unknown")
	}
	if len(uncertain) > 0 {
		lines = append(lines, "Recorded recovery uncertainty: "+strings.Join(uncertain, "; ")+".")
	}
	return lines
}

// workerExhaustionTUILines puts owner actions and historical caveats before
// values that a narrow terminal may clip. Each entry occupies one physical row.
func workerExhaustionTUILines(r apitypes.RunDTO) []string {
	if isRecoveryDecisionPark(r) {
		return recoveryDecisionTUILines(r)
	}
	if isMemoryHold(r) {
		return memoryHoldTUILines(r)
	}
	if !isWorkerRecoveryExhausted(r) {
		return nil
	}
	lines := []string{"worker recovery exhausted · owner Resume or Cancel"}
	if w := r.WorkerRecovery; w != nil {
		lines = append(lines, fmt.Sprintf("%d of %d automatic requeues used · %d remaining", w.EpisodeUsed, w.AutomaticRequeueLimit, w.EpisodeRemaining),
			fmt.Sprintf("episode %d · lifetime charged count %d", w.Episode, r.RequeueCount))
	} else {
		lines = append(lines, "automatic requeue allowance unknown", fmt.Sprintf("lifetime charged count %d", r.RequeueCount))
	}
	lines = append(lines, "Resume: uzi run resume "+cellText(r.ID), "Cancel: uzi run cancel "+cellText(r.ID),
		"Only owner Resume starts a fresh allowance; no auto-resume.")
	if r.WorkerRecovery == nil || r.WorkerRecovery.Evidence == nil {
		return append(lines, "Recovery evidence unavailable or unknown.")
	}
	e := r.WorkerRecovery.Evidence
	lines = append(lines, "Historical evidence: availability/latest edits unverified.")
	if e.CheckpointTip != nil && *e.CheckpointTip != "" {
		lines = append(lines, "Recorded checkpoint: "+cellText(*e.CheckpointTip))
	}
	if e.AvailableCapture {
		stamp := "unknown time"
		if !e.RecordedAt.IsZero() {
			stamp = e.RecordedAt.UTC().Format(time.RFC3339)
		}
		lines = append(lines, "Capture may expire/discard, lack latest edits: "+stamp)
	}
	if e.PublicationUncertain {
		lines = append(lines, "Recorded publication pending or uncertain.")
	}
	if e.CaptureUncertain {
		lines = append(lines, "Recorded capture pending or uncertain.")
	}
	if e.CustodyUncertain {
		lines = append(lines, "Recorded retained source custody uncertain.")
	}
	if e.Unknown || (e.CheckpointTip == nil && !e.AvailableCapture && !e.PublicationUncertain && !e.CaptureUncertain && !e.CustodyUncertain) {
		lines = append(lines, "Recovery evidence unavailable or unknown.")
	}
	return lines
}

func workerExhaustionRows(r apitypes.RunDTO) [][]string {
	if !isOwnerRequiredWorkerHold(r) && !isRecoveryDecisionPark(r) {
		return nil
	}
	label := "WORKER_RECOVERY"
	if isRecoveryDecisionPark(r) {
		label = "RETAINED_RECOVERY"
		if strOr(r.RecoveryWaitCause, "") == "codex_idle_stall" {
			label = "CODEX_IDLE_STALL"
		}
	}
	if isMemoryHold(r) {
		label = "MEMORY_HOLD"
	}
	rows := [][]string{{label, workerExhaustionLine(r)}}
	for _, line := range workerExhaustionEvidence(r) {
		rows = append(rows, []string{"RECOVERY_EVIDENCE", line})
	}
	return rows
}

// Closed-set recovery_wait_reason values (issue #4918). A client renders only these; an unknown
// value reads as absent and is never printed.
const (
	remediationReasonFindingOnSource      = "finding_on_source"
	remediationReasonRestrictedReachable  = "restricted_root_reachable"
	remediationReasonRestrictedRelatedTip = "restricted_root_on_related_tip"
	remediationReasonProofUnavailable     = "proof_unavailable"
)

// The fixed copy of the remediation evidence block (issue #4918). The web renders the same facts.
const (
	remediationReasonUnavailableCopy = "Reason not shown: not recorded for this hold, or visible to the run owner only."
	remediationFindingMissingCopy    = "Finding not recorded (detector and commit unavailable)."
	remediationFindingMalformedCopy  = "Finding record in an unrecognised format."
	remediationPathWithheldCopy      = "path withheld"
	remediationJoin                  = " · "
)

// The grammars the api enforces on a finding record before it stores one. A client re-checks them
// and never prints a member that fails, so a record outside them reads as unrecognised.
var (
	remediationCommitRE   = regexp.MustCompile(`^[0-9a-f]{12}$`)
	remediationRuleIDRE   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	remediationVariableRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
)

// remediationMoreMax mirrors the api's recoveryWaitEvidenceMaxMore in
// api/internal/workersvc/recovery_wait_evidence.go: a larger further-findings count is out of range
// and is not shown.
const remediationMoreMax = 999

// remediationEvidenceApplies reports the only park that carries remediation evidence: a run held
// at retained_recovery_adoption_failed with the secret_remediation_active or
// remediation_proof_unknown detail. Every other park keeps its generic copy.
func remediationEvidenceApplies(r apitypes.RunDTO) bool {
	if r.Status != statusRecoveryWait {
		return false
	}
	switch adoptionFailedDetail(r) {
	case recoveryDetailSecretRemediationActive, recoveryDetailRemediationProofUnknown:
		return true
	}
	return false
}

// remediationEvidence is the rendered form of one run's evidence: the closed-set reason ("" when
// the server sent none or one this client does not know), its sentence, and the finding line
// ("" when the reason takes no finding).
type remediationEvidence struct {
	reason   string
	sentence string
	finding  string
}

// remediationEvidenceOf renders the evidence a run's single-run read carried. The reason decides
// everything: an absent or unknown reason shows the fallback sentence and no finding, and
// proof_unavailable shows its sentence and no finding even when one was sent.
func remediationEvidenceOf(reason *string, finding *apitypes.RecoveryWaitFindingDTO) remediationEvidence {
	e := remediationEvidence{sentence: remediationReasonUnavailableCopy}
	if reason == nil {
		return e
	}
	switch *reason {
	case remediationReasonFindingOnSource:
		e.sentence = "A secret-scan finding on the retained source."
	case remediationReasonRestrictedReachable:
		e.sentence = "A restricted commit is reachable from the retained source."
	case remediationReasonRestrictedRelatedTip:
		e.sentence = "A restricted commit is reachable from a related tip the guard must prove."
	case remediationReasonProofUnavailable:
		e.sentence = "The remediation proof was unavailable (missing, untrusted, unknown or stale)."
	default:
		return e
	}
	e.reason = *reason
	if e.reason != remediationReasonProofUnavailable {
		e.finding = remediationFindingLine(e.reason, finding)
	}
	return e
}

// reasonCell is the `uzi run get` REMEDIATION_REASON value: the closed-set reason and its sentence,
// or the fallback sentence alone.
func (e remediationEvidence) reasonCell() string {
	if e.reason == "" {
		return e.sentence
	}
	return e.reason + remediationJoin + e.sentence
}

// lines is the prose form drawn where there are no row labels (the TUI pane and the follow notice).
func (e remediationEvidence) lines() []string {
	if e.finding == "" {
		return []string{e.sentence}
	}
	return []string{e.sentence, e.finding}
}

// remediationFindingLine renders the one redacted finding record of an active reason. Every member
// is untrusted: it must fit the api's grammar and still passes cellText, and a record that does not
// fit reads as unrecognised without printing any of it. The api never carries a path, so the line
// says only that the path is withheld.
func remediationFindingLine(reason string, f *apitypes.RecoveryWaitFindingDTO) string {
	if f == nil {
		return remediationFindingMissingCopy
	}
	if !remediationCommitRE.MatchString(f.Commit) {
		return remediationFindingMalformedCopy
	}
	commit := cellText(f.Commit)
	phrase, qualifier, state := remediationDetectorPhrase(f)
	switch state {
	case remediationDetectorInvalid:
		return remediationFindingMalformedCopy
	case remediationDetectorAbsent:
		// A commit alone is a restricted root; a finding on the source always names its detector.
		if reason == remediationReasonFindingOnSource {
			return remediationFindingMalformedCopy
		}
		return "restricted commit " + commit + remediationJoin + "detector unavailable" + remediationJoin + remediationPathWithheldCopy
	}
	if reason == remediationReasonFindingOnSource {
		parts := []string{phrase, "commit " + commit}
		if qualifier != "" {
			parts = append(parts, qualifier)
		}
		parts = append(parts, remediationPathWithheldCopy)
		if f.More != nil && *f.More >= 1 && *f.More <= remediationMoreMax {
			parts = append(parts, "and "+itoa(*f.More)+" more")
		}
		return strings.Join(parts, remediationJoin)
	}
	parts := []string{"restricted commit " + commit, "earlier finding: " + phrase}
	if qualifier != "" {
		parts = append(parts, qualifier)
	}
	parts = append(parts, remediationPathWithheldCopy)
	return strings.Join(parts, remediationJoin)
}

type remediationDetectorState int

const (
	remediationDetectorAbsent remediationDetectorState = iota
	remediationDetectorInvalid
	remediationDetectorKnown
)

// remediationDetectorPhrase words what fired and how the commit was attributed. Detector, rule id
// and attribution are one group: all absent, or all present and recognised.
func remediationDetectorPhrase(f *apitypes.RecoveryWaitFindingDTO) (phrase, qualifier string, state remediationDetectorState) {
	if f.Detector == nil && f.RuleID == nil && f.Attribution == nil {
		return "", "", remediationDetectorAbsent
	}
	if f.Detector == nil || f.RuleID == nil || f.Attribution == nil {
		return "", "", remediationDetectorInvalid
	}
	switch *f.Attribution {
	case "object_history":
		qualifier = "commit returned by object-history lookup"
	case "scanned_tip":
		qualifier = "scanned tip, introducing commit unknown"
	case "path_change":
		qualifier = "commit changes this path, introducing commit unknown"
	case "commit_hit", "detector_commit":
		// The commit is the finding's own; there is nothing to qualify.
	default:
		return "", "", remediationDetectorInvalid
	}
	switch *f.Detector {
	case "gitleaks_rule":
		if !remediationRuleIDRE.MatchString(*f.RuleID) {
			return "", "", remediationDetectorInvalid
		}
		phrase = "Gitleaks rule " + cellText(*f.RuleID)
	case "exact_value":
		switch *f.RuleID {
		case "uzi-provider-key":
			phrase = "exact-value match of the provider key"
		case "uzi-run-env":
			phrase = "exact-value match of a run variable"
			if f.Variable != nil {
				if !remediationVariableRE.MatchString(*f.Variable) {
					return "", "", remediationDetectorInvalid
				}
				phrase = "exact-value match of run variable " + cellText(*f.Variable)
			}
		default:
			return "", "", remediationDetectorInvalid
		}
	default:
		return "", "", remediationDetectorInvalid
	}
	return phrase, qualifier, remediationDetectorKnown
}

// remediationEvidenceLines is the prose evidence for a run, or nil when its park carries none.
func remediationEvidenceLines(r apitypes.RunDTO) []string {
	if !remediationEvidenceApplies(r) {
		return nil
	}
	return remediationEvidenceOf(r.RecoveryWaitReason, r.RecoveryWaitFinding).lines()
}

// remediationTUIRowMax is the width of the recovery pane's hand-wrapped rows (its longest fixed row is
// 56 columns). A finding is wrapped to it rather than left to the pane's clamp, which would drop the
// tail of a long line (the path-withheld notice and the count of further findings) on a narrow terminal.
const remediationTUIRowMax = 56

// remediationTUIMaxRowsPerSegment bounds the rows a single over-long segment may take (a 64-character
// rule id and its phrase need two); wrapWords would end the last row with an ellipsis beyond it.
const remediationTUIMaxRowsPerSegment = 4

// remediationEvidenceTUILines is remediationEvidenceLines wrapped into rows of at most
// remediationTUIRowMax columns. Rows break at the " · " joins first, and at spaces only inside a segment
// too long to fit alone, so joining the rows with one space gives the line back (a single word wider than
// a row is the one thing split mid-word).
func remediationEvidenceTUILines(r apitypes.RunDTO) []string {
	var rows []string
	for _, line := range remediationEvidenceLines(r) {
		rows = append(rows, wrapEvidenceRow(line, remediationTUIRowMax)...)
	}
	return rows
}

// wrapEvidenceRow packs the " · " separated segments of s into rows of at most limit columns; each
// segment but the last keeps its trailing " ·" so the break reads as a continuation.
func wrapEvidenceRow(s string, limit int) []string {
	segs := strings.Split(s, remediationJoin)
	var packed []string
	cur := ""
	for i, seg := range segs {
		piece := seg
		if i < len(segs)-1 {
			piece += " ·"
		}
		switch {
		case cur == "":
			cur = piece
		case visualWidth(cur)+1+visualWidth(piece) <= limit:
			cur += " " + piece
		default:
			packed = append(packed, cur)
			cur = piece
		}
	}
	packed = append(packed, cur)
	var rows []string
	for _, row := range packed {
		rows = append(rows, wrapWords(row, limit, remediationTUIMaxRowsPerSegment)...)
	}
	return rows
}

// remediationEvidenceRows are the `uzi run get` REMEDIATION_REASON and REMEDIATION_FINDING rows. The
// finding row is omitted when the reason takes no finding (proof_unavailable, absent or unknown).
func remediationEvidenceRows(r apitypes.RunDTO) [][]string {
	if !remediationEvidenceApplies(r) {
		return nil
	}
	e := remediationEvidenceOf(r.RecoveryWaitReason, r.RecoveryWaitFinding)
	rows := [][]string{{"REMEDIATION_REASON", e.reasonCell()}}
	if e.finding != "" {
		rows = append(rows, []string{"REMEDIATION_FINDING", e.finding})
	}
	return rows
}
