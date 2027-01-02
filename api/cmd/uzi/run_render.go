package main

// run_render.go holds the `uzi run get` detail/report rendering helpers moved out of
// run.go (PRD #1009 M1): the run-detail block, milestone/summary rows, message and
// steer-input rendering, and the wait-limit line formatting.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/autoselect"
	"github.com/vtmocanu/uzi/api/internal/runpresentation"
	"github.com/vtmocanu/uzi/api/internal/runprogress"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// harnessListCell renders the `uzi run list` HARNESS column cell (PRD #1429 M5): Codex is
// EXPLICIT, Claude stays visually UNMARKED (blank cell) — the terse convention the task
// description asks for and the CLI twin of the web's HarnessBadge, which self-hides for
// everything except "codex". A closed server enum, so no sanitizer is needed; an
// unrecognised future value also renders blank (only "codex" is ever marked), rather than
// widening the terse column with a value this build has no vocabulary for.
func harnessListCell(h string) string {
	if h == "codex" {
		return "codex"
	}
	return ""
}

// inputOutcome is the human confirmation line for a submitted input.
func inputOutcome(kind string, serverSide bool) string {
	switch kind {
	case kindApprovePlan:
		return "plan approved"
	case kindRejectPlan:
		if serverSide {
			return "plan rejected (run stopped)"
		}
		return "plan rejection sent"
	case kindCancel:
		if serverSide {
			return "run cancelled"
		}
		return "cancellation sent"
	case kindStop:
		// A stop always enqueues (never a server-side transition), so serverSide is always
		// false here — the worker finalizes the graceful wind-down.
		return "stop sent"
	case kindFollowUp:
		return "follow-up sent"
	case kindRevisePlan:
		return "plan revision sent"
	case kindAnswer:
		return "answer sent"
	case kindScope:
		return "scope directive sent"
	default:
		return "input submitted"
	}
}

// renderRunDetail prints a run as an aligned key/value block. Health + the health
// reason are surfaced here (Risk 4): a run parked behind a locked vault carries
// its reason on the DTO, so `uzi run get` shows it without a webui round-trip.
//
// STOP_KIND is here for PRD #108 M9b, and it is the one row this block genuinely
// owed. Without it an auto-stopped run reads
//
//	STATUS           failed
//	FAILURE_REASON   run cancelled
//
// — byte-identical to a user cancel, because on the live-poller half the worker's
// own SetRunFailed overwrites failure_reason with REASON_CANCELLED. stop_kind is
// the ONLY field that survives both halves of that stop, so without this row the
// CLI cannot distinguish "you stopped this" from "uzi stopped this because your
// updates could not be saved". The reasons need no change here: this block already
// prints HEALTH_REASON and FAILURE_REASON generically, switching on no vocabulary,
// so PRD #108's new reason strings flow through untouched.
func renderRunDetail(p *uzicli.Printer, r apitypes.RunDTO, origin ...string) error {
	return renderRunDetailAt(p, r, time.Now(), origin...)
}

// leadConfigRows are the LEAD and LEAD_SOURCE rows (PRD #3244 section 8), emitted only when the run
// carries lead_config (a lead-lane run). LEAD is the chip text without its "lead: " prefix; LEAD_SOURCE joins
// the tooltip lines with "; ". Model strings are worker-attested, so both cells go through sanitizeTTY.
func leadConfigRows(r apitypes.RunDTO) [][]string {
	if r.LeadConfig == nil {
		return nil
	}
	v := runpresentation.LeadConfigView(runpresentation.LeadConfigViewInputFromRun(r))
	if v.Chip == "" {
		return nil
	}
	return [][]string{
		{"LEAD", sanitizeTTY(strings.TrimPrefix(v.Chip, "lead: "))},
		{"LEAD_SOURCE", sanitizeTTY(strings.Join(v.Lines, "; "))},
	}
}

func renderRunDetailAt(p *uzicli.Printer, r apitypes.RunDTO, now time.Time, origin ...string) error {
	rows := [][]string{
		{"ID", r.ID},
		{"KIND", r.Kind},
		// HARNESS (PRD #1429 M5, D2): the run's ACTUAL execution harness, a closed enum
		// always on the wire (runs.harness is NOT NULL DEFAULT 'claude') — printed
		// unconditionally like KIND/TRIGGER above, never a blank/emit-only-when-set row. A
		// closed server enum is not untrusted free text (unlike ANTHROPIC_TOKEN's label
		// below), so no sanitizer is needed; an unrecognised future value still renders
		// honestly, byte for byte, rather than being special-cased away.
		{"HARNESS", r.Harness},
		// issue #857: what/how/who started the run. A NOT NULL server enum (DEFAULT
		// 'manual'), so it is always set and printed unconditionally like KIND above.
		{"TRIGGER", r.TriggerSource},
		// RunDTO.IsRevising (issue #2760) is the server-derived "mid-revise replan" flag,
		// so a re-planning run reads "revising" here instead of waiting on the owner.
		// displayRunStatus resolves human stops and base rejections before needs_landing.
		{"STATUS", displayRunStatus(r.Status, r.IsPlanning, r.IsRevising, r.LandingState, strOr(r.StopKind, ""), strOr(r.FailOrigin, ""))},
		{"TITLE", runTitle(r)},
		{"BRANCH", strOr(r.Branch, "-")},
		{mrAbbrev(r.ForgeType), int64Or(r.MrIID, "-")},
		// The human HEALTH word goes through the display map, so the `slow` enum PRD #1170
		// kept (D1) prints "near timeout" here, matching the TUI token. --json is unchanged
		// and still carries the raw enum (machine-facing, D1).
		{"HEALTH", displayHealth(r.Health)},
	}
	for _, line := range harnessDecisionLines(r.HarnessDecision) {
		// Keep this key within the existing table width so the unattributed
		// milestone/NOW region retains its byte-for-byte baseline.
		rows = append(rows, []string{"HARNESS_PICK", "at creation: " + line})
	}
	rows = append(rows, createdIssueRows(r.CreatedIssues)...)
	rows = append(rows, leadConfigRows(r)...)
	if len(r.AutoApproveBlockedReasons) > 0 {
		rows = append(rows, []string{"AUTO_APPROVE_BLOCKED", strings.Join(r.AutoApproveBlockedReasons, ", ")})
	}
	if r.RepoPath != "" {
		rows = append(rows, []string{"REPO", sanitizeTTY(r.RepoPath)})
	}
	rows = append(rows, semanticGateRows(r)...)
	rows = append(rows, completionPendingRows(r)...)
	rows = append(rows, semanticDriftRows(r)...)
	rows = append(rows, planCrossCheckRows(r)...)
	if label := crossCheckActiveLabel(r.CrossCheckActive); label != "" {
		rows = append(rows, []string{"CROSS_CHECK", label})
	}
	rows = append(rows, codeCrossCheckRows(r)...)
	rows = append(rows, workerExhaustionRows(r)...)
	rows = append(rows, remediationEvidenceRows(r)...)
	for _, line := range forgeRunLines(r) {
		rows = append(rows, []string{"FORGE", line})
	}
	// DEADLINE (PRD #1170): the run's wall-clock stop time and countdown, emitted only when
	// the server set a deadline (a running issue run) — right after HEALTH, and emit-only-
	// when-set like HEALTH_REASON below, so a chat/judge/non-running run prints no new row.
	if r.DeadlineAt != nil {
		cell := deadlineCell(*r.DeadlineAt, time.Now())
		// PRD #1189 M3: name the owner-granted extension folded into this deadline, so the row
		// reads "15:20 · 1h05m left · +2h extended" on an extended run. budget_extension_seconds
		// is a non-pointer int (0 = never extended), so the clause is emit-only-when-positive.
		if r.BudgetExtensionSeconds > 0 {
			cell += " · +" + shortDuration(time.Duration(r.BudgetExtensionSeconds)*time.Second) + " extended"
		}
		rows = append(rows, []string{"DEADLINE", cell})
	}
	// CODEX_ACCOUNT (PRD #1590 D6): what a run held on its Codex account needs next,
	// emit-only-when-held. No retry countdown: the hold ends when the account recovers.
	if line := codexAccountActionLine(r); line != "" {
		rows = append(rows, []string{"CODEX_ACCOUNT", line})
	}
	if line := providerParkLine(r); line != "" {
		rows = append(rows, []string{"PROVIDER", line})
	}
	// VAULT (issue #1766): a vault_locked park, emit-only-when-parked, with its next retry.
	if line := vaultParkLine(r); line != "" {
		rows = append(rows, []string{"VAULT", line})
	}
	if line := spendLimitHoldLine(r); line != "" {
		rows = append(rows, []string{"SPEND_LIMIT", line})
	}
	// DISK: current retry/hold timing and the lifetime disk-park count, only while parked.
	if line := diskParkLine(r); line != "" {
		rows = append(rows, []string{"DISK", line})
		for _, guidance := range diskHoldLines(r) {
			rows = append(rows, []string{"", guidance})
		}
	}
	// HOME (PRD #1809 M6, D8): the run's HOME and cache size on its worker, emit-only-when-
	// reported (the server sets them only from a fresh worker report).
	if line := runDiskSizeLine(r); line != "" {
		rows = append(rows, []string{"HOME", line})
	}
	// CHECKPOINT (PRD #1809 M6, D8): whether the parked run's published checkpoint holds its
	// latest committed work, emit-only-while-parked-and-reported.
	if line := checkpointDurabilityLine(r); line != "" {
		rows = append(rows, []string{"CHECKPOINT", line})
	}
	if reason := runHealthReasonAt(r, now); reason != "" {
		rows = append(rows, []string{"HEALTH_REASON", sanitizeTTY(reason)})
	}
	if hint := runHealthHint(r); hint != "" {
		rows = append(rows, []string{"HEALTH_HINT", hint})
	}
	if reason := runQueueReason(r); reason != "" {
		rows = append(rows, []string{"QUEUE_REASON", reason})
	}
	if reason := codexAdmissionLineAt(r, now); reason != "" {
		rows = append(rows, []string{"CODEX_ADMISSION", reason})
	}
	// RESERVE (PRD #3522): the weekly usage reserve's visible reason on a queued run it holds
	// ("weekly usage reserve: 72% >= 70%", or "... weekly usage unknown"), emit-only-when-set. The
	// text is server-built from numbers, but it rides a persisted column, so it is sanitized.
	if r.ReserveHoldReason != nil && *r.ReserveHoldReason != "" {
		rows = append(rows, []string{"RESERVE", sanitizeTTY(*r.ReserveHoldReason)})
	}
	// WEEKLY_LIMIT / FIX (PRD #4123): the server-built weekly-limit block, emit-only-when-set. The
	// labels are owner-authored and bounded; the FIX command is sanitized but never truncated.
	if cell := weeklyLimitCell(r); cell != "" {
		rows = append(rows, []string{"WEEKLY_LIMIT", cell})
		rows = append(rows, weeklyLimitFixRows(r.WeeklyLimit)...)
	}
	if r.FailureReason != nil && *r.FailureReason != "" {
		rows = append(rows, []string{"FAILURE_REASON", sanitizeTTY(*r.FailureReason)})
	}
	// FAIL_ORIGIN (PRD #1809 M5): the typed fail_origin, emit-only-when-set, so a run that
	// failed on a data volume that stayed full says so beside its free-text reason.
	if r.FailOrigin != nil && *r.FailOrigin != "" {
		rows = append(rows, []string{"FAIL_ORIGIN", failOriginCell(r)})
	}
	// SALVAGE (PRD #1867 M4): the failed run's checkpoint salvage state, its archive ref and
	// the fetch command while promoted. Emit-only-when-set, so every run without a salvage row
	// renders as before.
	rows = append(rows, salvageRows(r)...)
	// The run's inferred scheduling requirement set (PRD #84 M4), the CLI twin of the
	// three DTO fields added in 4c. All three are model/inference-derived, hence UNTRUSTED,
	// and each is emit-only-when-set exactly like HEALTH_REASON/FAILURE_REASON above: a run
	// predating the feature, or one whose plan-time inference produced nothing, carries no
	// blank row. The two slices are comma-joined into a single cell before sanitizeTTY, so
	// the untrusted join goes through the same scrub the sibling free-text rows use.
	if len(r.RequiredCapabilities) > 0 {
		rows = append(rows, []string{"REQUIRED_CAPABILITIES", sanitizeTTY(strings.Join(r.RequiredCapabilities, ","))})
	}
	if len(r.IgnoredInferredCapabilities) > 0 {
		rows = append(rows, []string{"IGNORED_INFERRED_CAPABILITIES", sanitizeTTY(strings.Join(r.IgnoredInferredCapabilities, ","))})
	}
	if r.CapabilityProvenance != nil {
		if len(r.CapabilityProvenance.Capabilities) > 0 {
			if !r.CapabilityProvenance.HintsKnown {
				rows = append(rows, []string{"CAPABILITY_PROVENANCE", "repo-hint history unknown"})
			}
			if !r.CapabilityProvenance.InferenceKnown {
				rows = append(rows, []string{"CAPABILITY_PROVENANCE", "inference evidence unknown"})
			}
		}
		for _, item := range r.CapabilityProvenance.Capabilities {
			status := "required"
			if !item.Required {
				status = "not currently required"
			}
			if item.InferenceIgnored {
				status += "; inference ignored"
			}
			rows = append(rows, []string{"CAPABILITY_SOURCE", sanitizeTTY(item.Capability + ": " + strings.Join(item.Sources, "+") + "; " + status)})
			for _, trigger := range item.Triggers {
				rows = append(rows, []string{"CAPABILITY_TRIGGER", sanitizeTTY(item.Capability + ": " + trigger.Reason + ": " + trigger.Path)})
			}
			if item.Truncated {
				rows = append(rows, []string{"CAPABILITY_TRIGGER", sanitizeTTY(item.Capability + ": additional or invalid trigger paths omitted")})
			}
		}
	}
	if len(r.RequiredTools) > 0 {
		rows = append(rows, []string{"REQUIRED_TOOLS", sanitizeTTY(strings.Join(r.RequiredTools, ","))})
	}
	if len(r.InjectedEnv) > 0 {
		rows = append(rows, []string{"INJECTED_ENV", injectedEnvCell(r.InjectedEnv)})
	}
	if r.SizeClass != "" {
		rows = append(rows, []string{"SIZE_CLASS", sanitizeTTY(r.SizeClass)})
	}
	rows = append(rows, agentSourceRows(r)...)
	// Emitted only when set, like its two neighbours — every non-stopped run would
	// otherwise carry a blank row. It is a server-controlled enum, so sanitizeTTY is
	// not strictly required; applied anyway for uniformity with the free text above,
	// and because "server-controlled today" is exactly the assumption that rots.
	if r.StopKind != nil && *r.StopKind != "" {
		rows = append(rows, []string{"STOP_KIND", sanitizeTTY(*r.StopKind)})
	}
	// STOP_REASON carries an optional operator reason or server-composed branch
	// supersession diagnostics. Treat the text as untrusted and sanitizeTTY like
	// FAILURE_REASON above; emitted only
	// when set, so a non-stopped run (or a stop with no reason given) carries no blank row.
	if r.StopReason != nil && *r.StopReason != "" {
		rows = append(rows, []string{"STOP_REASON", sanitizeTTY(*r.StopReason)})
	}
	// issue #279: a report-only completion opened no MR on purpose, so the `MR -` above
	// would otherwise read as a run that never produced its deliverable. Emitted only when
	// set (a server-controlled bool, false on every normal completion), like STOP_KIND.
	// The scrubbed report_md itself is printed below the table, off the rail — see the
	// tail of this function.
	if r.ReportOnly {
		rows = append(rows, []string{"REPORT_ONLY", "yes"})
	}
	// Plain-English run summaries (PRD #362 M5): the intent ("what this run will
	// implement"), the plan summary ("what the proposed plan will do"), and the deltas
	// (how the plan diverged from the ask). All three are model-authored UNTRUSTED text
	// and every one is emit-only-when-set, so a pre-feature run or one whose summaries
	// have not landed yet is byte-for-byte unchanged. Routed through cellText below.
	rows = append(rows, summaryRows(r)...)
	// PRD #1798 M7: the run's published PR description, the `run get` twin of RunView's
	// "Delivered" section. Emit-only-when-present like the summary rows above.
	rows = append(rows, prDescriptionRows(r)...)
	// PRD-link lifecycle (#150), the CLI twin of the fields exposed on the DTO in the
	// prior commit. Both rows are emit-only-when-set: a run that moved no PRD, or one
	// predating the feature, must not print a blank row. PRD_MOVE carries the run's own
	// worker-declared path, so it is untrusted text and goes through sanitizeTTY like the
	// free-text rows above; PRD_PATCH_SETTLED_AT is a server timestamp rendered exactly
	// like LIMIT_RESETS_AT below.
	if r.PrdDonePath != nil {
		rows = append(rows, []string{"PRD_MOVE", sanitizeTTY(*r.PrdDonePath)})
	}
	if r.PrdPatchSettledAt != nil {
		rows = append(rows, []string{"PRD_PATCH_SETTLED_AT", r.PrdPatchSettledAt.UTC().Format(time.RFC3339)})
	}
	// Milestone progress + effective budget (PRD #122 M5), the CLI twin of the web's
	// RunProgressCard / MilestoneRows. Both blocks are conditional so a run with no
	// frozen milestone list and a global-default budget is byte-for-byte unchanged — the
	// same back-compat contract the DTO's nil slices and null budgets carry.
	if row := progressRow(r); row != nil {
		rows = append(rows, row)
	}
	rows = append(rows, milestoneRows(r)...)
	// The NOW row(s). PRD #1353 M5 makes LIVE LANES the authoritative live display: when the run has
	// at least one in-progress milestone with ≥1 lane in MilestonesLive, milestoneLaneRows emits the
	// OWNER + per-lane `NOW <id>` rows and SUPERSEDES the M1 single-current_activity display when a
	// lane shares the live activity's agent_instance — lanes are the real live frames, so the single
	// `current_activity` line would only duplicate them. A live activity on NO lane (its instance
	// matches none, or it carries no instance — the lead, an orchestrator frame, a pre-#1460 run)
	// still gets the global nowRow (lanesShowInstance). This is the D5 branch on lane PRESENCE (never
	// a nil test): a non-terminal run with lanes takes the lanes path, everything else renders
	// byte-for-byte as M1 did.
	//
	// The M1 path (PRD #1064 M5, D7; PRD #1224 M6; PRD #1353 M1 D6): with EFFECTIVE per-milestone
	// attribution on a non-terminal run (D8), milestoneNowRows emits one row per attributed in-progress
	// milestone — a `NOW <id>` row for the D3 unique-matching (live) lane carrying live tool/age, and a
	// QUIET `OWNER <id>` tag row (role + label only, no age) for every idle declared owner. It ALSO
	// emits the single global nowRow whenever the live agent is NOT already shown on a `NOW <id>` row —
	// it matches no declared owner (a reviewer/tester) or is ambiguous (a repeated role, so
	// uniqueMilestoneAgentMatch is ""). That keeps a live non-owner visible instead of vanishing. When
	// the live agent DOES uniquely match a declared owner, its live info already rides that milestone's
	// `NOW <id>` row, so the global is skipped. The unattributed / [] / invalid-only / stale-only /
	// terminal cases are byte-for-byte unchanged (the M4 CLI baseline locks this).
	if laneRows := milestoneLaneRows(r); len(laneRows) > 0 {
		rows = append(rows, laneRows...)
		// D6 holds in the lanes branch too: the lanes supersede current_activity ONLY when one of
		// them shares its agent_instance (the D4 instance match). A live activity on no lane (an
		// untagged dispatch, a subagent on a milestone not in progress, or the lead / an orchestrator
		// frame that carries no instance) would otherwise vanish, so it keeps the single global
		// nowRow. nowRow carries the nil/terminal guards.
		if act := r.CurrentActivity; act != nil && !lanesShowInstance(milestonesLiveIndex(r), act.AgentInstance) {
			if row := nowRow(r); row != nil {
				rows = append(rows, row)
			}
		}
	} else {
		rows = append(rows, milestoneNowRows(r)...)
		if act := r.CurrentActivity; act != nil && !terminalRunStatuses[r.Status] {
			if uniqueMilestoneAgentMatch(effectiveMilestoneAgents(r), act.Agent) == "" {
				if row := nowRow(r); row != nil {
					rows = append(rows, row)
				}
			}
		}
	}
	// The honest completion-interlock block (PRD #1226 M5, D8): the phase label, the unmet
	// milestone ids, the attempt count and the same-worker-only HOLD_CONTEXT. Placed right after
	// the milestone block it references (COMPLETION_UNMET names frozen-list ids). Every row is
	// emit-only-when-set, so a non-interlocked run (legacy, seeded, or kill-switched) adds nothing.
	rows = append(rows, completionRows(r)...)
	// The HOLD row (PRD #1497 M3): a one-line summary of ANY held run — a wall park
	// (hold_reason=budget_exhausted) or a completion hold (completion_blocked) — naming why
	// the run is parked, how long ago, its milestone progress, and (for a wall park) the
	// extend command. Emit-only-when-held, so a run with a null hold_reason adds nothing and
	// renders byte-for-byte as before. Placed after the completion block so a completion hold
	// reads its HOLD summary line just below the HOLD_CONTEXT durability row that block emits.
	if row := holdRow(r, time.Now()); row != nil {
		rows = append(rows, row)
	}
	if row := policyPendingRow(r); row != nil {
		rows = append(rows, row)
	}
	if row := policyFreshPendingRow(r); row != nil {
		rows = append(rows, row)
	}
	if r.BudgetMaxIterations != nil {
		rows = append(rows, []string{"BUDGET_ITERATIONS", itoa(*r.BudgetMaxIterations)})
	}
	if r.BudgetWallSeconds != nil {
		rows = append(rows, []string{"BUDGET_WALL", fmtUntil(time.Duration(*r.BudgetWallSeconds) * time.Second)})
	}
	// COST (PRD #1429 M5, D7): the run's HONEST per-run cost reading, branching on
	// cost_status exactly like the TUI SPEND block and the web cost tile — never a bare
	// dollar figure derived by guessing from cost_usd == 0. Emitted only when the run
	// carries a usage bundle at all (pre-#40 / unclaimed runs have none), like the budget
	// rows above.
	if r.Usage != nil {
		rows = append(rows, []string{"COST", runCostDetailCell(r)})
	}
	// EST. TAIL (issue #2014, ADR-2014): the ESTIMATED usage of an interrupted Claude
	// session, a separate row beside COST and never folded into it. Absent for the all-zero
	// complete tail every normally finished run carries.
	if r.UsageEstimatedTail != nil && usageTailVisible(*r.UsageEstimatedTail) {
		rows = append(rows, []string{"EST. TAIL", usageTailCell(*r.UsageEstimatedTail)})
	}
	// Which Anthropic credential this run spent (PRD #111 M1). Emitted only when the
	// server recorded one — a pre-feature or still-queued run has nothing to say and
	// must not print a blank row.
	//
	// Through cellText, NOT sanitizeTTY, and the difference is load-bearing here in a
	// way it is not for the rows above. This is the first genuinely USER-AUTHORED
	// string in this block. cellText is the table-cell wrapper: sanitizeTTY plus
	// newline folding, tab folding and a length cap.
	//
	// This used to justify itself with "uzicli.Printer.Table does not sanitize what it
	// is handed", which #180 made false: Table now runs CellText over every cell, so
	// the newline fold happens with or without this call. What is left is a genuine
	// reason rather than a residual one — the length cap is cellText's alone, and a
	// call site that names its own untrusted input keeps stating that fact if the row
	// is ever moved off Printer.Table.
	//
	// 🔴 THE PREMISE THIS USED TO GIVE IS NOW FALSE, AND THE CONCLUSION STILL HOLDS —
	// which is exactly why the premise is being corrected rather than deleted. It read
	// "validateSecretLabel rejects control characters and U+FFFD but NOT unicode.Cf, so
	// a bidi-override label is storable". Since PRD #111 M2 the validator DOES reject
	// Cf, so a reader checking that premise would find it false and reasonably conclude
	// that sanitizeTTY now suffices here.
	//
	// It does not, for two reasons that survive the validator:
	//   - NEWLINE FOLDING. sanitizeTTY deliberately spares "\n"; a newline in a table
	//     cell breaks the rail. Only cellText folds it. That is the difference the
	//     mutation control in render_test.go pins, and the one an earlier version of
	//     that control failed to test.
	//   - The validator governs what the SERVER ACCEPTS ON WRITE. Rows stored before
	//     it landed were never re-validated and nothing re-validates on read, so a
	//     hostile label still reaches this line through history, through a future
	//     write path that skips validation, and through a direct database write.
	if r.AnthropicSecretLabel != nil && *r.AnthropicSecretLabel != "" {
		rows = append(rows, []string{"ANTHROPIC_TOKEN", credentialCell(r)})
	}
	// The custom model provider the run was bound to (PRD #4320), in place of an Anthropic token
	// (a provider run has none). The name is user-authored: providerCell runs it through cellText.
	if isProviderRun(r) {
		rows = append(rows, []string{"PROVIDER", providerCell(r)})
	}
	if r.Harness == "codex" && r.CodexSecretLabel != nil && *r.CodexSecretLabel != "" {
		rows = append(rows, []string{"CODEX_ALIAS", codexAliasCell(r)})
	}
	// The per-run token CHOICE and any in-flight switch (PRD #1247 M8), DISTINCT from the
	// ANTHROPIC_TOKEN row above: that names the token the run SPENT, this names what the
	// owner chose for this run and any held-state transition in flight. Emit-only-when-set,
	// so a run that inherits the worker binding (credential_override null, credential_switch
	// null, a single-credential history) adds nothing here.
	rows = append(rows, credentialOverrideRows(r)...)
	rows = append(rows, limitWaitRows(r, time.Now())...)
	// The pause block (PRD #1190 M4): a PAUSED row while parked by an owner pause, or a
	// PAUSE_REQUESTED row while a pause is pending and the run has not yet parked into
	// `paused` (so it shows on a running run AND on one involuntarily parked — limit_wait
	// etc. — that still carries the request). Empty for every other run, so a run that was
	// never paused is byte-for-byte unchanged.
	rows = append(rows, pauseDetailRows(r, time.Now(), origin...)...)
	// MR_REWORK rides every run like WAIT_ON_LIMIT above, and is tri-state (PRD #841):
	// "inherit" (nil → follow the owner's account default), "on" or "off". An always-present
	// row keeps "inherit" distinguishable from an old CLI that does not know the field.
	rows = append(rows, []string{"MR_REWORK", triStateStr(r.MrReworkEnabled)})
	// CI_AUTOFIX is the same tri-state for automatic CI fixes on this run's branch.
	rows = append(rows, []string{"CI_AUTOFIX", triStateStr(r.CiAutofixEnabled)})
	// MR_REWORK_CYCLES is the OWNER-ONLY automatic-rework ledger view (PRD #1202): cycles
	// spent / the live admin cap, with " (stopped)" once the cap is reached (on-demand
	// rework is how the owner reworks past it). Rendered ONLY when BOTH fields are present,
	// so an old server that omits them keeps the old output (no row).
	if r.MrReworkAutoCycles != nil && r.MrReworkAutoCap != nil {
		cycles := fmt.Sprintf("%d/%d", *r.MrReworkAutoCycles, *r.MrReworkAutoCap)
		if *r.MrReworkAutoCycles >= *r.MrReworkAutoCap {
			cycles += " (stopped)"
		}
		rows = append(rows, []string{"MR_REWORK_CYCLES", cycles})
	}
	rows = append(rows, reconciliationReviewRows(r)...)
	if err := p.Table(nil, rows); err != nil {
		return err
	}
	// issue #279: the report-only run's actual deliverable is report_md — the lead's
	// server-scrubbed findings. It is UNTRUSTED worker/model text and is multi-line, so it
	// prints on its own lines below the table (a table cell would fold the newlines),
	// through sanitizeTTY exactly like the judge summary. Guarded so a normal completion
	// and a report_only run with an empty summary print nothing.
	if r.ReportOnly && r.ReportMd != nil {
		if s := sanitizeTTY(strings.TrimSpace(*r.ReportMd)); s != "" {
			p.Println()
			p.Println("findings:")
			p.Println(s)
		}
	}
	// PRD #212: the plan turn's worktree writes (git status --porcelain lines), surfaced
	// at the approval gate exactly like the web PlanPanel (M3). Multi-line by nature, so it
	// prints below the table like report_md above, not in a table cell. Each element is
	// UNTRUSTED repo-controlled path text; a synthetic non-porcelain "… (+K more)" marker
	// may be present (print it verbatim, do not parse porcelain status codes).
	//
	// 🔴 sanitizeTTY, NOT cellText. cellText ends in strings.TrimSpace (termsafe.CellText),
	// which strips the LEADING space of the porcelain XY status code (" M path" =
	// modified-in-worktree vs "M  path" = modified-in-index) — the exact corruption M1
	// fixed server-side, and the whole point of storing porcelain lines (status + path).
	// sanitizeTTY preserves the leading space and still strips control/bidi runes. The
	// server already stripped \n/\t per line (M1's sanitizePlanChangedLine), so cellText's
	// newline fold buys nothing here; and this is off-table free text (like the report_md
	// tail), not a tabwriter rail an embedded newline could forge a row in. Emitted only
	// when non-empty: a clean plan turn and any pre-#212 run carry [] and print nothing.
	if len(r.PlanChangedFiles) > 0 {
		p.Println()
		p.Println("files changed during planning:")
		for _, line := range r.PlanChangedFiles {
			p.Println(sanitizeTTY(line))
		}
	}
	return nil
}

