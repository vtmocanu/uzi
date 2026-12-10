package workersvc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/codexselect"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Creation thresholds are deliberately independent of the account selector's policy.
const (
	overflowPreferredBelow   = 20
	overflowOtherAtLeast     = 30
	overflowAdvantageAtLeast = 15
)

// harnessCreationOrigin is creation-only authority. Its zero value excludes every
// helper caller unless the issue service explicitly supplies its provenance.
// Direct chat's two SQL inserts leave the nullable decision columns absent.
type harnessCreationOrigin struct {
	Kind              string
	TriggerSource     string
	Explicit          *Harness
	Model             *string
	AnthropicOverride bool
	ScheduledIssue    bool
	ProviderChoice    issueProviderChoice
	// InheritFrom is the source run of a SUCCESSOR (mr_rework, task child, chat continuation; PRD
	// #4320). A provider-bound source gives a provider-bound successor with the binding copied
	// verbatim and the owner's current source never read; a vendor source gives a vendor successor
	// resolved WITHOUT the owner's provider source. Nil for a fresh creation.
	InheritFrom *store.Run
	// CheckerLane marks a plan or code cross-check child creation (PRD #4574 M2, PRD #4322 M2). Under
	// the shared secret-mutation lock, taken before the source read as JobLane's is, checkerLaneDecision
	// decides the lane from the checker engine and one GetUserProviderLaneSources read (the lead's
	// provider-boundness is not an input): Refused (an engine other than Claude or Codex) returns
	// ErrProviderLaneUnsupported before any resolution, Vendor resolves vendor credentials only
	// (vendorOnly), and Provider resolves the owner's source and freezes it (a resolution that carries
	// no source is ProviderSourceUnusableError, never a vendor child). It requires an explicit
	// recognized harness and is mutually exclusive with JudgeLane and JobLane.
	CheckerLane bool
	// JudgeLane marks a judge creation (PRD #4322 M1a). The judge's own pin policy and provider
	// sources decide its lane in the create transaction under the shared secret-mutation lock: a
	// Claude judge is vendor (pinned with a credential, or no Claude source) or provider-bound to
	// the owner's Claude source; a Codex judge is vendor (no Codex source) or provider-bound to the
	// owner's Codex source (PRD #4574 M1). It
	// requires an explicit recognized harness and is mutually exclusive with CheckerLane.
	JudgeLane bool
	// JobLane marks a job creation (PRD #4322 M1b). Under the shared secret-mutation lock, taken
	// before the lane read, a job whose owner selected no Claude source is a vendor job (resolved
	// exactly as before), and one whose owner selected a Claude source is provider-bound to it (frozen
	// under the same lock, then verified against its model map); a job on a site list (JobSiteList) with
	// a Claude source selected is provider-bound too (PRD #4322 M3), and the create closure admits it only
	// when the frozen provider's host is an operator-listed isolated provider host on port 443
	// (ErrProviderHostNotAdmittedIsolated otherwise). It requires an explicit recognized harness and is
	// mutually exclusive with CheckerLane and JudgeLane.
	JobLane bool
	// JobSiteList says the job names an egress profile (a site list). Only meaningful with JobLane; the
	// transactional create reads the closure's resolved profile instead, and only the non-transactional
	// path (jobLaneNonAtomic, which keeps refusing a site-list job under a selected source) reads this flag.
	JobSiteList bool
	// ConsumerGateRepo, when valid, makes createRunAtomic take that repository's shared terminal
	// consumer gate as the first lock of the create transaction (issue #4488, ADR-4007 T3). The zero
	// value gates nothing.
	ConsumerGateRepo pgtype.UUID
}

func (o harnessCreationOrigin) eligible(p store.GetHarnessCreationPolicyRow) bool {
	if o.Kind != "issue" || o.Explicit != nil || o.AnthropicOverride ||
		(o.Model != nil && *o.Model != "") || p.PlanCrossCheckEnabled || p.CodeCrossCheckEnabled {
		return false
	}
	return o.TriggerSource == "manual" || o.TriggerSource == "autopilot" || o.TriggerSource == "schedule"
}

// overflowEvidence separates comparison capacity from measurement. A hold on the
// preferred side gives a known zero even when measurement is unavailable. A
// destination comparison can remain unknown despite a measurement or hold.
type overflowEvidence struct {
	Measured    pgtype.Float8
	Held        bool
	Destination bool
	value       pgtype.Float8
	hasValue    bool
}

func (e overflowEvidence) comparison() pgtype.Float8 {
	if e.hasValue {
		return e.value
	}
	if e.Held {
		return pgtype.Float8{Float64: 0, Valid: true}
	}
	return e.Measured
}

