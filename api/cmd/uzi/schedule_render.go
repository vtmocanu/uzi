package main

// Schedule renderers (created-schedule, detail, last-fire, run-now) and the skip-reason
// label/hint maps, split out of schedule.go (PRD #1009 M2). Declaration motion only.

import (
	"fmt"
	"strings"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// renderCreatedSchedule prints a freshly created schedule. Under --json it dumps the
// DTO; in human mode it confirms the id and when it fires next.
func renderCreatedSchedule(env Env, gf *globalFlags, s apitypes.ScheduleDTO) error {
	p := env.printer(gf)
	if p.Format == uzicli.FormatJSON {
		return p.JSON(s)
	}
	if gf.quiet {
		return nil
	}
	when := scheduleWhen(s)
	next := scheduleNext(s, time.Now())
	p.Printf("created schedule %s · %s · next %s\n", s.ID, when, next)
	return nil
}

// renderCreatedSchedules prints the schedules created by a multi-repo `schedule create`
// fan-out: under --json the whole slice, in human mode one "created schedule …" line per
// row. Called both on success and, with the partial slice, on a mid-loop failure so the
// schedules that already landed are reported before the error propagates.
func renderCreatedSchedules(env Env, gf *globalFlags, created []apitypes.ScheduleDTO) error {
	p := env.printer(gf)
	if p.Format == uzicli.FormatJSON {
		return p.JSON(created)
	}
	if gf.quiet {
		return nil
	}
	for _, s := range created {
		p.Printf("created schedule %s · %s · next %s\n", s.ID, scheduleWhen(s), scheduleNext(s, time.Now()))
	}
	return nil
}

// renderScheduleDetail prints a schedule as an aligned key/value block, mirroring
// renderRunDetail. Optional rows (issue/labels/prompt, cron/run_at, last fired, next
// fires) are emitted only when set, so a row is never blank.
func renderScheduleDetail(p *uzicli.Printer, s apitypes.ScheduleDTO) error {
	rows := [][]string{
		{"ID", s.ID},
		{"TARGET", scheduleTarget(s)},
		{"REPO", strOr(&s.RepoPath, "-")},
		{"TIMING", s.Timing},
		{"WHEN", scheduleWhen(s)},
		{"WHEN TO SEND", scheduleCapacitySetting(s)},
	}
	if s.Timing == schedTimingOnce && s.RunAt != nil {
		rows = append(rows, []string{"RUN_AT", s.RunAt.UTC().Format(time.RFC3339)})
	}
	if s.Timing == schedTimingRecurring {
		rows = append(rows, []string{"TIMEZONE", s.Timezone})
	}
	if (s.Target == schedTargetPrompt || s.Target == schedTargetCIWatch) && s.Prompt != "" {
		rows = append(rows, []string{"PROMPT", s.Prompt})
	}
	if s.Target == schedTargetSweep {
		rows = append(rows, []string{"MAX_ISSUES", maxIssuesStr(s.MaxIssues)})
	}
	if s.Target == schedTargetIssue || s.Target == schedTargetSweep {
		rows = append(rows, []string{"GUIDANCE", strOr(s.Guidance, "-")})
	}
	// A sweep default surfaces the read-only baked catalog guidance separately from the owner
	// overlay (issue #675); BakedGuidance is nil for every other row, so the row is emitted
	// only when present.
	if s.BakedGuidance != nil {
		rows = append(rows, []string{"BAKED_GUIDANCE", strOr(s.BakedGuidance, "-")})
	}
	rows = append(rows,
		[]string{"MODEL", strOr(s.Model, "default (worker model)")},
		[]string{"PROVIDER", scheduleProviderCell(s)},
		[]string{"APPLY_MODEL_TO_AGENTS", boolStr(s.OverrideSubagentModel != nil && *s.OverrideSubagentModel)},
		[]string{"AUTO_APPROVE", boolStr(s.AutoApprove)},
		[]string{"WAIT_ON_LIMIT", boolStr(s.WaitOnLimit)},
		[]string{"REMOVE_LABEL_ON_DISPATCH", boolStr(s.RemoveLabelOnDispatch)},
		[]string{"MR_REWORK", triStateStr(s.MrReworkEnabled)},
		[]string{"TOKEN", scheduleTokenCell(s)},
		// HARNESS (PRD #1429 M5, D2): the schedule's per-run harness pin. A null pin is an
		// EXPLICIT "implicit" (D11 resolves it fresh per fire), distinct from "-" (the row's
		// other "not set at all" convention elsewhere in this block), since a nil pin here is
		// a meaningful, deliberate configuration state rather than an absent optional field.
		[]string{"HARNESS", strOr(s.Harness, "implicit")},
		[]string{"ENABLED", boolStr(s.Enabled)},
		[]string{"STATUS", s.Status},
	)
	if s.NextFireAt != nil {
		rows = append(rows, []string{"NEXT_FIRE_AT", s.NextFireAt.UTC().Format(time.RFC3339)})
	}
	if s.LastFiredAt != nil {
		rows = append(rows, []string{"LAST_FIRED_AT", s.LastFiredAt.UTC().Format(time.RFC3339)})
	}
	for i, f := range s.NextFires {
		rows = append(rows, []string{fmt.Sprintf("  next[%d]", i), f.UTC().Format(time.RFC3339)})
	}
	if err := p.Table(nil, rows); err != nil {
		return err
	}
	renderLastFire(p, s.LastFire)
	renderRecentFires(p, s.RecentFires)
	if s.Target == schedTargetCIWatch {
		renderCIWatchDetail(p, s)
	}
	return nil
}

func scheduleProviderCell(s apitypes.ScheduleDTO) string {
	if s.Provider == nil {
		return "inherit (account selection)"
	}
	if *s.Provider == "none" {
		return "none (vendor only)"
	}
	if s.ProviderName != nil && *s.ProviderName != "" {
		return fmt.Sprintf("%s (%s, pinned)", *s.ProviderName, *s.Provider)
	}
	return fmt.Sprintf("%s (pinned)", *s.Provider)
}

// scheduleTokenCell renders the TOKEN detail row (PRD #1247 M6): the pinned token's LABEL for
// a pinned override (falling back to the bare "pinned" mode when the label could not be
// resolved — a renamed/deleted token), the bare mode for auto/default, and "inherit" when the
// schedule carries no override (the fired run follows the worker binding).
func scheduleTokenCell(s apitypes.ScheduleDTO) string {
	co := s.CredentialOverride
	if co == nil {
		return "inherit"
	}
	if co.Mode == "pinned" && co.Label != nil && *co.Label != "" {
		return *co.Label
	}
	return co.Mode
}

// skipReasonLabels maps a schedsvc.SkipReason wire string to a short human label for CLI
// output (PRD #308 M5). This is PRESENTATIONAL only — it is NOT the cross-language drift
// guard (that is the Go↔TS test in web/src/lib/scheduleSkipReasons.test.ts). An unknown
// reason falls back to the raw wire string in skipReasonLabel, so a new server-side reason
// degrades gracefully rather than rendering blank.
var skipReasonLabels = map[string]string{ //nolint:gosec // G101: schedule skip-reason labels (credential_disabled is a VOCABULARY value), no credential.
	"config_not_supported":    "configuration not supported",
	"not_eligible":            "not eligible",
	"schedule_dispatch_stale": "schedule changed during dispatch",
	"already_running":         "already running",
	"description_too_large":   "description too large",
	"fetch_failed":            "fetch failed",
	"consumer_gate_busy":      "repository busy",
	"schedules_paused":        "all schedules paused",
	"credential_disabled":     "pinned credential is disabled",
	"codex_pool_unavailable":  "no pooled Codex account is available",
	"harness_label_conflict":  "issue harness label conflicts with schedule pin",
	"harness_label_invalid":   "invalid issue harness labels",
	// The remaining non-CI reasons, so every schedsvc skip reason renders a label (the same
	// wording as web/src/lib/scheduleSkipReasons.ts).
	"vault_locked":                "vault locked",
	"self_improve_mr_cap_reached": "self-improve MR cap reached",
	"open_mr_exists":              "issue already has an open MR",
	"codex_override_conflict":     "Codex harness cannot use an Anthropic credential override",
	"no_usable_credential":        "no usable credential",
	// PRD #4320 M4: the owner's source is a model provider and the fire was refused.
	"provider_source_unusable":            "model provider is unusable",
	"provider_lane_unsupported":           "this run kind does not support a model provider",
	"provider_model_unmapped":             "model is not mapped by the model provider",
	"provider_binding_stale":              "inherited provider key or URL changed",
	"provider_destination_not_allowed":    "provider URL is no longer allowed",
	"provider_not_granted":                "no longer granted the organization model provider",
	"credential_override_provider_source": "credential override cannot be used with a model provider",
	// PRD #2865: the ci_watch fire path.
	"ci_green":              "CI is green",
	"ci_already_handled":    "failure already handled",
	"ci_halted_no_progress": "halted: same failure after a repair attempt",
	"ci_halted_attempt_cap": "halted: repair attempt limit reached",
	"ci_watched_not_seen":   "watched workflow not seen",
	"ci_unsupported":        "forge has no CI API",
	"no_default_branch":     "repo has no default branch",
	"ci_capacity":           "watched workflow limit reached",
	"ci_evidence_limited":   "CI evidence too large to read",
	"ci_not_failed":         "newest execution neither failed nor passed",
	"ci_config_changed":     "schedule changed during the fire",
}

// skipReasonLabel renders a skip reason as its human label, falling back to the raw wire
// string for an unmapped value (graceful degradation — the wire is the source of truth).
func skipReasonLabel(reason string) string {
	if label, ok := skipReasonLabels[reason]; ok {
		return label
	}
	return reason
}

// skipReasonHints carries an optional remediation hint per skip reason for the run-now
// per-candidate breakdown. A reason with no actionable hint is absent (empty), and the
// caller omits the trailing `# …` for it.
var skipReasonHints = map[string]string{
	"not_eligible":           "add the configured uzi label or assign the issue to uzi",
	"consumer_gate_busy":     "start the skipped issue manually; a one-time scheduled fire retries its remaining slots",
	"harness_label_conflict": "match the issue harness label to the schedule pin, or change the pin",
	"harness_label_invalid":  "keep exactly one of harness::codex or harness::claude and remove other harness::* labels",
	// PRD #1732 D2/D12: the schedule's pin is kept, never substituted; enabling is web-only.
	"credential_disabled": "enable the credential in Settings, or change the schedule's token",
	// Issue #3719: Codex account mode is auto and no pooled account can be bound.
	"codex_pool_unavailable": "link, re-authenticate or pool a Codex account in Settings",
	// PRD #4320 M4: the provider is only repaired by its owner.
	"provider_source_unusable":            "repair the provider (key, URL, retired) or clear the provider source for the schedule's engine in Settings",
	"provider_model_unmapped":             "add the model to the provider's model map, or change the schedule's model",
	"provider_binding_stale":              "start a fresh run; the source run's provider key or URL changed",
	"provider_destination_not_allowed":    "ask the operator to allow the provider URL, or start a fresh run",
	"provider_not_granted":                "ask an admin for access to the organization model provider, or start a fresh run",
	"credential_override_provider_source": "remove the schedule's token override, or clear the provider source for the schedule's engine in Settings",
}

// skipReasonHint returns the remediation hint for a skip reason, or "" when none applies.
func skipReasonHint(reason string) string { return skipReasonHints[reason] }

// lastFireCappedHint is the one-line steer shown when a capped fire started nothing and
// every examined candidate was skipped — newer eligible issues were never reached. It
// names no reason: the per-candidate skip lines above already say why each was skipped.
const lastFireCappedHint = "newer eligible issues not reached — the candidates ahead of them were skipped; see the reasons above"

// ineligibleMatchedLine returns the diagnostic for a label sweep whose selector matched
// open issues that are not eligible (issue #1543), or "" when the count is unknown (nil:
// a historical fire or a non-label sweep) or zero.
func ineligibleMatchedLine(n *int64) string {
	if n == nil || *n <= 0 {
		return ""
	}
	if *n == 1 {
		return "  1 open issue matches the selector but is not eligible — add the configured uzi label or assign it to uzi"
	}
	return fmt.Sprintf("  %d open issues match the selector but are not eligible — add the configured uzi label or assign them to uzi", *n)
}

// printIneligibleMatched prints the ineligible-matched diagnostic line when it applies.
func printIneligibleMatched(p *uzicli.Printer, n *int64) {
	if line := ineligibleMatchedLine(n); line != "" {
		p.Printf("%s\n", line)
	}
}

// fireCandidateLabel renders a started/skipped candidate's identity: "#<iid>" for an
// issue/sweep candidate, or "prompt" for a prompt schedule (which carries a nil iid).
func fireCandidateLabel(iid *int64) string {
	if iid == nil {
		return "prompt"
	}
	return fmt.Sprintf("#%d", *iid)
}

// renderLastFire appends the "Last fire" block to a schedule detail (PRD #308 M5),
// summarising the schedule's most recent persisted fire: a one-line summary, the runs it
// started, the candidates it skipped (with human reason labels), when a capped fire
// reached nobody the not-reached hint, and (label sweeps, issue #1543) how many selector
// matches are not eligible. A nil last_fire means the schedule never fired.
func renderLastFire(p *uzicli.Printer, lf *apitypes.LastFire) {
	if lf == nil {
		p.Printf("Last fire: never fired\n")
		return
	}
	p.Printf("Last fire:\n")
	if lf.Capacity != nil {
		p.Printf("  %s\n", capacityLine(lf.Capacity))
	}
	p.Printf("  fired %s · examined %d · started %d · skipped %d\n",
		lf.FiredAt.UTC().Format(time.RFC3339), lf.Matched, len(lf.Started), len(lf.Skips))
	for _, st := range lf.Started {
		renderStartedScheduleRun(p, "    ", st)
	}
	for _, sk := range lf.Skips {
		p.Printf("    %s  %s  %s\n", fireCandidateLabel(sk.IssueIID), skipReasonLabel(sk.Reason), sk.Title)
		// PRD #1732: a credential_disabled skip is the one last-fire skip the owner resolves
		// outside the schedule itself, so the detail says where (Settings).
		if sk.Reason == "credential_disabled" || sk.Reason == "codex_pool_unavailable" {
			p.Printf("      # %s\n", skipReasonHint(sk.Reason))
		}
	}
	if lf.Capped && len(lf.Skips) > 0 && len(lf.Started) == 0 {
		p.Printf("  %s\n", lastFireCappedHint)
	}
	printIneligibleMatched(p, lf.IneligibleMatched)
}

// renderRecentFires prints the "Recent fires" history block (issue #2519), newest first:
// one summary line per fire plus its started runs and skips, in the same style as the
// "Last fire" block. It prints nothing when there is no history.
func renderRecentFires(p *uzicli.Printer, fires []apitypes.LastFire) {
	if len(fires) == 0 {
		return
	}
	p.Printf("Recent fires:\n")
	for _, f := range fires {
		p.Printf("  %s · started %d · skipped %d\n",
			f.FiredAt.UTC().Format(time.RFC3339), len(f.Started), len(f.Skips))
		for _, st := range f.Started {
			renderStartedScheduleRun(p, "    ", st)
		}
		for _, sk := range f.Skips {
			// CellText folds newlines in the untrusted forge title so it cannot forge a line.
			p.Printf("    %s  %s  %s\n", fireCandidateLabel(sk.IssueIID), skipReasonLabel(sk.Reason), uzicli.CellText(sk.Title))
		}
	}
}

// renderRunNow prints the human outcome of a `schedule run-now` fire (PRD #308 M5) from
// the widened RunNowResponse: a header with the started run ids, a per-started line, and —
// when candidates were skipped — the examined/skipped tally with a human reason label and
// an optional remediation hint per skip. A fire that started nothing AND skipped nothing is
// a benign dedup (a prior run still live), reported as such rather than as "started 0" —
// unless the label sweep reports ineligible selector matches, in which case it says there
// were no eligible candidates (issue #1543). The ineligible line ends every other path.
func renderRunNow(p *uzicli.Printer, id string, res apitypes.RunNowResponse) {
	if res.Capacity != nil && res.Capacity.Blocked {
		p.Printf("%s\n", capacityLine(res.Capacity))
		return
	}
	if res.Created == 0 && len(res.Skips) == 0 {
		if ineligibleMatchedLine(res.IneligibleMatched) != "" {
			// Nothing was a candidate because every selector match is ineligible (issue
			// #1543): say so instead of blaming a benign dedup.
			p.Printf("no run started from %s: no eligible candidates\n", id)
			printIneligibleMatched(p, res.IneligibleMatched)
			return
		}
		p.Printf("no run started from %s (a matching run may already be active)\n", id)
		return
	}
	if res.Created == 0 {
		// The flagship case (a sweep that skipped every candidate): lead with a clean
		// period-terminated clause rather than "Started 0 run(s) from <id>" trailing into
		// the skip breakdown below.
		p.Printf("Started 0 runs from %s.\n", id)
	} else {
		p.Printf("Started %d run(s) from %s", res.Created, id)
		if len(res.RunIDs) > 0 {
			p.Printf(": %s", strings.Join(res.RunIDs, ", "))
		}
		p.Printf("\n")
	}
	for _, st := range res.Started {
		renderStartedScheduleRun(p, "  ", st)
	}
	if len(res.Skips) > 0 {
		p.Printf("Examined %d candidate(s), skipped %d:\n", res.Matched, len(res.Skips))
		for _, sk := range res.Skips {
			line := fmt.Sprintf("  %s  %s", fireCandidateLabel(sk.IssueIID), skipReasonLabel(sk.Reason))
			if hint := skipReasonHint(sk.Reason); hint != "" {
				line += "   # " + hint
			}
			p.Printf("%s\n", line)
		}
	}
	printIneligibleMatched(p, res.IneligibleMatched)
}

// renderStartedScheduleRun uses only the fire-time selector snapshot. Older fires
// without a snapshot get generic wording rather than the schedule's current label.
func renderStartedScheduleRun(p *uzicli.Printer, indent string, st apitypes.LastFireStarted) {
	outcome := ""
	label := "label"
	if st.SelectorLabel != "" {
		label = uzicli.CellText(st.SelectorLabel)
	}
	switch {
	case st.LabelRemoveFailed:
		outcome = " · " + label + " could not be removed (the run started; remove it by hand)"
	case st.LabelRemoved:
		outcome = " · " + label + " removed"
	}
	p.Printf("%s%s → run %s  %s%s\n", indent, fireCandidateLabel(st.IssueIID),
		uzicli.CellText(st.RunID), uzicli.CellText(st.Title), outcome)
}

func scheduleCapacitySetting(s apitypes.ScheduleDTO) string {
	if s.CapacityLimit == nil || s.CapacityRoomNeeded == nil {
		return "off"
	}
	return fmt.Sprintf("limit %d · room %d", *s.CapacityLimit, *s.CapacityRoomNeeded)
}
func capacityLine(c *apitypes.CapacityCheck) string {
	noun := "runs"
	if c.Room == 1 {
		noun = "run"
	}
	if c.Blocked {
		return fmt.Sprintf("Waiting for room: space for %d more %s; needs %d", c.Room, noun, c.RoomNeeded)
	}
	return fmt.Sprintf("Capacity: %d unfinished runs · limit %d · room %d · needs %d", c.InFlight, c.Limit, c.Room, c.RoomNeeded)
}
