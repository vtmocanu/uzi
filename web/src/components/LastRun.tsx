// LastRun — the shared "Last run" UI for a schedule row (PRD #308 M4, mock §1/§2).
//
// Extracted verbatim from Schedules.tsx so it can be reused without a circular import
// (Schedules.tsx imports ScheduleListRow, which renders these, so re-exporting the "last run"
// pieces from Schedules.tsx would cycle). The public surface is LastRunOutcome (the list
// cell), LastFireDetail (the expandable panel), and formatStamp (the single source of
// truth for the schedules' timestamp formatting). Issue #2519 adds RecentFiresPanel, the
// expanded "Recent fires" list.

import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { Badge, type BadgeTone, cx } from "./ui";
import { ChevronDownIcon } from "./icons";
import { ForgeIssueAnchor } from "./ForgeIssueAnchor";
import { scheduleSkipReasonLabel } from "../lib/scheduleSkipReasons";
import type { LastFireStarted, LastFire, LastFireSkip, Schedule, ScheduleSkipReason } from "../lib/api";
import { useAuth } from "../auth/AuthContext";
import { api, type Run } from "../lib/api";
import { offersOwnerActionsLink, parkLabel } from "../lib/runBadge";

// Outcomes use the fire-time snapshot, including after the selector has been edited.
export function labelRemovalOutcome(run: LastFireStarted): string | null {
  const label = run.selector_label || "label";
  if (run.label_remove_failed) return `${label} could not be removed (the run started; remove it by hand)`;
  return run.label_removed ? `${label} removed` : null;
}

// Skip-reason badge tone, mirroring the mock's semantics: the actionable skips a
// schedule owner can fix (not eligible, a transient fetch failure) read amber; the
// benign, self-resolving ones (already running, body too large) read neutral.
// Exhaustive so a new union member is a tsc error, not a default.
const SKIP_REASON_TONES: Record<ScheduleSkipReason, BadgeTone> = {
  config_not_supported: "warning",
  not_eligible: "warning",
  already_running: "neutral",
  description_too_large: "neutral",
  fetch_failed: "warning",
  consumer_gate_busy: "warning",
  // A locked owner vault (self_improve, PRD #590) is benign and self-resolving: the
  // cycle re-fires on schedule once the vault is unlocked, so it reads neutral like the
  // other self-resolving skips.
  vault_locked: "neutral",
  // The concurrent-open-MR cap (self_improve, PRD #686 D10) is benign and self-resolving:
  // the cycle re-fires next cadence once a human merges or closes an outstanding MR.
  self_improve_mr_cap_reached: "neutral",
  // issue #856: a prior completed run's MR is still open, so a fresh run is refused. Benign
  // and self-resolving like already_running — the cadence re-fires once the MR merges/closes.
  open_mr_exists: "neutral",
  // PRD #1429 (D5): a null-harness schedule resolved to Codex at fire time while carrying a
  // stored Anthropic credential override, which Codex cannot use. Actionable — the owner clears
  // the override or the Codex default — so it reads amber like the other owner-fixable skips.
  codex_override_conflict: "warning",
  harness_label_conflict: "warning",
  harness_label_invalid: "warning",
  // PRD #1093: the owner's user-level "pause all schedules" switch was on when this fire
  // came due. Benign and self-resolving — the cadence advanced as normal and re-fires on
  // resume, nothing replays (the explanatory detail-row copy is added in M4).
  schedules_paused: "neutral",
  // No usable credential at fire time (neither harness under D11, or a label-selected harness), so
  // Actionable — the owner adds/repairs a credential — so it reads amber.
  no_usable_credential: "warning",
  // PRD #1732 (D2): the schedule's pinned credential is disabled, or its pinned harness has no
  // enabled credential. Actionable — the owner enables it in Settings — so it reads amber.
  credential_disabled: "warning",
  // #3719: Codex auto mode with a pool but no eligible account. Actionable in Settings.
  codex_pool_unavailable: "warning",
  // PRD #4320 M4: a provider-sourced owner's fire was refused at creation. Owner-fixable.
  provider_source_unusable: "warning",
  provider_lane_unsupported: "warning",
  provider_model_unmapped: "warning",
  provider_binding_stale: "warning",
  provider_destination_not_allowed: "warning",
  provider_not_granted: "warning",
  schedule_dispatch_stale: "warning",
  credential_override_provider_source: "warning",
  // PRD #2865 (ci_watch): self-resolving outcomes of a CI-repair fire read neutral; a halted
  // episode or a repo without a default branch needs the owner, so it reads amber.
  ci_green: "neutral",
  ci_already_handled: "neutral",
  ci_not_failed: "neutral",
  ci_watched_not_seen: "neutral",
  ci_unsupported: "neutral",
  ci_evidence_limited: "neutral",
  ci_capacity: "neutral",
  ci_config_changed: "neutral",
  ci_halted_no_progress: "warning",
  ci_halted_attempt_cap: "warning",
  no_default_branch: "warning",
};