// Harness creation decision reasons. The overflow reasons apply to an explicit default; the
// auto_* reasons (#3845) to an unset ("Default · automatic") default, where auto_fallback
// always keeps Claude.
const (
	harnessReasonOff               = "off"
	harnessReasonPreferred         = "preferred"
	harnessReasonOverflow          = "overflow"
	harnessReasonUnknownUsage      = "unknown_usage"
	harnessReasonExcluded          = "excluded"
	harnessReasonAutoSoonestReset  = "auto_soonest_reset"
	harnessReasonAutoOnlyQualified = "auto_only_qualified"
	harnessReasonAutoFallback      = "auto_fallback"
)

// harnessDecisionReasons is the closed reason vocabulary of runs.harness_decision_reason. It
// must equal the set in the runs_harness_decision_shape CHECK; harness_decision_vocab_test.go
// guards that against the newest migration defining the constraint.
var harnessDecisionReasons = []string{
	harnessReasonOff, harnessReasonPreferred, harnessReasonOverflow, harnessReasonUnknownUsage, harnessReasonExcluded,
	harnessReasonAutoSoonestReset, harnessReasonAutoOnlyQualified, harnessReasonAutoFallback,
}

func overflowReason(enabled, eligible bool, preferred, other overflowEvidence) string {
	if !enabled {
		return harnessReasonOff
	}
	if !eligible {
		return harnessReasonExcluded
	}
	p, o := preferred.comparison(), other.comparison()
	if !p.Valid || !o.Valid {
		return harnessReasonUnknownUsage
	}
	if other.Destination && !other.Held && p.Float64 < overflowPreferredBelow &&
		o.Float64 >= overflowOtherAtLeast && o.Float64-p.Float64 >= overflowAdvantageAtLeast {
		return harnessReasonOverflow
	}
	return harnessReasonPreferred
}

type harnessCreationDecision struct {
	Preferred         Harness
	Reason            string
	PreferredEvidence overflowEvidence
	OtherEvidence     overflowEvidence

	// Automatic decisions (#3845): the chosen harness, both sides, their weekly resets (the
	// record's *_weekly_reset_at) and the instant the decision was made at.
	Chosen                                 Harness
	ClaudeSide, CodexSide                  autoSide
	PreferredWeeklyReset, OtherWeeklyReset *time.Time
	decidedAt                              time.Time
}

func (d *harnessCreationDecision) chosen() Harness {
	if isAutomaticReason(d.Reason) {
		return d.Chosen
	}
	if d.Reason != harnessReasonOverflow {
		return d.Preferred
	}
	if d.Preferred == HarnessClaude {
		return HarnessCodex
	}
	return HarnessClaude
}

func codexOverflowEvidence(c codexselect.Candidate, reason codexselect.Reason, destination bool) overflowEvidence {
	e := overflowEvidence{
		Measured:    pgtype.Float8{Float64: c.Score, Valid: c.ScoreKnown},
		Held:        c.CapacityExcluded,
		Destination: c.Structural && (reason == codexselect.ReasonAuto || reason == codexselect.ReasonBestOfPool || string(reason) == "default"),
	}
	if destination && (!e.Destination || e.Held) {
		// Only an admissible receiver has a comparison score. Keep the raw
		// measurement separately; held=0 is a preferred-side exception.
		e.hasValue = true
		e.value = pgtype.Float8{}
	}
	return e
}

// claudeOverflowEvidence enumerates the complete enabled set, including unpooled
// defaults. The query joins gauges on enablement_rev; rejected rows do not count.
// Reserve loading is independent of gauge loading, including when reserve is off.
func (s *Service) claudeOverflowEvidence(ctx context.Context, q *store.Queries, userID uuid.UUID, now time.Time, destination bool) (overflowEvidence, error) {
	snap, err := buildReserveSnapshot(ctx, q, userID, now, s.reserveIntervals(), false)
	if err != nil {
		return overflowEvidence{}, err
	}
	rows, err := q.ListAutoSelectCandidates(ctx, userID)
	if err != nil {
		return overflowEvidence{}, err
	}
	evidence := make([]overflowEvidence, 0, len(rows))
	for _, r := range rows {
		if r.Rejected {
			continue
		}
		e := overflowEvidence{Held: snap.claudeBlocked(r.UserSecretID), Destination: true}
		if r.SyncedAt.Valid && r.SevenDayPct.Valid && s.p.Autoselect.MaxStaleness > 0 &&
			now.Sub(r.SyncedAt.Time) <= s.p.Autoselect.MaxStaleness {
			score := 100 - float64(r.SevenDayPct.Int16)
			if r.FiveHourPct.Valid {
				score = math.Min(score, 100-float64(r.FiveHourPct.Int16))
			}
			e.Measured = pgtype.Float8{Float64: score, Valid: true}
		}
		evidence = append(evidence, e)
	}
	return aggregateClaudeOverflow(evidence, destination), nil
}