// completionPhaseLabel maps the SERVER-COMPUTED completion_phase enum to the SAME human label
// the web renders (ui.tsx RUN_STATUS_LABEL: completion_checking/_reworking/_blocked), so the
// CLI and web read the same state off the one server-computed field (PRD #1226 M5, D8). The
// phase is the single source of truth — this NEVER re-derives it from interlock/attempts. An
// unrecognised value (a newer server than this binary), and the inert "" a non-interlocked run
// carries, both fall through to "": the caller then emits NO COMPLETION row rather than
// inventing a label.
func completionPhaseLabel(phase string) string {
	switch phase {
	case "checking":
		return "Checking completion"
	case "reworking":
		return "Reworking unmet milestones"
	case "blocked":
		return "Completion blocked"
	default:
		return ""
	}
}

// completionRows renders the honest completion-interlock state of `uzi run get` (PRD #1226 M5,
// D8), the CLI twin of the web's CompletionStatePanel. Every row is emit-only-when-set, so a
// NON-interlocked run (legacy, seeded, or kill-switched) — completion_phase "", an empty unmet list,
// zero attempts and a null hold_context — adds NOTHING and renders byte-for-byte as today.
//
//   - COMPLETION: the phase as a human label, via completionPhaseLabel (the SINGLE
//     server-computed source the web shares, never re-derived). Emitted only when the phase maps
//     to a known label.
//   - COMPLETION_UNMET: the bounded still-unmet milestone ids, comma-joined. The ids are
//     server-validated milestone keys, but each is UNTRUSTED display text at render, so the
//     joined cell goes through sanitizeTTY like the milestone-title rows — never raw model
//     output. Emitted only when non-empty.
//   - COMPLETION_ATTEMPTS: how many structural completion attempts the run recorded. Emitted
//     only when > 0.
//   - HOLD_CONTEXT: the D8 provider-context constant ("unavailable(same_worker_only)") a
//     completion hold states, through sanitizeTTY, so the same-worker-only durability limitation
//     is VISIBLE in the CLI. Emitted only when set.
func completionRows(r apitypes.RunDTO) [][]string {
	var rows [][]string
	if label := completionPhaseLabel(r.CompletionPhase); label != "" {
		rows = append(rows, []string{"COMPLETION", label})
	}
	if len(r.CompletionUnmet) > 0 {
		rows = append(rows, []string{"COMPLETION_UNMET", sanitizeTTY(strings.Join(r.CompletionUnmet, ","))})
	}
	if r.CompletionAttempts > 0 {
		rows = append(rows, []string{"COMPLETION_ATTEMPTS", itoa(r.CompletionAttempts)})
	}
	if r.HoldContext != nil && *r.HoldContext != "" {
		rows = append(rows, []string{"HOLD_CONTEXT", sanitizeTTY(*r.HoldContext)})
	}
	return rows
}

// holdRow renders the HOLD row of `uzi run get` for ANY held run (PRD #1497 M3), the CLI
// summary of a parked run's reason and the owner's next step. It returns nil for a run with a
// null hold_reason, so a run that is not held adds nothing (emit-only-when-set, like the rows
// around it). The value cell is a "·"-joined line:
//
//   - budget_exhausted (a wall park): "time limit reached · parked HH:MM (dur) · C/N milestones ·
//     extend: uzi run extend <id> --by 2h"
//   - completion_blocked (the PRD #1226 hold): "completion blocked · parked HH:MM (dur) · C/N milestones"
//   - credential_disabled (PRD #1732 D14): "credential disabled · parked HH:MM (dur) · C/N milestones ·
//     enable it in Settings[, or switch token: uzi run set-token <id> <label>]"
//   - base_attestation_missing (issue #3194): "base not attested · parked HH:MM (dur) · C/N milestones ·
//     recover the kept work: uzi run recovery <id>, uzi run export <id> --output <path>, or start a
//     successor run"
//
// The milestone clause is dropped when the run carries no frozen milestones (a prompt-kind park),
// and the extend clause rides ONLY the wall park (a completion hold resumes through its own
// decision, not by extending the clock). hold_reason is unconstrained text on the wire, so an
// UNRECOGNISED value (a newer server than this binary) is passed through cellText as a neutral
// label rather than dropped — the same terminal-safety obligation the HOLD_CONTEXT row above
// carries — so a future hold still surfaces honestly instead of vanishing.
//
// It takes now so the parked-since clock unit-tests deterministically, matching pausedSummary.
func holdRow(r apitypes.RunDTO, now time.Time) []string {
	if r.HoldReason == nil || *r.HoldReason == "" {
		return nil
	}
	// Resume retains this marker through queued/claimed until the running report.
	// Only the paused state is still an owner hold.
	if (*r.HoldReason == holdProviderUnavailable && !isProviderUnavailableHold(r)) ||
		(*r.HoldReason == holdIterationExhausted && !isIterationHold(r)) ||
		(*r.HoldReason == holdRunOverrideUnavailable && !isRunOverrideHold(r)) ||
		(*r.HoldReason == holdProviderNotGranted && r.Status != statusPaused) ||
		(*r.HoldReason == holdPhaseSwitchUnavailable && !isPhaseSwitchHold(r)) ||
		(*r.HoldReason == holdRunEnvHistoryUnavailable && !isRunEnvHistoryHold(r)) {
		return nil
	}
	if *r.HoldReason == holdCodexPolicy && !isCodexPolicyHold(r) {
		return nil
	}
	clauses := []string{holdReasonLabel(*r.HoldReason), holdParkedClause(r, now)}
	if done, total, _ := milestoneProgress(r); total > 0 {
		clauses = append(clauses, fmt.Sprintf("%d/%d milestones", done, total))
	}
	switch *r.HoldReason {
	case holdIterationExhausted:
		clauses = append(clauses, iterationHoldAction(r))
	case holdCodexPolicy:
		clauses = append(clauses, policyCaptureClause(r))
		clauses = append(clauses, policyHoldDetailClauses(r)...)
		clauses = append(clauses, policyHoldAction(r))
	case holdBudgetExhausted:
		clauses = append(clauses, "extend: uzi run extend "+r.ID+" --by 2h")
	case holdCredentialDisabled:
		clauses = append(clauses, credentialDisabledAction(r))
	case holdCredentialsReset:
		clauses = append(clauses, credentialsResetAction)
	case holdProviderUnavailable:
		clauses = append(clauses, providerHoldAction(r))
	case holdCredentialSwitchSettling, holdCredentialSwitchUnsettled:
		clauses = append(clauses, credentialSwitchAction(r))
	case holdBaseAttestation:
		clauses = append(clauses, baseAttestationAction(r))
	case holdRepoAgentSource:
		clauses = append(clauses, repoAgentSourceAction(r))
	case holdRunOverrideUnavailable:
		clauses = append(clauses, runOverrideAction(r))
	case holdProviderNotGranted:
		clauses = append(clauses, providerNotGrantedAction(r))
	case holdRunEnvHistoryUnavailable:
		clauses = append(clauses, runEnvHistoryAction(r))
	case holdPhaseSwitchUnavailable:
		clauses = append(clauses, phaseSwitchAction(r))
	case holdWeeklyReserve:
		clauses = append(clauses, weeklyReserveAction(r))
	}
	return []string{"HOLD", strings.Join(clauses, " · ")}
}

// holdReasonLabel maps known holds to human labels. cellText folds controls and newlines
// in unknown reasons so a newer server still gets one terminal-safe notice.
func holdReasonLabel(reason string) string {
	switch reason {
	case holdIterationExhausted:
		return "Iteration limit reached"
	case holdCodexPolicy:
		return "Codex policy hold confirmed by server"
	case holdBudgetExhausted:
		return "time limit reached"
	case holdCompletionBlocked:
		return "completion blocked"
	case holdCredentialDisabled:
		return "credential disabled"
	case holdCredentialsReset:
		return "credentials were reset"
	case holdProviderUnavailable:
		return "provider unavailable"
	case holdCredentialSwitchSettling:
		return "credential switch settling"
	case holdCredentialSwitchUnsettled:
		return "credential switch unsettled"
	case holdBaseAttestation:
		return "base not attested"
	case holdRepoAgentSource:
		return "repo agents unreadable"
	case holdRunOverrideUnavailable:
		return "model choice unavailable"
	case holdRunEnvHistoryUnavailable:
		return "variable history unavailable"
	case holdPhaseSwitchUnavailable:
		return "planning switch unavailable"
	case holdWeeklyReserve:
		return "weekly usage reserve"
	case holdProviderDestinationNotAllowed:
		return "provider URL not allowed"
	case holdProviderBindingStale:
		return "provider binding changed"
	case holdProviderNotGranted:
		return "provider access revoked"
	default:
		return cellText(reason)
	}
}

// repoAgentSourceAction is the owner's next step for a repo_agent_source_unavailable hold.
func repoAgentSourceAction(r apitypes.RunDTO) string {
	return "resume once the repository can be fetched: uzi run resume " + cellText(r.ID)
}

// isRunOverrideHold reports whether r is paused on a run_override_unavailable hold. Resume keeps
// the marker through queued/claimed until the run starts, so only paused is an owner hold.
func isRunOverrideHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdRunOverrideUnavailable
}

// providerNotGrantedAction is the owner's next step for a provider_not_granted hold (PRD #4540 M2):
// an admin restores the owner's access to the organization-funded key, then the owner Resumes.
func providerNotGrantedAction(r apitypes.RunDTO) string {
	id := cellText(r.ID)
	return "ask an admin for access, then Resume; Resume: uzi run resume " + id + "; Cancel: uzi run cancel " + id
}

