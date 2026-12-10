package schedsvc

import (
	"errors"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// SkipReason is the authoritative, closed set of reasons a schedule fire started no
// run for a candidate (PRD #308 M1). It is declared here — once, in Go — as the single
// source of truth: a later-milestone cross-language contract test parses the plain
// "snake_case" string literals out of THIS file to prove the TS reason union has not
// drifted from the Go enum. So keep each reason a bare string literal in the const
// block below, and keep any prose in // comments the parser can strip.
type SkipReason string

const (
	SkipConfigNotSupported SkipReason = "config_not_supported"
	// SkipNotEligible ← workersvc.ErrNotPRDIssue: the issue does not carry the uzi label.
	SkipNotEligible SkipReason = "not_eligible"

	// SkipAlreadyRunning ← the active-run pre-check bool (HasActiveRunForIssue /
	// HasActiveRunForSchedule true) AND the seam's ErrActiveRunExists / ErrActivePromptExists
	// race. A prior run for the same issue/schedule is still live. Also ←
	// workersvc.ErrBranchInUse (issue #1626): an active ci_fix / mr_rework run holds the
	// issue's agent/issue-<iid> branch — except for a one-time issue schedule, which
	// createIssueRun holds un-advanced (transient) so the issue run still starts later.
	SkipAlreadyRunning SkipReason = "already_running"

	// SkipDescriptionTooLarge ← workersvc.ErrDescriptionTooLarge: the composed run
	// description exceeds the run-creation cap.
	SkipDescriptionTooLarge SkipReason = "description_too_large"

	// SkipFetchFailed ← a per-candidate transient error inside a sweep fan-out (an
	// active-run DB error, a forge GetIssue error, or an unexpected mid-sweep create
	// error) that today is logged-and-continued. Recorded so the candidate is not
	// silently dropped and the matched == started + skipped invariant still balances.
	SkipFetchFailed SkipReason = "fetch_failed"

	// SkipConsumerGateBusy is recorded only after a sweep has already started work. A
	// recurring sweep's partial fire is consumed; a scheduled one-time sweep is not advanced
	// and resumes its remaining slots (issue #4512); before any start the busy error remains
	// retryable.
	SkipConsumerGateBusy SkipReason = "consumer_gate_busy"

	// SkipVaultLocked ← the self_improve fire path (PRD #590 M1) when the enabling owner's
	// vault DEK is not cached, so the autonomous run cannot spend the owner's token this
	// cycle. Benign: the schedule advances normally (the cadence re-fires on schedule once
	// the vault is unlocked), and the owner gets a selfimprove_skipped notification.
	SkipVaultLocked SkipReason = "vault_locked"

	// SkipSelfImproveMRCapReached ← the self_improve fire path (PRD #686 D10) when the repo
	// already has selfImproveMaxOpenMRs OPEN self-improve MRs (open-state resolved LIVE from
	// the forge per candidate, not from runs.mr_state — D12). Benign: the schedule advances
	// normally and re-fires next cadence once a human merges or closes an outstanding MR, and
	// the owner gets a selfimprove_skipped notification.
	SkipSelfImproveMRCapReached SkipReason = "self_improve_mr_cap_reached"

	// SkipOpenMRExists ← workersvc.ErrOpenMRExists (issue #856): a prior completed run for
	// this issue still owns an OPEN merge request, so createRun refuses a fresh run. Benign:
	// the sweep skips this candidate and advances, and the cadence re-fires once the MR is
	// merged or closed.
	SkipOpenMRExists SkipReason = "open_mr_exists"

	// SkipCodexOverrideConflict ← the fire-time codex+override fail-closed gate (PRD #1429 M2, D5):
	// a null-harness schedule carrying a stored Anthropic credential override now resolves to Codex
	// under D11. The Anthropic override cannot ride a Codex run and there is no cross-harness
	// fallback, so the fire starts no run and leaves the stored override untouched. Benign for a
	// recurring row: the schedule advances and re-fires next cadence (a credential change may make
	// it resolvable again). Also mapped from workersvc.ErrCredentialOverrideHarnessUnsupported by
	// skipReasonForErr, so a stored override that reaches the create seam classifies the same way.
	SkipCodexOverrideConflict SkipReason = "codex_override_conflict"

	// SkipHarnessLabelConflict: the issue's harness label disagrees with the schedule pin.
	SkipHarnessLabelConflict SkipReason = "harness_label_conflict"

	// SkipHarnessLabelInvalid: the issue has both recognized labels or an unsupported harness::* value.
	SkipHarnessLabelInvalid SkipReason = "harness_label_invalid"

	// SkipSchedulesPaused ← the user-level "pause all schedules" kill switch (PRD #1093):
	// the owner has paused every schedule they own (optionally until an auto-resume instant),
	// so a fire that comes due while paused starts no run. Benign for a recurring row: the
	// schedule advances normally, the cadence re-fires on resume, and nothing replays (the
	// #396 property). A once row is different — it is held un-advanced in process() so it
	// fires on the first tick after the pause ends — and so never records this skip.
	SkipSchedulesPaused SkipReason = "schedules_paused"

	// SkipNoUsableCredential ← workersvc.ErrNoUsableCredential (PRD #1429 review fix): D11
	// resolved NEITHER harness usable for the owner (no Anthropic token AND no usable Codex
	// credential) and no explicit harness selection forces a hard refusal. Before M2 this fell
	// through skipReasonForErr's default arm as a TRANSIENT error, so the fire never advanced
	// and the schedule re-fired (and re-hit the forge) every tick — a tick-storm. Benign for a
	// recurring row instead: the schedule advances normally and re-fires next cadence, once the
	// owner configures a usable credential. This is deliberately narrower than
	// ErrNoCredentialForHarness (an EXPLICIT/inherited harness that is unusable), which stays a
	// hard, non-advancing refusal in skipReasonForErr. createIssueRun also records this reason
	// for an unpinned, label-selected sweep candidate whose selected harness has no usable
	// credential; sibling candidates may use another harness. That candidate skip does not
	// hold a one-time sweep or stop its siblings. This scoped classification does not change
	// the global refusal mapping or the single-issue schedule's hard refusal.
	SkipNoUsableCredential SkipReason = "no_usable_credential" //nolint:gosec // G101: a schedule-skip-reason VOCABULARY value, not a credential — mirrors the same-shaped exclusion already granted the "credential"-named vocabulary constants elsewhere (e.g. store.KindAnthropicToken, capability.CredentialSwitchV1).

	// SkipCredentialDisabled ← workersvc.ErrCredentialDisabled or
	// workersvc.ErrHarnessCredentialDisabled (PRD #1732 D2/D15): the schedule's stored token pin
	// is a credential the owner has disabled, or its pinned harness has no enabled credential.
	// The fire starts no run and never substitutes another credential or harness; the stored
	// pin is kept. Benign for a recurring row: the schedule advances and re-fires next cadence,
	// once the owner enables the credential or changes the pin. A one-time row is held
	// un-advanced instead, with this skip recorded in last_fire (holdsOnceCredentialDisabled), so
	// its pinned work waits rather than being consumed. An implicit-harness fire with no enabled credential anywhere records
	// no_usable_credential instead (D15). createIssueRun also records credential_disabled for
	// an unpinned, label-selected sweep candidate whose selected harness has only disabled
	// credentials; that candidate skip does not hold a one-time sweep or stop its siblings.
	// A disabled stored credential override retains the schedule-wide hold/stop semantics.
	SkipCredentialDisabled SkipReason = "credential_disabled" //nolint:gosec // G101: a schedule-skip-reason VOCABULARY value, not a credential (see SkipNoUsableCredential).

	// SkipCodexPoolUnavailable ← workersvc.ErrCodexPoolUnavailable (issue #3719): the schedule
	// pins an explicit Codex harness (or a pooled pick fails under the lock), the owner runs codex_account_mode 'auto' with a configured pool, and
	// no pooled alias can be bound (every one is unlinked, quarantined or needs
	// re-authentication). Handled exactly like SkipCredentialDisabled: the fire starts no run and
	// never falls back to Claude, a recurring row advances and re-fires next cadence, and a
	// one-time row is held un-advanced with this skip recorded in last_fire
	// (holdsOnceCredentialDisabled) until the owner fixes the pool.
	SkipCodexPoolUnavailable SkipReason = "codex_pool_unavailable"

	// PRD #4320 M4: the owner's Claude source is a model provider and the fire was refused at the
	// run-creation seam. Each reason is the workersvc sentinel's literal token. All are benign and
	// advancing (the fire starts no run and never falls back to a vendor credential or the other
	// engine); a recurring row re-fires next cadence once the owner repairs the provider.
	// provider_source_unusable ← ErrProviderSourceUnusable (retired, URL off the allowlist, key
	// missing or disabled); provider_lane_unsupported ← ErrProviderLaneUnsupported (job,
	// cross-check or isolated run, or a Codex judge for a Codex source; a Claude judge runs on the
	// provider since PRD #4322 M1a); provider_model_unmapped ← ErrProviderModelUnmapped;
	// provider_binding_stale / provider_destination_not_allowed ← the inherited-binding re-check;
	// credential_override_provider_source ← ErrCredentialOverrideProviderSource (a stored
	// credential override cannot ride a provider-sourced owner); provider_not_granted <- ErrProviderNotGranted
	// (PRD #4540 R10: the inherited organization-funded binding is no longer granted to the run owner; benign and
	// advancing, deliberately NOT in holdsOnceCredentialDisabled).
	SkipProviderSourceUnusable           SkipReason = "provider_source_unusable"
	SkipProviderLaneUnsupported          SkipReason = "provider_lane_unsupported"
	SkipProviderModelUnmapped            SkipReason = "provider_model_unmapped"
	SkipProviderBindingStale             SkipReason = "provider_binding_stale"
	SkipProviderDestinationNotAllowed    SkipReason = "provider_destination_not_allowed"
	SkipCredentialOverrideProviderSource SkipReason = "credential_override_provider_source" //nolint:gosec // G101: a skip-reason VOCABULARY value, not a credential.
	// Run Now already admitted at least one candidate when config changed.
	SkipScheduleDispatchStale SkipReason = "schedule_dispatch_stale"
	SkipProviderNotGranted    SkipReason = "provider_not_granted"

	// The ci_watch fire path (PRD #2865). Each is benign: the schedule advances and the
	// next cadence tries again. ci_green: every watched workflow's newest completed
	// execution succeeded. ci_already_handled: this execution was already handled, and a
	// stale observation (an older execution, or a superseded revision) maps here too.
	SkipCIGreen          SkipReason = "ci_green"
	SkipCIAlreadyHandled SkipReason = "ci_already_handled"
	// ci_halted_no_progress / ci_halted_attempt_cap: the loop guard halted the episode
	// (same failure signature as the last attempt, or the attempt cap reached).
	SkipCIHaltedNoProgress SkipReason = "ci_halted_no_progress"
	SkipCIHaltedAttemptCap SkipReason = "ci_halted_attempt_cap"
	// ci_watched_not_seen: a watched workflow had no completed execution in the listed
	// window. Never reported as ci_green.
	SkipCIWatchedNotSeen SkipReason = "ci_watched_not_seen"
	// ci_unsupported ← forge.ErrForgeVersionUnsupported (a Forgejo without the Actions API).
	SkipCIUnsupported SkipReason = "ci_unsupported"
	// no_default_branch: the repo row carries no default branch.
	SkipNoDefaultBranch SkipReason = "no_default_branch"
	// ci_capacity ← ErrCIWatchCapacity: the lifetime 1024-key admission limit is reached.
	SkipCICapacity SkipReason = "ci_capacity"
	// ci_evidence_limited ← forge.ErrCIReadBudget: a discovery or evidence read budget was
	// exceeded; no episode write and no run, and the next fire tries again.
	SkipCIEvidenceLimited SkipReason = "ci_evidence_limited"
	// ci_not_failed: the newest completed execution is neither red nor green (cancelled,
	// skipped, neutral, action_required): no start and no reset.
	SkipCINotFailed SkipReason = "ci_not_failed"
	// ci_config_changed ← ErrCIWatchConfigChanged: the lock-time recheck found the
	// schedule or repo configuration differs from what the fire read, or the schedule is gone.
	SkipCIConfigChanged SkipReason = "ci_config_changed"
)

// AllSkipReasons lists every SkipReason in the closed set. The cross-language contract
// test (a later milestone) reads this to enumerate the Go side.
var AllSkipReasons = []SkipReason{
	SkipConfigNotSupported,
	SkipNotEligible,
	SkipAlreadyRunning,
	SkipDescriptionTooLarge,
	SkipFetchFailed,
	SkipConsumerGateBusy,
	SkipVaultLocked,
	SkipSelfImproveMRCapReached,
	SkipOpenMRExists,
	SkipCodexOverrideConflict,
	SkipHarnessLabelConflict,
	SkipHarnessLabelInvalid,
	SkipSchedulesPaused,
	SkipNoUsableCredential,
	SkipCredentialDisabled,
	SkipCodexPoolUnavailable,
	SkipProviderSourceUnusable,
	SkipProviderLaneUnsupported,
	SkipProviderModelUnmapped,
	SkipProviderBindingStale,
	SkipProviderDestinationNotAllowed,
	SkipProviderNotGranted,
	SkipScheduleDispatchStale,
	SkipCredentialOverrideProviderSource,
	SkipCIGreen,
	SkipCIAlreadyHandled,
	SkipCIHaltedNoProgress,
	SkipCIHaltedAttemptCap,
	SkipCIWatchedNotSeen,
	SkipCIUnsupported,
	SkipNoDefaultBranch,
	SkipCICapacity,
	SkipCIEvidenceLimited,
	SkipCINotFailed,
	SkipCIConfigChanged,
}

// SkipReasonForErr is skipReasonForErr for callers outside the package (the read-only schedule
// preview classifies a refusal with the same map the fire path records). It returns
// (reason, true) for a recognized benign sentinel and ("", false) otherwise.
func SkipReasonForErr(err error) (SkipReason, bool) { return skipReasonForErr(err) }

// skipReasonForErr maps the benign run-creation seam sentinels to their SkipReason.
// It returns (reason, true) for a recognized benign sentinel and ("", false) for
// anything else, so the caller decides whether an unrecognized error is transient or
// permanent rather than this helper guessing. ErrActivePromptExists is intentionally NOT
// mapped here — the prompt path records already_running at its own site — but
// ErrActiveRunExists is, since createIssueRun classifies it inline.
func skipReasonForErr(err error) (SkipReason, bool) {
	switch {
	case errors.Is(err, workersvc.ErrNotPRDIssue):
		return SkipNotEligible, true
	case errors.Is(err, workersvc.ErrActiveRunExists):
		return SkipAlreadyRunning, true
	case errors.Is(err, workersvc.ErrBranchInUse):
		// Issue #1626: an active ci_fix / mr_rework run is already working this issue's
		// agent/issue-<iid> branch, so a fresh issue run for it is refused. That is an active
		// run working the issue, so it records the existing already_running reason (the closed
		// set is mirrored by the web union; no new wire value). Benign, advancing: without this
		// arm it fell to the transient default and the schedule re-fired every tick. Exception:
		// createIssueRun returns it as transient for a one-time issue schedule before reaching
		// this helper, since advancing a once row marks it fired and the run never starts.
		return SkipAlreadyRunning, true
	case errors.Is(err, workersvc.ErrDescriptionTooLarge):
		return SkipDescriptionTooLarge, true
	case errors.Is(err, workersvc.ErrOpenMRExists):
		return SkipOpenMRExists, true
	case errors.Is(err, workersvc.ErrCredentialOverrideProviderSource):
		// PRD #4320 D8. Checked BEFORE the harness-unsupported arm below, which this sentinel
		// wraps: otherwise it would be mislabelled as a Codex override conflict.
		return SkipCredentialOverrideProviderSource, true
	case errors.Is(err, workersvc.ErrProviderSourceUnusable):
		return SkipProviderSourceUnusable, true
	case errors.Is(err, workersvc.ErrProviderLaneUnsupported):
		return SkipProviderLaneUnsupported, true
	case errors.Is(err, workersvc.ErrProviderModelUnmapped):
		return SkipProviderModelUnmapped, true
	case errors.Is(err, workersvc.ErrProviderBindingStale):
		return SkipProviderBindingStale, true
	case errors.Is(err, workersvc.ErrProviderDestinationNotAllowed):
		return SkipProviderDestinationNotAllowed, true
	case errors.Is(err, workersvc.ErrProviderNotGranted):
		return SkipProviderNotGranted, true
	case errors.Is(err, workersvc.ErrCredentialOverrideHarnessUnsupported):
		// PRD #1429 M2 (D5): a stored Anthropic override that reached the create seam on a run
		// resolving to Codex. The scheduler's fire-time gate normally catches this first, but the
		// mapping keeps the classification stable if a fire ever surfaces it via the seam.
		return SkipCodexOverrideConflict, true
	case errors.Is(err, workersvc.ErrCodexPoolUnavailable):
		// Issue #3719: an explicit Codex harness whose auto-mode pool has no bindable alias.
		// Checked before the generic credential arms: it wraps ErrNoCredentialForHarness, which
		// otherwise stays a hard refusal. Benign and advancing like credential_disabled, and
		// held for a one-time row (holdsOnceCredentialDisabled).
		return SkipCodexPoolUnavailable, true
	case errors.Is(err, workersvc.ErrCredentialDisabled), errors.Is(err, workersvc.ErrHarnessCredentialDisabled):
		// PRD #1732 D2/D15: a disabled stored pin, or a pinned harness with no enabled
		// credential. Checked before any other credential arm: ErrHarnessCredentialDisabled
		// wraps ErrNoCredentialForHarness, which otherwise stays a hard refusal. Benign,
		// advancing, and never a substitution. Exception: the fire paths return it as transient
		// for a one-time schedule before reaching this helper (holdsOnceCredentialDisabled).
		return SkipCredentialDisabled, true
	case errors.Is(err, workersvc.ErrNoUsableCredential):
		// Review fix (PRD #1429): D11 found neither harness usable for the owner. Checked with
		// errors.Is (not ==) because ErrNoUsableCredential wraps errCredentialUnavailable. Benign,
		// advancing — see the SkipNoUsableCredential doc for why this must NOT fall to the
		// transient default arm (it would tick-storm: re-fire, re-hit the forge, never advance).
		// ErrNoCredentialForHarness is intentionally NOT mapped here: an explicit/inherited
		// harness with no usable credential stays a hard, non-advancing refusal.
		return SkipNoUsableCredential, true
	default:
		return "", false
	}
}

// holdsOnceCredentialDisabled reports whether a fire error is the credential_disabled refusal
// (a disabled stored pin, or a pinned harness with no enabled credential) or the
// codex_pool_unavailable refusal (issue #3719) on a ONE-TIME
// schedule. The fire paths return such an error instead of the benign advancing skip: advancing
// a once row marks it fired and its pinned work would never start, while PRD #1732 D2 says
// pinned work waits. process() then holds the row quietly (holdOnceCredentialDisabled): not
// advanced, the credential_disabled skip recorded in last_fire, and no transient-error warning,
// until the owner enables the credential or changes the pin. process() also runs the same check
// before firing (RunCreator.ScheduleCredentialDisabled), so a held row spends no forge call per
// tick. A recurring row keeps the benign skip and advances.
//
// provider_source_unusable (PRD #4320) is the same class: the owner's Claude provider source is
// retired, off the allowlist or has a missing or disabled key, which only the owner can fix, so a
// one-time row is held rather than consumed. That reason is not covered by the pre-fire check, so
// the hold happens after the fire attempt (a forge read per tick until the owner repairs it).
func holdsOnceCredentialDisabled(sched store.RunSchedule, err error) bool {
	if sched.Timing != "once" {
		return false
	}
	reason, ok := skipReasonForErr(err)
	return ok && (reason == SkipCredentialDisabled || reason == SkipCodexPoolUnavailable || reason == SkipProviderSourceUnusable)
}
