import { accountCooldownText } from "../lib/runBadge";
import { isAccountingStatus, isProgressNote, isSummaryUsage, isUsageCheckpoint } from "../lib/accountingStatus";
import { planCheckEventText } from "./PlanCrossCheck";
import type { PlanCrossCheckSummary } from "../lib/apiTypes";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import type { Run, RunMessage } from "../lib/api";
import { PROVIDER_GATEWAY_LIMIT, usageLimitPhrase } from "../lib/limitWait";
import { formatTokens } from "../lib/formatTokens";
import { prefs } from "../lib/prefs";
import { isRevisingRun } from "../lib/runBadge";
import { stripUnsafeChars } from "../lib/safeText";
import { deriveRunUsage, type PhaseUsage } from "../lib/runUsage";
import { useReconnectingBanner, useTailOnAppend } from "../lib/useFollowScroll";
import { useNow } from "../lib/useNow";
import {
  buildToolIndex,
  describeError,
  describeStatus,
  RunEventRow,
  toolSummary,
  truncate,
} from "./RunEvent";
import { ChevronRightIcon } from "./icons";
import { cx } from "./ui";
import { parseDraftPlanCapture } from "./DraftPlanCapture";
import { isInPlaceSwitch } from "../lib/credentialSwitchFeed";

// Each agent gets a stable accent so consecutive blocks are scannable — the
// same role that avatars + status colors play on a chat message list.
const AGENT_ACCENTS = [
  "text-brand border-brand/40",
  "text-info border-info/40",
  "text-ok border-ok/40",
  "text-warn border-warn/40",
  "text-danger border-danger/40",
];

function agentAccent(agent: string): string {
  let h = 0;
  for (let i = 0; i < agent.length; i++) h = (h * 31 + agent.charCodeAt(i)) | 0;
  return AGENT_ACCENTS[Math.abs(h) % AGENT_ACCENTS.length];
}

// The role name the worker falls back to when a frame carries no `subagent_type`.
// It is a VALUE, not a marker: see laneRole below for why that distinction bites.
const LEAD = "lead";

// agentGroup is a run of consecutive messages produced by the same agent.
interface AgentGroup {
  agent: string;
  messages: RunMessage[];
  startedAt: string;
}

// groupByAgent is the pre-#99 chronological grouping: a new block on every switch of
// the CONSECUTIVE message author. It is retained, not superseded — the `Timeline` view
// renders exactly this (PRD #99 Decision 2 keeps the raw stream one toggle away), while
// `By agent` uses groupByInstance below.
function groupByAgent(messages: RunMessage[]): AgentGroup[] {
  const groups: AgentGroup[] = [];
  for (const m of messages) {
    const agent = m.agent ?? LEAD;
    const last = groups[groups.length - 1];
    if (last && last.agent === agent) last.messages.push(m);
    else groups.push({ agent, messages: [m], startedAt: m.created_at });
  }
  return groups;
}

// ── Instance lanes (PRD #99) ──────────────────────────────────────────────────
// A lane is one actor's WHOLE contribution, keyed by the subagent invocation rather
// than by turn order, so a lead↔subagent ping-pong stops multiplying near-empty bars
// (Problem 1) and two parallel same-role subagents stay distinct (Problem 2).
interface AgentLane {
  /** agent_instance ?? agent ?? "lead" — the invocation, or the role when there is none. */
  key: string;
  role: string;
  label: string | null;
  messages: RunMessage[];
  startedAt: string;
}

// The lane key falls back to the role, and then to "lead", so pre-migration rows and
// the orchestrator's own turns (both NULL-instance) coalesce into one lane per role.
// An empty-string instance is impossible on the wire — the API stores "" as SQL NULL —
// but `??` would keep one, so nothing here may treat "" as a key.
function laneKeyOf(m: RunMessage): string {
  return m.agent_instance || m.agent || LEAD;
}

function groupByInstance(messages: RunMessage[]): AgentLane[] {
  const byKey = new Map<string, RunMessage[]>();
  const order: string[] = [];
  for (const m of messages) {
    const key = laneKeyOf(m);
    const bucket = byKey.get(key);
    if (bucket) bucket.push(m);
    else {
      byKey.set(key, [m]);
      order.push(key);
    }
  }
  return order.map((key) => {
    const msgs = byKey.get(key) as RunMessage[];
    return {
      key,
      role: laneRole(msgs),
      label: laneLabel(msgs),
      messages: msgs,
      startedAt: msgs[0].created_at,
    };
  });
}

// laneRole takes the first frame naming a NON-lead role, NOT the lane's first frame.
// Why: an SDK replay frame carries `parent_tool_use_id` but no `subagent_type`, and the
// worker's `subagent_type ?? "lead"` fallback therefore stores the literal string "lead"
// on it — so a resumed subagent's lane can OPEN with a lead-looking frame and would be
// titled `lead` while holding a coder's tool rail (PRD #99 Decision 8).
//
// Testing `agent != null` instead would NOT catch that: the absent field is already
// collapsed to "lead" upstream (`agentOf`, agent/src/sdk-messages.ts), never to null.
//
// The fallback is the lane's FIRST role and may legitimately BE "lead": a repo can ship
// `.claude/agents/lead.md`, which registers as an ordinary invocable subagent (no lead
// filter in subagentsFromTemplates), so an all-"lead" lane can be a real invocation with
// a real instance id. That is why this cannot be "the first non-lead role, or bust".
//
// NOTE for anyone mutation-testing this: the final fallback is PROVABLY EQUIVALENT to
// a bare `return LEAD`, so that mutant cannot be killed and its survival is not a gap
// in the suite. If control reaches it, every message satisfied `!m.agent || m.agent
// === LEAD`, so `messages[0].agent` is null or "lead"; it could only differ on "",
// and "" cannot arrive — `hub.PublishMessage` OMITS an empty agent from the WS frame
// (`if agent != ""`), and the REST path stores "" as SQL NULL, so `RunMessage.agent`
// is null or non-empty, never "". What IS pinned is the fallback's VALUE: replacing
// it with "unknown" or "" fails 14 tests. Keep the expression anyway — it states the
// Decision 8 intent ("else the lane's first role, which may legitimately BE lead")
// and stays correct if the wire ever carries a third case.
function laneRole(messages: RunMessage[]): string {
  for (const m of messages) {
    if (m.agent && m.agent !== LEAD) return m.agent;
  }
  return messages[0]?.agent ?? LEAD;
}

// laneLabel is INDEPENDENT of laneRole (Decision 1/3): the label is a separate column
// and can be absent for reasons that have nothing to do with the role, so the first
// frame carrying one wins and a lane with none renders the role alone — no `· task`
// suffix, no placeholder.
function laneLabel(messages: RunMessage[]): string | null {
  for (const m of messages) {
    if (m.agent_label) return m.agent_label;
  }
  return null;
}

// The label is model-authored text: it is rendered PLAIN and clamped to a single
// truncated line, never through <Markdown> (Decision 7). The API's cap is a STORAGE
// bound (Decision 7a); this is the layout one, and both must exist.
//
// UNITS DIFFER, deliberately stated rather than glossed: the server cap is 80 RUNES
// (Go `truncateRunes`, code points), but this one is 48 UTF-16 CODE UNITS, because
// `truncate` is `s.length`/`s.slice` and JS strings are UTF-16. For BMP text the two
// coincide, which is why every fixture here reads the same either way; for astral
// text they do not. MEASURED: 30 rocket emoji are 30 code points but 60 code units,
// so this clamp keeps 24 of them and leaves an UNPAIRED HIGH SURROGATE at the cut,
// which renders as the replacement glyph.
//
// Cosmetic, pre-existing, and shared with all 8 `truncate` call sites, so it is NOT
// fixed here — a surrogate-aware clamp is a behaviour change to shared code and
// belongs in its own commit. The comment says "code units" so the next reader is not
// misled into thinking this matches the server's rune cap. It does not.
const LABEL_MAX = 48;