// LastRunOutcome is the enriched "Last run" cell for a schedule that has a
// persisted fire (PRD #308 M4, mock §1): an outcome badge, a muted "{stamp} ·
// examined N" line, and a disclosure that toggles the "Last fire" detail row.
//
// Issue #2519: the caller passes the fire to SHOW (recent_fires[0] when the schedule has
// recent fires, else last_fire), the disclosure's label ("Recent fires" then), and, when
// the latest tick was capacity-blocked behind those recent fires, its time as
// waitingSince for one extra warning line.
export function LastRunOutcome({
  fire,
  expanded,
  onToggle,
  panelId,
  label = "Last fire",
  waitingSince,
}: {
  fire: LastFire;
  expanded: boolean;
  onToggle: () => void;
  // The detail row's element id, for the disclosure's aria-controls.
  panelId: string;
  // The disclosure's text.
  label?: string;
  // The fired_at of a newer, capacity-blocked tick than `fire`; absent when there is none.
  waitingSince?: string;
}) {
  return (
    <div className="flex flex-col gap-1">
      <span className="inline-flex">
        <OutcomeBadge fire={fire} />
      </span>
      <span className="text-[11px] text-faint tabular-nums">
        {formatStamp(fire.fired_at)} · {fire.capacity?.blocked
          ? `space for ${fire.capacity.room} more run${fire.capacity.room === 1 ? "" : "s"}; needs ${fire.capacity.room_needed}`
          : `examined ${fire.matched}`}
      </span>
      {waitingSince && (
        <span className="text-[11px] text-warn tabular-nums">Waiting for room at {formatStamp(waitingSince)}</span>
      )}
      {fire.started.map((run) => labelRemovalOutcome(run) && (
        <span key={run.run_id} className={cx("text-[11px]", run.label_remove_failed ? "text-warn" : "text-muted")}>{labelRemovalOutcome(run)}</span>
      ))}
      {/* A DISCLOSURE, not a link (ux-tweaks item 2): it expands the detail row in
          place, so it must not wear the app's link costume (text-info + underline
          promises navigation). Muted text + a chevron is the vocabulary every other
          expander here uses. The chevron is the SVG icon, not the ▾ font glyph — the
          glyph's metrics drift per font and its rotated open state rendered as thin
          stray lines; the SVG is viewBox-centred and crisp in both themes (the same
          trade ChevronsRightIcon records in icons.tsx). */}
      <button
        type="button"
        onClick={onToggle}
        aria-expanded={expanded}
        // Only reference the panel while it is mounted: the caller renders the detail
        // (and its id={panelId} element) only when expanded, so a collapsed disclosure
        // must not carry a dangling aria-controls to a non-existent id (issue #690 CR).
        aria-controls={expanded ? panelId : undefined}
        className="inline-flex w-fit items-center gap-1 rounded text-[11px] font-medium text-muted transition-colors hover:text-fg"
      >
        {label}
        <ChevronDownIcon className={cx("h-3 w-3 transition-transform", expanded && "rotate-180")} />
      </button>
    </div>
  );
}

const CURRENT_STARTED_RUN_LIMIT = 4;

// Only the first CURRENT_STARTED_RUN_LIMIT entries mount a read per expanded fire:
// at most four parallel attempts, no retries or polling; failures do not block siblings.
// Cleanup retires responses on collapse/unmount; it does not cancel pending requests.
function CurrentStartedRun({ runId }: { runId: string }) {
  const [state, setState] = useState<{ id: string; run?: Run; unavailable?: boolean } | null>(null);
  useEffect(() => {
    let active = true;
    api.getRun(runId).then(({ run }) => {
      if (active && run.id === runId) setState({ id: runId, run });
    }).catch(() => {
      if (active) setState({ id: runId, unavailable: true });
    });
    return () => { active = false; };
  }, [runId]);
  const current = state?.id === runId ? state : null;
  return <span className="text-[11.5px] text-muted">
    {current?.run ? `Current: ${parkLabel(current.run)}` : current?.unavailable ? "Current state unavailable" : "Loading current state…"}
    {current?.run && (
      offersOwnerActionsLink(current.run)) &&
      <Link className="ml-2 underline" to={`/runs/${runId}`}>View owner actions</Link>}
  </span>;
}