// Finite fold over the full query result; one unheld unknown invalidates the
// aggregate, and any held token blocks a destination. Measured aggregation remains
// independent of holds and is absent if any underlying measurement is missing.
func aggregateClaudeOverflow(rows []overflowEvidence, destination bool) overflowEvidence {
	out := overflowEvidence{Destination: len(rows) > 0}
	if len(rows) == 0 {
		return out
	}
	measuredKnown, comparisonKnown := true, true
	measured, comparison := float64(0), float64(0)
	if destination {
		measured, comparison = 100, 100
	}
	combine := math.Max
	if destination {
		combine = math.Min
	}
	for _, r := range rows {
		out.Held = out.Held || r.Held
		if !r.Measured.Valid {
			measuredKnown = false
		} else {
			measured = combine(measured, r.Measured.Float64)
		}
		c := r.comparison()
		if !c.Valid {
			comparisonKnown = false
		} else {
			comparison = combine(comparison, c.Float64)
		}
	}
	out.Measured = pgtype.Float8{Float64: measured, Valid: measuredKnown}
	// Mixed held/unknown must remain unknown, rather than the held-zero shortcut.
	// For preferred, a partial hold must not hide a healthy token's maximum.
	allHeld := true
	for _, r := range rows {
		allHeld = allHeld && r.Held
	}
	out.Held = allHeld
	if destination {
		out.Held = anyOverflowHeld(rows)
	}
	out.Destination = !destination || !anyOverflowHeld(rows)
	out.value = pgtype.Float8{Float64: comparison, Valid: comparisonKnown}
	out.hasValue = true
	return out
}

func anyOverflowHeld(rows []overflowEvidence) bool {
	for _, r := range rows {
		if r.Held {
			return true
		}
	}
	return false
}

var errHarnessOverflowRequiresTx = errors.New("harness overflow creation requires transaction")
var errHarnessOverflowFence = errors.New("harness overflow decision changed at credential fence")

// evaluateCreationOverflow runs under the shared secret-mutation lock before any
// run/branch/alias lock. It retains both the exact Codex pick and the alternate
// resolution so the final fence cannot silently change the selected harness.
func (s *Service) evaluateCreationOverflow(ctx context.Context, q *store.Queries, userID uuid.UUID, explicit *Harness, res resolvedHarness, p store.GetHarnessCreationPolicyRow, origin harnessCreationOrigin) (resolvedHarness, *codexPoolPick, error) {
	d := &harnessCreationDecision{Preferred: res.Harness}
	res.CreationPolicy = &p
	res.Decision = d
	if automaticHarnessEligible(res, explicit, origin, p) {
		// The overflow toggle is irrelevant here: an unset default has no preferred harness.
		return s.evaluateAutomaticHarness(ctx, q, userID, res, origin.ProviderChoice.vendorOnly())
	}
	if res.ClaudeSourceSet || res.CodexSourceSet {
		// A set provider source (usable or not, PRD #4320 D13): unknown provider usage is
		// never compared with vendor readings, and the run never moves to the other engine's vendor
		// credential. Exits before the other-side resolution, in either direction.
		d.Reason = harnessReasonExcluded
		return res, nil, nil
	}
	if res.DefaultUnset {
		d.Reason = harnessReasonExcluded
		return res, nil, nil
	}
	eligible := origin.eligible(p)
	if !p.HarnessOverflowEnabled || !eligible {
		d.Reason = overflowReason(p.HarnessOverflowEnabled, eligible, overflowEvidence{}, overflowEvidence{})
		return res, nil, nil
	}
	otherHarness := HarnessClaude
	if res.Harness == HarnessClaude {
		otherHarness = HarnessCodex
	}
	other, err := s.resolveRunHarnessMode(ctx, userID, &otherHarness, q, origin.ProviderChoice.vendorOnly())
	if err != nil {
		if errors.Is(err, errNoCredentialForHarness) || errors.Is(err, errNoUsableCredential) || errors.Is(err, errCodexPoolUnavailable) {
			d.Reason = harnessReasonExcluded
			return res, nil, nil
		}
		return res, nil, err
	}
	codex := res
	if res.Harness != HarnessCodex {
		codex = other
	}
	var pick *codexPoolPick
	ce := overflowEvidence{}
	if codex.Codex != nil && codex.Codex.Select == codexChoicePool {
		picked, e := s.selectCodexPoolAlias(ctx, q, userID, nil)
		if e != nil {
			return res, nil, e
		}
		pick = &picked
		ce = codexOverflowEvidence(picked.Candidate, picked.Reason, res.Harness == HarnessClaude)
		choice := *codex.Codex
		choice.SecretID = picked.AliasID
		codex.Codex = &choice
	} else if codex.Codex != nil && codex.Codex.AuthMode == codexAuthModeSubscription {
		row, e := q.GetCodexDefaultSelectionCandidate(ctx, store.GetCodexDefaultSelectionCandidateParams{UserID: userID, AliasID: codex.Codex.SecretID})
		if e != nil {
			return res, nil, e
		}
		r := store.ListCodexPoolAliasesRow(row)
		if !codexPoolRowStructural(r) && res.Harness == HarnessClaude {
			// The legacy default resolver still regards this linked account as
			// usable. An unavailable destination must not fail the Claude run.
			d.Reason = harnessReasonExcluded
			return res, nil, nil
		}
		cs, e := s.scoreCodexCandidates(ctx, q, userID, []store.ListCodexPoolAliasesRow{r}, s.selectionNow())
		if e != nil {
			return res, nil, e
		}
		picked := codexPoolPick{AliasID: r.AliasID, AccountID: uuid.UUID(r.ProviderAccountID.Bytes), ProviderUserID: r.ProviderUserID.String, WorkspaceAccountID: r.WorkspaceAccountID.String, Reason: codexselect.Reason(codex.Codex.Select), Candidate: cs[0]}
		// Default-mode preferred accounts retain their existing creation
		// behavior even when quarantined or needing re-login. Their score is
		// still the selected account's reading (reauth makes that unknown).
		picked.Candidate.Structural = codexPoolRowStructural(r)
		pick = &picked
		ce = codexOverflowEvidence(picked.Candidate, picked.Reason, res.Harness == HarnessClaude)
	}
	claude, e := s.claudeOverflowEvidence(ctx, q, userID, s.selectionNow(), res.Harness == HarnessCodex)
	if e != nil {
		return res, nil, e
	}
	if res.Harness == HarnessCodex {
		d.PreferredEvidence, d.OtherEvidence = ce, claude
	} else {
		d.PreferredEvidence, d.OtherEvidence = claude, ce
	}
	d.Reason = overflowReason(true, true, d.PreferredEvidence, d.OtherEvidence)
	if d.chosen() == HarnessCodex {
		res.Codex = codex.Codex
	} else {
		res.Codex = nil
	}
	res.Harness = d.chosen()
	return res, pick, nil
}