// Whitespace is FLATTENED, not cut at the first newline. Taking `split("\n")[0]`
// matches toolSummary's firstLine idiom, but it drops the remainder SILENTLY when
// the first line is short: "short first line\nSECOND LINE" rendered as
// "short first line" with no ellipsis, so nothing on screen said content was
// missing (MEASURED). Collapsing runs of whitespace keeps the single-line
// requirement while leaving truncate as the only thing that removes text — and
// truncate always leaves the "…" that says so. The server's 80-rune cap bounds
// what can arrive, so flattening cannot blow the string up. (That cap is in runes;
// LABEL_MAX above is in UTF-16 code units — see the note there.)
//
// firstLine is right for toolSummary, where line 1 of a tool input IS the summary.
// It is wrong here: `task_description` is an Agent-tool description argument that
// is single-line by expectation, so a multi-line value is anomalous and hiding
// half of it hides the anomaly too.
function laneLabelText(label: string | null): string {
  if (!label) return "";
  // `agent_label` is model-authored, attacker-influenceable free text (issue #124), and
  // it reaches the DOM as a plain text child plus the header's aria-label/title — none of
  // which strip Unicode Cf. Strip Cc/Cf FIRST (before the whitespace-collapse and the
  // truncate, so a removed char can't be split around), the same render-site transform
  // every other untrusted sink on this page uses. It spares \n/\t, which the \s+ collapse
  // below already folds, so multi-line flattening is unchanged.
  return truncate(
    stripUnsafeChars(label).replace(/\s+/g, " ").trim(),
    LABEL_MAX,
  );
}

// ── View toggle (Decision 2) ──────────────────────────────────────────────────
// `By agent` is the default; `Timeline` is the escape hatch for anyone debugging a
// cross-agent interleaving, and reproduces the pre-#99 rendering verbatim. The choice
// persists GLOBALLY (not per run) through the typed prefs wrapper — the same one behind
// uzi.sidebar.collapsed and uzi.board.<id>.hideEmpty, so a disabled/full store degrades
// to the default instead of throwing into render.
type ViewMode = "agent" | "timeline";
const VIEW_KEY = "uzi.activity.view";

function storedView(): ViewMode {
  return prefs.get<ViewMode>(VIEW_KEY, "agent") === "timeline"
    ? "timeline"
    : "agent";
}

// isEmptyText marks a text message that renders to nothing (RunEventRow returns
// null for empty/blank text): it must neither split the tool rail nor count as a
// hidden "message".
function isEmptyText(m: RunMessage): boolean {
  if (m.kind !== "text") return false;
  const t = (m.payload as { text?: unknown } | null)?.text;
  return typeof t !== "string" || t === "";
}

// ── Crew roster (PRD #95 Decision 2) ──────────────────────────────────────────
// The per-agent state ladder derived CLIENT-SIDE from run.status + run.health +
// message recency — no new backend (the pane already has all three on the wire).
type CrewState = "working" | "stalled" | "waiting" | "idle" | "done";

// Recency only governs the NON-active waiting↔idle split. It never gates the active
// speaker's `working` (B2): with the server stall flag defaulting to 300s, a long tool
// call between 45s and 300s must still read working, so the active speaker trusts
// run.health, not this timer.
const STALE_MS = 45_000;

// `stalled`/`looping` are PRD #47 no-progress WARN flags → amber `stalled`, never green
// `working` (a looping agent is spinning without progress; it must not read as healthy).
// `slow` is DELIBERATELY EXCLUDED: since PRD #1170 it means "near timeout" — the run has
// used most of its wall-clock budget while running — which is a fact about the run's
// deadline, NOT about the speaker's progress, so a run can be `slow` while it is actively
// emitting messages. The actively-speaking lane on a near-timeout run is genuinely
// working, so it must keep its green pulsing `working` dot — the run-level "near timeout"
// badge (RunHealthBadge) already carries the budget warning, with its own countdown.
const STALLED_HEALTH = new Set<string>(["stalled", "looping"]);

// crewStateFor is the Decision-2 ladder. Precedence: terminal → gate/worker-wait →
// active-speaker (health, NOT recency) → non-active recency split.
//
// `actor` is an OPAQUE identity compared only for equality against `activeActor`: a
// role name in Timeline view, a lane key (invocation id) in By-agent view. PRD #99
// multiplies the rendering site, not the state model — the ladder itself is unchanged.
function crewStateFor(
  run: Run,
  actor: string,
  activeActor: string | undefined,
  lastActivityMs: number,
  now: number,
): CrewState {
  if (isTerminalStatus(run.status)) return "done";
  // Gate / no-live-worker dominates the whole crew: everyone is blocked.
  // PRD #88: a clarification park blocks the whole crew the same way the plan gate
  // does — the lead is stopped between turns and nothing else can proceed — so it joins
  // the gate arm rather than falling through to the recency split, which would age every
  // lane to `idle` while a human is simply thinking.
  // Issue #2760: a revising run (awaiting_approval + is_revising) is the lead re-planning,
  // not the owner being asked, so it skips the plan-gate arm and falls through to the
  // active-speaker ladder below.
  if (
    (run.status === "awaiting_approval" && !isRevisingRun(run)) ||
    run.status === "awaiting_input" ||
    // PRD #517: a follow-up park blocks the whole crew the same way — the lead is
    // stopped between turns awaiting the user's next follow-up and nothing else can
    // proceed — so it joins the gate arm rather than aging every lane to `idle`.
    run.status === "awaiting_followup" ||
    // Issue #1727: a usage-limit park (limit_wait) and an auto-lane pool park (pool_wait)
    // stop the whole crew until the limit resets or a credential frees up — no lane is
    // working, and aging them to `idle` would read as a dead run rather than a parked one.
    run.status === "limit_wait" ||
    run.status === "pool_wait" ||
    run.health === "waiting_worker" ||
    !!accountCooldownText(run, now)
  )
    return "waiting";
  if (run.health === "waiting_account_cooldown") return "idle";
  if (actor === activeActor) {
    return STALLED_HEALTH.has(run.health) ? "stalled" : "working";
  }
  // Non-active agent: recency is the ONLY signal we have for "handed off" vs "quiet"
  // (no SDK handoff event), and it is a cosmetic split — never touches the exact states.
  return now - lastActivityMs < STALE_MS ? "waiting" : "idle";
}

function isTerminalStatus(status: string): boolean {
  return (
    status === "completed" || status === "failed" || status === "cancelled"
  );
}

// Presentation: the dot inherits the chip's tone via bg-current (mirrors Badge). The
// `working` dot pulses — index.css neutralizes animate-pulse under prefers-reduced-motion,
// so the pulse is honored there for free.
const CREW_TONE: Record<CrewState, string> = {
  working: "text-ok",
  stalled: "text-warn",
  waiting: "text-info",
  idle: "text-faint",
  done: "text-muted",
};

// Attention priority for the role rollup's single dot (Decision 5): one stalled tester
// must surface over a working one, so the WORST state wins, not the newest.
const STATE_PRIORITY: Record<CrewState, number> = {
  stalled: 0,
  waiting: 1,
  working: 2,
  idle: 3,
  done: 4,
};

// The glance threshold (Decision 5, committed at 6): past this many lanes the collapsed
// lanes stop being scannable as a roster, so the role rollup earns its place. Below it —
// and with no doubled role — there is deliberately NO strip: the lanes ARE the roster,
// and rendering both is the duplication this PRD exists to remove.
const GLANCE_LANES = 6;