// ineligibleMatched is the count of selector-matching issues the fire could not run
// because they are not eligible (issue #1543), or 0. Absent/null is UNKNOWN (an older
// fire, or a non-label sweep), not zero, so only a positive count is reported. The one
// predicate both the list cell's badge and the detail panel's note read (issue #1727).
function ineligibleMatched(fire: LastFire): number {
  return typeof fire.ineligible_matched === "number" && fire.ineligible_matched > 0
    ? fire.ineligible_matched
    : 0;
}

// OutcomeBadge is the one-line verdict shown in the list cell: green when a fire
// started runs, amber when it fired but started nothing (starved or skipped), neutral
// for an empty-label sweep that matched nothing (a legitimate outcome, not an error).
//
// Issue #1727: a sweep whose selector matched only ineligible issues started nothing
// yet has no candidates to skip, so it used to read the neutral "matched 0", the same as
// a sweep that matched nothing at all. When nothing started, the badge names every reason
// it has: skips and ineligible matches can each need the owner (an ineligible issue never
// runs until it is labelled or assigned; an amber skip such as no_usable_credential never
// clears until a credential is repaired), so neither count may hide the other.
function OutcomeBadge({ fire }: { fire: LastFire }) {
  if (fire.capacity?.blocked) return <Badge tone="warning" dot>Waiting for room</Badge>;
  if (fire.started.length > 0) {
    return (
      <Badge tone="ok" dot>
        {fire.started.length} started
      </Badge>
    );
  }
  const ineligible = ineligibleMatched(fire);
  if (ineligible > 0) {
    return (
      <Badge
        tone="warning"
        dot
        title={`${ineligible} open ${ineligible === 1 ? "issue matches" : "issues match"} the selector but ${ineligible === 1 ? "isn't" : "aren't"} eligible`}
      >
        {fire.skips.length > 0
          ? `0 started · ${fire.skips.length} skipped · ${ineligible} not eligible`
          : `0 started · ${ineligible} not eligible`}
      </Badge>
    );
  }
  if (fire.skips.length > 0) {
    return (
      <Badge tone="warning" dot>
        0 started · {fire.skips.length} skipped
      </Badge>
    );
  }
  return (
    <Badge tone="neutral" dot>
      matched 0
    </Badge>
  );
}