func (s *Service) persistHarnessDecision(ctx context.Context, q *store.Queries, run *store.Run, d *harnessCreationDecision) error {
	if d == nil {
		return nil
	}
	p, o := d.PreferredEvidence, d.OtherEvidence
	n, err := q.SetRunHarnessDecision(ctx, store.SetRunHarnessDecisionParams{
		ID: run.ID, UserID: run.UserID, Preferred: string(d.Preferred), Reason: d.Reason,
		PreferredScore: p.comparison(), OtherScore: o.comparison(), PreferredMeasured: p.Measured, OtherMeasured: o.Measured,
		PreferredHeld: p.Held, OtherHeld: o.Held,
		PreferredWeeklyResetAt: timestamptzOf(d.PreferredWeeklyReset), OtherWeeklyResetAt: timestamptzOf(d.OtherWeeklyReset),
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("harness decision: wrote %d rows, want 1", n)
	}
	run.HarnessPreferred = pgtype.Text{String: string(d.Preferred), Valid: true}
	run.HarnessDecisionReason = pgtype.Text{String: d.Reason, Valid: true}
	run.HarnessPreferredScore, run.HarnessOtherScore = p.comparison(), o.comparison()
	run.HarnessPreferredMeasured, run.HarnessOtherMeasured = p.Measured, o.Measured
	run.HarnessPreferredHeld = pgtype.Bool{Bool: p.Held, Valid: true}
	run.HarnessOtherHeld = pgtype.Bool{Bool: o.Held, Valid: true}
	run.HarnessPreferredWeeklyResetAt = timestamptzOf(d.PreferredWeeklyReset)
	run.HarnessOtherWeeklyResetAt = timestamptzOf(d.OtherWeeklyReset)
	return nil
}

// Nil preserves bare CreateRun/fake compatibility via the SQL COALESCE fallback.
func capturedCreationFlag(p *store.GetHarnessCreationPolicyRow, plan bool) pgtype.Bool {
	if p == nil {
		return pgtype.Bool{}
	}
	value := p.CodeCrossCheckEnabled
	if plan {
		value = p.PlanCrossCheckEnabled
	}
	return pgtype.Bool{Bool: value, Valid: true}
}