// agentOneLiner is the live header summary ("Running go build", "Reading files",
// "Thinking…") that updates IN PLACE from the agent's newest message — the thing you
// read instead of expanding the log (Problem 1). Reuses RunEvent's own describers.
function agentOneLiner(latest: RunMessage | undefined, detail?: PlanCrossCheckSummary): string {
  if (!latest) return "";
  switch (latest.kind) {
    case "tool_use": {
      const p = latest.payload as { name?: string; input?: unknown } | null;
      return toolSummary(p?.name, p?.input);
    }
    case "tool_result":
      // A non-state phrase on purpose: "Working"/"waiting"/"idle" are the crew-CHIP
      // lexicon, so echoing one here read as a contradiction ("coder Ran a tool" is
      // fine, but "coder Working" clashed with a `waiting` chip on a blocked agent).
      return "Ran a tool";
    case "thinking":
      return "Thinking…";
    case "text": {
      const t = (latest.payload as { text?: string } | null)?.text ?? "";
      return truncate((t.split("\n")[0] ?? "").trim(), 80);
    }
    case "status":
      return describeStatus(latest.payload);
    case "error":
      return `Error: ${describeError(latest.payload)}`;
    case "cross_check":
      return (latest.payload as { stage?: string } | null)?.stage === "plan"
        ? planCheckEventText(latest.payload, detail) : "Cross-check outcome unavailable";
    case "plan":
      return "Submitted a plan";
    case "plan_revising":
      return "Revising the plan";
    case "plan_feedback":
      return "Sent revision feedback";
    // PRD #88. Deliberately NOT the question text: this line is the header summary for a
    // whole lane, so it must stay one short phrase, and the text is untrusted
    // model output that would render here as a plain string outside the <Markdown> sink
    // the feed row uses.
    case "question":
      return "Asked you a question";
    case "answer":
      return "Received your answer";
    // PRD #35. Fixed strings, deliberately: this one-liner is the lane header's live
    // summary and the payload behind these two kinds is worker-authored, so the one
    // place that must not interpolate it is the line a user reads at a glance
    // without the surrounding row's context. The window, reset and attempt are on
    // the feed row itself, where they go through the closed lookup.
    case "limit_wait":
      // PRD #4320: a closed comparison against one fixed literal, never an interpolation.
      return (latest.payload as { rate_limit_type?: unknown } | null)?.rate_limit_type === PROVIDER_GATEWAY_LIMIT
        ? "Waiting on a provider gateway rate limit"
        : "Paused on a usage limit";
    case "limit_hit":
      return (latest.payload as { rate_limit_type?: unknown } | null)?.rate_limit_type === PROVIDER_GATEWAY_LIMIT
        ? "Hit a provider gateway rate limit"
        : "Hit a usage limit";
    // PRD #634: the worker acknowledged an operator scope directive and finalized the
    // committed slice at the ceiling. `text` is worker-authored; it renders here as a
    // plain escaped string child (same as the `status`/`text` cases above), truncated to
    // one lane-header phrase, with a fixed fallback when it is empty.
    case "steer_ack": {
      const t = (latest.payload as { text?: string } | null)?.text ?? "";
      return truncate(t.trim(), 80) || "Finalized at the scope ceiling";
    }
    // Issue #4201. Fixed phrases, like the limit_* cases: the lane header never carries the
    // user-authored token label.
    case "credential_switch":
      return isInPlaceSwitch(latest.payload) ? "Switched token in place" : "Switched token";
    case "credential_switch_uncertain":
      return "Paused: token switch unconfirmed";
    default:
      return "";
  }
}

// relativeTime renders an ISO instant as a coarse "time ago" for the block header
// (the absolute value lives in the element's title).
function relativeTime(iso: string, now: number): string {
  const t = new Date(iso).getTime();
  if (!Number.isFinite(t)) return "";
  const s = Math.max(0, Math.floor((now - t) / 1000));
  if (s < 60) return "just now";
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ago`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ago`;
  return `${Math.floor(h / 24)}d ago`;
}

// Keep the DOM bounded on very long runs: past the trigger, render only the most
// recent VISIBLE messages behind a "show earlier" expander (cap-and-expand). Untouched
// by the M2 follow-scroll refactor (PRD #95 N4).
const CAP_TRIGGER = 1000;
const CAP_VISIBLE = 500;

// The announced string is untrusted and unbounded, and aria-atomic re-reads the whole
// thing on every change — so cap it (PRD #38 M4 audit).
const ANNOUNCE_MAX = 200;

// Per-actor aggregates: how many messages, the newest one (for the one-liner) and the
// last activity instant (for the recency split).
interface ActorAgg {
  count: number;
  latest: RunMessage | undefined;
  lastMs: number;
}

// ── Lead context-window meter (PRD #516) ──────────────────────────────────────
// The molten "steel channel": window FILL (how full the lead's context window is —
// predicts autocompaction), DISTINCT from token SPEND (PhaseUsage). Lead lane only.
type LeadContext = { used: number; window: number; pct: number };
type ContextState = "cool" | "molten" | "near";

// Three ramp states keyed off the TRUE (unclamped) pct. `rawMaxTokens` is the
// autocompact window, so 100% is the compaction line and >=95% is near-compaction —
// pct >= 100 folds into `near` (it is >= 95). NOT a 90% tick (see PRD Decision 4).
function contextState(pct: number): ContextState {
  if (pct >= 95) return "near";
  if (pct >= 70) return "molten";
  return "cool";
}

// Fill gradient + glow per state. Cool steel stays quiet (no glow); molten warms with a
// brand glow; near-compaction saturates danger with a stronger glow. The near-state
// meniscus pulse is added at the call site so `prefers-reduced-motion` can neutralize it
// (index.css neutralizes `animate-pulse`).
const CONTEXT_FILL: Record<ContextState, string> = {
  cool: "bg-gradient-to-r from-edge-strong to-muted",
  molten:
    "bg-gradient-to-r from-brand to-brand-hover shadow-[0_0_8px_rgb(var(--brand)/0.55)]",
  near: "bg-gradient-to-r from-danger to-danger shadow-[0_0_10px_rgb(var(--danger)/0.75)]",
};
const CONTEXT_MENISCUS: Record<ContextState, string> = {
  cool: "bg-muted",
  molten: "bg-brand-hover shadow-[0_0_6px_rgb(var(--brand-hover)/0.8)]",
  near: "bg-danger shadow-[0_0_6px_rgb(var(--danger)/0.9)]",
};

// The visible bar width clamps to [0,100]; the LABEL always shows the true number, so a
// pct of 110 renders a full channel beside a "110%" label.
function contextBarWidth(pct: number): number {
  return Math.max(0, Math.min(100, pct));
}

function contextAriaLabel(ctx: LeadContext): string {
  return `lead context ${Math.round(ctx.pct)}% — ${formatTokens(ctx.used)}/${formatTokens(ctx.window)} tokens`;
}