// runOverrideAction is the owner's next step for a run_override_unavailable hold (issue #3250).
func runOverrideAction(r apitypes.RunDTO) string {
	id := cellText(r.ID)
	return "the run's chosen model or effort cannot run on its harness; Resume retries only if the choice has become available on that harness, otherwise Cancel and start a new run with a different choice; Resume: uzi run resume " +
		id + "; Cancel: uzi run cancel " + id
}

// injectedEnvCell renders the INJECTED_ENV row of `uzi run get` (PRD #4416 M2): "NAME (scope[, secret])"
// per variable, comma-joined. Names only; the DTO carries no value. Names and scopes come from the
// server, so each goes through cellText.
func injectedEnvCell(vars []apitypes.InjectedEnvVarDTO) string {
	parts := make([]string, 0, len(vars))
	for _, v := range vars {
		detail := cellText(v.Scope)
		if v.Secret {
			detail += ", secret"
		}
		parts = append(parts, cellText(v.Name)+" ("+detail+")")
	}
	return strings.Join(parts, ", ")
}

// isRunEnvHistoryHold reports whether r is paused on a run_env_history_unavailable hold. Resume
// keeps the marker through queued/claimed until the claim succeeds, so only paused is an owner hold.
func isRunEnvHistoryHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdRunEnvHistoryUnavailable
}

// runEnvHistoryAction is the owner's next step for a run_env_history_unavailable hold (PRD #4416 M2).
func runEnvHistoryAction(r apitypes.RunDTO) string {
	id := cellText(r.ID)
	return "a secret variable version the run was given can no longer be read, so its output cannot be masked; Resume retries once the variable history is restored, otherwise Cancel the run; Resume: uzi run resume " +
		id + "; Cancel: uzi run cancel " + id
}

// isPhaseSwitchHold reports whether r is paused on a phase_switch_unavailable hold. Resume keeps the
// marker through queued/claimed until the run starts, so only paused is an owner hold.
func isPhaseSwitchHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdPhaseSwitchUnavailable
}

// phaseSwitchAction is the owner's next step for a phase_switch_unavailable hold (issue #3252).
func phaseSwitchAction(r apitypes.RunDTO) string {
	id := cellText(r.ID)
	return "the runtime did not switch between the planning and implementation model or effort; Resume retries on a new claim, otherwise Cancel to end the run; Resume: uzi run resume " +
		id + "; Cancel: uzi run cancel " + id
}

// weeklyReserveAction is the owner's next step for a weekly_reserve hold (PRD #3522): the run resumes
// by itself when usage falls below the threshold, and `uzi run resume` overrides the reserve until the
// next weekly reset.
func weeklyReserveAction(r apitypes.RunDTO) string {
	return "resumes when usage drops below the threshold; override: uzi run resume " + cellText(r.ID)
}

// baseAttestationAction is the owner's next step for a base_attestation_missing hold (issue
// #3194). The server refuses resume and extend, so it names only the recovery verbs.
func baseAttestationAction(r apitypes.RunDTO) string {
	id := cellText(r.ID)
	return "recover the kept work: uzi run recovery " + id + ", uzi run export " + id +
		" --output <path>, or start a successor run"
}

// isCredentialDisabledHold reports whether r is parked because a credential it needs is
// disabled (PRD #1732 D14: status paused, hold_reason credential_disabled).
func isCredentialDisabledHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdCredentialDisabled
}

// isCredentialsResetHold reports whether r is parked because an admin reset its owner's account
// and deleted every model credential (PRD #3989: status paused, hold_reason credentials_reset).
func isCredentialsResetHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdCredentialsReset
}

// isProviderDestinationHold and isProviderBindingStaleHold report the two parks of a provider-bound run
// whose next claim was refused (PRD #4320 module 5). Neither is owner-resumable (Resume is refused, 409).
func isProviderDestinationHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdProviderDestinationNotAllowed
}

func isProviderBindingStaleHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdProviderBindingStale
}

// credentialsResetAction is the owner's next step for a credentials_reset hold (PRD #3989). The
// run resumes by itself once a credential exists, and the server refuses `uzi run resume` on it
// (409), so it names Settings and no CLI verb.
const credentialsResetAction = "add a credential in Settings; the run resumes automatically" //nolint:gosec // G101: owner-facing guidance text, not a credential.

// credentialSwitchableLane reports whether the CLI offers a per-run token switch (`uzi run
// set-token`) for r, the D16 rule the web's isCredentialSwitchRefusedLane applies: never a
// Codex run (the override is Anthropic-only), a task review, a chat, the Judge or
// self-improve. The server refuses Codex, chat, Judge and self-improve runs; it does accept
// a switch on a task review, but neither the CLI nor the web offers one there, so a held
// review is pointed at Settings only.
func credentialSwitchableLane(r apitypes.RunDTO) bool {
	if r.Harness == "codex" || r.TriggerSource == "task_review" {
		return false
	}
	switch r.Kind {
	case "chat", "judge", "self_improve":
		return false
	}
	return true
}

// credentialDisabledAction is the owner's next step for a credential_disabled hold (PRD #1732
// D12/D16). Enabling stays web-only (D12), so it always names Settings; the set-token switch
// is appended only where the lane supports a per-run override.
func credentialDisabledAction(r apitypes.RunDTO) string {
	action := "enable it in Settings"
	if credentialSwitchableLane(r) {
		// cellText: r.ID is server text headed for a terminal (stderr notices, table cells).
		action += ", or switch token: uzi run set-token " + cellText(r.ID) + " <label>"
	}
	return action
}

// pausedHoldNotice names a paused run's hold and the owner's next step, for the one-line
// notices `run logs --follow` and `run wait` print when a run moves from the
// credential_disabled hold straight into another pause. The credential_disabled promoter
// does that (PRD #1732 D14): a held run with a pending owner pause settles into that pause
// (hold_reason null), and one whose wall budget is spent into budget_exhausted, so "resumed"
// would be false there.
func pausedHoldNotice(r apitypes.RunDTO, origin ...string) string {
	if row := policyPendingRow(r); row != nil {
		return row[1]
	}
	id := cellText(r.ID)
	switch reason := strOr(r.HoldReason, ""); reason {
	case holdIterationExhausted:
		return "Iteration limit reached; " + iterationHoldAction(r)
	case holdCodexPolicy:
		if !isCodexPolicyHold(r) {
			return ""
		}
		parts := append([]string{holdReasonLabel(reason), policyCaptureClause(r)}, policyHoldDetailClauses(r)...)
		return strings.Join(append(parts, policyHoldAction(r)), "; ")
	case "":
		return pauseOriginLabel(r, false, origin...) + "; resume with uzi run resume " + id
	case holdBudgetExhausted:
		return "parked at its time limit; extend: uzi run extend " + id + " --by 2h"
	case holdCredentialDisabled:
		return "held, a credential it needs is disabled; " + credentialDisabledAction(r)
	case holdCredentialsReset:
		return "held, your credentials were reset; " + credentialsResetAction
	case holdProviderUnavailable:
		return "held, provider unavailable; " + providerHoldAction(r)
	case holdCredentialSwitchSettling:
		return "held, credential switch settling; " + credentialSwitchAction(r)
	case holdCredentialSwitchUnsettled:
		return "held, credential switch unsettled; " + credentialSwitchAction(r)
	case holdBaseAttestation:
		return "held, its kept work is not attested against the planned base (--require-base); " + baseAttestationAction(r)
	case holdRunOverrideUnavailable:
		return "held, " + holdReasonLabel(reason) + "; " + runOverrideAction(r)
	case holdRunEnvHistoryUnavailable:
		return "held, " + holdReasonLabel(reason) + "; " + runEnvHistoryAction(r)
	case holdPhaseSwitchUnavailable:
		return "held, " + holdReasonLabel(reason) + "; " + phaseSwitchAction(r)
	case holdWeeklyReserve:
		return "held by the weekly usage reserve; " + weeklyReserveAction(r)
	case holdProviderDestinationNotAllowed:
		return "held, the provider's URL is not allowed by the operator; the run resumes by itself once it is allowed again, or cancel: uzi run cancel " + id
	case holdProviderNotGranted:
		return "held, " + holdReasonLabel(reason) + "; " + providerNotGrantedAction(r)
	case holdProviderBindingStale:
		return "held, its provider or key changed after the run was created, so it cannot continue; start a new run, which uses the current key, and cancel this one: uzi run cancel " + id
	default:
		return "paused (" + holdReasonLabel(reason) + ")"
	}
}

// credentialDisabledLine is the one-line held-run sentence the TUI detail and `run logs
// --follow` print for a credential_disabled hold, or "" for any other run. It names no label:
// which credential the run waits on depends on server-side resolution the DTO does not carry
// (the run's CREDENTIAL row already names its Codex alias).
func credentialDisabledLine(r apitypes.RunDTO) string {
	if !isCredentialDisabledHold(r) {
		return ""
	}
	return "waiting: credential disabled · " + credentialDisabledAction(r)
}

// credentialsResetLine is the one-line held-run sentence the TUI detail and board print for a
// credentials_reset hold (PRD #3989), or "" for any other run; the twin of credentialDisabledLine.
func credentialsResetLine(r apitypes.RunDTO) string {
	if !isCredentialsResetHold(r) {
		return ""
	}
	return "waiting: credentials were reset · " + credentialsResetAction
}

// credentialHoldLine is the held-run sentence for either credential park (credential_disabled or
// credentials_reset), or "" for any other run. The TUI slots that draw one line for a credential
// hold call this so neither reason falls through to the owner-pause wording.
func credentialHoldLine(r apitypes.RunDTO) string {
	if line := credentialDisabledLine(r); line != "" {
		return line
	}
	return credentialsResetLine(r)
}

// holdParkedClause renders "parked HH:MM (dur)" from the instant the run entered its current
// status (statusEnteredAt: status_since, else updated_at), the hold-row twin of
// pauseSinceClause — same UTC derivation and the same two-unit duration in parens
// (fmtUntil), worded "parked" for a hold rather than "since" for an owner pause. A negative
// elapsed (clock skew) floors to 0s.
func holdParkedClause(r apitypes.RunDTO, now time.Time) string {
	at := statusEnteredAt(r)
	d := now.Sub(at)
	if d < 0 {
		d = 0
	}
	return "parked " + at.UTC().Format("15:04") + " (" + fmtUntil(d) + ")"
}

// statusEnteredAt is when the run entered its current status: status_since when the server
// sent it, else updated_at (an older server omits status_since). updated_at alone is the
// wrong anchor on a current server because any unrelated write to the row moves it
// (issue #1727), so a park would read as younger than it is.
func statusEnteredAt(r apitypes.RunDTO) time.Time {
	if r.StatusSince != nil {
		return *r.StatusSince
	}
	return r.UpdatedAt
}

// limitWaitRows is the usage-limit park block of `uzi run get` (PRD #35), split out
// because it is the one part of this render with a live clock in it and therefore the
// one part worth testing without a Printer.
//
// It answers TWO different questions off the SAME columns, and conflating them would
// be the bug. The server leaves limit_resets_at / retry_not_before / rate_limit_type in
// place across a promotion, deliberately, as history — so on a parked run they say
// "here is when this resumes", and on a run that has already resumed the identical
// columns say "this run spent part of its wall clock waiting on a usage limit". A
// completed run rendering "resumes in 4h12m" would be the natural result of ignoring
// the distinction, and it would be nonsense.
func limitWaitRows(r apitypes.RunDTO, now time.Time) [][]string {
	// WAIT_ON_LIMIT rides every run, unlike its neighbours above, because it is
	// meaningful BEFORE any park has happened — it is the answer to "will this run
	// survive a usage limit, or just die on one?", which is a question about a queued
	// run as much as a parked one. A conditional row would make "off" indistinguishable
	// from an old CLI that does not know the field.
	rows := [][]string{{"WAIT_ON_LIMIT", boolStr(r.WaitOnLimit)}}
	if r.Status == statusLimitWait {
		rows = append(rows, []string{"LIMIT_WAIT", limitWaitLine(r, now)})
		// The reported window reset, as CONTEXT for the countdown above and never as a
		// substitute for it: a pool-aware promotion can land hours earlier than this.
		if r.LimitResetsAt != nil {
			rows = append(rows, []string{"LIMIT_RESETS_AT", r.LimitResetsAt.UTC().Format(time.RFC3339)})
		}
		return rows
	}
	if r.LimitWaitCount > 0 {
		rows = append(rows, []string{"LIMIT_WAITS", itoa(int(r.LimitWaitCount)) + " (resumed)"})
	}
	return rows
}

// pauseDetailRows is the pause block of `uzi run get` (PRD #1190 M4). It renders at most
// one row, and the two are mutually exclusive by construction: a PAUSED run has cleared its
// pause_requested_at (SetRunPaused nulls it), and the PAUSE_REQUESTED row is gated to a run
// that has NOT yet parked into `paused` (the PAUSED arm returns first). So a run is never both.
//
//   - PAUSED (status == paused): when the run parked, how long ago, its milestone progress,
//     and how recently its checkpoint was pushed.
//   - PAUSE_REQUESTED (pause_requested_at set, status != paused): the boundary the pending
//     request waits for — the next milestone (milestone mode) or the next turn (`now`). This
//     is gated on pause_requested_at, NOT on status == running, because a pending pause
//     SURVIVES an involuntary park: limit_wait/pool_wait/awaiting_input leave the pause
//     columns untouched, and the request lands at the first boundary after the run resumes
//     (PRD D6). So this row shows on a running run AND on such a parked run that still carries
//     the request — matching the web's pending chip (shown whenever pause_requested_at is set).
//
// It takes now so the elapsed clocks unit-test deterministically, matching limitWaitRows.
func pauseDetailRows(r apitypes.RunDTO, now time.Time, origin ...string) [][]string {
	if r.Status == statusPaused {
		summary := pausedSummary(r, now)
		if strOr(r.HoldReason, "") == "" {
			summary = pauseOriginLabel(r, false, origin...) + " · " + summary
		}
		return [][]string{{"PAUSED", summary}}
	}
	if r.PauseRequestedAt != nil {
		return [][]string{{"PAUSE_REQUESTED", pauseBoundaryClause(r)}}
	}
	return nil
}

// pausedSummary is the value cell of the PAUSED row and the source of the TUI's paused line:
// "since <hh:mm> (<dur>) · <c>/<n> milestones · checkpoint <age> ago". The milestone and
// checkpoint clauses are dropped when the run carries no frozen milestones / no checkpoint,
// so a prompt-kind pause (no milestones) or a pause before the first checkpoint reads
// cleanly rather than with an empty "0/0" or "checkpoint -".
//
// The checkpoint clause renders the checkpoint's AGE, not a git sha: M1 puts only
// checkpoint_tip_at (a timestamp) on the wire — the sha is not a DTO field — and that field
// is explicitly the "(Nm ago)" signal, so the age is the honest rendering of what is served.
func pausedSummary(r apitypes.RunDTO, now time.Time) string {
	clauses := []string{pauseSinceClause(r, now)}
	if done, total, _ := milestoneProgress(r); total > 0 {
		clauses = append(clauses, fmt.Sprintf("%d/%d milestones", done, total))
	}
	if c := pauseCheckpointClause(r, now); c != "" {
		clauses = append(clauses, c)
	}
	return strings.Join(clauses, " · ")
}

// pauseSinceClause renders "since <hh:mm> (<dur>)" from the instant the run entered its
// current status (statusEnteredAt: status_since, else updated_at). UTC, so the clock reads
// deterministically and matches the CLI's other timestamp rows; the duration in parens is
// the load-bearing part and disambiguates a pause that spans a day. A negative elapsed
// (clock skew) floors to 0s.
func pauseSinceClause(r apitypes.RunDTO, now time.Time) string {
	at := statusEnteredAt(r)
	d := now.Sub(at)
	if d < 0 {
		d = 0
	}
	return "since " + at.UTC().Format("15:04") + " (" + fmtUntil(d) + ")"
}

// pauseCheckpointClause renders "checkpoint <age> ago" from checkpoint_tip_at, or "" when no
// checkpoint has been published yet. See pausedSummary for why it is an age, not a sha.
func pauseCheckpointClause(r apitypes.RunDTO, now time.Time) string {
	if r.CheckpointTipAt == nil {
		return ""
	}
	d := now.Sub(*r.CheckpointTipAt)
	if d < 0 {
		d = 0
	}
	return "checkpoint " + fmtUntil(d) + " ago"
}

// pauseBoundaryClause renders the boundary a pending pause waits for: "now" for a now-mode
// request, else "after M<N>" naming the milestone the run will finish before parking, or
// "after the current step" on a run with no frozen milestones (where the pause lands at the
// next turn boundary). N = pause_after_count + 1: pause_after_count is len(milestones_completed)
// at request time (the count the milestone rule waits to EXCEED), so the run parks once the
// (N)th milestone completes.
func pauseBoundaryClause(r apitypes.RunDTO) string {
	if r.PauseMode != nil && *r.PauseMode == "now" {
		return "now"
	}
	// PRD #3522: the weekly usage reserve files the same milestone-boundary request; name the cause so
	// the owner does not read it as their own pause.
	suffix := ""
	if r.PauseMode != nil && *r.PauseMode == "reserve" {
		suffix = " (weekly usage reserve)"
	}
	if len(r.Milestones) == 0 {
		return "after the current step" + suffix
	}
	n := 1
	if r.PauseAfterCount != nil {
		n = *r.PauseAfterCount + 1
	}
	return fmt.Sprintf("after M%d", n) + suffix
}