// LastFireDetail is the expandable "Last fire" panel (mock §2): a header with the
// fire timestamp + a status badge, an examined/started/skipped/max-issues tally, one
// row per started run (linking to the run) and per skipped candidate (with its
// typed reason), the cap hint when a capped fire started nothing, and — for a label
// sweep (issue #1543) — the count of selector-matching issues that are not eligible.
//
// Since #1543 a sweep filters by eligibility (the configured uzi label OR assignment to
// the bot) BEFORE its scan window, so selector-only issues are no longer per-candidate
// `not_eligible` skips: they surface only as the aggregate `ineligible_matched`, and
// `capped` means more ELIGIBLE issues sit beyond the window.
//
// `heading` titles the panel; inside the "Recent fires" list (issue #2519) the entries are
// titled "Latest fire" / "Earlier fire" rather than each reading "Last fire".
export function LastFireDetail({ s, fire, heading = "Last fire" }: { s: Schedule; fire: LastFire; heading?: string }) {
  const { uziLabel } = useAuth();
  const good = fire.started.length > 0;
  // A pause-all fire (PRD #1093): the owner's user-level switch was on when this fire came
  // due, so the fire matched but started nothing and its only skip(s) carry the
  // schedules_paused reason. It gets one explanatory row instead of a per-candidate list —
  // there is no candidate a run could have started for; the cadence just advanced.
  const pausedFire =
    fire.started.length === 0 &&
    fire.skips.length > 0 &&
    fire.skips.every((sk) => sk.reason === "schedules_paused");
  // The cap hint (PRD #308 Goal 2): a capped fire whose in-window candidates were all
  // skipped, so the newer eligible issues behind them were never tried. The copy stays
  // generic on purpose — the skip rows above carry the actual reasons (already running,
  // fetch failed, …), and clearing those skips is the fix; raising the cap would also raise
  // how many runs one fire can start, so the copy no longer suggests it (issue #1543).
  // Rendered ONLY under exactly that condition.
  const showHint = fire.capped && fire.skips.length > 0 && fire.started.length === 0;
  // Selector-matching issues that are not eligible (issue #1543); see ineligibleMatched.
  // It renders independently of the candidate list: a zero-candidate fire is exactly where
  // it explains why nothing ran.
  const ineligible = ineligibleMatched(fire);
  // Nothing started although the fire had skipped candidates or ineligible matches: the
  // header reads amber, not the neutral "matched 0" of a genuinely empty sweep (#1727).

  const startedNothing = !good && (fire.skips.length > 0 || ineligible > 0);
  // Anything rendered between the tally and the note (candidate rows, the paused row, the
  // cap hint — all imply started or skips) earns the note a top margin.
  const hasBody = fire.started.length > 0 || fire.skips.length > 0;
  if (fire.capacity?.blocked) {
    return <div className="rounded-lg border border-edge border-l-2 border-l-warn/60 bg-surface p-4">
      <div className="flex flex-wrap items-center gap-2.5">
        <span className="text-[13px] font-semibold">{heading}</span>
        <span className="font-mono text-[12px] text-faint">{formatStamp(fire.fired_at)} · {s.timezone}</span>
        <OutcomeBadge fire={fire} />
      </div>
      <p className="mt-3 text-[12px] text-muted">{fire.capacity.in_flight} unfinished runs, limit {fire.capacity.limit} · space for {fire.capacity.room} more run{fire.capacity.room === 1 ? "" : "s"}; needs {fire.capacity.room_needed} · nothing examined</p>
    </div>;
  }
  return (
    <div
      className={cx(
        "rounded-lg border border-edge bg-surface p-4",
        good ? "border-l-2 border-l-ok/60" : "border-l-2 border-l-warn/60",
      )}
    >
      <div className="mb-3 flex flex-wrap items-baseline gap-2.5">
        <span className="text-[13px] font-semibold text-fg">{heading}</span>
        <span className="font-mono text-[12px] text-faint">
          {formatStamp(fire.fired_at)} · {s.timezone}
        </span>
        <span className="ml-auto">
          {good ? <Badge tone="ok" dot>{fire.started.length} started</Badge>
            : startedNothing ? <Badge tone="warning" dot>started nothing</Badge>
            : <Badge tone="neutral" dot>matched 0</Badge>}
        </span>
      </div>

      {fire.capacity && <p className="mb-3 text-[12px] text-muted">{fire.capacity.in_flight} unfinished runs, limit {fire.capacity.limit} · space for {fire.capacity.room} more run{fire.capacity.room === 1 ? "" : "s"}; needs {fire.capacity.room_needed}</p>}
      <div className="mb-3.5 flex flex-wrap gap-x-5 gap-y-2">
        <Tally n={fire.matched} label="examined" tone="mut" />
        <Tally n={fire.started.length} label="started" tone={fire.started.length > 0 ? "ok" : "mut"} />
        <Tally n={fire.skips.length} label="skipped" tone={fire.skips.length > 0 ? "warn" : "mut"} />
        <Tally
          n={s.max_issues == null ? "—" : s.max_issues}
          label="max issues"
          tone="mut"
        />
      </div>

      {pausedFire ? (
        // The single explanatory row for a paused fire — no candidate list (PRD #1093 §3).
        <div className="flex items-start gap-2.5 rounded-lg border border-edge bg-raised/50 px-3 py-2.5 text-[12.5px] text-muted">
          <span aria-hidden="true" className="shrink-0 font-bold text-warn">
            ⏸
          </span>
          <div>
            <span className="font-semibold text-fg">All your schedules were paused</span> when this
            fire came due. The cadence advanced as normal; nothing replays on resume.
          </div>
        </div>
      ) : (fire.started.length > 0 || fire.skips.length > 0) && (
        <div className="flex flex-col gap-2">
          {fire.started.length > CURRENT_STARTED_RUN_LIMIT && <p className="text-[12px] text-muted">Current state is checked for only the first four started entries in each expanded fire.</p>}
          {fire.started.map((r, index) => (
            <div
              key={r.run_id}
              className="flex items-start gap-3 rounded-lg border border-edge bg-raised/50 px-3 py-2"
            >
              <IssueRef issueIID={r.issue_iid} webURL={r.web_url} />
              <div className="min-w-0 flex-1">
                {r.title && <div className="text-[12.5px] text-muted">{r.title}</div>}
                {labelRemovalOutcome(r) && <div className={cx("text-[11.5px]", r.label_remove_failed ? "text-warn" : "text-muted")}>{labelRemovalOutcome(r)}</div>}
              </div>
              {index < CURRENT_STARTED_RUN_LIMIT ? <CurrentStartedRun runId={r.run_id} /> :
                <span className="text-[11.5px] text-muted">Open run for current state</span>}
              <Link
                to={`/runs/${r.run_id}`}
                className="inline-flex shrink-0 items-center gap-1 rounded-md border border-ok/35 bg-ok/[0.08] px-2 py-0.5 font-mono text-[11.5px] text-ok hover:bg-ok/15"
              >
                run {r.run_id.slice(0, 8)}…
              </Link>
            </div>
          ))}
          {fire.skips.map((skip, i) => (
            <SkipRow key={`${skip.issue_iid ?? "prompt"}-${i}`} skip={skip} />
          ))}
        </div>
      )}

      {showHint && (
        <div className="mt-3.5 flex items-start gap-2.5 rounded-lg border border-brand/25 bg-brand/[0.06] px-3 py-2.5 text-[12.5px] text-muted">
          <span aria-hidden="true" className="shrink-0 font-bold text-brand">
            →
          </span>
          <div>
            <span className="font-semibold text-fg">Nothing newer was reached.</span> The{" "}
            {fire.skips.length === 1 ? "candidate" : "candidates"} ahead of the newer eligible issues{" "}
            {fire.skips.length === 1 ? "was" : "were"} skipped. See the{" "}
            {fire.skips.length === 1 ? "reason" : "reasons"} above.
          </div>
        </div>
      )}

      {ineligible > 0 && (
        <div
          role="note"
          className={cx(
            "flex items-start gap-2.5 rounded-lg border border-edge bg-raised/50 px-3 py-2.5 text-[12.5px] text-muted",
            hasBody && "mt-3.5",
          )}
        >
          <div>
            <span className="font-semibold text-fg">
              {ineligible} open {ineligible === 1 ? "issue matches" : "issues match"}
            </span>{" "}
            the selector but {ineligible === 1 ? "isn't" : "aren't"} eligible. Add the{" "}
            <code className="rounded bg-raised px-1 text-fg">{uziLabel}</code> label or assign{" "}
            {ineligible === 1 ? "it" : "them"} to uzi to make {ineligible === 1 ? "it" : "them"} runnable.
          </div>
        </div>
      )}
    </div>
  );
}