// The lane-header meter: a machined near-black channel (track: --raised fill, --edge
// border, inset shadow) with a molten fill, a bright leading-edge meniscus cap, and a
// faint danger wash over the last band marking the 100% compaction line.
function ContextMeter({ ctx }: { ctx: LeadContext }) {
  const state = contextState(ctx.pct);
  const width = contextBarWidth(ctx.pct);
  return (
    <span
      role="meter"
      aria-label={contextAriaLabel(ctx)}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={width}
      aria-valuetext={`${Math.round(ctx.pct)}%`}
      data-testid="lead-context-meter"
      data-context-state={state}
      title={contextAriaLabel(ctx)}
      className="hidden shrink-0 items-center gap-1.5 sm:inline-flex"
    >
      <span className="relative h-1.5 w-20 overflow-hidden rounded-full border border-edge bg-raised shadow-[inset_0_1px_2px_rgb(0_0_0/0.6)]">
        {/* Compaction wash: a faint danger band over the last ~12% of the channel — the
            top of the channel IS the autocompact line. */}
        <span
          aria-hidden="true"
          className="absolute inset-y-0 right-0 w-[12%] rounded-r-full bg-danger/20"
        />
        {/* The molten fill. */}
        <span
          aria-hidden="true"
          data-testid="lead-context-meter-fill"
          className={cx("absolute inset-y-0 left-0 rounded-full", CONTEXT_FILL[state])}
          style={{ width: `${width}%` }}
        >
          {/* Bright leading-edge meniscus cap; slow pulse at near-compaction (reduced
              motion neutralizes animate-pulse → a steady full-width cap). */}
          <span
            aria-hidden="true"
            className={cx(
              "absolute inset-y-0 right-0 w-0.5 rounded-full",
              CONTEXT_MENISCUS[state],
              state === "near" && "animate-pulse",
            )}
          />
        </span>
      </span>
      <span className="text-[11px] tabular-nums text-muted">
        {Math.round(ctx.pct)}%
        <span className="ml-1 hidden text-[10px] text-faint md:inline">
          {formatTokens(ctx.used)}/{formatTokens(ctx.window)}
        </span>
      </span>
    </span>
  );
}

// The crew-chip rollup: the compact glance (there is no separate run-headline band).
// A tiny channel + `%`, sharing the ramp logic with the lane meter.
function ContextMicroMeter({ ctx }: { ctx: LeadContext }) {
  const state = contextState(ctx.pct);
  const width = contextBarWidth(ctx.pct);
  return (
    <span
      role="meter"
      aria-label={contextAriaLabel(ctx)}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={width}
      aria-valuetext={`${Math.round(ctx.pct)}%`}
      data-testid="lead-context-micrometer"
      data-context-state={state}
      title={contextAriaLabel(ctx)}
      className="inline-flex items-center gap-1"
    >
      <span className="relative h-1 w-7 overflow-hidden rounded-full border border-edge bg-raised">
        <span
          aria-hidden="true"
          data-testid="lead-context-micrometer-fill"
          className={cx("absolute inset-y-0 left-0 rounded-full", CONTEXT_FILL[state])}
          style={{ width: `${width}%` }}
        />
      </span>
      <span className="text-[10px] tabular-nums text-faint">{Math.round(ctx.pct)}%</span>
    </span>
  );
}