// joinSheddingClauses joins clauses with " · ", DROPPING trailing clauses (from the right)
// until the joined line fits within width visual columns. clauses[0] is the load-bearing
// lead and is never dropped — it survives even if it alone overflows width (the caller's
// final clamp handles that pathological narrow case). Empty clauses are skipped. This is the
// TUI row-2 shedding idiom (PRD #1190 M4 / #1170): shed clauses whole rather than clamp
// mid-word, so a narrow terminal drops "checkpoint" then "done" but keeps the pause label.
func joinSheddingClauses(width int, clauses ...string) string {
	parts := make([]string, 0, len(clauses))
	for _, c := range clauses {
		if c != "" {
			parts = append(parts, c)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	for len(parts) > 1 {
		if joined := strings.Join(parts, " · "); visualWidth(joined) <= width {
			return joined
		}
		parts = parts[:len(parts)-1] // shed the rightmost clause
	}
	return parts[0]
}

// pausedLine is the run detail's row-2 line for a PAUSED run (PRD #1190 M4), drawn in the
// wait colour beside the rate-limit park line. One physical row: it sheds clauses from the
// right (checkpoint first, then done) to fit width, never clamping mid-word, with
// the pause label and since clause always surviving. Built off the same clauses as the CLI's
// PAUSED row so the two surfaces read the same.
func pausedLine(r apitypes.RunDTO, now time.Time, width int, origin ...string) string {
	lead := "‖ " + tuiPauseLabel(r, width, origin...) + " · " + pauseSinceClause(r, now)
	var doneClause string
	if done, total, _ := milestoneProgress(r); total > 0 {
		doneClause = fmt.Sprintf("%d/%d done", done, total)
	}
	// Order matters: shedding drops from the right, so checkpoint (last) goes first, then
	// done — the PRD's "checkpoint first, then done" rule.
	return joinSheddingClauses(width, lead, doneClause, pauseCheckpointClause(r, now))
}

// pauseRequestedLine is the run detail's row-2 line for a run that carries a pending pause and
// has not yet parked into `paused` (PRD #1190 M4) — a running run, or one involuntarily parked
// (limit_wait etc.) that still carries the request. One physical row, wait colour, shedding
// from the right: it drops the "manage …" hint first, then the "after M<N>" boundary, keeping
// "pause requested" as the surviving lead.
//
// The hint is "manage from the web or CLI", deliberately NOT "cancel or pause now": the TUI
// footer already binds `x` to CANCEL THE RUN, so a "cancel" here would read as that key, and
// "pause now" duplicated the "now" the boundary clause already carries for a now-mode request.
func pauseRequestedLine(r apitypes.RunDTO, width int) string {
	return joinSheddingClauses(width,
		"pause requested", pauseBoundaryClause(r), "manage from the web or CLI")
}

// milestoneRows renders a milestone-structured run's progress block for `uzi run get`
// (PRD #122 M5): a `{done}/{total} reported complete` summary followed by one indented
// row per milestone in FROZEN order, marked done / in progress / left. It is the CLI twin
// of the web's RunProgressCard / MilestoneRows; both read the same row-state fields.
// PRD #390 M4: a run that NEVER reported progress (MilestonesCompleted == nil) renders a
// NEUTRAL `–/{total}` numerator instead of `0/{total}`; the web card reads `– of M reported`
// (see the summary branch below for the null-vs-`[]` contract).
//
// Empty for a run with no frozen milestone list, so a pre-#122 (or non-milestone) run is
// byte-for-byte unchanged — the same back-compat contract the nil Milestones slice carries.
//
// The summary says "reported complete", NEVER "verified" (PRD Decision 6): the worker
// REPORTS a milestone done and nothing in uzi has verified it, so the wording must not
// imply it has. `done` counts only completed ids that are MEMBERS of the frozen list —
// milestones_completed is a monotone union that can still name a milestone dropped after
// it was ticked, and counting those would let the summary read 8/7. Iterating the frozen
// list (rather than reducing over the completed set) also makes the count immune to a
// duplicate id, matching milestoneBadge's count for the web card's `k of M reported complete`.
//
// Titles are UNTRUSTED repo/agent-authored text (apitypes.Milestone), so each goes through
// cellText — the same newline-fold, tab-fold and 200-char cap the ANTHROPIC_TOKEN row
// relies on, which is what keeps a hostile title from breaking the table rail.
func milestoneRows(r apitypes.RunDTO) [][]string {
	if len(r.Milestones) == 0 {
		return nil
	}
	completed := make(map[string]bool, len(r.MilestonesCompleted))
	for _, id := range r.MilestonesCompleted {
		completed[id] = true
	}
	inProgress := make(map[string]bool, len(r.MilestonesInProgress))
	for _, id := range r.MilestonesInProgress {
		inProgress[id] = true
	}
	done := 0
	perMilestone := make([][]string, 0, len(r.Milestones))
	for _, m := range r.Milestones {
		state := "left"
		switch {
		case completed[m.ID]:
			state = "done"
			done++
		case inProgress[m.ID]:
			state = "in progress"
		}
		perMilestone = append(perMilestone, []string{"  " + state, cellText(m.Title)})
	}
	rows := make([][]string, 0, len(r.Milestones)+1)
	// PRD #390 D5: distinguish "never reported" from "reported zero". The null-vs-`[]`
	// contract is carried by MilestonesCompleted: nil ⇒ the milestones_completed column
	// is SQL NULL (the run never reported progress), non-nil (even an empty `[]`) ⇒ a
	// report landed. A never-reported run must render a NEUTRAL numerator (en-dash `–`,
	// matching the web badge's `M–/N`), NOT `0/N`, which reads as a failure. Test nil
	// exactly — len()==0 would conflate a reported empty list with never-reported.
	var summary string
	if r.MilestonesCompleted == nil {
		summary = fmt.Sprintf("–/%d reported complete", len(r.Milestones))
	} else {
		summary = fmt.Sprintf("%d/%d reported complete", done, len(r.Milestones))
	}
	rows = append(rows, []string{"MILESTONES", summary})
	rows = append(rows, perMilestone...)
	return rows
}

// progressRow renders the PROGRESS row of `uzi run get` (PRD #2602), sharing progress
// state semantics with the web and TUI surfaces. It reads server-derived RunDTO.Progress and
// returns nil when it is absent (a terminal run, or an older server), so those runs render
// byte-for-byte as before. Forms: `≈70% · milestone 3 of 3` (k is the active milestone's place
// in the frozen order, else `N of M done`; the pct is clamped to 0..100), `stalled · since 16:41`
// (health_since, UTC like the other since clauses), `waits on you · plan gate|question|follow-up`
// by status, `parked · limit wait|pool wait|recovery wait|paused`, `queued` and `planning`. A
// non-empty MaybeBlockedByRunID appends ` · may be blocked by <id8>` to any of them, and alone
// (`may be blocked by <id8>`) for a none, unknown or pct-less percent state, like the TUI block.
// Only the closed state enum, the integer counts, server timestamps and the cleaned, shortened
// blocked-by id are drawn; the active milestone id is used for its position and never printed.
func progressRow(r apitypes.RunDTO) []string {
	p := r.Progress
	if p == nil {
		return nil
	}
	row := func(v string) []string {
		// The hint comes from untrusted question text server-side, so the id is cleaned
		// and shortened before it is printed.
		if p.MaybeBlockedByRunID != nil && *p.MaybeBlockedByRunID != "" {
			hint := "may be blocked by " + shortRunID(cellText(*p.MaybeBlockedByRunID))
			if v == "" {
				v = hint
			} else {
				v += " · " + hint
			}
		}
		if v == "" {
			return nil
		}
		return []string{"PROGRESS", v}
	}
	switch p.State {
	case runprogress.StatePercent:
		if p.Pct == nil {
			return row("")
		}
		out := fmt.Sprintf("≈%d%%", min(max(*p.Pct, 0), 100))
		pos := fmt.Sprintf("%s · %d of %d done", out, p.MilestoneDone, p.MilestoneTotal)
		if p.ActiveMilestoneID != "" {
			for i, m := range r.Milestones {
				if m.ID == p.ActiveMilestoneID {
					pos = fmt.Sprintf("%s · milestone %d of %d", out, i+1, p.MilestoneTotal)
					break
				}
			}
		}
		// PRD #2603: the model-written Now summary is untrusted text, so it goes through cellText.
		if p.NowNote != nil {
			if text := cellText(p.NowNote.Text); strings.TrimSpace(text) != "" {
				pos += " · now: " + text + " (model summary"
				if !p.NowNote.At.IsZero() {
					pos += ", " + relAge(p.NowNote.At) + " ago"
				}
				pos += ")"
			}
		}
		return row(pos)
	case runprogress.StateStalled:
		if r.HealthSince != nil {
			return row("stalled · since " + r.HealthSince.UTC().Format("15:04"))
		}
		return row("stalled")
	case runprogress.StateWaiting:
		if activeAccountCooldown(r) {
			return row("waiting on account")
		}
		switch r.Status {
		case "awaiting_approval":
			return row("waits on you · plan gate")
		case "awaiting_input":
			return row("waits on you · question")
		case "awaiting_followup":
			return row("waits on you · follow-up")
		}
		return row("waits on you")
	case runprogress.StateParked:
		return row("parked · " + progressParkWord(r.Status))
	case runprogress.StateQueued:
		return row("queued")
	case runprogress.StatePlanning:
		return row("planning")
	}
	// none and any state this build does not know draw only the blocked-by hint, when set.
	return row("")
}

// progressParkWord is the CLI's full park wording; the 8-col board abbreviations
// (progParkWord) stay board-local. The HOLD row already names a pause's reason.
func progressParkWord(status string) string {
	switch status {
	case "limit_wait":
		return "limit wait"
	case "pool_wait":
		return "pool wait"
	case "recovery_wait":
		return "recovery wait"
	}
	return "paused"
}

// nowRow renders the NOW line of `uzi run get` (PRD #1064 M5, D7): the run's
// server-derived current_activity folded into one row,
// `<agent> · <agent_label> · <tool> <detail> · <age> ago`. It is the CLI twin of the
// web run view's now line, the TUI board's second line (boardSecondLine) and the crew
// rail's `↳` line, and reads RunDTO.CurrentActivity directly — no milestone
// precondition (D5). A non-terminal run with activity gets the row unless it is
// waiting on account cooldown.
//
// Rendered only when current_activity is present, the run is non-terminal, and
// activeAccountCooldown is false: a retained tool frame is not live during that wait. The
// server already returns null for a terminal run and for a run with no tool_use frame,
// so the nil guard alone matches the wire; the terminal-status guard is the same
// belt-and-braces the board's boardShowSecondLine carries — a finished run has no
// "now" — so a hostile/buggy server that leaves an activity on a terminal run still
// prints nothing. A pre-#1064 run, a chat/self-improve run with no activity, and every
// terminal run therefore render byte-for-byte as before.
//
// Each display part is joined with " · " and EMPTY parts are dropped, so a lead frame
// with no dispatch label (AgentLabel "") or a tool with no detail never leaves a
// dangling separator. Age is rendered by relAge — the CLI's existing relative-age
// helper (the steer-queue AGE column) — with the " ago" suffix the PRD mock carries.
//
// Agent, AgentLabel, Tool and Detail are UNTRUSTED, model-authored text. The server
// caps only Detail/AgentLabel, leaving Agent/Tool unsanitized on the wire (D7), so
// every part goes through cellText — the render-time backstop that strips
// terminal-unsafe runes, folds newlines/tabs and caps width, the same wrapper the
// milestone-title and ANTHROPIC_TOKEN rows rely on to keep a hostile value from
// breaking the table rail. The runactivity rule that builds current_activity NEVER
// puts a Bash command in Detail (it uses the Bash tool's description), so the NOW row
// inherits that exclusion and can never surface a raw command.
func nowRow(r apitypes.RunDTO) []string {
	act := r.CurrentActivity
	if act == nil || terminalRunStatuses[r.Status] || activeAccountCooldown(r) {
		return nil
	}
	parts := make([]string, 0, 4)
	if agent := cellText(act.Agent); agent != "" {
		parts = append(parts, agent)
	}
	if label := cellText(act.AgentLabel); label != "" {
		parts = append(parts, label)
	}
	// Tool + its most identifying argument as ONE segment: "Edit <path>",
	// "Agent <description>", or a bare tool name when the rule left no detail.
	tool := cellText(act.Tool)
	detail := cellText(act.Detail)
	switch {
	case tool != "" && detail != "":
		parts = append(parts, tool+" "+detail)
	case tool != "":
		parts = append(parts, tool)
	case detail != "":
		parts = append(parts, detail)
	}
	parts = append(parts, relAge(act.At)+" ago")
	return []string{"NOW", strings.Join(parts, " · ")}
}

// milestoneNowRows is the ATTRIBUTED-case per-milestone tag/now block (PRD #1224 M6; PRD #1353 M1
// D6): one row per effective-attributed in-progress milestone, in FROZEN order (iterating
// r.Milestones) so they align with milestoneRows above. Each carries that milestone's DECLARED
// role + optional label (MilestoneAgent.Agent/.AgentLabel), and the prefix distinguishes a LIVE
// owner from an IDLE one:
//
//   - The D3 unique-matching lane — the single declared agent whose value byte-matches
//     current_activity.agent — is the run's live agent, so it rides a `NOW <id>` row carrying the
//     live tool detail + age (the exact segments nowRow builds).
//   - Every OTHER attributed milestone is an IDLE declared owner (a non-match, or ALL of them when a
//     repeated role makes the unique match ambiguous). PRD #1353 M1 demotes it to a QUIET `OWNER <id>`
//     tag row — role + label only, NO `NOW` prefix and NO guessed age — because the lead lacks the
//     agent_instance to prove that owner is live. Before M1 an idle owner also read as `NOW <id>`, so
//     an idle declared owner falsely looked live; the `OWNER` tag is the honesty fix.
//
// Because an idle owner no longer occupies a `NOW <id>` row, the caller (renderRunDetail) STILL emits
// the single global nowRow whenever the live agent is not on a `NOW <id>` row here — a reviewer/tester
// matching no owner, or an ambiguous repeated role — so a live non-owner is never suppressed (D6).
//
// Returns nil (so the caller renders only the single global nowRow, keeping the unattributed / [] /
// invalid-only / stale-only cases byte-for-byte, D8) UNLESS the run is non-terminal AND at least one
// attribution survives the D6 read-time re-filter (effectiveMilestoneAgents).
//
// Agent, AgentLabel, Tool and Detail are UNTRUSTED, model-authored text (the server caps only
// Detail/AgentLabel, leaving Agent/Tool unsanitized on the wire), so every display segment goes
// through cellText — the same terminal-safety backstop nowRow and the milestone-title rows rely
// on to keep a hostile value from breaking the table rail.
func milestoneNowRows(r apitypes.RunDTO) [][]string {
	if terminalRunStatuses[r.Status] {
		return nil
	}
	eff := effectiveMilestoneAgents(r)
	if len(eff) == 0 {
		return nil
	}
	act := r.CurrentActivity
	if activeAccountCooldown(r) {
		act = nil
	}
	uniqueID := ""
	if act != nil {
		uniqueID = uniqueMilestoneAgentMatch(eff, act.Agent)
	}
	var rows [][]string
	for _, mi := range r.Milestones {
		e, ok := eff[mi.ID]
		if !ok {
			continue
		}
		parts := make([]string, 0, 4)
		if role := cellText(e.Agent); role != "" {
			parts = append(parts, role)
		}
		if label := cellText(e.AgentLabel); label != "" {
			parts = append(parts, label)
		}
		// The D3 unique-matching lane is the LIVE agent: it rides a `NOW <id>` row carrying the live
		// tool + its most identifying argument + the age. Every other attributed milestone is an idle
		// declared owner and demotes to a QUIET `OWNER <id>` tag row (role + label only, no age).
		// Empty segments drop, joined with " · " exactly like nowRow, so no dangling separator.
		if act != nil && mi.ID == uniqueID {
			tool := cellText(act.Tool)
			detail := cellText(act.Detail)
			switch {
			case tool != "" && detail != "":
				parts = append(parts, tool+" "+detail)
			case tool != "":
				parts = append(parts, tool)
			case detail != "":
				parts = append(parts, detail)
			}
			parts = append(parts, relAge(act.At)+" ago")
			rows = append(rows, []string{"NOW " + mi.ID, strings.Join(parts, " · ")})
		} else {
			rows = append(rows, []string{"OWNER " + mi.ID, strings.Join(parts, " · ")})
		}
	}
	return rows
}

// milestoneLaneRows is the LIVE-LANES per-milestone block of `uzi run get` (PRD #1353 M5), and the
// AUTHORITATIVE live display whenever the run HAS LANES — i.e. a non-terminal run with at least one
// in-progress milestone carrying ≥1 lane in MilestonesLive (each lane is a subagent working that
// milestone right now). It returns nil otherwise, which is the D5 back-compat branch: the caller
// then falls to the M1 milestoneNowRows + global-now path unchanged. The branch is on lane PRESENCE
// (a non-empty milestonesLiveIndex), never a nil test, so a pre-#1353 run — MilestonesLive JSON null
// — renders exactly as before.
//
// Iterating r.Milestones (FROZEN order) keeps these rows aligned with milestoneRows above. For each
// in-progress milestone the block emits, in order:
//
//   - a QUIET `OWNER <id>` tag row (declared role + label, NO age) when the milestone has a declared
//     owner (effectiveMilestoneAgents) — the same honesty tag milestoneNowRows uses for an idle owner;
//   - one `NOW <id>` row per LANE (matched by milestone id), `<agent> · <label> · <tool> <detail> ·
//     <age> ago`, built exactly like nowRow / the M1 unique-match branch (empty segments drop, joined
//     with " · "). Multiple lanes on one milestone yield multiple `NOW <id>` rows (reviewer×2 → two).
//
// In this branch the M1 unique-match promotion is NOT emitted, and the caller emits the single
// global/unattached now-line only when no lane shares the live activity's agent_instance
// (lanesShowInstance): the lanes ARE the live frames, so a current_activity line for a subagent
// already on a lane would only duplicate it.
//
// Agent, AgentLabel, Tool and Detail are UNTRUSTED, model-authored text (the server caps only
// Detail/AgentLabel, leaving Agent/Tool unsanitized on the wire, D7), so every display segment goes
// through cellText — the same terminal-safety backstop nowRow and the milestone-title rows rely on to
// keep a hostile value from breaking the table rail.
func milestoneLaneRows(r apitypes.RunDTO) [][]string {
	if terminalRunStatuses[r.Status] {
		return nil
	}
	laneIdx := milestonesLiveIndex(r)
	if len(laneIdx) == 0 {
		return nil
	}
	eff := effectiveMilestoneAgents(r)
	var rows [][]string
	for _, mi := range r.Milestones {
		lanes := laneIdx[mi.ID]
		e, hasOwner := eff[mi.ID]
		if len(lanes) == 0 && !hasOwner {
			continue
		}
		// The quiet declared-owner row is emitted ONLY when the owner is IDLE — its declared agent
		// is not among this milestone's live lanes. When the owner IS live (the common case: the
		// declared owner is one of the lanes), the `NOW <id>` lane row already carries it live, so a
		// quiet OWNER row would just duplicate that lane (same role + label). Suppressing it here is
		// the tui-ux dedup fix; an idle owner (agent name not among the lanes) still gets the "assigned
		// to" tag above the lanes.
		if hasOwner && !laneHasAgent(lanes, e.Agent) {
			parts := make([]string, 0, 2)
			if role := cellText(e.Agent); role != "" {
				parts = append(parts, role)
			}
			if label := cellText(e.AgentLabel); label != "" {
				parts = append(parts, label)
			}
			rows = append(rows, []string{"OWNER " + mi.ID, strings.Join(parts, " · ")})
		}
		for _, lane := range lanes {
			parts := make([]string, 0, 4)
			if role := cellText(lane.Agent); role != "" {
				parts = append(parts, role)
			}
			if label := cellText(lane.AgentLabel); label != "" {
				parts = append(parts, label)
			}
			// Tool + its most identifying argument as ONE segment: "Edit <path>", "Agent
			// <description>", or a bare tool name when the rule left no detail — the exact shape nowRow
			// builds. Empty segments drop, so no dangling separator.
			tool := cellText(lane.Tool)
			detail := cellText(lane.Detail)
			switch {
			case tool != "" && detail != "":
				parts = append(parts, tool+" "+detail)
			case tool != "":
				parts = append(parts, tool)
			case detail != "":
				parts = append(parts, detail)
			}
			parts = append(parts, relAge(lane.At)+" ago")
			rows = append(rows, []string{"NOW " + mi.ID, strings.Join(parts, " · ")})
		}
	}
	return rows
}

// milestonesLiveIndex is the read-time re-filter of RunDTO.MilestonesLive keyed by milestone id
// (PRD #1353 M5/M6), the lanes twin of effectiveMilestoneAgents. It restricts to entries whose id is
// GENUINELY in progress — a frozen member of the live MilestonesInProgress set AND not already
// completed — and carries ≥1 lane, so a stale snapshot never activates the lanes branch. Returns nil
// when nothing survives, so a caller branches on "has lanes" via `len(...) > 0` (the D5 lane-presence
// trigger, NOT a MilestonesLive-non-nil test). First-occurrence-wins on a duplicated milestone id
// mirrors the server's first-valid-wins (and effectiveMilestoneAgents). Shared by the CLI `run get`
// and the TUI crew rail so the two surfaces activate LIVE LANES off the identical rule.
func milestonesLiveIndex(r apitypes.RunDTO) map[string][]apitypes.MilestoneLane {
	if len(r.MilestonesLive) == 0 || len(r.MilestonesInProgress) == 0 || len(r.Milestones) == 0 {
		return nil
	}
	inProg := make(map[string]bool, len(r.MilestonesInProgress))
	for _, id := range r.MilestonesInProgress {
		inProg[id] = true
	}
	completed := make(map[string]bool, len(r.MilestonesCompleted))
	for _, id := range r.MilestonesCompleted {
		completed[id] = true
	}
	frozen := make(map[string]bool, len(r.Milestones))
	for _, mi := range r.Milestones {
		frozen[mi.ID] = true
	}
	var out map[string][]apitypes.MilestoneLane
	for _, ml := range r.MilestonesLive {
		if !frozen[ml.MilestoneID] || !inProg[ml.MilestoneID] || completed[ml.MilestoneID] {
			continue
		}
		if len(ml.Lanes) == 0 {
			continue
		}
		if _, dup := out[ml.MilestoneID]; dup {
			continue // first-occurrence wins (matches the server's first-valid-wins)
		}
		if out == nil {
			out = make(map[string][]apitypes.MilestoneLane, len(r.MilestonesLive))
		}
		out[ml.MilestoneID] = ml.Lanes
	}
	return out
}

// laneHasAgent reports whether any of a milestone's live lanes is driven by the given declared-owner
// agent (a byte-match on MilestoneLane.Agent, the same equality uniqueMilestoneAgentMatch uses). It is
// the owner-line dedup predicate shared by the CLI `run get` (milestoneLaneRows) and the TUI crew rail
// (renderMilestones' lanes branch): when it is true the declared owner is already shown live on a
// `NOW <id>` lane row, so the quiet OWNER/"assigned to" line would only duplicate that lane and is
// suppressed; when it is false the owner is idle (its agent is not among the lanes) and the quiet line
// is kept above the lanes.
func laneHasAgent(lanes []apitypes.MilestoneLane, agent string) bool {
	for _, lane := range lanes {
		if lane.Agent == agent {
			return true
		}
	}
	return false
}

// lanesShowInstance reports whether ANY rendered live lane, on any in-progress milestone, shares the
// given agent_instance. It decides whether the lanes already show the run's live activity BY INSTANCE
// (PRD #1353 D4): true means current_activity would only duplicate a lane, so the single global
// now-line is dropped; false means the live activity is on no lane and keeps that now-line. Two live
// subagents of the SAME role are told apart by instance, so a laned one no longer suppresses the
// now-line of an unlaned twin — the D4 violation the old role-name match caused (a laned reviewer
// hid an unlaned reviewer). An EMPTY instance (the lead, an orchestrator frame, a pre-#1460 activity
// that carries no instance) matches nothing and returns false immediately, so the single global
// now-line is always kept for it.
//
// This REPLACES the old role-NAME match (which compared lane.Agent == agent). Instance-matched, not
// name-matched, because a name match cannot distinguish same-role twins; and NOT timestamp/frame-
// matched, because the TUI folds its now-line from its OWN frames, which run ahead of the polled DTO
// lanes, so a timestamp match would flicker a duplicate now-line on every tool call. An instance
// match is exact and lag-robust. Shared by the CLI `run get` and the TUI crew rail. (laneHasAgent,
// the role-name byte-match, survives for the OWNER-line dedup, which matches a DECLARED owner role
// that has no instance against the lane roles.)
func lanesShowInstance(laneIdx map[string][]apitypes.MilestoneLane, instance string) bool {
	if instance == "" {
		return false
	}
	for _, lanes := range laneIdx {
		for _, lane := range lanes {
			if lane.AgentInstance == instance {
				return true
			}
		}
	}
	return false
}

// summaryRows is the CLI surface of the plain-English run summaries (PRD #362 M5): the
// intent summary, the plan summary, and the per-delta rows describing how the proposed
// plan diverged from the original ask. It is the `run get` twin of RunView's summary
// cards; the web derives a "proposed"/"approved" label from run status, but the CLI
// keeps a single plain "PLAN SUMMARY" label — a status-derived label is a web concern.
//
// EVERYTHING here is model-authored UNTRUSTED text (Decision 10: the summary runner is
// tool-less and a crafted issue/PRD could bias it), so every value goes through cellText
// — the same newline-fold, tab-fold and length cap the ANTHROPIC_TOKEN and milestone-title
// rows rely on to keep a hostile string from breaking the table rail.
//
// Every row is emit-only-when-non-empty: a run with no summaries (pre-feature, still
// queued, or a seeded run that never planned) adds nothing, so its detail is byte-for-byte
// what it was before this milestone. Malformed deltas are already coerced to null
// server-side (Decision 6), so r.SummaryDeltas is nil/[] here rather than junk; the
// per-entry emptiness guard covers a stray blank entry without crashing regardless.
func summaryRows(r apitypes.RunDTO) [][]string {
	var rows [][]string
	if r.SummaryIntent != nil {
		if s := cellText(*r.SummaryIntent); s != "" {
			rows = append(rows, []string{"INTENT", s})
		}
	}
	if r.SummaryPlan != nil {
		if s := cellText(*r.SummaryPlan); s != "" {
			rows = append(rows, []string{"PLAN SUMMARY", s})
		}
	}
	for _, d := range r.SummaryDeltas {
		// The whole line (glyph, kind and text) is sanitized together: kind is a
		// server-validated enum today, but "tolerated on read" means the CLI must not
		// trust it, and cellText over the composed line caps and folds the untrusted
		// text in one pass. Drop an entry whose text SANITIZES to empty (whitespace, or
		// a control/bidi rune that cellText strips) rather than render a bare "+ added:".
		if cellText(d.Text) == "" {
			continue
		}
		rows = append(rows, []string{"DELTA", cellText(deltaGlyph(d.Kind) + " " + d.Kind + ": " + d.Text)})
	}
	return rows
}

// prDescriptionRows is the CLI surface of the run's published PR description (PRD #1798 M7):
// the summary (DELIVERED), published diagram edges (DIAGRAM), the size line (SIZE),
// and a note when the PR's last description write did not publish (PR_UPDATE). The web twin is DeliveredCard
// (web/src/pages/runView/DeliveredCard.tsx); `--json` already carries the whole artifact.
//
// The fields are lead- or model-authored UNTRUSTED text that the api sanitized for the forge's
// markdown, so each is first unescaped for display (displayPrText) and then goes through
// cellText, the same untrusted-text path as the PRD #362 summary rows: control, bidi and format
// runes stripped (the sanitizer's U+200B breakers included; a terminal forms no mention or
// closing directive), newlines and tabs folded, length capped. Nothing is emitted when the run
// has neither a published description nor a non-published outcome, so such a run's detail is
// unchanged. When nothing was ever published but the write was skipped or failed (the api
// returns a nil description with that outcome), the PR_UPDATE row is emitted alone.
func prDescriptionRows(r apitypes.RunDTO) [][]string {
	var rows [][]string
	if d := r.PrDescription; d != nil {
		if s := cellText(displayPrText(d.Fields.Summary)); s != "" {
			rows = append(rows, []string{"DELIVERED", s})
			// PRD #1798 D8 rung 2: a lead_only summary is the lead's own claims, not checked against
			// the diff. The PR body carries that note; so must this surface (web twin: DeliveredCard).
			if d.Source == "lead_only" {
				rows = append(rows, []string{"UNCHECKED", "Summary written by the agent, not checked against the diff."})
			}
		}
		if d.DiagramPublished && d.Fields.Diagram != nil {
			labels := make(map[string]string, len(d.Fields.Diagram.Nodes))
			for _, node := range d.Fields.Diagram.Nodes {
				labels[node.Key] = cellText(displayPrText(node.Label))
			}
			for _, edge := range d.Fields.Diagram.Edges {
				line := labels[edge.From] + " → " + labels[edge.To]
				if label := cellText(displayPrText(edge.Label)); label != "" {
					line += ": " + label
				}
				rows = append(rows, []string{"DIAGRAM", cellText(line)})
			}
		}
		if body := prSizeBody(d.Size); body != "" {
			rows = append(rows, []string{"SIZE", body})
		}
	}
	if note := prDescriptionOutcomeNote(r.PrDescriptionOutcome); note != "" {
		rows = append(rows, []string{"PR_UPDATE", cellText(note)})
	}
	return rows
}

// prDescEncoding matches, in ONE left-to-right alternation, the two encodings the api sanitizer
// applies as a CommonMark forge reads them: a backslash escape (a backslash before ASCII
// punctuation; a backslash before anything else is literal in CommonMark and is kept) or one of
// the entities an HTML-escaping writer emits (the sanitizer itself only emits `&lt;`). Replaced
// output is never rescanned, so `&amp;lt;` reads as the literal text `&lt;` (never `<`), and the
// sanitizer's `\&lt;` (from the lead's `\<`) reads `&lt;`: the escaped `&` consumes the ampersand.
var prDescEncoding = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])|&(lt|gt|amp|quot|#39|#x27|apos);")

var prDescEntity = map[string]string{"lt": "<", "gt": ">", "amp": "&", "quot": `"`, "#39": "'", "#x27": "'", "apos": "'"}

// displayPrText undoes the forge-markdown encoding the api sanitizer applied to a PR
// description field (api/internal/workersvc/pr_description_sanitize.go, step 3) in one pass. The
// result is display text, as hostile as the lead wrote it, and must still go through the
// untrusted-text path (cellText).
func displayPrText(s string) string {
	return prDescEncoding.ReplaceAllStringFunc(s, func(m string) string {
		if m[0] == '\\' {
			return m[1:]
		}
		return prDescEntity[m[1:len(m)-1]]
	})
}

// prSizeBuckets is the size line's bucket order (D3), matching agent/src/pr-size.ts.
var prSizeBuckets = []struct {
	name   string
	bucket func(*apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket
}{
	{"code", func(s *apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket { return s.Code }},
	{"tests", func(s *apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket { return s.Tests }},
	{"docs", func(s *apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket { return s.Docs }},
	{"config", func(s *apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket { return s.Config }},
	{"generated", func(s *apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket { return s.Generated }},
	{"vendored", func(s *apitypes.PrDescriptionSize) apitypes.PrDescriptionSizeBucket { return s.Vendored }},
}

// prSizeBody is the size line after its "Size: " label, in the agent's format
// (agent/src/pr-size.ts renderSizeLine, PRD #1798 D3): `code +1,810 −12 · tests +40 −0 · 2 files`,
// buckets with no added and no deleted lines omitted, U+2212 minus, U+00B7 separator, en-US
// thousands separators; "unavailable" for an unavailable size; "" (no row) for a nil size or
// one with no files. Pinned with the web's prSizeLine to fixtures/pr-size-line/cases.json.
func prSizeBody(size *apitypes.PrDescriptionSize) string {
	if size == nil {
		return ""
	}
	if size.Unavailable {
		return "unavailable"
	}
	if size.Files <= 0 {
		return ""
	}
	var parts []string
	for _, b := range prSizeBuckets {
		v := b.bucket(size)
		if v.Added == 0 && v.Deleted == 0 {
			continue
		}
		parts = append(parts, b.name+" +"+groupThousands(v.Added)+" \u2212"+groupThousands(v.Deleted))
	}
	noun := "files"
	if size.Files == 1 {
		noun = "file"
	}
	parts = append(parts, groupThousands(size.Files)+" "+noun)
	return strings.Join(parts, " \u00b7 ")
}

// groupThousands formats n with en-US thousands separators (1810 → "1,810").
func groupThousands(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	digits := strconv.FormatInt(n, 10)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// prDescriptionOutcomeNote is the PR's last description-write outcome, other than published, as
// one plain sentence ("" for published or none). Mirrors the web's prDescriptionOutcomeNote. An
// outcome this binary does not know (a newer server) is named rather than dropped; the caller
// runs the whole note through cellText.
func prDescriptionOutcomeNote(outcome *string) string {
	if outcome == nil || *outcome == "" || *outcome == "published" {
		return ""
	}
	switch *outcome {
	case "skipped_human_edit":
		return "Last PR update skipped: a human edited the description."
	case "skipped_no_region":
		return "Last PR update skipped: the description no longer has a uzi section."
	case "skipped_malformed":
		return "Last PR update skipped: the uzi section of the description was damaged."
	case "skipped_snapshot_moved":
		return "Last PR update skipped: the branch moved before the update was written."
	case "write_failed":
		return "Last PR update failed: the forge did not accept the new description."
	}
	return "Last PR update was not published (" + *outcome + ")."
}

// deltaGlyph is the one-rune prefix for a plan-summary delta kind, mirroring the web's
// added/changed/dropped affordance in ASCII the table rail can hold. An unrecognised
// kind (a newer server than this binary) renders a neutral bullet rather than being
// dropped — same pass-through-the-unknown stance as limitWaitLine's rate_limit_type.
func deltaGlyph(kind string) string {
	switch kind {
	case "added":
		return "+"
	case "changed":
		return "~"
	case "dropped":
		return "-"
	default:
		return "•"
	}
}

// credentialCell renders WHICH credential a run spent and WHY (PRD #111 M5, D20).
//
// The label alone was never enough, and this is the sentence that says why: an auto
// pick and a default fallback can name the SAME token, so "console-key" answers
// "which account paid" and leaves "why that account" unanswered. PRD #104's
// compatibility path also creates a row labelled literally `default`, so the label is
// not even a reliable hint at the mode.
//
// Since #754 the two live non-pick reasons name a POOLED token, not the default:
// `pool_stale` renders `auto (pooled token, no fresh readings)` and `open_failed`
// `auto (fell to another pooled token; …)` — the auto lane floors onto a pooled token
// and never spends the out-of-pool default. Only the LEGACY `pool_empty` still renders
// `default (auto: …)`, and only on pre-#754 rows where the default genuinely was spent
// (an empty pool now HOLDS in pool_wait instead). The mode is spelled out rather than
// left as a bare label because an auto pick and a legacy default can name the same
// token, so the label alone cannot say which account paid or why.
//
// An UNRECOGNISED reason prints as itself. The CLI is versioned separately from the
// API, so a newer server can ship a ninth reason this binary has never heard of, and
// inventing a rendering for it — or dropping it — would be worse than passing it
// through. Same stance as the web's autoStatusChip.
//
// A nil reason prints the bare label: a run claimed before M1 recorded no mode, and
// guessing one is exactly the wrong answer.
func credentialCell(r apitypes.RunDTO) string {
	label := cellText(*r.AnthropicSecretLabel)
	// F8's CLI half. The id goes null when the token is deleted while the snapshotted
	// label survives (00086's SET NULL), so this is a normal historical run — and the
	// difference between "go look at this token" and "this token is gone" is worth one
	// word. The web chip says the same thing; CLI parity is a rule here, not a nicety.
	if r.AnthropicSecretID == nil {
		label += " (deleted)"
	}
	if r.AnthropicSelectReason == nil || *r.AnthropicSelectReason == "" {
		return label
	}
	return label + " — " + selectReasonText(autoselect.Reason(*r.AnthropicSelectReason), r.AnthropicHeadroomPct)
}

// selectReasonText is the mode half, EXHAUSTIVE over autoselect.AllReasons() and
// pinned as such by TestCredentialCellCoversEveryReason — asserted over the
// vocabulary rather than by sampling, because a reason with no rendering is invisible
// until the one user it happens to reaches support.
//
// headroom is rendered only where it exists. It is present on an auto pick and nil
// everywhere else, including on D14's retry, where the measurement described the
// credential that would NOT open.
//
// 🔴 A LATENT COUPLING WITH THE WEB, recorded because no test can currently see it.
// This appends the suffix only under `auto` and `best_of_pool`; web's
// lib/runCredential.ts appends it for ANY reason with a non-null headroom. The two
// agree today by accident of the server rather than by construction — headroom is
// written only on an auto pick, and D14 explicitly nulls it on the retry, so no
// reachable state distinguishes them. The day something records a headroom on a
// fallback, the CLI silently drops it and the web silently shows it. Whichever
// surface changes first should make the other match.
func selectReasonText(reason autoselect.Reason, headroom *int) string {
	pct := ""
	if headroom != nil {
		pct = ", " + strconv.Itoa(*headroom) + "% headroom"
	}
	switch reason {
	case autoselect.ReasonDefault:
		return "default"
	case autoselect.ReasonPinned:
		return "pinned"
	case autoselect.ReasonJudge:
		return "judge binding"
	case autoselect.ReasonAuto:
		return "auto" + pct
	case autoselect.ReasonBestOfPool:
		// Named rather than folded into `auto`: every pooled token was under the
		// headroom floor and the emptiest was picked anyway (D10). The run worked, and
		// the user's pool is nearly exhausted — a thing to know, not an error.
		return "auto (best of pool)" + pct
	case autoselect.ReasonPoolEmpty:
		// LEGACY VALUE — no longer produced on new runs (#754). An auto worker with
		// a genuinely empty pool now HOLDS the run in pool_wait and spends nothing,
		// rather than falling back to the out-of-pool default. This string is kept
		// only for PRE-#754 historical rows, where the default genuinely WAS spent;
		// it is deliberately worded to stay true for those without implying that an
		// empty pool spends the default today.
		return "default (auto: pool was empty — legacy)"
	case autoselect.ReasonPoolStale:
		// The run FLOORED onto a POOLED token that had no fresh usage reading to rank
		// on — it spent one of the user's OWN pooled tokens as a last resort, not the
		// out-of-pool default (#754). A floored stale token carries no headroom, so no
		// pct is appended here.
		return "auto (pooled token, no fresh readings)"
	case autoselect.ReasonOpenFailed:
		// The selector's picked token would not decrypt, so the run FLOORED onto
		// ANOTHER POOLED token — again not the default (#754).
		return "auto (fell to another pooled token; the chosen one would not open)"
	case autoselect.ReasonRunPinned:
		// A per-run credential override (PRD #1247) named this token for THIS run,
		// outranking the worker's own binding. Distinct wording from `pinned` (the
		// worker binding) so the run view names the source of the choice (D2/D20).
		return "run-pinned"
	case autoselect.ReasonRunDefault:
		// A per-run credential override of mode 'default' (PRD #1247): the owner
		// default chosen for THIS run, distinct from an unset binding falling through
		// to the default (rendered "default").
		return "run-default"
	}
	// A Codex claim's binding epoch (issue #4201). Not in autoselect's vocabulary: only the
	// epoch journal records it, so it is matched on the wire string here.
	if string(reason) == "codex_binding" {
		return "Codex binding"
	}
	return string(reason)
}

// credentialOverrideRows renders `uzi run get`'s per-run token CHOICE, in-flight switch, and
// applied-switch history (PRD #1247 M8) — the CLI twin of the run view's override/switch chips
// and epoch journal. It is DISTINCT from the ANTHROPIC_TOKEN (spent) row above: that says which
// account paid, this says what the owner CHOSE for the run and what transition is in flight.
//
// Every row is emit-only-when-set, so a run that inherits the worker binding (credential_override
// null, credential_switch null) with at most a single credential in its history renders NOTHING —
// byte-for-byte what it did before this milestone. The TOKEN row folds the override mode and the
// pending switch onto one row; when only a switch is pending (no override) the switch stands on the
// TOKEN row alone.
func credentialOverrideRows(r apitypes.RunDTO) [][]string {
	var rows [][]string
	tokenCell := ""
	if r.CredentialOverride != nil {
		tokenCell = credentialOverrideCell(r.CredentialOverride)
	}
	switchCell := ""
	if r.CredentialSwitch != nil && *r.CredentialSwitch != "" {
		switchCell = credentialSwitchText(*r.CredentialSwitch)
	}
	switch {
	case tokenCell != "" && switchCell != "":
		rows = append(rows, []string{"TOKEN", tokenCell + " · " + switchCell})
	case tokenCell != "":
		rows = append(rows, []string{"TOKEN", tokenCell})
	case switchCell != "":
		rows = append(rows, []string{"TOKEN", switchCell})
	}
	rows = append(rows, credentialEpochRows(r)...)
	return rows
}

// credentialOverrideCell renders the mode of a per-run credential override (PRD #1247): a pinned
// override names its snapshotted token label and the run-pinned reason ("<label> (run-pinned)"),
// an auto/default override names the mode. The label is USER-AUTHORED and lands in a table cell,
// so it goes through cellText — the same newline-fold, tab-fold and length cap the ANTHROPIC_TOKEN
// row relies on to keep a hostile label from breaking the rail. A pinned override whose label has
// gone (a deleted token) drops to the bare "run-pinned" reason. An UNRECOGNISED mode prints as
// itself through sanitizeTTY (the API is deployed separately, so a newer server can ship a mode
// this binary has not heard of; inventing a rendering or dropping it would be worse).
func credentialOverrideCell(co *apitypes.CredentialOverrideDTO) string {
	switch co.Mode {
	case "pinned":
		if co.Label != nil && *co.Label != "" {
			return cellText(*co.Label) + " (run-pinned)"
		}
		return "run-pinned"
	case "auto":
		return "auto"
	case "default":
		return "default"
	default:
		return sanitizeTTY(co.Mode)
	}
}

// credentialSwitchText renders the state of a pending held-state credential switch (PRD #1247
// D14): a "requested" switch was stamped but not yet released; a "released" switch handed the
// token back and is awaiting the worker's reclaim. An UNRECOGNISED value prints as itself through
// sanitizeTTY, the same pass-through-the-unknown stance the mode cell and selectReasonText take.
func credentialSwitchText(s string) string {
	switch s {
	case "requested":
		return "switch requested"
	case "released":
		return "switch released, awaiting reclaim"
	default:
		return "switch " + sanitizeTTY(s)
	}
}

// credentialEpochRows renders the applied-switch history of `uzi run get` (PRD #1247 M8, D7): a
// TOKEN_HISTORY header plus one indented row per claim generation (oldest first), each naming the
// token that generation spent, why, and when. It is emitted ONLY when the history names MORE THAN
// ONE distinct credential — i.e. an applied switch actually changed the token, not a plain reclaim
// of the same token across a resume — so a single-credential run adds nothing (the ANTHROPIC_TOKEN
// row already names the one token it spent).
//
// Each epoch label is snapshotted USER-AUTHORED text and lands in a table cell, so it goes through
// cellText like the ANTHROPIC_TOKEN row; a generation whose token was deleted (null label) reads
// "(deleted)". The select_reason reuses selectReasonText (the same mode vocabulary the spent-token
// row uses), and applied_at renders as a UTC RFC3339 timestamp exactly like LIMIT_RESETS_AT.
func credentialEpochRows(r apitypes.RunDTO) [][]string {
	if !credentialHistoryHasSwitch(r.CredentialEpochs) {
		return nil
	}
	// In-place switch epochs (ordinal >= 1) share their claim's generation, so "claims" counts
	// distinct generations and the switches are tallied apart (issue #4201).
	gens := make(map[int64]bool, len(r.CredentialEpochs))
	switches := 0
	for _, e := range r.CredentialEpochs {
		gens[e.ClaimGeneration] = true
		if e.Ordinal >= 1 {
			switches++
		}
	}
	summary := itoa(len(gens)) + " claims"
	if switches == 1 {
		summary += ", 1 in-place switch"
	} else if switches > 1 {
		summary += ", " + itoa(switches) + " in-place switches"
	}
	rows := make([][]string, 0, len(r.CredentialEpochs)+1)
	rows = append(rows, []string{"TOKEN_HISTORY", summary})
	for _, e := range r.CredentialEpochs {
		gen := "  gen " + strconv.FormatInt(e.ClaimGeneration, 10)
		if e.Ordinal >= 1 {
			gen += "." + strconv.FormatInt(int64(e.Ordinal), 10)
		}
		rows = append(rows, []string{gen, credentialEpochCell(e)})
	}
	return rows
}

// credentialHistoryHasSwitch reports whether the epoch history names more than one DISTINCT
// credential — the signal that an applied switch changed the token, as opposed to the same token
// being reclaimed across a resume (which still mints a fresh claim generation, D7). Distinctness is
// keyed on secret_id, which is STABLE across a rename: a label can be renamed and reused after a
// delete, so keying on the label could both manufacture a false switch and hide a real one. Epochs
// whose id is null (a deleted token) are grouped under one "deleted" sentinel bucket, so multiple
// deleted-token generations count as one — the honest reading when the data cannot prove a switch.
func credentialHistoryHasSwitch(epochs []apitypes.CredentialEpochDTO) bool {
	if len(epochs) < 2 {
		return false
	}
	seen := make(map[string]bool, len(epochs))
	for _, e := range epochs {
		key := "\x00nil" // a sentinel distinct from any real id so deleted (null id) tokens group together
		if e.SecretID != nil {
			key = *e.SecretID
		}
		seen[key] = true
		if len(seen) > 1 {
			return true
		}
	}
	return false
}

// credentialEpochCell renders one claim generation's credential attribution: "<label> — <reason> ·
// <applied_at>". The label goes through cellText (USER-AUTHORED, table cell); a null label reads
// "(deleted)". The reason reuses selectReasonText with no headroom (epochs carry none); a null/empty
// reason drops the "— <reason>" clause rather than render a bare em dash.
func credentialEpochCell(e apitypes.CredentialEpochDTO) string {
	label := "(deleted)"
	if e.Label != nil && *e.Label != "" {
		label = cellText(*e.Label)
	}
	cell := label
	if e.SelectReason != nil && *e.SelectReason != "" {
		cell += " — " + selectReasonText(autoselect.Reason(*e.SelectReason), nil)
	}
	cell += " · " + e.AppliedAt.UTC().Format(time.RFC3339)
	if e.Usage != nil {
		cell += " · $" + strconv.FormatFloat(e.Usage.CostUSD, 'f', 2, 64)
	}
	return cell
}

// renderMessage prints one run message, hiding accounting evidence in human mode.
// In --json mode it emits one compact JSON
// object per line (NDJSON), so `--follow` streams cleanly and an agent parses it
// line by line — and since it marshals the DTO whole, `agent_instance` and
// `agent_label` have been in the JSON output since they were added to MessageDTO
// (PRD #99 M1), with no work here. In human mode it prints a single
// #seq/kind/actor/payload line, where the actor cell is what M4 widens.
func renderMessage(p *uzicli.Printer, m apitypes.MessageDTO) error {
	if p.Format == uzicli.FormatJSON {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		p.Println(string(b))
		return nil
	}
	if isAccountingMessage(m.Kind, m.Payload) {
		return nil
	}
	// %-*s pads to a fixed RUNE width (Go's fmt measures width in runes, not bytes),
	// and actorCell has already capped its result to that width, so the payload column
	// starts at the same rune offset on every line.
	payload := compactPayload(m.Payload)
	// Cross-check activity events (PRD #3166) print as a human line built from validated
	// fields, through the same capCell(cellText(...)) composition as renderer.Plain.
	// Diagnostics use that sanitizer too; other payloads keep the generic row.
	if line, ok := activityMessageLine(m.Kind, m.Payload); ok {
		payload = capCell(cellText(line), 200)
	} else if line, ok := credentialSwitchMessageLine(m.Kind, m.Payload); ok {
		payload = line
	} else if m.Kind == "status" {
		var diagnostic struct {
			Event   string  `json:"event"`
			Outcome string  `json:"outcome"`
			Text    *string `json:"text"`
		}
		// Display status text without interpreting its code or cause.
		// Missing, null or nonstring text keeps the generic payload row.
		if json.Unmarshal(m.Payload, &diagnostic) == nil && diagnostic.Text != nil &&
			(diagnostic.Event == "cross_check_diagnostic" || diagnostic.Outcome == "proceeded_on_exhausted") {
			text := *diagnostic.Text
			if diagnostic.Event == "cross_check_diagnostic" {
				if cls, ok := diagnosticProviderClass(m.Payload); ok {
					text += " (provider class: " + cls + ")"
				}
			}
			payload = capCell(cellText(text), 200)
		}
	}
	p.Printf("#%-4d %-16s %-*s %s\n", m.Seq, m.Kind, actorCellWidth, actorCell(m), payload)
	return nil
}

// diagnosticProviderClasses is the worker's pinned provider-class vocabulary, a copy of
// PROVIDER_CLASSES in agent/src/cross-check-diagnostic.ts (drift drops the class, never the text).
var diagnosticProviderClasses = map[string]struct{}{
	"authentication_failed": {}, "oauth_org_not_allowed": {}, "account_on_hold": {},
	"verification_required": {}, "billing_error": {}, "rate_limit": {}, "overloaded": {},
	"invalid_request": {}, "model_not_found": {}, "server_error": {}, "unknown": {},
	"max_output_tokens": {}, "cloud_credential_error": {},
}

// diagnosticProviderClass decodes provider_class separately from the main diagnostic
// decode, so a malformed value can never break the text row. The value is a
// worker-pinned literal and is matched against the allowlist before display.
func diagnosticProviderClass(raw json.RawMessage) (string, bool) {
	// A map, not a tagged struct: encoding/json matches struct tags case-insensitively, so only
	// the exact `provider_class` member may supply the class, as on the web.
	var members map[string]json.RawMessage
	if json.Unmarshal(raw, &members) != nil {
		return "", false
	}
	value, ok := members["provider_class"]
	if !ok {
		return "", false
	}
	var cls string
	if json.Unmarshal(value, &cls) != nil {
		return "", false
	}
	if _, ok := diagnosticProviderClasses[cls]; !ok {
		return "", false
	}
	return cls, true
}

// credentialSwitchMessageLine renders the two in-place credential-switch feed messages (issue #4201).
// A `credential_switch` message carrying an ordinal is an applied in-place switch ("switched in place
// to <label>"); one without it is the claim path's message and keeps the generic payload row. A
// `credential_switch_uncertain` message is the owner pause for an outcome the worker could not prove.
// The label is USER-AUTHORED, so it goes through the same capCell(cellText(...)) composition as every
// other worker-bound cell; the uncertain text is fixed and reads nothing from the payload.
func credentialSwitchMessageLine(kind string, raw json.RawMessage) (string, bool) {
	switch kind {
	case "credential_switch":
		var p struct {
			Label   *string `json:"label"`
			Ordinal int32   `json:"ordinal"`
		}
		if json.Unmarshal(raw, &p) != nil || p.Ordinal <= 0 {
			return "", false
		}
		label := "another token"
		if p.Label != nil && cellText(*p.Label) != "" {
			label = cellText(*p.Label)
		}
		return capCell("switched in place to "+label, 200), true
	case "credential_switch_uncertain":
		return "token switch outcome unknown; run paused; resume to retry", true
	}
	return "", false
}

// actorCellWidth bounds the human table's actor column. The payload column beside
// it already runs to 200 characters, so terminal width is not the scarce resource
// this trades against — the cap exists to keep the columns ALIGNED down the stream,
// which is what `uzi run logs --follow` is read through. (Rune alignment, like the
// rest of this CLI's tables: a CJK label still occupies two terminal columns per
// rune, which no part of this tool accounts for — out of scope, not a regression.)
const actorCellWidth = 34

// actorCell renders WHO produced a message: the role, the short id of the
// invocation that produced it when the frame carries one, and that invocation's
// task label. Two parallel `coder` subagents therefore read distinctly (PRD #99
// Decision 10) instead of as two identical `coder` rows:
//
//	#12   tool_use   coder/3v6ptu · API wi…  {"name":"Edit"}
//	#13   tool_use   coder/2k9xqf · web ga…  {"name":"Edit"}
//
// The short id alone already separates them, so a truncated label costs clarity,
// never correctness. A frame with no instance — the orchestrator's own turns, infra
// frames, and every pre-migration message — renders as the bare role exactly as it
// did before, and a missing role still renders "-".
//
// Both new fields are worker-supplied text bound for a TTY, and `agent_label` is
// free model-authored prose rather than a role drawn from a fixed roster, so each
// goes through cellText's sanitize-and-fold (Risk 13: a raw CSI sequence in this
// cell could clear the screen or spoof output). That also closes the same hole for
// `agent`, which this function inherited printing verbatim.
func actorCell(m apitypes.MessageDTO) string {
	cell := "-"
	if m.Agent != nil {
		if role := cellText(*m.Agent); role != "" {
			cell = role
		}
	}
	if m.AgentInstance != nil {
		if id := cellText(shortInstanceID(*m.AgentInstance)); id != "" {
			cell += "/" + id
		}
	}
	if m.AgentLabel != nil {
		if label := cellText(*m.AgentLabel); label != "" {
			cell += " · " + label
		}
	}
	return capCell(cell, actorCellWidth)
}

// compactPayload renders a message payload as a single truncated line for the
// human table. The payload is server-forwarded run content; it is DATA, printed
// verbatim (never interpreted).
func compactPayload(raw json.RawMessage) string {
	return compactText(string(raw))
}

// renderRunInputs prints the steer queue (follow-ups and scope directives,
// newest-first) as a kind/body/state/age table (PRD #95 M4, #634). The body is the
// user's own text, sanitized like any free text bound for a TTY. State is derived per
// kind — from the receipt timestamps and run.Status for a follow_up, from disposition for a scope
// directive; age is relative to created_at.
func renderRunInputs(p *uzicli.Printer, inputs []apitypes.SteerInputDTO, run apitypes.RunDTO) error {
	rows := make([][]string, 0, len(inputs))
	for _, in := range inputs {
		body := "-"
		if in.Body != nil {
			body = compactText(*in.Body)
		}
		rows = append(rows, []string{
			steerKindLabel(in.Kind),
			body,
			steerStateForRun(in, run),
			relAge(in.CreatedAt),
		})
	}
	return p.Table([]string{"KIND", "BODY", "STATE", "AGE"}, rows)
}

// steerKindLabel renders the KIND column: a scope directive shows "scope", everything
// else (a follow_up, or an empty kind on a degraded read) shows "follow-up".
func steerKindLabel(kind string) string {
	if kind == kindScope {
		return "scope"
	}
	return "follow-up"
}

// steerState derives a steer-queue row's state label. For a kind='scope' operator
// directive (PRD #634) the state IS its disposition (a scope row is never consumed):
// nil → "active (scope ceiling set)", applied/declined/superseded → their explained
// forms, any other value → the raw string. For a follow_up it derives the label from the
// row's receipt timestamps and the run's live status (issue #1800):
//   - not consumed, run terminal   → "not delivered (run finished)"
//   - not consumed, run parked     → "queued" + the park's reason suffix (usage limit /
//     empty token pool / transient-recovery)
//   - not consumed, otherwise      → "queued"
//   - included_at set              → "included in a prompt" on any run status
//   - consumed, not included, run terminal, inclusion reported → "not confirmed (run finished)"
//   - consumed, not included, run terminal, not reported → base + " (no inclusion report)"
//   - consumed, not included, otherwise → base ("routed" when applied_at is set, else
//     "received") plus one qualifier: awaiting_approval "(waits for approval)",
//     awaiting_input "(awaits your answer)", awaiting_followup "(resumes the run)",
//     a park's reason suffix, or "(no inclusion report)" for a legacy row.
//
// "Included" means the turn carrying the follow-up reached the model; it never claims the model acted
// on it. Nothing here says "delivered" for a consumed-but-not-included row: the worker having
// received a follow-up is not the agent having been given it. The harness (Claude or Codex)
// does not change a label; the DTO carries no harness.
//
// runStatus may be "" when the run's status could not be fetched (Decision 10
// floor): the gate/terminal nuance is then dropped and only the receipt-derived label shows
// — the acceptable CLI minimum.
//
// The park-status arms (limit_wait PRD #35, pool_wait PRD #754, recovery_wait issue
// #1197) are a SUFFIX on the existing answer, never a replacement for it. A park changes
// nothing about whether a follow-up was handed to the worker; it changes only whether
// anything is currently acting on it. Rewriting "queued" to something else on a parked
// run would be the same lie as dropping the park entirely, one level down: the queue
// state is still queued.
//
// PRD #1392 M5: recoveryCause is the optional RecoveryWaitCause of a recovery_wait run — a
// variadic tail so the ~two dozen existing call sites that do not have it stay valid. When
// it is "forge_unreachable" the recovery suffix names the forge instead of the transient
// empty turn; "codex_account_unavailable" (PRD #1590) names the Codex account, and
// "vault_locked" (issue #1766) names the vault unlock the run is waiting for, and
// "data_volume_full" (PRD #1809) names the disk space it is waiting for.
func steerState(in apitypes.SteerInputDTO, runStatus string, recoveryCause ...string) string {
	return steerStateWithRun(in, runStatus, recoveryCause, nil)
}

// steerStateForRun preserves explicit NULL versus finite timing from a full read.
func steerStateForRun(in apitypes.SteerInputDTO, run apitypes.RunDTO) string {
	return steerStateWithRun(in, run.Status, []string{strOr(run.RecoveryWaitCause, "")}, &run)
}

func steerStateWithRun(in apitypes.SteerInputDTO, runStatus string, recoveryCause []string, run *apitypes.RunDTO) string {
	kind, consumedAt, disposition := in.Kind, in.ConsumedAt, in.Disposition
	// PRD #634: a scope directive's state IS its disposition — it is never consumed, so
	// consumed_at/runStatus carry no delivery signal for it. A nil disposition means the
	// ceiling is still pending (only reachable on a live run).
	if kind == kindScope {
		if disposition == nil {
			return "active (scope ceiling set)"
		}
		switch *disposition {
		case "applied":
			return "applied (finalized at the ceiling)"
		case "declined":
			return "declined (not acted on)"
		case "superseded":
			return "superseded (a later directive replaced it)"
		default:
			return *disposition
		}
	}
	// A parked/held run is deliberately NOT terminal here, matching terminalRunStatuses:
	// its queue survives the park and drains when the run resumes, so "not delivered
	// (run finished)" would be false.
	const parkedSuffix = " (run paused on a usage limit)"
	// PRD #754: a pool_wait run is HELD on an empty token pool, not a usage limit, so its
	// suffix names the actual reason (distinct copy for a distinct hold).
	const heldSuffix = " (run held on an empty token pool)"
	// issue #1197: a recovery_wait run is parked recovering from a transient interruption,
	// neither a usage limit nor an empty pool, so its suffix names the actual reason.
	// PRD #1392 M5: a forge-unreachable park names the forge instead — the compact core of
	// the shared "waiting for the forge …" wording (the retry/cap detail is width-shed here,
	// it lives on the fuller run-get notice and the web panel). issue #1088 widened the
	// non-forge cause to any transient interruption (a transient empty turn or provider outage).
	recoveringSuffix := " (run recovering from a transient interruption)"
	if len(recoveryCause) > 0 && (recoveryCause[0] == retainedRecoveryExhaustedCause || recoveryCause[0] == "codex_idle_stall") {
		recoveringSuffix = " (retained recovery; retry timing unknown)"
		if recoveryCause[0] == "codex_idle_stall" {
			recoveringSuffix = " (Codex idle stall; retry timing unknown)"
		}
		if run != nil && isRecoveryDecisionPark(*run) {
			if run.RecoveryRetryNotBefore != nil {
				recoveringSuffix = " (timed retry)"
			}
			if isRecoveryDecisionHold(*run) {
				recoveringSuffix = " (owner Resume/Cancel)"
			}
		}
	}
	if len(recoveryCause) > 0 && (recoveryCause[0] == workerRequeueExhaustedCause || recoveryCause[0] == workerMemoryPressureCause || isAlwaysHeldRecoveryCause(recoveryCause[0])) {
		recoveringSuffix = " (owner Resume/Cancel)"
	}
	// Issue #4177: the server refuses Resume for an active secret-scan remediation.
	if run != nil && secretRemediationActiveDetail(*run) {
		recoveringSuffix = " (owner Cancel)"
	}
	if len(recoveryCause) > 0 && recoveryCause[0] == forgeUnreachableCause {
		recoveringSuffix = " (run waiting for the forge)"
	}
	// An Anthropic spend-limit hold is owner-held, never a transient interruption.
	if len(recoveryCause) > 0 && recoveryCause[0] == anthropicSpendLimitCause {
		recoveringSuffix = " (waiting for owner: spend limit)"
	}
	// PRD #1590: a run held on its Codex account names the account, not a transient
	// interruption; the action detail lives on the run-get row and the TUI detail line.
	if len(recoveryCause) > 0 && recoveryCause[0] == codexAccountUnavailableCause {
		recoveringSuffix = " (run held on its Codex account)"
	}
	// Issue #1766: a run parked because a Codex credential refresh or release found its
	// owner's vault locked waits for the vault unlock (the words vaultParkLine and the web
	// run page's "Waiting for vault unlock" heading use).
	if len(recoveryCause) > 0 && recoveryCause[0] == vaultLockedCause {
		recoveringSuffix = " (run waiting for vault unlock)"
	}
	// PRD #1809 M5: a run parked on a full worker data volume waits for disk space (the words
	// diskParkLine and the web run page's "Waiting for disk space" heading use).
	if len(recoveryCause) > 0 && recoveryCause[0] == dataVolumeFullCause {
		recoveringSuffix = " (run waiting for disk space; retry timing unknown)"
		if run != nil {
			switch diskWaitOf(*run) {
			case diskWaitHeld:
				recoveringSuffix = " (disk held; owner Resume/Cancel)"
			case diskWaitTimed:
				recoveringSuffix = " (run waiting for disk space)"
			}
		}
	}
	if consumedAt == nil {
		if terminalRunStatuses[runStatus] {
			return "not delivered (run finished)"
		}
		if runStatus == statusLimitWait {
			return "queued" + parkedSuffix
		}
		if runStatus == statusPoolWait {
			return "queued" + heldSuffix
		}
		if runStatus == statusRecoveryWait {
			return "queued" + recoveringSuffix
		}
		return "queued"
	}
	if in.IncludedAt != nil {
		return "included in a prompt"
	}
	base := "received"
	if in.AppliedAt != nil {
		base = "routed"
	}
	const notReportedSuffix = " (no inclusion report)"
	if terminalRunStatuses[runStatus] {
		if in.InclusionReported {
			return "not confirmed (run finished)"
		}
		return base + notReportedSuffix
	}
	if !in.InclusionReported {
		return base + notReportedSuffix
	}
	switch runStatus {
	case "awaiting_approval":
		return base + " (waits for approval)"
	case "awaiting_input":
		// PRD #88: the run is parked on a question, so a follow-up sits behind the
		// answer rather than behind an approval. Distinct wording because the action
		// the user owes is different, and telling them to approve something would be
		// simply wrong.
		return base + " (awaits your answer)"
	case "awaiting_followup":
		// PRD #517: the interactive task is parked awaiting the user's next follow-up;
		// a follow-up here is what wakes the parked run.
		return base + " (resumes the run)"
	case statusLimitWait:
		return base + parkedSuffix
	case statusPoolWait:
		return base + heldSuffix
	case statusRecoveryWait:
		return base + recoveringSuffix
	}
	return base
}

// forgeUnreachableCause is the RecoveryWaitCause a pre-clone forge-unreachable park writes
// (PRD #1392 M1). It is the one recovery_wait cause that earns forge-specific surface
// wording; a null/other cause keeps the generic transient-interruption wording (issue #1197/#1088).
const forgeUnreachableCause = "forge_unreachable"

// isForgePark reports whether a recovery_wait run is parked because the forge was
// unreachable (PRD #1392 M5) — the one cause that swaps in forge-specific surface wording.
func isForgePark(r apitypes.RunDTO) bool {
	return r.Status == statusRecoveryWait && strOr(r.RecoveryWaitCause, "") == forgeUnreachableCause
}

// vaultLockedCause is the RecoveryWaitCause of a run parked because a Codex credential
// refresh or release found its owner's vault locked (issue #1766). Explicit unlock queues
// existing parks promptly (#1792); RecoveryRetryNotBefore remains the fallback. A promoted
// run waits queued while locked, and normal claiming starts work after unlock.
const vaultLockedCause = "vault_locked"

// isVaultLockedPark reports whether a recovery_wait run is parked on a locked vault (issue #1766).
func isVaultLockedPark(r apitypes.RunDTO) bool {
	return r.Status == statusRecoveryWait && strOr(r.RecoveryWaitCause, "") == vaultLockedCause
}

// vaultParkLine is the vault_locked park sentence (issue #1766) `uzi run get`'s VAULT row and
// the `run logs --follow` notice share, "" for any other run. It is OWNER-NEUTRAL ("the run
// owner's vault"), like codexAccountActionLine's "the run's": an admin reading another owner's
// run sees the same words, and the CLI does not tell the reader to unlock anything. The retry
// clause is HH:MM on the viewer's local wall clock, like forgeParkLine, and is dropped when
// the server sent no retry stamp.
func vaultParkLine(r apitypes.RunDTO) string {
	if !isVaultLockedPark(r) {
		return ""
	}
	return vaultParkLead + ": the run owner's vault was locked when this Codex run needed its credential; explicit unlock queues promptly; " + vaultFallbackClause(r)
}

// vaultParkLead is the load-bearing opening every vault park rendering starts with.
const vaultParkLead = "waiting for vault unlock"

// vaultFallbackClause names the scheduled retry fallback, with local HH:MM when supplied.
func vaultFallbackClause(r apitypes.RunDTO) string {
	if r.RecoveryRetryNotBefore == nil {
		return "scheduled retry fallback"
	}
	return "scheduled retry fallback (" + r.RecoveryRetryNotBefore.Local().Format("15:04") + ")"
}

// vaultRetryClause is the timer-only retry wording shared by disk park renderings.
func vaultRetryClause(r apitypes.RunDTO) string {
	if r.RecoveryRetryNotBefore == nil {
		return "its next retry"
	}
	return "its next retry (" + r.RecoveryRetryNotBefore.Local().Format("15:04") + ")"
}

// fitVaultParkLine is vaultParkLine shed to fit a physical width, for the TUI's one-row slots
// (the board's selected second line and the run detail line). The full sentence ends in the
// retry time, so clamping it from the right would cut exactly the HH:MM; instead the
// explanation sheds first: full sentence, then the prompt-queue and fallback clauses,
// then the floor "waiting for vault unlock · retry fallback HH:MM"
// (just the lead without a retry stamp). The floor is never cut here, even when it alone
// overflows; the caller's clampVisual handles that pathological narrow case. "" for any run
// that is not a vault_locked park.
func fitVaultParkLine(r apitypes.RunDTO, width int) string {
	full := vaultParkLine(r)
	if full == "" {
		return ""
	}
	floor := vaultParkLead
	if r.RecoveryRetryNotBefore != nil {
		floor += " · retry fallback " + r.RecoveryRetryNotBefore.Local().Format("15:04")
	}
	short := vaultParkLead + ": unlock queues promptly; " + vaultFallbackClause(r)
	for _, cand := range []string{full, short} {
		if visualWidth(cand) <= width {
			return cand
		}
	}
	return floor
}

// runDiskSizeLine renders a run's HOME and cache size on its worker (PRD #1809 M6, D8) for
// `uzi run get`'s HOME row, e.g. "4.2 GiB (cache 3.0 GiB)". "at least" leads when the worker's
// size walk was truncated (both numbers are lower bounds). "" when the server sent no size (no
// fresh report from the run's worker).
func runDiskSizeLine(r apitypes.RunDTO) string {
	if r.HomeBytes == nil {
		return ""
	}
	line := humanBytes(*r.HomeBytes)
	if r.CacheBytes != nil {
		line += " (cache " + humanBytes(*r.CacheBytes) + ")"
	}
	if r.DiskTruncated {
		line = "at least " + line
	}
	return line
}

// parkedStatuses are the park statuses a checkpoint-durability report describes (PRD #1809 M6).
var parkedStatuses = map[string]bool{statusLimitWait: true, statusRecoveryWait: true, statusPaused: true}

// checkpointDurabilityLine is the parked run's checkpoint-durability sentence (PRD #1809 M6, D8):
// whether the checkpoint its latest park published contains the run's latest committed work. The
// api clears the flag on every claim and running report, so it only describes the park that
// reported it; it is shown only while the run is parked. "" when the run is not parked or the
// worker did not report it.
func checkpointDurabilityLine(r apitypes.RunDTO) string {
	if r.CheckpointContainsLatest == nil || !parkedStatuses[r.Status] || isOwnerRequiredWorkerHold(r) || isRecoveryDecisionPark(r) {
		return ""
	}
	if *r.CheckpointContainsLatest {
		return "contains the latest work"
	}
	return "does NOT contain the latest committed work (the worker keeps it)"
}

// dataVolumeFullCause is the RecoveryWaitCause of a run parked because its worker's data
// volume was full or about to fill (PRD #1809 M5, D6). Historical failed rows also use
// this fail_origin; current cap exhaustion holds the run for its owner (#3969).
const dataVolumeFullCause = "data_volume_full"

// isDiskFullPark reports whether a recovery_wait run is parked on a full data volume (PRD #1809).
func isDiskFullPark(r apitypes.RunDTO) bool {
	return r.Status == statusRecoveryWait && strOr(r.RecoveryWaitCause, "") == dataVolumeFullCause
}

// diskParkLead is the load-bearing opening every disk park rendering starts with.
const diskParkLead = "waiting for disk space"

// diskParkCountClause is "counted disk parks: N", the run's lifetime count of COUNTED disk
// parks. A preventive park is not counted, so N can stay 0 across several parks, and the cap is
// not on the DTO, so no surface renders "N of MAX" for this cause.
func diskParkCountClause(r apitypes.RunDTO) string {
	return "counted disk parks: " + itoa(r.DiskParkCount)
}

// diskParkLine is the data_volume_full park sentence (PRD #1809 M5) `uzi run get`'s DISK row,
// the `run logs --follow` notice and the TUI share, "" for any other run. The retry clause is
// HH:MM on the viewer's local wall clock for a finite retry; NULL holds and missing
// or invalid timing never promise an automatic retry.
func diskParkLine(r apitypes.RunDTO) string {
	if !isDiskFullPark(r) {
		return ""
	}
	switch diskWaitOf(r) {
	case diskWaitHeld:
		return diskParkLead + ": automatic disk retries exhausted; owner-held; owner Resume/Cancel; no automatic resume; " + diskParkCountClause(r)
	case diskWaitTimed:
		return diskParkLead + ": the worker's data volume is full or nearly full; uzi frees space on the worker and the run resumes at " + vaultRetryClause(r) + "; " + diskParkCountClause(r)
	default:
		return diskParkLead + ": retry timing unknown; " + diskParkCountClause(r)
	}
}

// fitDiskParkLine is diskParkLine shed to fit a physical width, for the TUI's one-row slots,
// in the same order as fitVaultParkLine: the full sentence, then "waiting for disk space:
// resumes at its next retry (HH:MM); counted disk parks: N", then the floor "waiting for disk space ·
// retry HH:MM". Holds retain Resume/Cancel and unknown timing retains its label.
// The floor is never cut here; the caller's
// clampVisual is the narrow-terminal backstop. "" for any run that is not a disk park.
func fitDiskParkLine(r apitypes.RunDTO, width int) string {
	full := diskParkLine(r)
	if full == "" {
		return ""
	}
	floor := "Disk wait · timing unknown"
	short := floor + "; " + diskParkCountClause(r)
	switch diskWaitOf(r) {
	case diskWaitHeld:
		floor = "Disk held · Resume/Cancel"
		short = floor + "; " + diskParkCountClause(r)
	case diskWaitTimed:
		floor = diskParkLead + " · retry " + r.RecoveryRetryNotBefore.Local().Format("15:04")
		short = diskParkLead + ": resumes at " + vaultRetryClause(r) + "; " + diskParkCountClause(r)
	}
	for _, cand := range []string{full, short} {
		if visualWidth(cand) <= width {
			return cand
		}
	}
	return floor
}

// failOriginCell is `uzi run get`'s FAIL_ORIGIN cell: the typed fail_origin enum, with a plain
// explanation for historical data_volume_full failures (PRD #1809 M5), whose raw name does not say that uzi parked
// and retried before giving up. N is the counted parks only (preventive parks are uncounted). The enum is server-coerced, but an unrecognised value from a
// newer server still prints as itself, through sanitizeTTY like the STOP_KIND row.
func failOriginCell(r apitypes.RunDTO) string {
	origin := strOr(r.FailOrigin, "")
	if origin == dataVolumeFullCause {
		return origin + " (the worker's data volume stayed full after " + itoa(r.DiskParkCount) + " counted disk parks)"
	}
	return sanitizeTTY(origin)
}

// codexAccountUnavailableCause is the RecoveryWaitCause of a run held on its Codex
// subscription account (PRD #1590). Unlike the forge park it has no retry clock: the run
// resumes when the account does, so no surface renders a countdown for it.
const codexAccountUnavailableCause = "codex_account_unavailable"

// The RunDTO.CodexAccountAction vocabulary (PRD #1590 D6), kept in sync with
// workersvc.CodexAccountAction* on the wire.
const (
	codexActionReconciling     = "reconciling"
	codexActionReloginRequired = "relogin_required"
	codexActionVerifyingLogin  = "verifying_login"
	codexActionResuming        = "resuming"
)

// isCodexAccountHold reports whether a recovery_wait run is held on its Codex account
// (PRD #1590), the one cause whose surface wording is the codex_account_action line.
func isCodexAccountHold(r apitypes.RunDTO) bool {
	return r.Status == statusRecoveryWait && strOr(r.RecoveryWaitCause, "") == codexAccountUnavailableCause
}

// codexAccountActionLine is the held-run sentence (PRD #1590 D6) the CLI, the TUI and the web
// share, keyed on CodexAccountAction. It returns "" for any run that is not a Codex account
// hold, so every call site can call it unconditionally. An unrecognised or null action (a newer
// server, or a best-effort derivation that failed) reads the generic "Codex account
// unavailable" rather than inventing a meaning.
//
// CodexSecretLabel is USER-AUTHORED text (the owner's alias label), so it goes through
// cellText, which strips control and format runes, folds newlines and bounds its length; a
// hostile label cannot reach the terminal as an escape sequence. A relogin_required hold with
// no label still says what to do, just without naming the credential; it says "the run's",
// not "your", because an admin reading another owner's run sees the same copy (and the web's).
func codexAccountActionLine(r apitypes.RunDTO) string {
	if !isCodexAccountHold(r) {
		return ""
	}
	switch strOr(r.CodexAccountAction, "") {
	case codexActionReconciling:
		return "Codex account is reconciling"
	case codexActionReloginRequired:
		if label := cellText(strOr(r.CodexSecretLabel, "")); label != "" {
			return "re-log in Codex credential " + label + " to continue"
		}
		return "re-log in the run's Codex credential to continue"
	case codexActionVerifyingLogin:
		return "verifying the new Codex login"
	case codexActionResuming:
		return "Codex account available again"
	default:
		return "Codex account unavailable"
	}
}

// codexAccountActionShort is the bounded, label-free form of codexAccountActionLine for the
// run tables' STATUS cell. The table sizes each column to its widest cell, so one held run's
// full sentence (which carries the user-authored alias label, up to cellText's bound) would
// widen that column on EVERY row; this form never names the label and stays under 27 runes.
// The full sentence, label included, stays on `run get`'s CODEX_ACCOUNT row. "" for any run
// that is not a Codex account hold.
func codexAccountActionShort(r apitypes.RunDTO) string {
	if !isCodexAccountHold(r) {
		return ""
	}
	switch strOr(r.CodexAccountAction, "") {
	case codexActionReconciling:
		return "Codex reconciling"
	case codexActionReloginRequired:
		return "re-log in Codex credential"
	case codexActionVerifyingLogin:
		return "verifying Codex login"
	case codexActionResuming:
		return "Codex available again"
	default:
		return "Codex unavailable"
	}
}

// runStatusCell is the STATUS cell of the run tables (`uzi run list`, `uzi admin runs`):
// displayRunStatus, plus the short Codex account action in parentheses for a run held on its
// Codex account (PRD #1590), so the list says what the held run needs without a `run get`.
// Issue #1766: a vault_locked park adds "(waiting for vault unlock)" the same way, and
// (PRD #1809) a data_volume_full park adds "(waiting for disk space)".
// A run held on credential_disabled (PRD #1732 D14) gets "(credential disabled)" likewise.
func runStatusCell(r apitypes.RunListItemDTO) string {
	return runStatusCellAt(r, time.Now())
}

func runStatusCellAt(r apitypes.RunListItemDTO, now time.Time) string {
	s := displayRunStatus(r.Status, r.IsPlanning, r.IsRevising, r.LandingState, strOr(r.StopKind, ""), strOr(r.FailOrigin, ""))
	if isForgePark(r.RunDTO) {
		s += " (" + forgeParkLine(r.RunDTO) + ")"
	}
	if r.ForgeOriginCooldown != nil {
		s += " (" + strings.Join(forgeOriginLines(r.ForgeOriginCooldown), "; ") + ")"
	}
	if isOwnerRequiredWorkerHold(r.RunDTO) || isRecoveryDecisionPark(r.RunDTO) {
		return workerExhaustionLine(r.RunDTO)
	}
	if isSpendLimitHold(r.RunDTO) {
		return s + " (" + spendLimitHoldShort + ")"
	}
	if short := codexAccountActionShort(r.RunDTO); short != "" {
		s += " (" + short + ")"
	} else if isVaultLockedPark(r.RunDTO) {
		s += " (waiting for vault unlock)"
	} else if isDiskFullPark(r.RunDTO) {
		switch diskWaitOf(r.RunDTO) {
		case diskWaitHeld:
			s += " (disk held; owner Resume/Cancel)"
		case diskWaitTimed:
			s += " (waiting for disk space)"
		default:
			s += " (waiting for disk space; retry timing unknown)"
		}
	}
	if isCredentialDisabledHold(r.RunDTO) {
		// PRD #1732 D14: say why the run is paused, so it does not read as an owner pause.
		s += " (credential disabled)"
	}
	if isCredentialsResetHold(r.RunDTO) {
		s += " (credentials were reset)"
	}
	switch {
	case isCredentialSwitchSettlingHold(r.RunDTO):
		s += " (credential switch settling)"
	case isCredentialSwitchUnsettledHold(r.RunDTO):
		s += " (credential switch unsettled)"
	}
	admission := codexAdmissionLineAt(r.RunDTO, now)
	if cooldown := accountCooldownLineAt(r.RunDTO, now); cooldown != "" {
		admission = cooldown
	}
	if reason := runQueueReason(r.RunDTO); reason != "" {
		s += " (" + reason + ")"
	} else if reason := strOr(r.HealthReason, ""); r.Status == "queued" && (reason == "recovery custody capacity is full; retained holds still protect your work; resolve or discard a retained hold to free capacity" || reason == apitypes.ReasonCustodyRunHoldBound || reason == "your Codex account is unavailable (quarantined or being re-linked), so this run can't start" || (admission != "" && reason != "" && !apitypes.IsCodexAdmissionReason(reason))) {
		// The API keeps higher-priority queued blockers in HealthReason. Retain
		// them after maintenance and before the independent admission details.
		s += " (" + reason + ")"
	}
	if admission != "" {
		s += " (" + admission + ")"
	}
	return s
}

// codexAdmissionLineAt uses only owner-authorized typed fields, never persisted health text.
func codexAdmissionLineAt(r apitypes.RunDTO, now time.Time) string {
	if r.Status != "queued" || r.CodexAdmissionClass == nil || r.CodexAdmissionEligibleAt == nil || !r.CodexAdmissionEligibleAt.After(now) {
		return ""
	}
	return apitypes.CodexAdmissionReason(*r.CodexAdmissionClass, *r.CodexAdmissionEligibleAt)
}

// runHealthReasonAt discards stale persisted provider reasons, retaining other blockers.
func runHealthReasonAt(r apitypes.RunDTO, now time.Time) string {
	reason := strOr(r.HealthReason, "")
	if reason == apitypes.AccountCooldownReason {
		return accountCooldownLineAt(r, now)
	}
	if apitypes.IsCodexAdmissionReason(reason) {
		return codexAdmissionLineAt(r, now)
	}
	return reason
}

// healthPublicationWithheld is the run health enum value for a running run whose checkpoint
// publication is withheld by a secret-scan restriction (issue #4257).
const healthPublicationWithheld = "publication_withheld"

// isPublicationWithheld reports the withheld state from the closed health enum, or the fixed
// server reason when a surface only carries that.
func isPublicationWithheld(r apitypes.RunDTO) bool {
	return r.Health == healthPublicationWithheld || strOr(r.HealthReason, "") == apitypes.ReasonCheckpointPublicationWithheld
}

// runHealthHint is the fixed, content-free owner hint for a withheld run. The hint is not on
// the wire; it is this binary's own copy of apitypes.HintCheckpointPublicationWithheld, so no
// server text reaches the row.
func runHealthHint(r apitypes.RunDTO) string {
	if isPublicationWithheld(r) {
		return apitypes.HintCheckpointPublicationWithheld
	}
	return ""
}

func runQueueReason(r apitypes.RunDTO) string {
	reason := strOr(r.QueueReason, "")
	switch reason {
	case "codex_rate_limit", "codex_overload":
		// CODEX_ADMISSION carries the independently active class and eligibility.
		return ""
	default:
		if r.Status != "queued" {
			return ""
		}
		return queueReasonCell(reason)
	}
}

// providerParkLine is CLI retry wording; shared TUI glyphs remain unchanged.
func providerParkLine(r apitypes.RunDTO) string {
	if r.Status != statusRecoveryWait || strOr(r.RecoveryWaitCause, "") != providerOutageCause {
		return ""
	}
	start, retry := "unknown", "unknown"
	if r.ProviderParkStreakStartedAt != nil {
		start = r.ProviderParkStreakStartedAt.Format(time.RFC3339)
	}
	if r.RecoveryRetryNotBefore != nil {
		retry = r.RecoveryRetryNotBefore.Format(time.RFC3339)
	}
	return "provider outage; counted parks: " + itoa(r.ProviderParkCount) + "; streak started: " + start + "; next retry: " + retry
}

func isProviderUnavailableHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdProviderUnavailable
}

// providerCommandID keeps command hints single-line and shell-inert even for malformed IDs.
// Valid opaque IDs retain their familiar unquoted spelling; other values are quoted.
func providerCommandID(id string) string {
	id = cellText(id)
	if id != "" && !strings.HasPrefix(id, "-") && strings.IndexFunc(id, func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') &&
			(c < '0' || c > '9') && c != '-' && c != '_'
	}) == -1 {
		return id
	}
	return "'" + strings.ReplaceAll(id, "'", "'\\''") + "'"
}

func providerHoldAction(r apitypes.RunDTO) string {
	id := providerCommandID(r.ID)
	retention := "claim and worker affinity retained"
	if r.Kind == "issue" {
		retention = "issue lock, claim and worker affinity retained"
	}
	action := "waiting for the owner; no automatic retry deadline; " + retention + "; clone and session files kept on the worker; recovery depends on the worker or a verified recovery copy; owner Resume: uzi run resume " + id + "; Cancel: uzi run cancel " + id
	done, total, _ := milestoneProgress(r)
	if r.CanStopAtProviderHold {
		return action + "; Stop: uzi run scope " + id + " --through " + itoa(done) + "; then, only if scope succeeds, Resume: uzi run resume " + id
	}
	reason := "server does not permit Stop (including interactive or otherwise refused runs)"
	if r.Kind != "issue" || total == 0 {
		reason = "requires a milestone issue run"
	} else if done == 0 {
		reason = "no completed milestone"
	}
	return action + "; Stop unavailable: " + reason
}

// forgeParkLine is the shared "waiting for the forge, retry at HH:MM (N of MAX)" wording
// (PRD #1392 M5) the CLI and web keep consistent for a forge-unreachable recovery park. MAX
// renders "unlimited" when the cap is disabled (ForgeParkMax == 0); the retry clause is
// dropped when the server sent no retry stamp. HH:MM is the viewer's local wall clock, the
// same idiom as the near-timeout / times-out rows above.
func forgeParkLine(r apitypes.RunDTO) string {
	// Issue #1324: a publication-phase park has no park-count budget, so it never reaches the
	// "N of MAX" wording below; an unknown phase gets a generic line, never the pre-clone one.
	if isPublicationPark(r) {
		return publicationParkLineAt(r, time.Now())
	}
	if isUnknownPhasePark(r) {
		return unknownPhaseParkLine(r)
	}
	capLabel := "unlimited"
	if r.ForgeParkMax != 0 {
		capLabel = itoa(r.ForgeParkMax)
	}
	count := itoa(r.ForgeParkCount) + " of " + capLabel
	if r.RecoveryRetryNotBefore != nil {
		return "waiting for the forge, retry at " + r.RecoveryRetryNotBefore.Local().Format("15:04") + " (" + count + ")"
	}
	if isForgeOwnerHold(r) {
		return "forge automatic retries exhausted; owner-held; no automatic resume (" + count + "); owner Resume or Cancel"
	}
	return "waiting for the forge (" + count + "); retry timing unknown"
}

// limitWaitLine is the ONE sentence every CLI surface renders for a parked run
// (PRD #35): `uzi run get`'s detail block, the `--follow` notice and the TUI's run
// header all call this, so the terminal cannot give three readings of one park.
//
// It returns "" for a run that is not parked, which is what makes it safe to call
// unconditionally at each of those sites.
//
// The countdown is off RetryNotBefore, NOT LimitResetsAt, and the two routinely
// differ — RetryNotBefore carries jitter, is clamped to RUN_LIMIT_MAX_PARK, is
// cross-checked against the owner's gauge and is pool-aware, so a user with a second
// credential that still has headroom is promoted long BEFORE the window it hit
// reopens. RetryNotBefore is when work resumes; LimitResetsAt is context, and
// renderRunDetail prints it as its own row rather than folding it in here.
//
// RateLimitType is server-allowlisted (anything outside the SDK union is coerced to
// "unknown"), so it is an enum by the time it reaches here — and it still goes through
// cellText, for the same reason the STOP_KIND row does: "server-controlled today" is
// exactly the assumption that rots, and this string lands in a table cell where a
// newline breaks the rail. An UNRECOGNISED type prints as itself; the CLI is versioned
// separately from the API, so inventing a rendering for a member a newer server ships,
// or dropping it, would both be worse than passing it through.
func limitWaitLine(r apitypes.RunDTO, now time.Time) string {
	if r.Status != statusLimitWait {
		return ""
	}
	// PRD #1190 D13: the leading word is "waiting:", NOT "paused:". Once an owner pause
	// exists, "paused:" on the rate-limit line would read as a user pause; "waiting:" says
	// plainly that the run is held on a usage limit, not parked by its owner.
	if strOr(r.RateLimitType, "") == providerGatewayLimitType {
		return providerGatewayLimitLine(r, now)
	}
	line := "waiting: usage limit"
	switch r.Harness {
	case "claude":
		line = "waiting: Anthropic usage limit"
	case "codex":
		line = "waiting: Codex usage limit"
	}
	if t := cellText(strOr(r.RateLimitType, "")); t != "" {
		line += " (" + t + ")"
	}
	line += " · " + resumesIn(r.RetryNotBefore, now)
	// Attempt N, never "N/cap": the cap is one server constant and is deliberately not
	// on RunDTO, so a denominator here would have to be a second copy of it in a binary
	// that ships on its own release cadence. 0 is a run that has not parked, which this
	// function has already excluded — but the guard stays, because a server that
	// reports a park without a count should print no number rather than "attempt 0".
	if r.LimitWaitCount > 0 {
		line += " · attempt " + itoa(int(r.LimitWaitCount))
	}
	return line
}

// providerGatewayLimitType is the server's rate_limit_type literal for a provider-bound run parked
// on a persistent gateway 429/529 (PRD #4320 module 5): workersvc.RateLimitTypeProviderGatewayLimit.
const providerGatewayLimitType = "provider_gateway_limit"

// providerGatewayLimitLine is limitWaitLine's reading of a provider gateway-limit park. It names the
// gateway, not a subscription window, and never claims a reset time: the run retries on a fixed
// capped backoff (1, 5, then 15 minutes) and then waits for its owner, which is the NULL
// RetryNotBefore case. The run DTO does not carry the provider's name yet, so it says "your provider".
func providerGatewayLimitLine(r apitypes.RunDTO, now time.Time) string {
	line := "waiting: your provider's gateway rate limit"
	switch {
	case r.RetryNotBefore == nil:
		line += " · waiting for you to resume (uzi run resume " + r.ID + ")"
	case !r.RetryNotBefore.After(now):
		line += " · retrying shortly"
	default:
		line += " · retrying at " + r.RetryNotBefore.Local().Format("15:04") + " (in " + fmtUntil(r.RetryNotBefore.Sub(now)) + ")"
	}
	if r.LimitWaitCount > 0 {
		line += " · attempt " + itoa(int(r.LimitWaitCount))
	}
	return line
}

// nearTimeoutClauseParts is the near-timeout row's raw pieces (PRD #1170), split so both
// the full-width nearTimeoutLine and the width-shed fitNearTimeoutLine build the same
// clauses from one place. ok is false when the run carries no near-timeout deadline — the
// flag is not `slow` (the enum PRD #1170 kept, D1) or DeadlineAt is nil (a run the sweeper
// never times out: not running, or a chat/judge/interactive kind).
//
// floor is the never-cut head ("▲ near timeout · 1h05m left"); ofBudget and stopsAt are
// the two optional, tail-shed clauses. Once the deadline has PASSED (now >= DeadlineAt),
// floor is "▲ near timeout · stopping" and both optional clauses are empty — the sweeper
// runs on a ticker, so a passed deadline is a run waiting on the next tick, not a fault.
// ofBudget is empty when BudgetWallSeconds is nil.
func nearTimeoutClauseParts(r apitypes.RunDTO, now time.Time) (floor, ofBudget, stopsAt string, ok bool) {
	if r.Health != "slow" || r.DeadlineAt == nil {
		return "", "", "", false
	}
	if !now.Before(*r.DeadlineAt) {
		return "▲ near timeout · stopping", "", "", true
	}
	floor = "▲ near timeout · " + fmtUntil(r.DeadlineAt.Sub(now)) + " left"
	if r.BudgetWallSeconds != nil {
		// shortDuration elides a whole-hour budget's "00m" so an 8h budget reads "of 8h"
		// (PRD #1170 Surfaces table), not "of 8h00m"; a mixed budget still reads "1h30m".
		ofBudget = " · of " + shortDuration(time.Duration(*r.BudgetWallSeconds)*time.Second)
	}
	stopsAt = " · stops at " + r.DeadlineAt.Local().Format("15:04")
	return floor, ofBudget, stopsAt, true
}

// nearTimeoutLine is the TUI run detail's conditional second row for a near-timeout run
// (PRD #1170 D9): `▲ near timeout · <time> left · of <budget> · stops at <HH:MM local>`,
// the countdown read off the server-computed deadline_at so the reason string can stay
// static (D4). "" when the run carries no near-timeout deadline, which makes it safe to
// call unconditionally beside limitWaitLine. This renders every applicable clause at full
// width; fitNearTimeoutLine sheds them to keep the row one physical line.
func nearTimeoutLine(r apitypes.RunDTO, now time.Time) string {
	floor, ofBudget, stopsAt, ok := nearTimeoutClauseParts(r, now)
	if !ok {
		return ""
	}
	return floor + ofBudget + stopsAt
}

// fitNearTimeoutLine is nearTimeoutLine shed to fit a physical width — the one-row #379
// invariant, kept out of the render path's string arithmetic. Clauses drop by PRIORITY,
// not by display position: `· of <budget>` sheds first, then `· stops at <HH:MM>`; the
// floor ("▲ near timeout · 1h05m left") is never cut, even when it alone overflows a very
// narrow terminal (which realistic terminals never reach, the same contract the header
// floor carries). "" when the run carries no near-timeout deadline.
func fitNearTimeoutLine(r apitypes.RunDTO, now time.Time, width int) string {
	floor, ofBudget, stopsAt, ok := nearTimeoutClauseParts(r, now)
	if !ok {
		return ""
	}
	// Widest first, then shed of-budget, then stops-at. visualWidth (not len) so a
	// multi-byte glyph or an East-Asian-wide cell is measured in columns.
	for _, cand := range []string{floor + ofBudget + stopsAt, floor + stopsAt, floor} {
		if visualWidth(cand) <= width {
			return cand
		}
	}
	return floor
}

// deadlineCell is the `uzi run get` DEADLINE row value (PRD #1170): the wall-clock stop
// time in local HH:MM plus the remaining countdown ("15:20 · 1h05m left"), or
// "15:20 · stopping" once the deadline has passed. The caller emits the row only when
// DeadlineAt is non-nil, so a chat/judge/non-running run prints nothing new.
func deadlineCell(deadline time.Time, now time.Time) string {
	local := deadline.Local().Format("15:04")
	if !now.Before(deadline) {
		return local + " · stopping"
	}
	return local + " · " + fmtUntil(deadline.Sub(now)) + " left"
}

// resumesIn renders the promotion clock for a parked run.
//
// A nil RetryNotBefore is a real case, not a defensive branch: an older server, or a
// park whose stamp failed to record. It must not render as "resumes in 0s" (a promise
// the CLI cannot keep) nor be silently omitted (the park then reads as an unexplained
// hang), so it says what is actually known.
//
// A stamp already in the past is the NORMAL steady state for a few seconds — the
// sweeper runs on a ticker, so there is always a window where the clock has passed and
// the promotion has not fired yet.
func resumesIn(retryNotBefore *time.Time, now time.Time) string {
	if retryNotBefore == nil {
		return "no resume time recorded"
	}
	d := retryNotBefore.Sub(now)
	if d <= 0 {
		return "resuming shortly"
	}
	return "resumes in " + fmtUntil(d)
}

// fmtUntil renders a forward-looking duration at TWO units, which is where it parts
// company with relAge's single unit next door.
//
// relAge answers "how old is this row" for a table column, where 3h is precise enough.
// This answers "when do I come back", over a range that runs from seconds to the
// seven-day window RUN_LIMIT_MAX_PARK clamps to — and across that range a single unit
// is unusable: a park with 3h59m left and one with 3h01m left both read "3h", which is
// an hour of error on the only number the user came for.
func fmtUntil(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// tuiPauseLabel keeps the pause clock and header duration visible in narrow views.
func tuiPauseLabel(r apitypes.RunDTO, width int, origin ...string) string {
	label := pauseOriginLabel(r, true, origin...)
	if width < 60 && label == "paused by the run's lead" {
		return "paused by lead"
	}
	return label
}

// pauseOriginLabel keeps callers without loaded evidence neutral, including follow notices.
func pauseOriginLabel(r apitypes.RunDTO, personal bool, origin ...string) string {
	value := ""
	if r.Status == statusPaused && strOr(r.HoldReason, "") == "" && len(origin) > 0 {
		value = origin[0]
	}
	return runpresentation.PauseLabel(value, personal)
}

// queueReasonCell renders a run's queue_reason. The two reasons today are spelled out:
// "maintenance" (PRD #3454) and "weekly_reserve" (PRD #3522, the exact figures are on the
// RESERVE row beside it); an unknown future value still renders, sanitized.
func queueReasonCell(reason string) string {
	switch reason {
	case "maintenance":
		return "maintenance (uzi is in maintenance mode)"
	case "weekly_reserve":
		return "weekly_reserve (held by your weekly usage reserve)"
	}
	return sanitizeTTY(reason)
}

// activeAccountCooldown follows health until a fresh report clears it, even when
// accountCooldownLineAt has no current typed metadata to display.
func activeAccountCooldown(r apitypes.RunDTO) bool {
	return r.Health == "waiting_account_cooldown" && (r.Status == "claimed" || r.Status == "running" || r.Status == "awaiting_approval")
}

func accountCooldownLineAt(r apitypes.RunDTO, now time.Time) string {
	if !activeAccountCooldown(r) || r.AccountCooldownClass == nil || r.AccountCooldownEligibleAt == nil || !r.AccountCooldownEligibleAt.After(now) {
		return ""
	}
	return apitypes.AccountCooldownLine(*r.AccountCooldownClass, *r.AccountCooldownEligibleAt)
}

// isIterationHold requires the paused state; a retained reason after Resume is not a hold.
func isIterationHold(r apitypes.RunDTO) bool {
	return r.Status == statusPaused && strOr(r.HoldReason, "") == holdIterationExhausted
}

// iterationHoldAction uses the server's frozen wall projection. Missing budget fields
// leave Resume authoritative rather than guessing the server's global timeout.
func iterationHoldAction(r apitypes.RunDTO) string {
	id := cellText(r.ID)
	action := "Resume: uzi run resume " + id + "; Cancel: uzi run cancel " + id
	if r.BudgetTotalSeconds != nil && r.BudgetUsedSeconds != nil && *r.BudgetUsedSeconds >= *r.BudgetTotalSeconds {
		action += "; wall time exhausted; add time: uzi run extend " + id + " --by 2h; Extend adds time only, then Resume"
	}
	return action
}

func agentSourceLabel(source string) string {
	switch source {
	case "own":
		return "my templates"
	case "repo":
		return "repo agents"
	}
	return sanitizeTTY(source)
}

func agentSourceRows(r apitypes.RunDTO) [][]string {
	var rows [][]string
	requested := strOr(r.AgentSourceRequested, "")
	if requested != "" {
		basis := "this run"
		if strOr(r.AgentSourceRequestedBasis, "") == "repo_default" {
			basis = "repo default"
		}
		rows = append(rows, []string{"AGENTS_REQUESTED", agentSourceLabel(requested) + " (" + basis + ")"})
		planned := "—"
		if source := strOr(r.PlanAgentSource, ""); source != "" {
			planned = agentSourceLabel(source)
			if source == requested {
				planned += " (" + basis + ")"
			}
		}
		rows = append(rows, []string{"PLANNED_WITH", planned})
	}
	if implemented := strOr(r.AgentSource, ""); implemented != "" {
		cell := agentSourceLabel(implemented)
		switch requested {
		case "":
		case implemented:
			cell += " (as requested)"
		default:
			cell += " (changed at approval)"
		}
		rows = append(rows, []string{"IMPLEMENTED_WITH", cell})
	}
	return rows
}