// RecentFiresPanel is the expanded "Recent fires" detail (issue #2519): the schedule's
// recent fires that did something, newest first. The newest renders open through
// LastFireDetail; each older one is a one-line header (stamp, outcome badge, counts) that
// expands to the same detail. When the latest persisted tick (last_fire) was blocked on
// capacity, a note naming that tick and its numbers leads the panel, since the list itself
// only holds fires that examined something. Callers render it only for a non-empty list.
export function RecentFiresPanel({ s, fires, panelId }: { s: Schedule; fires: LastFire[]; panelId: string }) {
  // Open state, React keys and DOM ids follow each fire's identity (fired_at), not its
  // position: a refetch after Run now prepends a fire, and a positional key would move the
  // open slot onto a different fire. A repeated fired_at gets an occurrence suffix.
  const [open, setOpen] = useState<ReadonlySet<string>>(() => new Set());
  const blocked = s.last_fire?.capacity?.blocked ? s.last_fire : null;
  const [newest, ...older] = fires;
  const seen = new Map<string, number>();
  const keys = older.map((f) => {
    const n = (seen.get(f.fired_at) ?? 0) + 1;
    seen.set(f.fired_at, n);
    return n === 1 ? f.fired_at : `${f.fired_at}#${n}`;
  });
  const toggle = (key: string) =>
    setOpen((cur) => {
      const next = new Set(cur);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  return (
    <div className="flex flex-col gap-3">
      {blocked?.capacity && (
        <div role="note" className="rounded-lg border border-warn/40 bg-warn/10 px-3 py-2.5 text-[12.5px] text-muted">
          <span className="font-semibold text-fg">Waiting for room</span> since the fire at{" "}
          <span className="tabular-nums">{formatStamp(blocked.fired_at)} · {s.timezone}</span>:{" "}
          {blocked.capacity.in_flight} unfinished runs, limit {blocked.capacity.limit} · space for{" "}
          {blocked.capacity.room} more run{blocked.capacity.room === 1 ? "" : "s"}; needs {blocked.capacity.room_needed}.
          Nothing was examined.
        </div>
      )}
      {newest && <LastFireDetail s={s} fire={newest} heading="Latest fire" />}
      {older.length > 0 && (
        <ul aria-label="Earlier fires" className="flex flex-col gap-2">
          {older.map((f, i) => {
            const key = keys[i];
            const isOpen = open.has(key);
            // fired_at slugged to id-safe characters; the occurrence suffix keeps it unique.
            const id = `${panelId}-earlier-${key.replace(/[^A-Za-z0-9_-]/g, "-")}`;
            return (
              <li key={key} className="flex flex-col gap-2">
                <button
                  type="button"
                  onClick={() => toggle(key)}
                  aria-expanded={isOpen}
                  // Only while the detail is mounted, as LastRunOutcome's disclosure does.
                  aria-controls={isOpen ? id : undefined}
                  className="flex w-full flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border border-edge bg-surface px-3 py-2 text-left transition-colors hover:bg-raised/60"
                >
                  <span className="font-mono text-[12px] text-faint">{formatStamp(f.fired_at)}</span>
                  <OutcomeBadge fire={f} />
                  <span className="text-[11.5px] text-muted tabular-nums">
                    examined {f.matched} · started {f.started.length} · skipped {f.skips.length}
                  </span>
                  <ChevronDownIcon className={cx("ml-auto h-3 w-3 text-muted transition-transform", isOpen && "rotate-180")} />
                </button>
                {isOpen && (
                  <div id={id} className="md:ml-4">
                    <LastFireDetail s={s} fire={f} heading="Earlier fire" />
                  </div>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </div>
  );
}

// Tally renders one big number + uppercase key in the detail panel's summary row.
function Tally({
  n,
  label,
  tone,
}: {
  n: number | string;
  label: string;
  tone: "ok" | "warn" | "mut";
}) {
  const color = tone === "ok" ? "text-ok" : tone === "warn" ? "text-warn" : "text-muted";
  return (
    <div className="flex flex-col gap-0.5">
      <span className={cx("text-[19px] font-semibold leading-none tabular-nums", color)}>{n}</span>
      <span className="text-[11px] uppercase tracking-wide text-faint">{label}</span>
    </div>
  );
}

// IssueRef renders the fire row's issue ref (PRD #411): `#<iid>` as an external forge
// link when the issue's web_url was snapshotted at fire time and is a valid https URL,
// otherwise a plain `#<iid>`; an issue-less fire (null iid) renders the "prompt" marker.
// The schedule DTO carries no forge_type on fire rows, so the accessible label uses a
// generic "the forge". This span is a SIBLING of the row's run <Link>, so a plain anchor
// is correct here (no nested-anchor, no stopPropagation needed).
function IssueRef({ issueIID, webURL }: { issueIID: number | null; webURL?: string | null }) {
  const cls = "min-w-[46px] shrink-0 pt-0.5 font-mono text-[12.5px] text-fg";
  if (issueIID == null) {
    return <span className={cls}>prompt</span>;
  }
  return (
    <ForgeIssueAnchor
      webUrl={webURL}
      iid={issueIID}
      label={`Open issue #${issueIID} on the forge`}
      className={cx(cls, "hover:text-brand")}
      fallbackClassName={cls}
    />
  );
}

// SkipRow renders one skipped candidate: its issue ref (or a prompt marker), its
// title when present, and a tone-coded badge carrying the human reason label.
function SkipRow({ skip }: { skip: LastFireSkip }) {
  return (
    <div className="flex items-start gap-3 rounded-lg border border-edge bg-raised/50 px-3 py-2">
      <IssueRef issueIID={skip.issue_iid} webURL={skip.web_url} />
      <div className="min-w-0 flex-1">
        {skip.title && <div className="text-[12.5px] text-muted">{skip.title}</div>}
      </div>
      <span className="flex shrink-0 flex-col items-end gap-1">
        <Badge tone={SKIP_REASON_TONES[skip.reason]}>{scheduleSkipReasonLabel(skip.reason)}</Badge>
        {/* PRD #1732: the pin is kept and the fire waits on it; the fix is in Settings. */}
        {skip.reason === "credential_disabled" && (
          <Link to="/settings" className="text-[11px] font-medium text-brand hover:text-brand-hover">
            Enable it in Settings
          </Link>
        )}
      </span>
    </div>
  );
}

export function formatStamp(iso: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return new Intl.DateTimeFormat(undefined, {
    weekday: "short",
    hour: "2-digit",
    minute: "2-digit",
    month: "short",
    day: "numeric",
  }).format(d);
}