export function ActivityFeed({
  messages,
  run,
  runningLive,
  connected,
  terminal,
  phaseUsageBySeq,
  leadContext: leadContextProp,
  onFindingMutation,
}: {
  messages: RunMessage[];
  // The full run (PRD #95 M1 seam). M2 consumes it: the crew roster reads run.health /
  // run.status to derive each agent's state (Decision 2).
  run: Run;
  runningLive: boolean;
  connected: boolean;
  terminal: boolean;
  // PRD #40: per-result-frame token/cost deltas keyed by seq. Optional.
  phaseUsageBySeq?: Map<number, PhaseUsage>;
  onFindingMutation?: () => void;
  // PRD #516 / issue #553: the lead's live context-window fill. Three-state contract:
  //   `undefined` ⇒ the parent did NOT derive (standalone/tests) — fall back to deriving
  //                 it here from `messages` below.
  //   `null`      ⇒ the parent derived but there is no reading (RunView threads
  //                 `usage.leadContext ?? null`) — use undefined, do NOT re-derive.
  //   an object   ⇒ the reading the parent already computed (RunView threads it from the
  //                 same RunUsage object it built for phaseUsageBySeq, so the run view
  //                 derives once, not twice), so this component skips the O(n) re-derive.
  leadContext?: LeadContext | null;
}) {
  const [showAll, setShowAll] = useState(false);
  // Opt-in Follow (Decision 3), default OFF — replaces the old whole-pane auto-jump.
  // When on, each EXPANDED agent body tails its own bounded scroll region.
  const [followLive, setFollowLive] = useState(false);
  const [view, setView] = useState<ViewMode>(storedView);
  const reconnecting = useReconnectingBanner(connected);
  const now = useNow(30_000);
  const byAgent = view === "agent";

  const selectView = (next: ViewMode) => {
    setView(next);
    prefs.set(VIEW_KEY, next);
  };

  const presentationMessages = useMemo(() => messages.filter((m) => !isAccountingStatus(m) && !isProgressNote(m) && !isSummaryUsage(m) && !isUsageCheckpoint(m)), [messages]);
  const toolIndex = useMemo(() => buildToolIndex(presentationMessages), [presentationMessages]);

  const capped = presentationMessages.length > CAP_TRIGGER && !showAll;
  const hiddenCount = capped ? presentationMessages.length - CAP_VISIBLE : 0;
  // Select from the full loaded stream, before the presentation cap. A future
  // version or malformed payload cannot supersede the last valid draft.
  const latestDraftSeq = useMemo(() => {
    let latest: number | undefined;
    for (const msg of messages) {
      if (parseDraftPlanCapture(msg) && (latest === undefined || msg.seq > latest)) latest = msg.seq;
    }
    return latest;
  }, [messages]);
  const visible = (capped ? presentationMessages.slice(-CAP_VISIBLE) : presentationMessages).filter(
    (msg) => !parseDraftPlanCapture(msg) || msg.seq === latestDraftSeq,
  );
  const groups = useMemo(() => groupByAgent(visible), [visible]);
  const lanes = useMemo(() => groupByInstance(visible), [visible]);
  // PRD #516: the lead's live context-window fill (latest-wins, lead-only). Prefer the
  // value the parent already derived (RunView threads it from the same RunUsage object it
  // built for phaseUsageBySeq, so the run view derives once, not twice). Only when it is
  // absent do we derive here, off `messages` (not `visible`) so the CAP that hides old
  // rows never drops a still-current reading. Feeds the lead-lane meter + crew micro-meter.
  const leadContext = useMemo(
    () =>
      leadContextProp === undefined
        ? deriveRunUsage(messages).leadContext
        : (leadContextProp ?? undefined),
    [leadContextProp, messages],
  );

  // Per-agent aggregates for the crew roster: first-seen order, message count, newest
  // message (for the one-liner), and last-activity time (for the recency split).
  const crew = useMemo(() => {
    const order: string[] = [];
    const count = new Map<string, number>();
    const latest = new Map<string, RunMessage>();
    const lastMs = new Map<string, number>();
    for (const g of groups) {
      for (const mm of g.messages) {
        const a = mm.agent ?? LEAD;
        if (!count.has(a)) order.push(a);
        count.set(a, (count.get(a) ?? 0) + 1);
        const prev = latest.get(a);
        if (!prev || mm.seq > prev.seq) latest.set(a, mm);
        const t = new Date(mm.created_at).getTime();
        if (Number.isFinite(t)) lastMs.set(a, Math.max(lastMs.get(a) ?? 0, t));
      }
    }
    return { order, count, latest, lastMs };
  }, [groups]);

  // The same aggregates per LANE. Kept separate from `crew` rather than parameterised:
  // the two key spaces coexist (a view flip must not recompute the other's map), and
  // Timeline's roster is unchanged by this PRD.
  const laneAgg = useMemo(() => {
    const map = new Map<string, ActorAgg>();
    for (const l of lanes) {
      let latest: RunMessage | undefined;
      let lastMs = 0;
      for (const mm of l.messages) {
        if (!latest || mm.seq > latest.seq) latest = mm;
        const t = new Date(mm.created_at).getTime();
        if (Number.isFinite(t)) lastMs = Math.max(lastMs, t);
      }
      map.set(l.key, { count: l.messages.length, latest, lastMs });
    }
    return map;
  }, [lanes]);

  // The active speaker is the actor of the newest message while the run is live
  // (claimed/running). Drives the `working`/`stalled` dot AND the per-row live styling.
  // Under a gate the crew ladder makes everyone `waiting` regardless. Keyed by ROLE for
  // the Timeline roster and by LANE for the lane dots, so exactly one lane pulses even
  // when two invocations of one role are running.
  const newestMsg = visible.length ? visible[visible.length - 1] : undefined;
  const newestAgent = newestMsg ? (newestMsg.agent ?? LEAD) : undefined;
  const newestLane = newestMsg ? laneKeyOf(newestMsg) : undefined;
  const live =
    !terminal && (run.status === "running" || run.status === "claimed" || isRevisingRun(run));
  const liveSpeaker = live ? newestAgent : undefined;
  const liveLane = live ? newestLane : undefined;
  // activeAgent drives RunEventRow's running-tool spinner; keep it running-only (the
  // pre-v2 behavior) so a claimed-but-not-running run shows no spinner.
  const activeAgent = runningLive ? newestAgent : undefined;
  const activeLane = runningLive ? newestLane : undefined;

  // ── Collapse-by-default with a single-agent auto-expand escape (S5) ──
  // Default: collapsed. A multi-agent run (live OR finished) opens collapsed; only a
  // single-actor run auto-expands, since it is already one lane. "Expand all" is the
  // one-click escape for reading a done 8-agent run without death-by-clicks. A per-actor
  // override (user click) always wins; Expand all / Collapse all sets a bulk mode and
  // clears overrides.
  //
  // Overrides are keyed by the CURRENT view's actor key (lane key vs role name). The two
  // key spaces overlap only where a lane has no instance and is keyed by its role, which
  // is the case where carrying the choice across a view flip is the right answer anyway.
  const [overrides, setOverrides] = useState<Map<string, boolean>>(
    () => new Map(),
  );
  const [bulk, setBulk] = useState<"none" | "all" | "collapsed">("none");
  const actorKeys = byAgent ? lanes.map((l) => l.key) : crew.order;
  const countFor = (key: string): number =>
    byAgent ? (laneAgg.get(key)?.count ?? 0) : (crew.count.get(key) ?? 0);
  const autoExpand = actorKeys.length <= 1;
  const isExpanded = (key: string): boolean => {
    const o = overrides.get(key);
    if (o !== undefined) return o;
    if (bulk === "all") return true;
    if (bulk === "collapsed") return false;
    return autoExpand;
  };
  const toggleActor = (key: string) =>
    setOverrides((prev) => new Map(prev).set(key, !isExpanded(key)));
  const expandAll = () => {
    setBulk("all");
    setOverrides(new Map());
  };
  const collapseAll = () => {
    setBulk("collapsed");
    setOverrides(new Map());
  };
  // Both jump sites use getElementById, which takes a LITERAL id — so an actor key
  // is safe here however it is shaped. querySelector would parse the same string as
  // a CSS SELECTOR, and both key spaces are worker-supplied: a lane key is an SDK
  // `parent_tool_use_id` and a Timeline key is a `subagent_type` role name. A
  // metacharacter in either would make querySelector throw inside a click handler.
  // Safe by construction today, silently unsafe after a plausible "modernise this to
  // querySelector" refactor — hence the note rather than a runtime guard.
  const jumpTo = (key: string) => {
    setOverrides((prev) => new Map(prev).set(key, true));
    document
      .getElementById(`agent-anchor-${key}`)
      ?.scrollIntoView?.({ block: "start" });
  };
  const allExpanded = actorKeys.length > 0 && actorKeys.every(isExpanded);

  // ── `+N` unseen-while-collapsed pill (a genuine rewrite, N4) ──────────────────
  // Per actor, the count of messages that arrived while it was COLLAPSED. Seen baselines
  // are held in a ref, synced after render: an actor is "caught up" to its current count
  // while EXPANDED (so reopening clears the pill) and on first sight (a freshly-appeared
  // collapsed actor starts at 0, then accrues).
  const seenRef = useRef<Map<string, number>>(new Map());
  useEffect(() => {
    const seen = seenRef.current;
    for (const key of actorKeys) {
      const cur = countFor(key);
      if (!seen.has(key) || isExpanded(key)) seen.set(key, cur);
    }
  });
  const unseenFor = (key: string): number => {
    if (isExpanded(key)) return 0;
    const seen = seenRef.current.get(key);
    if (seen === undefined) return 0;
    return Math.max(0, countFor(key) - seen);
  };

  // ── Conditional role rollup (Decision 5) ──────────────────────────────────────
  // One chip per ROLE, not per instance: a summary tier the per-instance lanes cannot
  // provide. It appears ONLY when a role is doubled or the lanes overflow the glance —
  // otherwise the collapsed lanes are the roster and there is no strip at all.
  const roles = useMemo(() => {
    const order: string[] = [];
    const count = new Map<string, number>();
    for (const l of lanes) {
      if (!count.has(l.role)) order.push(l.role);
      count.set(l.role, (count.get(l.role) ?? 0) + 1);
    }
    return { order, count };
  }, [lanes]);
  const showRollup =
    lanes.length > GLANCE_LANES ||
    roles.order.some((r) => (roles.count.get(r) ?? 0) >= 2);
  const worstStateFor = (role: string): CrewState => {
    let worst: CrewState = "done";
    for (const l of lanes) {
      if (l.role !== role) continue;
      const s = crewStateFor(
        run,
        l.key,
        liveLane,
        laneAgg.get(l.key)?.lastMs ?? 0,
        now,
      );
      if (STATE_PRIORITY[s] < STATE_PRIORITY[worst]) worst = s;
    }
    return worst;
  };
  // Chips render ATTENTION-FIRST, not first-seen: the worst state sorts to the front so
  // "the one stalled tester is the first thing you see" (the mockup's caption). Only the
  // POSITION was diverging — the dot colour was already worst-state-wins. Ties keep
  // first-seen order, so the strip does not reshuffle for equal-priority roles.
  const rolesByAttention = useMemo(
    () =>
      roles.order
        .map((role, seen) => ({ role, seen, state: worstStateFor(role) }))
        .sort(
          (a, b) =>
            STATE_PRIORITY[a.state] - STATE_PRIORITY[b.state] ||
            a.seen - b.seen,
        ),
    // worstStateFor closes over lanes/liveLane/laneAgg/now, so every input is listed.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [roles, lanes, liveLane, laneAgg, now, run],
  );
  const jumpToRole = (role: string) => {
    const hits = lanes.filter((l) => l.role === role);
    if (hits.length === 0) return;
    setOverrides((prev) => {
      const next = new Map(prev);
      for (const l of hits) next.set(l.key, true);
      return next;
    });
    // Literal id, not a selector — see the note on jumpTo above.
    document
      .getElementById(`agent-anchor-${hits[0].key}`)
      ?.scrollIntoView?.({ block: "start" });
  };

  const visibleToolUseIds = useMemo(() => {
    const ids = new Set<string>();
    for (const m of visible) {
      if (m.kind === "tool_use") {
        const id = (m.payload as { id?: string } | null)?.id;
        if (id) ids.add(id);
      }
    }
    return ids;
  }, [visible]);

  // One polite live region carries only MEANINGFUL narration (Decision 8): a handoff,
  // agent started/finished, a plan, an error, or the run finishing — never a per-tool
  // frame. Unchanged from PRD #38: it narrates the ROLE, never a `toolu_*` lane key,
  // which no screen-reader user could act on.
  const [announcement, setAnnouncement] = useState("");
  const announcedRef = useRef({
    agent: undefined as string | undefined,
    seq: 0,
    terminal: false,
    planCheckText: "",
  });
  useEffect(() => {
    const seen = announcedRef.current;
    let next: string | null = null;

    if (activeAgent && activeAgent !== seen.agent)
      next = `${activeAgent} is now active`;
    seen.agent = activeAgent;

    let meaningful: RunMessage | undefined;
    for (const mm of presentationMessages) {
      if (
        mm.kind === "status" ||
        mm.kind === "error" ||
        mm.kind === "plan" ||
        (mm.kind === "cross_check" && (mm.payload as { stage?: string } | null)?.stage === "plan") ||
        mm.kind === "plan_revising" ||
        mm.kind === "plan_feedback" ||
        // PRD #35: a park is exactly the event this region exists for — the run goes
        // quiet for hours and nothing else on the page says why at the moment it
        // happens. A sighted user gets the warn-toned row; without this a screen
        // reader gets silence.
        mm.kind === "limit_wait" ||
        mm.kind === "limit_hit" ||
        // PRD #634: a scope-cap finalization is the quiet, consequential peer of a
        // usage-limit park — the run stops taking new milestones and nothing else on
        // the page says so at the moment it happens. Announce it so a screen-reader
        // user is not left in silence at the cap.
        mm.kind === "steer_ack" ||
        // Issue #4201: an unconfirmed token switch parks the run for its owner; announce it
        // like a usage-limit park.
        mm.kind === "credential_switch_uncertain"
      )
        meaningful = mm;
    }
    const planCheckText = meaningful?.kind === "cross_check"
      ? planCheckEventText(meaningful.payload, run.plan_cross_check_summary) : "";
    if (meaningful && (meaningful.seq !== seen.seq ||
        (planCheckText !== "" && planCheckText !== seen.planCheckText))) {
      seen.planCheckText = planCheckText;
      seen.seq = meaningful.seq;
      next =
        meaningful.kind === "cross_check"
          ? planCheckEventText(meaningful.payload, run.plan_cross_check_summary)
          : meaningful.kind === "error"
          ? `Error: ${describeError(meaningful.payload)}`
          : meaningful.kind === "plan"
            ? "Plan submitted, awaiting approval"
            : meaningful.kind === "plan_revising"
              ? "Revising the plan"
              : meaningful.kind === "plan_feedback"
                ? "Revision feedback sent"
                : // Fixed strings for the same reason agentOneLiner uses them: the
                  // payload is worker-authored and this is announced, not read in
                  // context. Announcing the reset time would also be wrong here —
                  // the region fires once, at the park, and the run view's countdown
                  // is the surface that stays true as the clock moves.
                  meaningful.kind === "limit_wait"
                  ? (meaningful.payload as { rate_limit_type?: unknown } | null)?.rate_limit_type === PROVIDER_GATEWAY_LIMIT
                    ? "Run waiting on a provider gateway rate limit"
                    : `Run paused on ${usageLimitPhrase(run.harness)}`
                  : meaningful.kind === "limit_hit"
                    ? (meaningful.payload as { rate_limit_type?: unknown } | null)?.rate_limit_type === PROVIDER_GATEWAY_LIMIT
                      ? "Run hit a provider gateway rate limit"
                      : `Run hit ${usageLimitPhrase(run.harness)}`
                    : // Fixed phrase, matching the limit_* treatment: the steer_ack
                      // payload is worker-authored, and this is read aloud out of
                      // context, so it interpolates nothing from the payload.
                      meaningful.kind === "steer_ack"
                      ? "Run finalized at the operator scope ceiling"
                      : meaningful.kind === "credential_switch_uncertain"
                        ? "Run paused: the token switch could not be confirmed"
                        : describeStatus(meaningful.payload);
    }

    if (terminal && !seen.terminal) next = "Run finished";
    seen.terminal = terminal;

    if (next !== null) setAnnouncement(truncate(next, ANNOUNCE_MAX));
  }, [presentationMessages, activeAgent, terminal, run.plan_cross_check_summary, run.harness]);

  const anchored = new Set<string>();

  return (
    <div className="space-y-2">
      <div aria-live="polite" aria-atomic="true" className="sr-only">
        {announcement}
      </div>

      {/* flex-wrap (E1): this cluster is ~440px of fixed-width controls, so on a narrow
          viewport it used to push the whole page sideways rather than wrap. Wrapping
          is inert from 640px up, where it has always fit on one line. */}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-xs font-semibold uppercase tracking-wider text-faint">
          Activity
        </h2>
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          {/* By agent / Timeline (Decision 2). By-agent groups an invocation's whole
              contribution into one lane; Timeline is the raw chronological stream. */}
          <div
            role="group"
            aria-label="Activity view"
            className="inline-flex overflow-hidden rounded-lg border border-edge text-xs"
          >
            {(["agent", "timeline"] as const).map((v) => (
              <button
                key={v}
                type="button"
                onClick={() => selectView(v)}
                aria-pressed={view === v}
                className={cx(
                  "px-2.5 py-1 transition-colors",
                  v === "timeline" && "border-l border-edge",
                  view === v
                    ? "bg-raised font-medium text-fg"
                    : "text-muted hover:bg-raised/60",
                )}
              >
                {v === "agent" ? "By agent" : "Timeline"}
              </button>
            ))}
          </div>
          {actorKeys.length > 1 && (
            <button
              type="button"
              onClick={allExpanded ? collapseAll : expandAll}
              className="text-xs text-muted hover:text-fg"
            >
              {allExpanded ? "Collapse all" : "Expand all"}
            </button>
          )}
          {/* Follow live — opt-in, default off (Decision 3). Replaces the whole-pane yank. */}
          <label className="inline-flex cursor-pointer items-center gap-1.5 text-xs text-muted">
            <input
              type="checkbox"
              checked={followLive}
              onChange={(e) => setFollowLive(e.target.checked)}
              className="h-3 w-3 accent-brand"
            />
            Follow live
          </label>
          <span className="text-xs text-muted">{presentationMessages.length} messages</span>
        </div>
      </div>

      {actorKeys.length === 0 ? (
        !terminal && (
          <p className="rounded-lg border border-edge bg-ink/40 inset-panel px-3 py-2 text-xs text-muted">
            Waiting for the first agent…
          </p>
        )
      ) : byAgent ? (
        // Small By-agent crew: NO strip. Every collapsed lane already carries name + dot
        // + state, so a roster beside it would re-render the lane list (Decision 5).
        showRollup && (
          <div
            aria-label="Crew"
            className="flex flex-wrap items-center gap-1.5"
          >
            {rolesByAttention.map(({ role: r, state }) => {
              const n = roles.count.get(r) ?? 0;
              return (
                <button
                  key={r}
                  type="button"
                  onClick={() => jumpToRole(r)}
                  aria-label={`Jump to ${r} activity (${n} ${n === 1 ? "instance" : "instances"}, ${state})`}
                  title={`${r} ×${n}: ${state}`}
                  className={cx(
                    "inline-flex items-center gap-1.5 rounded-full border border-edge bg-raised px-2.5 py-0.5 text-xs hover:border-edge-strong",
                    CREW_TONE[state],
                  )}
                >
                  <span
                    aria-hidden="true"
                    className={cx(
                      "h-1.5 w-1.5 rounded-full bg-current",
                      state === "working" && "animate-pulse",
                    )}
                  />
                  <span className="font-medium text-fg">{r}</span>
                  {n > 1 && (
                    <span className="tabular-nums text-faint">×{n}</span>
                  )}
                  <span className="text-[11px] uppercase tracking-wide opacity-80">
                    {state}
                  </span>
                  {/* PRD #516: the lead's context-fill glance rides ONLY the lead chip. */}
                  {r === LEAD && leadContext && <ContextMicroMeter ctx={leadContext} />}
                </button>
              );
            })}
          </div>
        )
      ) : (
        // Timeline view keeps the PRD #95 jump strip: in a scattered chronological stream
        // a fixed status + jump strip is still the best navigation aid.
        <div aria-label="Crew" className="flex flex-wrap gap-1.5">
          {crew.order.map((a) => {
            const state = crewStateFor(
              run,
              a,
              liveSpeaker,
              crew.lastMs.get(a) ?? 0,
              now,
            );
            return (
              <button
                key={a}
                type="button"
                onClick={() => jumpTo(a)}
                aria-label={`Jump to ${a} activity (${state})`}
                title={`${a}: ${state}`}
                className={cx(
                  "inline-flex items-center gap-1.5 rounded-full border border-edge bg-raised px-2.5 py-0.5 text-xs hover:border-edge-strong",
                  CREW_TONE[state],
                )}
              >
                <span
                  aria-hidden="true"
                  className={cx(
                    "h-1.5 w-1.5 rounded-full bg-current",
                    state === "working" && "animate-pulse",
                  )}
                />
                <span className="font-medium text-fg">{a}</span>
                <span className="text-[11px] uppercase tracking-wide opacity-80">
                  {state}
                </span>
              </button>
            );
          })}
        </div>
      )}

      {reconnecting && (
        <div className="rounded-md border border-warn/40 bg-warn/10 px-3 py-1.5 text-xs text-warn">
          Reconnecting… live updates are paused.
        </div>
      )}

      {actorKeys.length === 0 ? (
        <p className="py-6 text-center text-sm text-muted">
          {terminal
            ? "No messages were recorded for this run."
            : "Waiting for the agent…"}
        </p>
      ) : (
        <div
          role="log"
          // role="log" implies aria-live="polite"; force it OFF so tool frames are not
          // announced. Meaningful transitions route through the sr-only region above.
          aria-live="off"
          aria-label="Run activity"
          className="space-y-3 rounded-lg border border-edge bg-ink/60 console p-3"
        >
          {capped && (
            <button
              type="button"
              onClick={() => setShowAll(true)}
              className="w-full rounded-md border border-edge bg-raised px-3 py-1.5 text-xs text-muted hover:text-fg"
            >
              Show {hiddenCount} earlier messages
            </button>
          )}
          {byAgent
            ? lanes.map((l) => (
                <AgentBlock
                  harness={run.harness}
                  key={l.key}
                  anchorId={`agent-anchor-${l.key}`}
                  bodyId={`agent-body-${l.messages[0]?.seq ?? 0}`}
                  agent={l.role}
                  label={laneLabelText(l.label)}
                  messages={l.messages}
                  lastActivity={
                    laneAgg.get(l.key)?.latest?.created_at ?? l.startedAt
                  }
                  state={crewStateFor(
                    run,
                    l.key,
                    liveLane,
                    laneAgg.get(l.key)?.lastMs ?? 0,
                    now,
                  )}
                  live={l.key === activeLane}
                  expanded={isExpanded(l.key)}
                  followLive={followLive}
                  // The one-liner and the +N pill live on the LANE, not on an agent's
                  // first block: that first-block-only rule is exactly what made every
                  // repeat bar a near-empty label (Problem 1), and a lane has no repeats.
                  oneLiner={agentOneLiner(laneAgg.get(l.key)?.latest, run.plan_cross_check_summary)}
                  unseen={unseenFor(l.key)}
                  onToggle={() => toggleActor(l.key)}
                  now={now}
                  toolIndex={toolIndex}
                  visibleToolUseIds={visibleToolUseIds}
                  phaseUsageBySeq={phaseUsageBySeq}
                  onFindingMutation={onFindingMutation}
                  planCheckDetail={run.plan_cross_check_summary}
                  // PRD #516: the context-window meter rides the LEAD lane only. The lead
                  // lane is the one whose key is LEAD (null instance + null/"lead" agent);
                  // a repo-shipped `lead.md` subagent has a real instance id → its key is
                  // that id, so it never matches and never draws a meter.
                  leadContext={l.key === LEAD ? leadContext : undefined}
                />
              ))
            : groups.map((g, i) => {
                const firstSeq = g.messages[0]?.seq ?? i;
                const firstBlock = !anchored.has(g.agent);
                if (firstBlock) anchored.add(g.agent);
                return (
                  <AgentBlock
                    harness={run.harness}
                    key={`${g.agent}-${firstSeq}`}
                    anchorId={
                      firstBlock ? `agent-anchor-${g.agent}` : undefined
                    }
                    bodyId={`agent-body-${firstSeq}`}
                    agent={g.agent}
                    messages={g.messages}
                    lastActivity={
                      g.messages[g.messages.length - 1]?.created_at ??
                      g.startedAt
                    }
                    live={g.agent === activeAgent}
                    expanded={isExpanded(g.agent)}
                    followLive={followLive}
                    oneLiner={
                      firstBlock ? agentOneLiner(crew.latest.get(g.agent), run.plan_cross_check_summary) : ""
                    }
                    unseen={firstBlock ? unseenFor(g.agent) : 0}
                    onToggle={() => toggleActor(g.agent)}
                    now={now}
                    toolIndex={toolIndex}
                    visibleToolUseIds={visibleToolUseIds}
                    phaseUsageBySeq={phaseUsageBySeq}
                    onFindingMutation={onFindingMutation}
                  planCheckDetail={run.plan_cross_check_summary}
                  />
                );
              })}
        </div>
      )}
    </div>
  );
}

function AgentBlock({
  harness,
  agent,
  label,
  messages,
  lastActivity,
  state,
  live,
  expanded,
  followLive,
  oneLiner,
  unseen,
  onToggle,
  now,
  anchorId,
  bodyId,
  toolIndex,
  visibleToolUseIds,
  phaseUsageBySeq,
  leadContext,
  planCheckDetail,
  onFindingMutation,
}: {
  planCheckDetail?: PlanCrossCheckSummary;
  harness?: string;
  agent: string;
  // The lane's task label, ALREADY clamped by laneLabelText: model-authored text
  // rendered plain, never through <Markdown> (Decision 7). Empty ⇒ no `· task` suffix.
  label?: string;
  messages: RunMessage[];
  // The lane's LAST-activity instant (its most recent message's created_at), NOT its
  // open time — the header timestamp reads "when did this actor last do something", so a
  // lane active a while ago but quiet now ages, while one still emitting reads fresh.
  lastActivity: string;
  // Per-lane state dot + word (Decision 3/4), so a COLLAPSED lane still shows whether
  // that actor is live. Absent in Timeline view, where the roster strip carries the dots
  // exactly as it did before this PRD.
  state?: CrewState;
  live: boolean;
  expanded: boolean;
  followLive: boolean;
  oneLiner: string;
  unseen: number;
  onToggle: () => void;
  now: number;
  anchorId?: string;
  bodyId: string;
  toolIndex: ReturnType<typeof buildToolIndex>;
  visibleToolUseIds: Set<string>;
  phaseUsageBySeq?: Map<number, PhaseUsage>;
  onFindingMutation?: () => void;
  // PRD #516: the lead's context-window fill. Set ONLY on the lead lane (undefined on
  // every subagent lane), so the header meter renders lead-only by construction.
  leadContext?: LeadContext;
}) {
  // Accent is keyed on the ROLE, not the lane, so two parallel coders read as one role
  // in two lanes rather than two unrelated colours.
  const accent = agentAccent(agent);
  // The dot's tooltip reinforces the colour (Decision 4) — there is deliberately NO
  // standing legend, because the state word beside every dot already IS the label.
  const name = label ? `${agent} · ${label}` : agent;
  // Tail this expanded body to its bottom on append, but ONLY while Follow live is on
  // (Decision 3). With Follow off, an append never moves the viewport.
  const bodyRef = useTailOnAppend(messages.length, followLive && expanded);

  // Build the body as a flow of full-width rows with any RUN of consecutive rail-kind
  // rows (tool_use, thinking, orphan tool_result) gathered into ONE bordered rail.
  const rows: ReactNode[] = [];
  let rail: ReactNode[] = [];
  let railSeq = 0;
  const flushRail = () => {
    if (rail.length === 0) return;
    rows.push(
      <div
        key={`rail-${railSeq}`}
        className="space-y-2 border-l border-tool-rail/70 pl-3"
      >
        {rail}
      </div>,
    );
    rail = [];
  };
  for (const m of messages) {
    if (isEmptyText(m)) continue;
    if (m.kind === "tool_result") {
      const useId = (m.payload as { tool_use_id?: string } | null)?.tool_use_id;
      if (useId && visibleToolUseIds.has(useId)) continue;
      if (rail.length === 0) railSeq = m.seq;
      rail.push(<RunEventRow harness={harness} key={m.seq} msg={m} live={live} />);
      continue;
    }
    if (m.kind === "tool_use" || m.kind === "thinking") {
      const result =
        m.kind === "tool_use"
          ? toolIndex.resultByUseId.get(
              (m.payload as { id?: string } | null)?.id ?? "",
            )
          : undefined;
      if (rail.length === 0) railSeq = m.seq;
      rail.push(
        <RunEventRow harness={harness} key={m.seq} msg={m} result={result} live={live} />,
      );
      continue;
    }
    flushRail();
    rows.push(
      <RunEventRow
        harness={harness}
        key={m.seq}
        msg={m}
        live={live}
        planCheckDetail={planCheckDetail}
        phaseUsage={phaseUsageBySeq?.get(m.seq)}
        onFindingMutation={onFindingMutation}
      />,
    );
  }
  flushRail();

  return (
    <div
      id={anchorId}
      className={cx(
        "rounded-lg border-l-2 bg-surface/60 py-3 pl-3 pr-3",
        accent,
      )}
    >
      <div className={cx("flex items-center gap-2", expanded && "mb-2")}>
        <button
          type="button"
          onClick={onToggle}
          aria-expanded={expanded}
          aria-controls={bodyId}
          aria-label={`${expanded ? "Collapse" : "Expand"} ${name} activity`}
          className="-ml-1 inline-flex h-6 w-6 shrink-0 items-center justify-center rounded text-muted transition-colors hover:bg-raised/60 hover:text-fg"
        >
          <span
            aria-hidden="true"
            className={cx(
              "inline-flex transition-transform",
              expanded && "rotate-90",
            )}
          >
            <ChevronRightIcon />
          </span>
        </button>
        {state && (
          <span
            title={`${name}: ${state}`}
            className={cx(
              "inline-flex shrink-0 items-center",
              CREW_TONE[state],
            )}
          >
            <span
              aria-hidden="true"
              className={cx(
                "h-1.5 w-1.5 rounded-full bg-current",
                state === "working" && "animate-pulse",
              )}
            />
          </span>
        )}
        <span
          className={cx(
            "max-w-[40%] shrink-0 truncate text-sm font-semibold",
            accent.split(" ")[0],
          )}
        >
          {agent}
        </span>
        {label && (
          // min-w-0 + truncate, NOT shrink-0 (E1): a 48-code-unit mono label is ~300px,
          // so as a fixed item it alone overflowed a 390px viewport.
          //
          // But shrinkable is not enough — it must shrink SLOWER than the one-liner
          // beside it. With both at the default flex-shrink:1 they yield at the same
          // rate and the label loses: at 390px it rendered 11px of an 86px `· web gate
          // UX`, i.e. ZERO characters, so two same-role lanes stopped being tellable
          // apart — the one thing this PRD exists to deliver. The label is the lane's
          // IDENTITY; the one-liner is detail about what it is doing right now. When
          // space runs out, detail yields first. Hence shrink-[20] on the one-liner
          // below rather than anything on the label.
          <span className="min-w-0 truncate font-mono text-[11px] text-faint">
            <span aria-hidden="true">· </span>
            {label}
          </span>
        )}
        {/* The live one-liner updates IN PLACE (no scroll) — the thing you read instead
            of expanding the log. On a lane it shows the lane's newest message.
            shrink-[20] (E1 follow-up): it yields ~20x faster than the label, which is
            what keeps the lane identifiable at phone widths and also restores full
            labels at 640-768 where the equal-rate version had started truncating. */}
        {/* Hidden below `sm` ONLY when the lane has a label (E1, third pass). Once the
            one-liner has yielded to the label it usually resolves to exactly 0px, which
            reads cleanly — but when the flex math lands it between ~1 and ~15px,
            `truncate` clips MID-GLYPH and leaves a single orphan mark floating between
            the label and the state word, which reads as a rendering artifact rather
            than as truncation. MEASURED slivers: 4/56px, 14/94px, and 2/181px rendering
            a bare `¡`. Confined to the 390–560 band in these fixtures, but it is not
            width-specific in principle — it is whatever width lands a given lane there.
            The condition is load-bearing: an UNLABELLED lane's one-liner is its only
            content and nothing competes with it, so hiding that one would remove real
            information. Same rule as the pill, one layer further: below `sm` a LABELLED
            lane shows identity and state, and detail is one tap away. */}
        {oneLiner && (
          <span
            className={cx(
              "min-w-0 shrink-[20] truncate text-xs text-muted",
              label && "hidden sm:inline",
            )}
          >
            {oneLiner}
          </span>
        )}
        {state && (
          <span
            className={cx(
              "shrink-0 text-[11px] uppercase tracking-wide",
              CREW_TONE[state],
            )}
          >
            {state}
          </span>
        )}
        {!expanded && unseen > 0 && (
          // Hidden below `sm` (E1 follow-up). The pill is shrink-0, as are the state
          // word and the timestamp, so on a LIVE run at 390px it takes the last of the
          // space the one-liner has already given up and the label starves again:
          // MEASURED mid-flight, the label averaged 23px (min 19) of the 166px it
          // needed — zero characters — against 46px with no pill. Seeded fixtures have
          // no unseen counts, so this configuration only reproduces on a live run and
          // every earlier 390px number was the BEST case.
          //
          // Same principle as the shrink priority above, one layer out: the pill is a
          // "there is more here" nudge, and it is redundant on a phone where the lane
          // is a tap away — the label is the lane's identity and cannot be recovered by
          // tapping. Detail yields before identity.
          <span
            title={`${unseen} new since you last looked`}
            className="hidden shrink-0 rounded-full bg-brand/15 px-1.5 py-0.5 text-[10px] font-medium text-brand sm:inline-flex"
          >
            +{unseen}
          </span>
        )}
        {/* Right-aligned group: the lead-lane context meter rides just left of the
            timestamp (PRD #516). ml-auto on the wrapper packs both to the far right. */}
        <span className="ml-auto flex shrink-0 items-center gap-2">
          {leadContext && <ContextMeter ctx={leadContext} />}
          <span
            className="shrink-0 text-[11px] tabular-nums text-faint"
            title={lastActivity}
          >
            {relativeTime(lastActivity, now)}
          </span>
        </span>
      </div>
      <div
        id={bodyId}
        ref={bodyRef}
        hidden={!expanded}
        className="max-h-[45vh] space-y-2 overflow-auto [overscroll-behavior:contain]"
      >
        {rows}
      </div>
    </div>
  );
}
