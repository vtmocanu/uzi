// PRD #1171 (M3, milestone 3) — the Codex run-harness core.
//
// This is the `RunHarness` for `kind:"codex"`: it integrates the M1/M2 units
// (the immutable per-run {@link ExecutionRegistry}, the isolated launch primitive,
// the app-server JSON-RPC {@link CodexTransport}, the fail-closed
// {@link CodexCallbackBroker} and the deterministic {@link renderCodexRun}) into a
// working per-turn stream. It decodes each raw app-server frame into EXACTLY ONE
// neutral {@link HarnessEvent} per the accepted event/error authority
// (e2e/codex-m0/harness-contract.md §"Event, reducer and error authority") and it
// routes every server→client tool-call request to the broker.
//
// FULLY UNIT-TESTABLE, NO REAL CODEX: every external effect is an INJECTED SEAM.
//   - `launchRoot(spec)` reserves+launches a provider supervisor root and returns an
//     in-memory {@link CodexTransport}; production wires `launchCodexRoot` + a
//     `CodexRootHandle`→transport adapter, tests inject a fake returning a scripted
//     in-memory transport. The harness RESERVES the launch in the registry before the
//     call and REGISTERS the returned root after it.
//   - `broker` is the sole callback authority; the harness never authorizes an effect
//     itself. It routes each `item/tool/call` to `broker.handleToolCall(...)` and only
//     replies (via `transport.respond`) AFTER the broker settles.
//   - `render` (default {@link renderCodexRun}) resolves the model/effort/prompt and the
//     per-role grants; the harness uses it to configure the thread/turn.
//   - `sessionInspect` backs {@link inspectSession}.
//
// SECURITY: pinned app-server auth receives the provider credential only through its
// private construction input and exchanges it on the initialize/login/refresh transport
// lane. The transitional env credential path is mutually exclusive. Neither path exposes
// auth to a thread/turn param, model callback broker, tool result or log line. This module
// NEVER logs raw frames, tokens or bodies.
//
// EVENT DECODE (app-server frame → neutral event), authoritative rules 1/3/8/9:
//   thread/started            → `initialized` (the model-bearing init; carries the
//                               configured model, distinct from a bare turn-start)
//   turn/started              → `activity`
//   item/completed (agent msg)→ `frame` (text/thinking items + call-basis usage + model)
//   item/* (deltas, other)    → `activity`  (Codex item updates are activity)
//   item/tool/call (id-bearing)→ intercepted: broker route + `transport.respond`; a DENIED,
//                               non-signal, delegation or child/foreign/stale call is yielded
//                               as `activity` (NOT a frame), while an ACCEPTED ROOT SIGNAL call
//                               (submit_plan/signal_done/checkpoint/progress/questions) ALSO
//                               yields a main-origin `frame` carrying the scanned `signals` so
//                               the run-lane reducer folds them (the model reply is unchanged).
//                               An ACTIVE-TURN non-signal, non-delegation root call is ALSO
//                               projected (issue #1583) as a lead tool started/finished frame
//                               pair, queued on the turn's outbox and drained ahead of its
//                               `activity`. An active-turn DELEGATION is projected as a lead
//                               "Agent" dispatch/completion pair around its child's
//                               subagent-origin frames (bindChildDispatch / emitChildFrame)
//   auth refresh request      → narrow auth owner (never broker), then `activity`
//   other server→client req   → fail-closed JSON-RPC method error, then `activity`
//   turn/completed            → `turn_finished` (decoded terminal; success/failed by
//                               status), then the iterator closes
// ERROR PRECEDENCE (run-lane, rule 9): a local watchdog/cancel (the owner's aborted
// `request.signal`) ends the stream first; a transport/iterator throw propagates next; a
// terminal provider failure is represented ONCE as `turn_finished` data and NEVER also
// thrown; a clean EOF with no terminal is Codex's own unexpected-EOF → a `protocol`
// {@link CodexHarnessError} throw (Claude's clean-EOF `exhausted` is unaffected).

import { randomUUID } from "node:crypto";
import { renderCodexRun } from "./render.js";
import { CATALOG_PROBE_LIMIT, parseCatalogEntry, type CodexCatalogEntry } from "./catalog-probe.js";

export type { CodexCatalogEntry } from "./catalog-probe.js";
import { CodexRateLimitObserver } from "./rate-limits.js";
import { LimitReachedError } from "../limit.js";
import { PROVIDER_GATEWAY_LIMIT, providerEntryEffortDecision, type SdkEffortDecision } from "../provider-binding.js";
import { PhaseSwitchUnverifiedError } from "../phase-switch-unverified.js";
import { buildCodexDynamicTools } from "./dynamic-tools.js";
import { DRAFT_PLAN_ACK } from "../draft-plan.js";
import { emptyCounts, sanitizeText } from "../sanitize.js";
import { CODEX_DELEGATE_TOOLS, CODEX_SIGNAL_TOOLS, canonicalizeCodexToolName, delegationTaskInput } from "./broker.js";
import {
  CodexTurnFailedError,
  formatCodexClassification,
  isCodexProviderGatewayLimit,
  normalizeCodexErrorInfo,
  normalizeCodexStatus,
  normalizeCodexTerminalErrors,
  normalizeCodexUsage,
  pickCodexClassification,
  type CodexErrorClassification,
} from "./terminal-normalize.js";
import { CodexUsageAccountant, deriveCodexRunCost, type CodexUsageDiagnostic } from "./token-accounting.js";
import {
  childProjectedId,
  newProjectionNonce,
  projectedId,
  projectLabel,
  projectOutputValue,
  projectText,
  projectToolInput,
  projectToolName,
  projectToolOutput,
  type ProjectionScrub,
} from "./projection.js";

import { evidencesModelProcessing } from "../harness.js";
import { decodeObservedModel, mapObservedEffort } from "../runtime-observation.js";
import type { Logger } from "../log.js";
import type {
  BoundaryRequest,
  ChildQuiescence,
  HarnessContext,
  HarnessAttribution,
  HarnessEffort,
  HarnessError,
  HarnessEvent,
  HarnessItem,
  HarnessTerminal,
  HarnessThrownFailure,
  HarnessTurn,
  HarnessUsage,
  ProcessReap,
  ProviderModelEffort,
  RunHarness,
  RunTurnRequest,
  RuntimeConfigObservation,
  SessionPresence,
  ToolDisposal,
  TurnSignals,
} from "../harness.js";
import {
  admitPolicyTurn,
  isPolicyRefusalTag,
  PolicyContinuationRejected,
  ProviderPolicyRefusal,
  validatePolicyRefusal,
} from "../provider-policy-refusal.js";
import type { CallbackResult, CodexCallbackBroker } from "./broker.js";
import { CODEX_PROVIDER_FIRST_RESPONSE_MS, codexInitialResponseWait, codexConnectionBudget, type CodexAuthSuspensionLease, type CodexAppServerAuthMode, type CodexAppServerAuthSession } from "./appserver-auth.js";
import type { ExecutionRegistry, RegisteredRoot } from "./registry.js";
import { CodexTransportError, isProviderTurnMethod, type CodexNotification, type CodexTransport } from "./transport.js";
import { assertResidueQuarantineOpen } from "../residue-quarantine.js";
import type { RenderedCodexRun } from "./render.js";
import { DISPATCH_OPEN_AT_TURN_END, DISPATCH_STOPPED, DISPATCH_STREAM_FAILED } from "./dispatch-diagnostics.js";

// --- typed harness error ------------------------------------------------------

/**
 * A neutral, typed error carrying a reusable {@link HarnessError}, mirroring
 * `CodexTransportError`. The harness throws one only for its OWN classifications —
 * chiefly the Codex-specific unexpected-EOF `protocol` throw and setup/protocol
 * violations — so a caller inspects `.failure.category` rather than a message.
 */
export class CodexHarnessError extends Error {
  readonly failure: HarnessError;
  constructor(failure: HarnessError) {
    super(failure.message);
    this.name = "CodexHarnessError";
    this.failure = failure;
  }
}

/** A rejected thread/resume, with no provider response content exposed to callers. */
export class CodexResumeError extends Error {
  constructor() {
    super("codex thread/resume failed");
    this.name = "CodexResumeError";
  }
}

// --- construction inputs / seams ---------------------------------------------

/** The FIXED provider the run points Codex at. In production these are immutable
 *  launcher-fixed values (endpoint/name/envKey/model); the credential is separate. */
export interface CodexProviderConfig {
  readonly name: string;
  readonly baseUrl: string;
  readonly envKey: string;
  readonly model: string;
}

/** The spec the harness builds and hands to {@link CodexHarnessOptions.launchRoot}. It
 *  carries only trusted, launcher-fixed values plus the per-run home/workspace. Managed
 *  app-server auth keeps the credential out of this shape; the optional legacy
 *  transitional credential remains private and never becomes model-visible. */
export interface CodexLaunchRootSpec {
  readonly codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa;
  readonly kind: "provider";
  readonly providerBinding?: import("../protocol.js").ClaimCodexProviderBinding;
  readonly provider: CodexProviderConfig;
  readonly model: string;
  /** The canonical project / launch cwd (provisioned untrusted). */
  readonly cwd: string;
  /** The runner-writable owned data root for the per-launch HOME/CODEX_HOME/XDG trees. */
  readonly ownedDataRoot: string;
  /** Executor-owned resume bit. Production derives the only allowed staging path from
   * ownedDataRoot; no caller- or model-supplied source path crosses the launcher. */
  readonly seedSession?: boolean;
  /** The provider credential; PRIVATE — the seam forwards it to the launcher env only. */
  readonly credentialValue?: string;
}

/** What {@link CodexHarnessOptions.launchRoot} returns: a registry-ownable supervisor
 *  root, the app-server transport over its stdio, and the supervisor pid. */
export interface CodexLaunchRootResult {
  readonly root: RegisteredRoot;
  readonly transport: CodexTransport;
  readonly supervisorPid: number;
}

/** The injected launch seam. Production wraps `launchCodexRoot`; tests inject a fake
 *  returning an in-memory transport (NO real Codex process). */
export type LaunchRootSeam = (spec: CodexLaunchRootSpec) => Promise<CodexLaunchRootResult>;

/** A control stopped provider preparation before the launcher could start a process. */
export class ProviderLaunchPrevented extends Error {
  constructor(readonly control: unknown) {
    super("provider launch stopped during preparation");
  }
}

/** The injected session-presence seam backing {@link CodexHarness.inspectSession}. */
export type SessionInspectSeam = (id: string) => Promise<SessionPresence>;

/**
 * A per-child-thread demux sink (PRD #1171 m3, part C). The m2
 * {@link CodexDelegationRunner} needs a per-child `ChildThreadController.notifications()`
 * over the SAME app-server transport, but `CodexTransport.notifications()` is
 * single-consumer (owned by the root loop). So a delegation callback registers a sink for
 * its child thread id via {@link CodexHarness.registerChildSink}; the root loop routes
 * every frame carrying that thread id into the sink and leaves every root frame on the root
 * loop. When no sink is registered the root path is BYTE-IDENTICAL to before the demux.
 */
export interface CodexChildSink {
  /** Deliver one demuxed child-thread frame to the child controller's stream. */
  push(note: CodexNotification): void;
}

/** Executor-owned, claim-local approval intent; share the cell across provider epochs. */
export interface CodexPhaseTransition {
  readonly threadId: string;
  readonly model: string;
  readonly effort?: RunTurnRequest["effort"];
  readonly modelSource?: RunTurnRequest["modelSource"];
  pending: boolean;
  /** A dispatched implementation attempt ended without a proved inbound root start. */
  boundaryUncertain?: boolean;
  verifiedHarness?: CodexHarness;
}

export interface CodexPhaseTransitionCell {
  current?: CodexPhaseTransition;
}

type CodexCatalogProbe = {
  readonly timeoutMs: number;
  /** Issue #3251: default true (the shipped awaited probe). False starts the same single request
   *  without awaiting it: the first `turn/start` does not wait, and the parse and `onEntry` run in a
   *  detached continuation bounded by `timeoutMs`; nothing is sent for a turn already stopped, and
   *  a stop before the reply suppresses `onEntry`. */
  readonly blocking?: boolean;
  readonly onEntry: (entry: CodexCatalogEntry | undefined, model: string) => void;
};

export interface CodexHarnessOptions {
  /** Issue #5115: the provider map entry the lead's request resolves to (its effort rule). It is resolved per
   *  request, from the map SLOT the request's phase uses (`request`), never from the gateway model alone: two
   *  slots may share a gateway model at different levels. The harness applies it to every lead turn: `off` sends
   *  no turn/start effort and reports none it did not send, and a level replaces a request that is uzi's own
   *  built-in default (`RunTurnRequest.effortBuiltin`). Absent for a vendor run and for a map with no effort
   *  entry, which keeps every turn byte-identical. `model` is the latched gateway model. */
  readonly providerEffortEntry?: (model: string, request: RunTurnRequest) => { readonly model: string; readonly effort?: ProviderModelEffort } | undefined;
  /** One cell per executor claim, shared with the claim's accountant across all epochs.
   *  Mint current only at approval; model is the canonical rendered implementation model.
   *  A later claim creates a new cell and must not inherit pending transition intent. */
  readonly phaseTransition?: CodexPhaseTransitionCell;
  readonly admissionReporter?: import("./admission-signal.js").CodexAdmissionReporter;
  readonly registry: ExecutionRegistry;
  readonly launchRoot: LaunchRootSeam;
  readonly broker: CodexCallbackBroker;
  readonly provider: CodexProviderConfig;
  /** The per-run canonical project / launch cwd. */
  readonly workspace: string;
  /** The per-run runner-writable owned data root. */
  readonly homeDir: string;
  readonly log: Logger;
  /** Defaults to {@link renderCodexRun}; injectable for tests. */
  readonly render?: (request: RunTurnRequest) => RenderedCodexRun;
  readonly sessionInspect: SessionInspectSeam;
  /** Pinned app-server authentication owner. This narrow transport seam is never
   *  exposed to the callback broker or model. */
  readonly appServerAuth?: CodexAppServerAuthSession;
  /** Transitional pre-auth integration input. Mutually exclusive with appServerAuth. */
  readonly credentialValue?: string;
  /** The RUN's immutable credential auth mode, from the binding. Either mode enables
   *  API-equivalent estimates from the pinned Standard price table when usage fully reconciles.
   *  When absent, entries and run cost stay unreported while token totals are retained. */
  readonly authMode?: CodexAppServerAuthMode;
  /** Provider first-response allowance per owned root (default
   *  {@link CODEX_PROVIDER_FIRST_RESPONSE_MS}). Internal test seam only: no env, claim or provider
   *  configuration reaches it. */
  readonly providerFirstResponseMs?: number;
  /** PRD #1332 C4a / CodeRabbit 4004800880: the executor-claim-leg token accountant, INJECTED so it
   *  survives provider-epoch recreation (plan approval, cooperative-checkpoint reaps). Each epoch
   *  builds a FRESH {@link CodexHarness}, but the accountant keeps the claim leg's cumulative
   *  per-thread reconciliation. A later worker claim constructs a new executor and accountant, and
   *  its explicit init marker gives that resumed delta a new server lineage. When ABSENT (a
   *  single-epoch or test construction) this defaults to a fresh accountant. */
  readonly accountant?: CodexUsageAccountant;
  /** Fixed, claim-wide usage diagnostic. Failure must never interrupt model execution. */
  readonly onTokenUsageIncomplete?: (text: string) => void | Promise<void>;
  /** Emit this executor claim leg's one explicit `initialized` event. The first provider epoch sets
   *  this true; recreated internal epochs set it false, so each worker claim creates exactly one
   *  persisted usage-lineage marker regardless of app-server `thread/started` behavior. */
  readonly emitClaimInit?: boolean;
  /** Millisecond clock for root dispatch duration; defaults to Date.now. */
  readonly nowMs?: () => number;
  /** Issue #1583: the redactor applied to every PROJECTED tool input/output string BEFORE it is
   *  bounded (the executor wires the run's runtime-released Codex tokens, which the batcher's
   *  claim-secret redactor never sees). Identity when absent; the batcher still redacts at persist. */
  readonly scrubProjected?: ProjectionScrub;
  /** Issue #1583: the 12-hex-char namespace of this harness's projected tool ids. Generated from
   *  `crypto.randomBytes` when absent; injectable so a test can pin the ids. */
  readonly idNonce?: string;
  /** PRD #3247 M2: opt-in, once-per-instance `model/list` probe, after thread preparation and
   *  before the first turn. `onEntry` receives the matching entry and model, or undefined on a
   *  bounded failure. Report-only probes do not delay the turn; a stop suppresses the callback,
   *  and onEntry faults never escape into the turn. */
  // A factory selects awaited explicit-effort versus report-only Runtime default from the
  // first actual turn request. It is consumed once, just like an already configured probe.
  readonly catalogProbe?: CodexCatalogProbe | ((request: RunTurnRequest) => CodexCatalogProbe | undefined);
}

// --- small pure helpers -------------------------------------------------------

function asObject(v: unknown): Record<string, unknown> | undefined {
  return v !== null && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined;
}

function asString(v: unknown): string | undefined {
  return typeof v === "string" ? v : undefined;
}

/** The app-server thread id a decoded notification carries, or undefined when it carries
 *  none. Lifecycle frames carry it top-level; `activity` frames (item/completed,
 *  item/tool/call, deltas) carry it in `params.threadId`. Used by the child-sink demux to
 *  decide whether a frame belongs to a delegated child thread. */
function noteThreadId(note: CodexNotification): string | undefined {
  if (note.kind === "rate_limits_updated") return undefined;
  if (note.kind !== "activity") return note.threadId;
  const params = asObject(note.params);
  return asString(params?.threadId);
}

/** Resumed accounting requires raw numeric evidence, including unpriced reasoning/total.
 * Transport coercion preserves liveness but cannot establish a historical baseline. */
function validResumedUsage(note: Extract<CodexNotification, { kind: "token_usage_updated" }>):
  { readonly ok: true } | { readonly ok: false; readonly diagnostic: CodexUsageDiagnostic } {
  const container = asObject(asObject(note.params)?.tokenUsage);
  if (!container) return { ok: false, diagnostic: { predicate: "missing container" } };
  let lastIsContextEstimate = false;
  for (const name of ["total", "last"] as const) {
    const raw = asObject(container[name]);
    if (!raw) return { ok: false, diagnostic: { predicate: "missing breakdown", breakdown: name } };
    const decoded = note.usage[name];
    for (const key of ["inputTokens", "cachedInputTokens", "cacheWriteInputTokens",
      "outputTokens", "reasoningOutputTokens", "totalTokens"] as const) {
      const value = raw[key];
      if (!(key in raw))
        return { ok: false, diagnostic: { predicate: "missing bucket", breakdown: name, bucket: key } };
      if (typeof value !== "number")
        return { ok: false, diagnostic: { predicate: "non-number", breakdown: name, bucket: key } };
      if (!Number.isSafeInteger(value) || value < 0)
        return { ok: false, diagnostic: { predicate: "unsafe or negative", breakdown: name, bucket: key } };
      if (value !== decoded[key])
        return { ok: false, diagnostic: { predicate: "raw-vs-decoded mismatch", breakdown: name, bucket: key } };
    }
    // Codex rust-v0.160.1 (d27764b8), core/src/session/mod.rs::recompute_token_usage,
    // preserves cumulative usage but replaces last with a context-size estimate.
    // Only this zero-detail last may violate the totalTokens relationships; all
    // raw validation above still applies. In particular, protocol.rs::fill_to_context_window
    // also resets TOTAL details, which must remain rejected by the normal total check.
    if (name === "last") {
      lastIsContextEstimate = decoded.totalTokens > 0 && decoded.inputTokens === 0 &&
        decoded.cachedInputTokens === 0 && decoded.cacheWriteInputTokens === 0 &&
        decoded.outputTokens === 0 && decoded.reasoningOutputTokens === 0;
    }
    const bucket = decoded.cachedInputTokens + decoded.cacheWriteInputTokens > decoded.inputTokens ? "cachedInputTokens"
      : decoded.reasoningOutputTokens > decoded.outputTokens ? "reasoningOutputTokens"
      : !lastIsContextEstimate && decoded.totalTokens !== decoded.inputTokens + decoded.outputTokens ? "totalTokens" : undefined;
    if (bucket !== undefined)
      return { ok: false, diagnostic: { predicate: "bucket relationship", breakdown: name, bucket } };
  }
  for (const key of ["inputTokens", "cachedInputTokens", "cacheWriteInputTokens", "outputTokens",
    "reasoningOutputTokens", "totalTokens"] as const) {
    if (key === "totalTokens" && lastIsContextEstimate) continue;
    if (note.usage.last[key] > note.usage.total[key])
      return { ok: false, diagnostic: { predicate: "last > total", breakdown: "last", bucket: key } };
  }
  if (note.usage.pricingEvidenceComplete === false)
    return { ok: false, diagnostic: { predicate: "pricing evidence incomplete" } };
  return { ok: true };
}

/** Extract non-empty text off an item, from a bare `text` string and/or a `content`
 *  array of `{ text }` parts. Empty strings are omitted (mirrors Claude decode). */
function extractText(item: Record<string, unknown>): string[] {
  const out: string[] = [];
  const bare = item.text;
  if (typeof bare === "string" && bare.length > 0) out.push(bare);
  const content = item.content;
  if (Array.isArray(content)) {
    for (const part of content) {
      const t = asObject(part)?.text;
      if (typeof t === "string" && t.length > 0) out.push(t);
    }
  }
  return out;
}

/** PRD #1332 C4a: fold the reconciled per-model `modelUsage` into a terminal {@link
 *  HarnessUsage}. When `modelUsage` is undefined (no usage reconciled) the base usage passes
 *  through UNCHANGED, so a Codex terminal with no token-usage notes is byte-identical to before
 *  C4a. When usage is reconciled but the turn carried no `turn.usage` (base is undefined), a
 *  minimal `turn`-basis usage is created to carry `modelUsage` — its `wire.usage` stays
 *  undefined so `payload.usage` remains absent exactly as before. */
function attachModelUsage(base: HarnessUsage | undefined, modelUsage: unknown): HarnessUsage | undefined {
  if (modelUsage === undefined) return base;
  if (base === undefined) {
    return { basis: "turn", tokens: {}, wire: { usage: undefined, modelUsage } };
  }
  return { ...base, wire: { usage: base.wire?.usage, modelUsage } };
}

/** A small best-effort deadline (ms) for tearing down a just-launched root that FAILED
 *  registry admission. The launch is already being failed; this only bounds the cleanup
 *  of the unadmitted root so it cannot hang the setup throw. */
const REGISTRY_ADMISSION_TEARDOWN_DEADLINE_MS = 1000;

/** What {@link CodexHarness.routeToolCall} hands back to {@link CodexHarness.mapNote} on the
 *  INLINE path when the broker ACCEPTED a TRUSTED ROOT workflow-signal callback: the scanned
 *  `signals` the reducer folds. It exists ONLY for a signal tool the active root turn owns —
 *  every non-signal, denied, delegation or non-active-turn outcome returns `undefined`, so a
 *  signals frame is emitted only where the authority gates already admitted a root signal. */
interface RoutedRootSignal {
  readonly signals: Readonly<Partial<TurnSignals>>;
}

/** Issue #1583: one ACTIVE-TURN root delegation callback, recorded when it is routed so the child
 *  it starts can be bound to it (see {@link CodexHarness.bindChildDispatch}). `pending` until its
 *  child starts, `bound` once the lead dispatch frame was emitted, `closed` once a completion was
 *  emitted (or can no longer be: the turn stopped/ended). Removed when its callback settles. */
interface DelegationDispatch {
  readonly threadId: string;
  readonly turnId: string;
  readonly callId: string;
  /** The namespaced projected id: the lead dispatch tool_use id AND the child lane's instance. */
  readonly dispatchId: string;
  /** The scrubbed + bounded `description` arg (display only, never authority); may be "". */
  readonly label: string;
  /** Display-only normalized assignment, scrubbed and bounded like the label. */
  readonly instructions?: string;
  readonly ordinal: number;
  /** Issue #1864: when the dispatch was reserved (epoch ms), for the open-at-turn-end warn. */
  readonly openedAt: number;
  state: "pending" | "bound" | "closed";
  /** The child binding once bound; kept after the child sink unregisters so a close can still
   *  settle its open child tools. */
  child?: ChildBinding;
}

/** A projected child tool `started` awaiting its `finished`. */
interface OpenChildTool {
  readonly id: string;
  readonly name: string;
}

/** A child thread bound to its dispatch: the projected (scrubbed, bounded) admitted role, and the
 *  per-child tool-id bookkeeping (ids unique within the child, started paired to finished). */
interface ChildBinding {
  readonly dispatch: DelegationDispatch;
  readonly role: string;
  counter: number;
  readonly issuedIds: Set<string>;
  /** Raw provider call id -> the projected starteds still open under it, oldest first: a reused
   *  raw id queues, and each `finished` closes the oldest. An empty queue is deleted. */
  readonly openTools: Map<string, OpenChildTool[]>;
  /** Projected child items / JSON bytes emitted so far for this dispatch (see
   *  {@link MAX_CHILD_ITEMS_PER_DISPATCH}); `capped` once this dispatch's or the turn's budget
   *  was exhausted and its one {@link CHILD_OUTPUT_CAPPED} marker went out. */
  items: number;
  bytes: number;
  capped: boolean;
}

/** The lead tool name a dispatch is projected under (the server's milestone-lane contract). */
const DISPATCH_TOOL_NAME = "Agent";
/** The per-dispatch budget of projected child items and of their JSON-serialized bytes. A child
 *  producing more (one frame with a huge part list, or many frames) gets ONE
 *  {@link CHILD_OUTPUT_CAPPED} text item and nothing further except the `finished` of a child
 *  tool whose `started` was already projected, whose output is then replaced by
 *  {@link CHILD_TOOL_OUTPUT_OMITTED}; its lead completion is unaffected. */
const MAX_CHILD_ITEMS_PER_DISPATCH = 2000;
const MAX_CHILD_BYTES_PER_DISPATCH = 4 * 1024 * 1024;
/** The same budget summed over EVERY dispatch of one turn, so N dispatches cannot project N times
 *  the per-dispatch cap. Once it is spent, each still-uncapped dispatch gets its one marker. */
const MAX_CHILD_ITEMS_PER_TURN = 10_000;
const MAX_CHILD_BYTES_PER_TURN = 16 * 1024 * 1024;
const CHILD_OUTPUT_CAPPED = "[further subagent output not shown]";
/** The output of a child tool `finished` that closes a projected `started` but does not fit the
 *  budget: the pair still closes, at a small constant size. */
const CHILD_TOOL_OUTPUT_OMITTED = "[output not shown: subagent output cap reached]";
/** The output synthesized for a child tool still open when its dispatch was closed. */
const CHILD_TOOL_UNCONFIRMED = "tool result not confirmed: delegation closed";

/** Count raw normalized JSON exactly, without recursion or a serialized copy. Traversal
 * stops as soon as the remaining queue budget is exceeded; no input is projected or changed.
 * Only JSON values (and optional undefined fields) occur in transport notifications. */
function boundedJsonBytes(value: unknown, limit: number): number {
  type Container = { value: Record<string, unknown> | unknown[]; keys: string[] | undefined; index: number; emitted: boolean };
  const stack: Container[] = [];
  const ancestors = new Set<object>();
  let bytes = 0;
  const stringBytes = (text: string): void => {
    bytes += 2;
    for (let i = 0; i < text.length && bytes <= limit; i++) {
      const code = text.charCodeAt(i);
      if (code === 34 || code === 92 || code === 8 || code === 9 || code === 10 || code === 12 || code === 13) bytes += 2;
      else if (code < 32) bytes += 6;
      else if (code < 128) bytes++;
      else if (code < 2048) bytes += 2;
      else if (code >= 0xd800 && code <= 0xdbff && text.charCodeAt(i + 1) >= 0xdc00 && text.charCodeAt(i + 1) <= 0xdfff) {
        bytes += 4;
        i++;
      } else if (code >= 0xd800 && code <= 0xdfff) bytes += 6;
      else bytes += 3;
    }
  };
  let current = value;
  for (;;) {
    if (current !== null && typeof current === "object") {
      if (ancestors.has(current)) throw new TypeError("cyclic notification JSON");
      ancestors.add(current);
      const array = Array.isArray(current);
      stack.push({ value: current as Record<string, unknown> | unknown[], keys: array ? undefined : Object.keys(current), index: 0, emitted: false });
      bytes += 2; // Container delimiters.
    } else if (typeof current === "string") stringBytes(current);
    else if (current === undefined || current === null) bytes += 4; // Undefined array entries serialize as null.
    else if (typeof current === "number" || typeof current === "boolean") bytes += JSON.stringify(current).length;
    else throw new TypeError("non-JSON notification value");
    if (bytes > limit) return bytes;

    let found = false;
    while (stack.length > 0) {
      const frame = stack[stack.length - 1]!;
      const length = frame.keys ? frame.keys.length : (frame.value as unknown[]).length;
      if (frame.index === length) {
        ancestors.delete(frame.value);
        stack.pop();
        continue;
      }
      const index = frame.index++;
      if (frame.keys) {
        const key = frame.keys[index]!;
        current = (frame.value as Record<string, unknown>)[key];
        if (current === undefined) continue; // Optional object fields are omitted.
        if (frame.emitted) bytes++;
        frame.emitted = true;
        stringBytes(key);
        bytes++;
      } else {
        if (index > 0) bytes++;
        current = (frame.value as unknown[])[index];
      }
      found = true;
      break;
    }
    if (!found || bytes > limit) return bytes;
  }
}

// --- the harness --------------------------------------------------------------

export class CodexHarness implements RunHarness {
  readonly kind = "codex" as const;

  private readonly admissionReporter?: import("./admission-signal.js").CodexAdmissionReporter;
  private admissionAttempt?: import("./admission-signal.js").AdmissionAttempt;
  private readonly registry: ExecutionRegistry;
  private readonly launchRootSeam: LaunchRootSeam;
  // The active callback broker. NOT `readonly`: turns run strictly sequentially, so the
  // owner re-points it BETWEEN turns via {@link useBroker} to make the broker's IMMUTABLE
  // per-(thread,turn) grants genuinely PER-TURN (phase-correct) instead of frozen at
  // construction. Within a turn it is stable (a turn fully settles before the next starts).
  private broker: CodexCallbackBroker;
  private readonly provider: CodexProviderConfig;
  private readonly workspace: string;
  private readonly homeDir: string;
  private readonly log: Logger;
  private readonly render: (request: RunTurnRequest) => RenderedCodexRun;
  private readonly sessionInspect: SessionInspectSeam;
  private readonly appServerAuth?: CodexAppServerAuthSession;
  // Transitional private input; never combined with the pinned app-server auth path.
  private readonly credentialValue?: string;
  // PRD #1332 C4b / D5: the run's immutable auth mode, used ONLY to project the terminal cost
  // semantics from the accountant. Undefined leaves the terminal price-free (unreported).
  private readonly authMode?: CodexAppServerAuthMode;
  private readonly providerFirstResponseMs: number;

  // Run-level provider root state (launched once, reused across turns; a reused
  // notifications() iterator is single-consumer so it is obtained exactly once).
  private transport?: CodexTransport;
  /** The unwrapped transport, used only by the stop path that must outlive lifetime closure. */
  private rawTransport?: CodexTransport;
  private notes?: AsyncIterableIterator<CodexNotification>;
  // At most one notifications().next() may be outstanding. If a turn aborts while
  // it is pending, the promise is retained and consumed by the next turn rather than
  // abandoning a waiter that would silently eat the next provider notification.
  private pendingNote?: Promise<IteratorResult<CodexNotification>>;
  private threadId?: string;
  /** The root thread a recreated provider epoch must resume (issue #1782). */
  get rootThreadId(): string | undefined {
    return this.threadId;
  }
  private currentModel?: string;
  private readonly providerEffortEntry?: CodexHarnessOptions["providerEffortEntry"];
  private readonly phaseTransition?: CodexPhaseTransitionCell;
  private verifiedTransition?: CodexPhaseTransition;
  // A strict resume preparation keeps its admission guard through turn dispatch,
  // including reclaimed implementation claims that have no pending segment cut.
  private phaseModelVerificationRequired = false;
  private attemptedResumedRoot?: { threadId: string; ordinal: number; transition?: CodexPhaseTransition };

  private assertPhaseBoundaryCertain(): void {
    if (this.phaseTransition?.current?.boundaryUncertain)
      throw new PhaseSwitchUnverifiedError("malformed", {}, {});
  }

  private assertOpen(): void {
    if (this.closed)
      throw new CodexHarnessError({ category: "transport", message: "codex harness is closed" });
  }

  /** Issue #5115: the lead request's map slot resolves to an `off` entry, so no effort is sent for it. */
  private leadEffortOff(request: RunTurnRequest): boolean {
    return this.currentModel !== undefined && this.providerEffortEntry?.(this.currentModel, request)?.effort === "off";
  }

  /** Issue #5115 (D3): the effort the lead's turn/start sends, after the provider model-map rule: the request's
   *  effort (as rendered, before the rule) and whether uzi chose it itself decide, per the entry of the request's
   *  own map slot. The one decision the turn sink, the observation report and the phase-transition check share. */
  private leadEffortDecision(request: RunTurnRequest, rendered: RenderedCodexRun): SdkEffortDecision<HarnessEffort> {
    const entry = this.currentModel !== undefined ? this.providerEffortEntry?.(this.currentModel, request) : undefined;
    return providerEntryEffortDecision(entry, rendered.lead.modelReasoningEffort, request.effortBuiltin === true);
  }

  private latchModel(rendered: RenderedCodexRun): void {
    const model = rendered.lead.model ?? this.provider.model;
    if (this.currentModel !== undefined && this.currentModel !== model)
      throw new CodexHarnessError({ category: "protocol", message: "codex lead model changed inside a provider epoch" });
    this.currentModel ??= model;
  }

  /** Recheck saved thread response after credential coordination, without consuming notes. */
  verifyPreparedPhaseModel(request: RunTurnRequest): void {
    this.assertOpen();
    this.phaseModelVerificationRequired = true;
    this.assertPhaseBoundaryCertain();
    request.signal.throwIfAborted();
    const rendered = this.render(request);
    this.latchModel(rendered);
    const expected = decodeObservedModel(rendered.lead.model ?? this.provider.model);
    const observed = decodeObservedModel(this.threadResponse?.model);
    const transition = this.phaseTransition?.current;
    // Do not expose unsafe provider strings or thread IDs in the error evidence.
    const fail = (cause: "malformed" | "model_mismatch"): never => {
      if (transition?.verifiedHarness === this) transition.verifiedHarness = undefined;
      this.verifiedTransition = undefined;
      const evidence = (model: string | undefined): { model?: string } => {
        if (model === undefined) return {};
        try { return { model: this.scrubProjected(sanitizeText(model, emptyCounts())) }; }
        catch { return {}; }
      };
      throw new PhaseSwitchUnverifiedError(cause, evidence(expected), evidence(observed));
    };
    if (request.phase !== "implement" || request.resumeSessionId === undefined ||
        this.threadId !== request.resumeSessionId || expected === undefined || observed === undefined)
      fail("malformed");
    if (observed !== expected) fail("model_mismatch");
    if (transition?.pending) {
      if (transition.threadId !== this.threadId || transition.model !== expected ||
          transition.effort !== this.leadEffortDecision(request, rendered).effort || transition.modelSource !== request.modelSource)
        fail("model_mismatch");
      transition.verifiedHarness = this;
      this.verifiedTransition = transition;
    }
  }

  private settleResumeAttempt(ordinal?: number): void {
    const attempt = this.attemptedResumedRoot;
    if (this.closed || attempt === undefined || (ordinal !== undefined && attempt.ordinal !== ordinal)) return;
    if (attempt.transition?.pending) {
      this.accountant.markIncomplete(attempt.threadId, "missing_replay_boundary");
      attempt.transition.boundaryUncertain = true;
      attempt.transition.verifiedHarness = undefined;
      this.verifiedTransition = undefined;
    } else if (!this.accountant.hasBaseline(attempt.threadId))
      this.accountant.markIncomplete(attempt.threadId, "attempted_resume_without_baseline");
    this.attemptedResumedRoot = undefined;
  }
  private readonly nowMs: () => number;
  private dispatchStartedAt?: number;
  // Usage lanes are independent of display bindings: normal child close retains the lane.
  private readonly childUsageLanes = new Map<string, Readonly<HarnessAttribution>>();
  private readonly pendingChildUsage = new Map<string, Extract<HarnessEvent, { kind: "usage_record" }>[]>();
  private closed = false;
  private closeCompletion?: Promise<void>;

  // PRD #1332 C4a: the executor-claim-leg token accountant. It holds the IMMUTABLE thread->model
  // map and survives provider-epoch recreation inside this executor invocation. Each terminal emits
  // the claim leg's cumulative-since-baseline modelUsage, which one server lineage row de-duplicates
  // with GREATEST. A later worker claim gets a new accountant and a new explicit init lineage.
  private readonly accountant: CodexUsageAccountant;
  private readonly onTokenUsageIncomplete?: (text: string) => void | Promise<void>;
  private resumedRoot = false;
  private resumeBoundarySeen = false;
  private resumeReplay?: Extract<CodexNotification, { kind: "token_usage_updated" }>["usage"];
  private readonly emitClaimInit: boolean;
  private claimInitEmitted = false;

  // Issue #1583: the tool-projection OUTBOX. A root callback is awaited inside mapNote, but its
  // `started` tool frame must reach the stream BEFORE the (possibly long) broker effect settles,
  // so routeToolCall pushes projected frames here and runTurn races `outboxReady()` against the
  // note/mapNote awaits, draining the queue whenever it wakes. Frames are accepted ONLY for the
  // turn whose stream is live (`liveProjectionTurn`): a wedged callback that settles after its
  // turn ended (abort/stop) can never leak a frame into a later turn's stream.
  private readonly scrubProjected: ProjectionScrub;
  private readonly idNonce: string;
  private readinessOrdinal = 0;
  private outbox: { event: HarnessEvent; ready: number }[] = [];
  private wakeOutbox?: () => void;
  private turnOrdinal = 0;
  private liveProjectionTurn?: number;
  // Per-turn id counter: the fallback for a call id empty after sanitising, and the `-n<k>`
  // suffix that disambiguates a colliding id.
  private projectionCounter = 0;
  // Ids already issued this turn: a reused call id (or two that sanitise identically) gets a
  // `-n<k>` suffix so every started/finished pair stays distinct.
  private issuedProjectionIds = new Set<string>();
  // Projected child items / JSON bytes emitted this turn across all dispatches (see
  // MAX_CHILD_ITEMS_PER_TURN); reset in startTurn.
  private childTurnItems = 0;
  private childTurnBytes = 0;

  // Child-thread demux (part C): a registered sink receives every frame carrying its
  // child thread id off the SAME transport, so a delegation's child turn can consume its
  // own notifications while the root loop keeps reading. Empty on the non-delegation path.
  private readonly childSinks = new Map<string, CodexChildSink>();
  // Concurrently-running DELEGATION callbacks. A delegate callback drives a child turn
  // whose frames this root loop demuxes, so it CANNOT be awaited inline (that would
  // deadlock the transport read). It runs in the background, tracked here, and the turn
  // stream flushes it before ending. Every non-delegate callback stays inline.
  private readonly pendingToolCalls = new Set<Promise<unknown>>();
  // Issue #1583: the in-flight root delegation callbacks (see DelegationDispatch) and the child
  // threads bound to one of them. A child frame projects ONLY through a binding.
  private readonly dispatches = new Set<DelegationDispatch>();
  private readonly childBindings = new Map<string, ChildBinding>();

  // Per-turn state (turns run strictly sequentially).
  private activeTurnId?: string;
  private turnClosed = false;
  private stopRequested = false;
  // PRD #1534: the classification captured from the active turn's final non-retrying
  // provider method:"error" frame, folded into the terminal at decode. Reset per turn.
  private pendingCodexError?: CodexErrorClassification;
  private retryCodexError?: CodexErrorClassification;
  private finalCodexErrorSeen = false;

  /** Closed retry context for the active root turn; never terminal selection. */
  get retryClassification(): Readonly<CodexErrorClassification> | undefined {
    return this.retryCodexError;
  }

  private emitted(event: HarnessEvent): HarnessEvent {
    if (evidencesModelProcessing(event)) this.retryCodexError = undefined;
    return event;
  }
  private rateLimits = new CodexRateLimitObserver();
  private catalogProbe?: CodexHarnessOptions["catalogProbe"];

  /** PRD #3247 M2: one bounded `model/list` call; the result (or undefined) goes to `onEntry`.
   *  Consumed on first use so a recreated turn or a resume fallback never probes twice. */
  private async runCatalogProbe(request: RunTurnRequest, abort: Promise<"aborted">, signal: AbortSignal): Promise<void> {
    const configured = this.catalogProbe;
    this.catalogProbe = undefined;
    const probe = typeof configured === "function" ? configured(request) : configured;
    if (!probe) return;
    // The exact model thread/start sends (currentModel is set in runTurn before this runs).
    const model = this.currentModel ?? this.provider.model;
    if (probe.blocking === false) {
      // Issue #3251: report-only probe. Send nothing for a turn already stopped; otherwise send the
      // same single request and let the first turn/start go without waiting for the reply.
      if (signal.aborted || this.stopRequested) return;
      let call: Promise<unknown>;
      try {
        call = this.requestOnTransport<unknown>("model/list", { limit: CATALOG_PROBE_LIMIT, includeHidden: true });
      } catch {
        return;
      }
      // Residual, accepted: transport.onEof (transport.ts) classifies an EOF as
      // `protocol: stream closed mid-request` only while a request is pending. The request has
      // no deadline or signal (see the blocking path below), so the pending entry stays until
      // Codex answers model/list (the app-server normally answers promptly), not until the probe
      // timeout, which only ends the wait. While it is unanswered an EOF is classified
      // `protocol` rather than a clean close; accepted for the same reason as the blocking path.
      call.catch(() => undefined);
      void this.finishCatalogProbe(probe, call, model, abort, signal);
      return;
    }
    let timer: ReturnType<typeof setTimeout> | undefined;
    let entry: CodexCatalogEntry | undefined;
    try {
      // No transport signal/deadline: either deletes the pending entry, so a late reply would
      // surface as an unmatched response id and the root loop would answer an id the server never
      // sent. The pending entry stays and absorbs a late reply; the race below bounds the wait.
      const call = this.requestOnTransport<unknown>(
        "model/list",
        { limit: CATALOG_PROBE_LIMIT, includeHidden: true },
      );
      const timeout = new Promise<undefined>((resolve) => {
        timer = setTimeout(() => resolve(undefined), probe.timeoutMs);
      });
      // A late rejection after the timeout wins must not become an unhandled rejection.
      call.catch(() => undefined);
      const result = await Promise.race([call, timeout, abort]);
      // A stop/abort ends the wait without a note; the caller's abort check then skips turn/start.
      if (result === "aborted") return;
      entry = parseCatalogEntry(result, model);
    } catch {
      entry = undefined;
    } finally {
      if (timer) clearTimeout(timer);
    }
    try {
      probe.onEntry(entry, model);
    } catch {
      /* the note is advisory; a callback fault never reaches the turn */
    }
  }

  /** The detached half of a non-blocking probe: parse + onEntry raced against the probe timeout.
   *  Never rejects; a stop/abort before the reply suppresses onEntry. */
  private async finishCatalogProbe(
    probe: CodexCatalogProbe,
    call: Promise<unknown>,
    model: string,
    abort: Promise<"aborted">,
    signal: AbortSignal,
  ): Promise<void> {
    let timer: ReturnType<typeof setTimeout> | undefined;
    let entry: CodexCatalogEntry | undefined;
    try {
      const timeout = new Promise<undefined>((resolve) => {
        timer = setTimeout(() => resolve(undefined), probe.timeoutMs);
      });
      const result = await Promise.race([call, timeout, abort]);
      if (result === "aborted") return;
      entry = parseCatalogEntry(result, model);
    } catch {
      entry = undefined;
    } finally {
      if (timer) clearTimeout(timer);
    }
    if (signal.aborted || this.stopRequested) return;
    try {
      probe.onEntry(entry, model);
    } catch {
      /* advisory; a callback fault never reaches the turn */
    }
  }
  // Resolves the current turn's abort race (see runTurn). The owner-aborted signal
  // resolves it via the listener; requestStop()/close() resolve it directly so a turn
  // WEDGED in a pending broker callback (a never-settling model-selected effect) still
  // ends promptly instead of hanging on that bare await. Undefined until the stream starts.
  private stopTurn?: () => void;

  constructor(opts: CodexHarnessOptions) {
    this.admissionReporter = opts.admissionReporter;
    this.nowMs = opts.nowMs ?? Date.now;
    this.registry = opts.registry;
    this.launchRootSeam = opts.launchRoot;
    this.broker = opts.broker;
    this.provider = opts.provider;
    this.workspace = opts.workspace;
    this.homeDir = opts.homeDir;
    this.log = opts.log;
    this.render = opts.render ?? renderCodexRun;
    this.sessionInspect = opts.sessionInspect;
    if (opts.appServerAuth !== undefined && opts.credentialValue !== undefined) {
      throw new CodexHarnessError({
        category: "protocol",
        message: "codex harness received conflicting authentication inputs",
      });
    }
    this.appServerAuth = opts.appServerAuth;
    this.credentialValue = opts.credentialValue;
    this.authMode = opts.authMode;
    this.providerFirstResponseMs = opts.providerFirstResponseMs ?? CODEX_PROVIDER_FIRST_RESPONSE_MS;
    this.accountant = opts.accountant ?? new CodexUsageAccountant();
    this.phaseTransition = opts.phaseTransition;
    this.providerEffortEntry = opts.providerEffortEntry;
    this.onTokenUsageIncomplete = opts.onTokenUsageIncomplete;
    this.emitClaimInit = opts.emitClaimInit ?? true;
    this.scrubProjected = opts.scrubProjected ?? ((s: string): string => s);
    this.idNonce = opts.idNonce ?? newProjectionNonce();
    this.catalogProbe = opts.catalogProbe;
  }

  inspectSession(id: string): Promise<SessionPresence> {
    return this.sessionInspect(id);
  }

  /** Re-point the callback broker used by the NEXT turn. The provider root, transport and
   *  the harness itself are constructed ONCE and reused; only the broker (its immutable
   *  per-(thread,turn) grants) changes per turn. Turns run strictly sequentially — the
   *  next turn's root frames only begin after this returns — so re-pointing between turns
   *  is race-safe: a root callback reads `this.broker` fresh at dispatch and a stale
   *  prior-turn root callback is rejected `not_active_turn`, while an in-flight CHILD
   *  callback holds its own child broker captured at spawn (this swap never touches it).
   *  Within a turn `this.broker` is stable. The executor uses it
   *  to serve each turn a PHASE-CORRECT broker (a plan-phase broker denies every file
   *  write; the implement-phase broker permits them), so the plan turn cannot mutate the
   *  worktree before its plan is approved. This STRENGTHENS the per-turn grant invariant:
   *  the grants are genuinely per-turn, not one implement-phase set frozen at construction. */
  useBroker(broker: CodexCallbackBroker): void {
    this.broker = broker;
  }

  // --- child-thread demux (part C) ---------------------------------------------
  // The delegation seam (built by the CodexExecutor) uses these to run a child turn on
  // the SAME provider transport as the root: it starts the child thread via
  // {@link requestOnTransport}, registers a sink for the child thread id so the root loop
  // routes the child's frames into the child controller, and answers the child's tool
  // callbacks via {@link respondOnTransport}. Root frames are untouched, so a run with no
  // subagents behaves exactly as before the demux.

  /** Route frames carrying `threadId` into `sink` instead of the root loop. */
  registerChildSink(threadId: string, sink: CodexChildSink): void {
    this.registry.assertWorkAdmission();
    this.childSinks.set(threadId, sink);
  }

  /** PRD #1332 C4a: capture the IMMUTABLE CHILD `threadId -> configured model` mapping. The
   *  executor's child-turn seam calls this the moment a delegated child thread id is known,
   *  with the model it selected (`spec.model ?? provider.model`), so the accountant can charge
   *  the child's token-usage notes to its ACTUAL model rather than the root's. A child thread
   *  is always fresh (ephemeral, never resumed), so it baselines at zero. */
  recordChildThreadModel(threadId: string, model: string): void {
    if (this.closed) return;
    this.accountant.registerThread(threadId, model, false);
  }

  /** Stop routing frames for `threadId` to a child sink (the child turn is done). Also drops the
   *  thread's dispatch binding, so a late note for it projects nothing. */
  unregisterChildSink(threadId: string): void {
    this.childSinks.delete(threadId);
    this.childBindings.delete(threadId);
    this.pendingChildUsage.delete(threadId);
  }

  /**
   * Issue #1583: bind a just-started child thread to the root delegation callback that started it,
   * and emit the LEAD dispatch frame (`tool_use` named "Agent", id = the dispatch id, input =
   * `{subagent_type, description}`). `parent` is the callback identity the broker handed the
   * delegate seam; `admittedRole` is the role the broker ADMITTED (never re-read from the args).
   *
   * Binds only a REGISTERED child thread to EXACTLY ONE pending, unbound dispatch of the live turn
   * with that parent key; none, or an ambiguous key (two in-flight calls sharing it), binds nothing
   * and the child runs unprojected. Fail-safe: never throws.
   */
  bindChildDispatch(
    childThreadId: string,
    parent: { readonly threadId: string; readonly turnId: string; readonly callId: string },
    admittedRole: string,
  ): void {
    try {
      if (!this.childSinks.has(childThreadId) || this.childBindings.has(childThreadId)) return;
      const matches = [...this.dispatches].filter(
        (d) =>
          d.state === "pending" &&
          d.threadId === parent.threadId &&
          d.turnId === parent.turnId &&
          d.callId === parent.callId,
      );
      if (matches.length !== 1) return;
      const dispatch = matches[0]!;
      if (dispatch.ordinal !== this.liveProjectionTurn) return;
      let role: string;
      try {
        role = projectToolName(admittedRole, this.scrubProjected);
      } catch {
        role = "unknown";
      }
      dispatch.state = "bound";
      const binding: ChildBinding = {
        dispatch,
        role,
        counter: 0,
        issuedIds: new Set(),
        openTools: new Map(),
        items: 0,
        bytes: 0,
        capped: false,
      };
      dispatch.child = binding;
      this.childBindings.set(childThreadId, binding);
      const lane = Object.freeze({
        agent: role,
        agentInstance: dispatch.dispatchId,
        ...(dispatch.label.length > 0 ? { agentLabel: dispatch.label } : {}),
      });
      this.childUsageLanes.set(childThreadId, lane);
      for (const event of this.pendingChildUsage.get(childThreadId) ?? [])
        this.emitProjected({ ...event, attribution: lane }, dispatch.ordinal);
      this.pendingChildUsage.delete(childThreadId);
      this.emitProjected(
        this.leadFrame({
          kind: "tool",
          phase: "started",
          id: dispatch.dispatchId,
          name: DISPATCH_TOOL_NAME,
          input: { subagent_type: role, description: dispatch.label,
            ...(dispatch.instructions === undefined ? {} : { prompt: dispatch.instructions }) },
        }),
        dispatch.ordinal,
      );
    } catch {
      /* projection is best-effort: the child runs regardless */
    }
  }

  /**
   * Issue #1583: project RAW child items as one subagent-origin frame attributed to the bound
   * dispatch (`agent` = the admitted role, `agentInstance` = the dispatch id, `agentLabel` = its
   * label when non-empty). Pushed ONLY while `childThreadId` is registered AND bound to a dispatch
   * that is still open, and under the dispatch's turn ordinal, so nothing projects after its turn
   * ended. The frame NEVER carries `signals`.
   *
   * Items are raw and projected here, so the caller never needs the scrub: text/thinking are
   * scrubbed then bounded; a tool item's `id` is the provider call id (a `started` is issued a
   * fresh `<dispatchId>/<callId>` id, and its `finished` reuses it; a finished with no open started
   * is dropped), its `name` the canonical tool name, its `input` the raw args and its `output` the
   * raw output value (the broker's message on failure).
   *
   * Bounded per dispatch AND per turn: every projected item is counted against
   * {@link MAX_CHILD_ITEMS_PER_DISPATCH} / {@link MAX_CHILD_BYTES_PER_DISPATCH} for this dispatch and
   * {@link MAX_CHILD_ITEMS_PER_TURN} / {@link MAX_CHILD_BYTES_PER_TURN} summed over every dispatch of
   * the turn (item by item, so one oversized frame is cut too). The first item that would exceed
   * any of them caps the dispatch: a single {@link CHILD_OUTPUT_CAPPED} text item is emitted for
   * it, and every later child item of it is dropped, EXCEPT a `finished` that closes a projected
   * `started`. Such a closer is emitted in full while it fits; once it does not (or the dispatch is
   * already capped) it is still emitted, so no projected tool is left running, but with its output
   * replaced by {@link CHILD_TOOL_OUTPUT_OMITTED}, so each over-budget closer costs a small constant
   * number of bytes (still counted). A `started` that would exceed a budget is never projected.
   * Child tools still open when the dispatch is closed are settled by
   * {@link closeOpenDispatches}. The lead completion is NOT a child item and is always still
   * emitted. Fail-safe: never throws.
   */
  emitChildFrame(childThreadId: string, items: readonly HarnessItem[]): void {
    try {
      if (!this.childSinks.has(childThreadId)) return;
      const binding = this.childBindings.get(childThreadId);
      if (binding === undefined || binding.dispatch.state !== "bound") return;
      if (binding.capped && binding.openTools.size === 0) return;
      const projected: HarnessItem[] = [];
      for (const item of items) {
        const closesOpen = item.kind === "tool" && item.phase === "finished" && binding.openTools.has(item.id ?? "");
        if (binding.capped && !closesOpen) continue;
        let one = this.projectChildItem(binding, item);
        if (one === undefined) continue;
        let size = Buffer.byteLength(JSON.stringify(one), "utf8");
        if (binding.capped || this.exceedsChildBudget(binding, size)) {
          if (!binding.capped) {
            binding.capped = true;
            projected.push({ kind: "text", text: CHILD_OUTPUT_CAPPED });
          }
          if (!closesOpen || one.kind !== "tool" || one.phase !== "finished") continue;
          // Close the visible tool anyway, at a constant size.
          one = { ...one, output: CHILD_TOOL_OUTPUT_OMITTED };
          size = Buffer.byteLength(JSON.stringify(one), "utf8");
        } else if (one.kind === "tool" && one.phase === "started" && one.id !== undefined) {
          const rawId = item.kind === "tool" ? (item.id ?? "") : "";
          const queue = binding.openTools.get(rawId) ?? [];
          queue.push({ id: one.id, name: one.name ?? "unknown" });
          binding.openTools.set(rawId, queue);
        }
        binding.items += 1;
        binding.bytes += size;
        this.childTurnItems += 1;
        this.childTurnBytes += size;
        projected.push(one);
      }
      this.emitChildItems(binding, projected);
    } catch {
      /* projection is best-effort: the child runs regardless */
    }
  }

  /** Whether one more projected child item of `size` bytes would exceed the dispatch's or the
   *  turn's item/byte budget. */
  private exceedsChildBudget(binding: ChildBinding, size: number): boolean {
    return (
      binding.items + 1 > MAX_CHILD_ITEMS_PER_DISPATCH ||
      binding.bytes + size > MAX_CHILD_BYTES_PER_DISPATCH ||
      this.childTurnItems + 1 > MAX_CHILD_ITEMS_PER_TURN ||
      this.childTurnBytes + size > MAX_CHILD_BYTES_PER_TURN
    );
  }

  /** Push already-projected child items as one subagent-origin frame of the binding's dispatch
   *  (nothing when empty). */
  private emitChildItems(binding: ChildBinding, items: HarnessItem[]): void {
    if (items.length === 0) return;
    const { dispatch, role } = binding;
    this.emitProjected(
      {
        kind: "frame",
        origin: { kind: "subagent", role, instanceId: dispatch.dispatchId },
        attribution: {
          agent: role,
          agentInstance: dispatch.dispatchId,
          ...(dispatch.label.length > 0 ? { agentLabel: dispatch.label } : {}),
        },
        items,
        sessionId: this.threadId,
      },
      dispatch.ordinal,
    );
  }

  /** Project one raw child item (see {@link emitChildFrame}); undefined drops it. A projected
   *  `started` is NOT recorded as open here: the caller records it only once it is emitted. */
  private projectChildItem(binding: ChildBinding, item: HarnessItem): HarnessItem | undefined {
    const scrub = this.scrubProjected;
    if (item.kind === "text" || item.kind === "thinking") return { kind: item.kind, text: projectText(item.text, scrub) };
    const rawId = item.id ?? "";
    let name: string;
    try {
      name = projectToolName(item.name, scrub);
    } catch {
      name = "unknown";
    }
    if (item.phase === "started") {
      const id = this.issueChildToolId(binding, rawId);
      let input: unknown;
      try {
        input = projectToolInput(item.input, scrub);
      } catch {
        input = { truncated: true };
      }
      return { kind: "tool", phase: "started", id, name, input };
    }
    const queue = binding.openTools.get(rawId);
    const open = queue?.shift();
    if (queue === undefined || open === undefined) return undefined;
    if (queue.length === 0) binding.openTools.delete(rawId);
    const id = open.id;
    let output: string;
    try {
      output = projectOutputValue(item.output, scrub);
    } catch {
      output = "[projection failed]";
    }
    return { kind: "tool", phase: "finished", id, name, output, isError: item.isError === true };
  }

  /** A `<dispatchId>/<callId>` id not yet issued within this child (a colliding one gets a
   *  `-n<counter>` suffix until unique). */
  private issueChildToolId(binding: ChildBinding, callId: string): string {
    binding.counter += 1;
    const dispatchId = binding.dispatch.dispatchId;
    let base: string;
    try {
      base = childProjectedId(dispatchId, callId, binding.counter, this.scrubProjected);
    } catch {
      base = childProjectedId(dispatchId, "", binding.counter);
    }
    let id = base;
    while (binding.issuedIds.has(id)) {
      binding.counter += 1;
      id = `${base}-n${binding.counter}`;
    }
    binding.issuedIds.add(id);
    return id;
  }

  /** Send a request on the shared provider transport. The child-thread seam uses it to
   *  start/interrupt a child thread on the SAME app-server; the child's frames are
   *  demuxed back via {@link registerChildSink}. Rejects if the provider root is not
   *  launched (a child turn is only ever started from inside an active root turn). */
  beginAdmissionAttempt(threadId: string): import("./admission-signal.js").AdmissionAttempt | undefined {
    return this.admissionReporter?.begin(threadId);
  }

  requestOnTransport<T = unknown>(
    method: string,
    params?: unknown,
    opts?: { signal?: AbortSignal; deadlineMs?: number },
  ): Promise<T> {
    const transport = this.transport;
    if (!transport) {
      return Promise.reject(new CodexHarnessError({ category: "protocol", message: "codex provider root is not launched" }));
    }
    // issue #2213: a delegated child's thread/turn start is a new provider turn. Synchronous,
    // immediately before the dispatch, as a rejected promise carrying the typed refusal.
    if (isProviderTurnMethod(method)) {
      try {
        assertResidueQuarantineOpen("provider_turn");
      } catch (err) {
        return Promise.reject(err);
      }
    }
    return this.registry.admitWork(() => transport.request<T>(method, params, opts));
  }

  /** `turn/interrupt` is a stop/cleanup request, not new work: it stays deliverable after the
   *  executor lifetime closes (so an owner abort still cancels), is retained so a seal joins its
   *  actual settlement, and a rejection is uncertainty that forbids a seal. */
  interruptOnTransport(
    params: { threadId: string; turnId: string },
    opts?: { deadlineMs?: number },
  ): Promise<unknown> {
    const raw = this.rawTransport;
    if (!raw) {
      return Promise.reject(new CodexHarnessError({ category: "protocol", message: "codex provider root is not launched" }));
    }
    let pending: Promise<unknown>;
    try { pending = raw.request("turn/interrupt", params, opts); } catch (error) { pending = Promise.reject(error); }
    return this.registry.retainCleanup(pending);
  }

  /** Answer a child server→client tool-call on the shared transport. Best-effort: an
   *  undeliverable reply into a closed transport is dropped, never thrown (mirrors the
   *  root {@link routeToolCall} reply guard). */
  respondOnTransport(
    requestId: number | string,
    response: { readonly result: unknown } | { readonly error: { readonly code: number; readonly message: string } },
  ): void {
    try {
      this.transport?.respond(requestId, response);
    } catch {
      /* the transport may already be closed; the child settles via its own terminal/abort */
    }
  }

  private activePolicyAdmission?: ReturnType<typeof admitPolicyTurn>;
  get policyAdmission(): ReturnType<typeof admitPolicyTurn> | undefined {
    return this.activePolicyAdmission;
  }

  /**
   * Authenticate an owned root and establish its thread without admitting model work.
   * Switch callers must supply the saved resume id. Only an explicit allowFresh permits
   * thread/start; the caller owns the decision after a confirmed resume refusal.
   * This does not read notifications, report initialization, or invoke callbacks.
   */
  async prepareRootAndThread(
    request: RunTurnRequest,
    options: { allowFresh?: boolean; verifyPhaseModel?: true } = {},
  ): Promise<string> {
    this.registry.assertWorkAdmission();
    if (this.closed) throw new CodexHarnessError({ category: "transport", message: "codex harness is closed" });
    request.signal.throwIfAborted();
    // Require the saved thread for this preparation, but latch verification only once
    // resume succeeds. An ordinary rejected resume may still use its existing fresh
    // recovery path; a pending approval transition independently forbids that fallback.
    if ((options.verifyPhaseModel === true || this.phaseModelVerificationRequired) && request.resumeSessionId === undefined)
      throw new PhaseSwitchUnverifiedError("malformed", {}, {});
    if (request.resumeSessionId === undefined && options.allowFresh !== true)
      throw new PolicyContinuationRejected("session_missing");
    const rendered = this.render(request);
    if (!await this.prepareThread(request, rendered))
      throw new CodexHarnessError({ category: "transport", message: "codex thread preparation stopped" });
    this.assertOpen();
    request.signal.throwIfAborted();
    if (this.stopRequested)
      throw new CodexHarnessError({ category: "transport", message: "codex thread preparation stopped" });
    if (options.verifyPhaseModel === true) this.verifyPreparedPhaseModel(request);
    return this.threadId!;
  }

  private async prepareThread(request: RunTurnRequest, rendered: RenderedCodexRun): Promise<boolean> {
    this.assertOpen();
    this.assertPhaseBoundaryCertain();
    if ((this.phaseModelVerificationRequired || this.phaseTransition?.current?.pending) && request.resumeSessionId === undefined)
      throw new PhaseSwitchUnverifiedError("malformed", {}, {});
    this.latchModel(rendered);
    if (request.signal.aborted || this.stopRequested) return false;
    // 1. Ensure the provider root + transport (launched once, reused after).
    await this.ensureRoot(request.signal);
    this.assertOpen();
    if (request.signal.aborted || this.stopRequested) {
      return false;
    }
    const transport = this.transport;
    const notes = this.notes;
    if (!transport || !notes) {
      throw new CodexHarnessError({ category: "protocol", message: "codex provider root is unavailable after launch" });
    }

    // 2. Start (or resume) the thread with the explicit untrusted / doc-max config —
    //    and NEVER a hook-trust bypass. Reused across turns once established.
    if (this.threadId === undefined) {
      // The single authoritative fresh-thread branch: a preserve-only turn with no session to resume
      // must re-hold, never start a new conversation (no thread/start is sent).
      if (request.preserveConversation === true && request.resumeSessionId === undefined) {
        // Only the claim's one-claim Fresh allowance may start a conversation, exactly once: it is spent
        // BEFORE thread/start, so a failure after the send can never admit a second new conversation.
        const allowance = request.policyFreshAllowance;
        if (allowance === undefined) throw new PolicyContinuationRejected("session_missing");
        // A spent allowance means a thread/start may already have been sent: do not assert none started.
        if (allowance.remaining !== 1) throw new PolicyContinuationRejected("fresh_start_uncertain");
        allowance.remaining = 0;
      }
      const resumed = request.resumeSessionId !== undefined;
      this.resumedRoot = resumed;
      this.threadId = resumed
        ? await this.resumeThread(transport, request, rendered)
        : await this.startThread(transport, rendered, request.signal);
      // PRD #1332 C4a: capture the ROOT thread->model mapping the moment the thread id is
      // known. The model is the immutable configured root model (currentModel); a resumed
      // thread baselines at its pre-resume cumulative rather than zero.
      this.assertOpen();
      this.accountant.registerThread(this.threadId, this.currentModel ?? this.provider.model, resumed);
      this.runtimeConfigPending = true;
    }

    return true;
  }

  startTurn(request: RunTurnRequest): HarnessTurn {
    this.registry.assertWorkAdmission();
    if (this.closed) {
      throw new CodexHarnessError({ category: "transport", message: "codex harness is closed" });
    }
    // Render synchronously so a render throw surfaces to the caller here; the rest of
    // the setup (launch, thread/start, turn/start) is deferred into the events
    // generator so a setup throw surfaces to the owner's for-await (its trip > throw >
    // terminal precedence handles it), exactly as the Claude adapter defers query
    // creation.
    const rendered = this.render(request);
    this.activePolicyAdmission = admitPolicyTurn(request.phase);
    this.turnClosed = false;
    this.activeTurnId = undefined;
    this.dispatchStartedAt = undefined;
    this.childUsageLanes.clear();
    this.pendingChildUsage.clear();
    this.stopRequested = false;
    this.stopTurn = undefined;
    this.pendingCodexError = undefined;
    this.retryCodexError = undefined;
    this.finalCodexErrorSeen = false;
    this.rateLimits = new CodexRateLimitObserver();
    this.turnOrdinal += 1;
    this.projectionCounter = 0;
    this.issuedProjectionIds = new Set();
    this.childTurnItems = 0;
    this.childTurnBytes = 0;
    this.outbox = [];

    return {
      events: this.runTurn(request, rendered),
      requestStop: (reason) => this.requestStop(reason),
      readContext: (timeoutMs) => this.readContext(timeoutMs),
      close: () => this.close(),
    };
  }

  // --- process-safety surface: delegate to the registry (it owns the epoch/reap/
  //     dispose logic). Only CodexHarness implements these optional members. --------

  quiesceChildren(request: BoundaryRequest): Promise<ChildQuiescence> {
    return this.registry.quiesceChildren(request.deadlineMs);
  }

  reapProcesses(request: BoundaryRequest, closedEpoch: number): Promise<ProcessReap> {
    return this.registry.reapProcesses(request.deadlineMs, closedEpoch);
  }

  disposeTools(request: BoundaryRequest): Promise<ToolDisposal> {
    return this.registry.disposeTools(request.deadlineMs);
  }

  // --- per-turn control ---------------------------------------------------------

  /** Request the in-flight turn stop by interrupting the thread's active turn. This is
   *  a CANCELLATION REQUEST, not a process kill (rule: "request root stop"). Best-effort
   *  and fire-and-forget; a failed interrupt never surfaces as a turn failure. */
  private requestStop(_reason: "terminal" | "cancel" | "timeout"): void {
    this.stopRequested = true;
    const transport = this.transport;
    const threadId = this.threadId;
    const turnId = this.activeTurnId;
    if (transport && threadId !== undefined && turnId !== undefined) {
      this.interruptOnTransport({ threadId, turnId }).catch(() => {
        /* interrupt is best-effort; the terminal/EOF path settles the turn */
      });
    }
    // End the stream even when it is wedged in a pending broker callback. The sticky
    // stopRequested bit also covers the lazy-generator window before stopTurn exists.
    this.stopTurn?.();
  }

  /** Bounded lead-context read. Codex exposes no characterized context-window RPC yet,
   *  so this returns `undefined` (absence) rather than fabricate a reading. The contract
   *  is bounded + swallow-to-undefined on absence/error/hang; immediate-undefined honors
   *  it. Deferred to a later milestone when a context source is measured. */
  private async readContext(_timeoutMs: number): Promise<HarnessContext | undefined> {
    return undefined;
  }

  /** Idempotent root iterator/transport closure ONLY. Closes the turn's iteration and
   *  the shared root transport (idempotent); it does NOT drain children, kill groups or
   *  reap — that is quiesce/reap/dispose. Public so the executor's terminal cleanup can
   *  close the transport (rejecting any straggler request) after the registry reaps the
   *  provider root; the per-turn `HarnessTurn.close` seam routes here too. */
  close(): Promise<void> {
    if (this.closeCompletion) return this.closeCompletion;
    let resolve!: () => void;
    let reject!: (error: unknown) => void;
    const completion = new Promise<void>((done, fail) => { resolve = done; reject = fail; });
    this.closeCompletion = completion;
    this.registry.retainCleanup(completion);
    void this.closeOwned().then(resolve, reject);
    return completion;
  }

  /** Reversible preflight fence; retirement still uses close(). */
  suspendRefreshAdmission(): CodexAuthSuspensionLease {
    if (this.closed || this.appServerAuth === undefined) {
      throw new Error("codex authentication suspension is unavailable");
    }
    const lease = this.appServerAuth.suspendRefreshAdmission();
    return {
      drain: () => lease.drain(),
      assertHealthy: () => {
        if (this.closed) throw new Error("codex authentication suspension is unavailable");
        lease.assertHealthy();
      },
      resume: () => lease.resume(),
    };
  }

  /** Caller must first prove every registered root has reaped. */
  async settleReapedAuth(): Promise<void> {
    await this.appServerAuth?.settleReapedAuth();
  }

  private async closeOwned(): Promise<void> {
    this.settleResumeAttempt();
    const transition = this.phaseTransition?.current;
    if (transition?.verifiedHarness === this) transition.verifiedHarness = undefined;
    if (this.verifiedTransition?.verifiedHarness === this)
      this.verifiedTransition.verifiedHarness = undefined;
    this.verifiedTransition = undefined;
    this.closed = true;
    this.turnClosed = true;
    this.stopRequested = true;
    // Wake a run loop wedged in a pending broker callback so the generator returns rather
    // than hang on that await while the transport is torn down underneath it.
    this.stopTurn?.();
    this.appServerAuth?.closeAdmissionAndCancel();
    let primary: unknown;
    let failed = false;
    try { await this.transport?.close(); }
    catch (error) { primary = error; failed = true; }
    try { await this.appServerAuth?.drainInterceptedRequests(); }
    catch (error) {
      if (failed) throw new AggregateError([primary, error], "codex harness close failed");
      throw error;
    }
    if (failed) throw primary;
  }

  /** Shared stop path for an owner abort / watchdog / requestStop / close: interrupt the
   *  turn (a cancellation REQUEST, not a process kill) and mark the stream closed. The
   *  pending effect's process cleanup is the registry's reap job at the safety boundary
   *  (quiesce/reap), not the harness's — here we only guarantee the STREAM ends. */
  private endTurnOnStop(): void {
    this.requestStop("cancel");
    this.turnClosed = true;
  }

  // --- setup + stream -----------------------------------------------------------

  // --- projection outbox (issue #1583) ---------------------------------------------

  /** Queue one projected event for the turn `ordinal` and wake the run loop. Dropped when that
   *  turn's stream is no longer live (a late callback settling after its turn ended). */
  private emitProjected(ev: HarnessEvent, ordinal: number): void {
    if (ordinal !== this.liveProjectionTurn) return;
    this.outbox.push({ event: ev, ready: ++this.readinessOrdinal });
    const wake = this.wakeOutbox;
    this.wakeOutbox = undefined;
    wake?.();
  }

  /** Resolves once the outbox holds at least one event. Only the run loop awaits it, and it
   *  races one at a time, so a single wake slot suffices; a superseded waiter simply never
   *  resolves (it is only ever referenced by a race that already settled). */
  private outboxReady(): Promise<"outbox"> {
    if (this.outbox.length > 0) return Promise.resolve("outbox");
    return new Promise((resolve) => {
      this.wakeOutbox = (): void => resolve("outbox");
    });
  }

  /** Before a stream-failure throw: give every bound dispatch of turn `ordinal` its synthesized,
   *  unconfirmed error completion and yield the drained outbox, so the lead lane settles instead
   *  of lingering. The caller throws AFTER this returns; a consumer that keeps pulling gets the
   *  throw, and one that stops early (return()) simply never sees it. */
  private *closeDispatchesOnFailure(ordinal: number): Generator<HarnessEvent> {
    this.closeOpenDispatches(ordinal, DISPATCH_STREAM_FAILED);
    yield* this.drainOutbox();
  }

  /** Yield every queued projected event, including any queued while a yield was pending. */
  private *drainOutbox(): Generator<HarnessEvent> {
    for (let ev = this.outbox.shift(); ev !== undefined; ev = this.outbox.shift()) yield this.emitted(ev.event);
  }

  private async *runTurn(request: RunTurnRequest, rendered: RenderedCodexRun): AsyncGenerator<HarnessEvent> {
    this.registry.assertWorkAdmission();
    this.assertOpen();
    this.latchModel(rendered);
    const ordinal = this.turnOrdinal;
    this.liveProjectionTurn = ordinal;

    // A local watchdog/cancel (owner-aborted signal) ends the stream FIRST (rule 9).
    // requestStop()/close() also settle it via `stopTurn`, so a turn wedged in a pending
    // broker callback ends promptly and does not depend on a new notification arriving.
    let onAbort: (() => void) | undefined;
    let settleStop: (() => void) | undefined;
    const abortPromise = new Promise<"aborted">((resolve) => {
      settleStop = (): void => resolve("aborted");
      this.stopTurn = settleStop;
      if (request.signal.aborted || this.stopRequested) {
        resolve("aborted");
        return;
      }
      onAbort = (): void => resolve("aborted");
      request.signal.addEventListener("abort", onAbort, { once: true });
    });

    const deferred: { note: CodexNotification; bytes: number }[] = [];
    let deferredBytes = 0;
    const refuse = (transport: CodexTransport, note: CodexNotification): void => {
      if (note.kind === "activity" && note.requestId !== undefined)
        this.safeRespond(transport, note.requestId, { ok: false, code: "not_active_turn", message: "callback does not match the active turn" });
    };
    let responseWait: ReturnType<typeof codexInitialResponseWait> | undefined;
    const refuseDeferred = (): void => {
      const transport = this.transport;
      if (transport) for (const entry of deferred) refuse(transport, entry.note);
      deferred.length = 0;
      deferredBytes = 0;
    };

    try {
      // startTurn returns a lazy iterable. A stop may arrive before its first next();
      // honor that request without launching a provider root or starting model work.
      if (request.signal.aborted || this.stopRequested) {
        this.turnClosed = true;
        return;
      }
      if (!await this.prepareThread(request, rendered)) {
        this.turnClosed = true;
        return;
      }
      this.assertOpen();
      const transport = this.transport!;
      const notes = this.notes!;

      // PRD #3247 M2: advisory catalog probe, before the abort check so a stop during it is honoured.
      await this.runCatalogProbe(request, abortPromise, request.signal);

      this.assertOpen();
      // 3. Stop before sending model work if cancellation arrived during thread setup.
      if (request.signal.aborted || this.stopRequested) {
        this.turnClosed = true;
        return;
      }
      const threadId = this.threadId;
      if (threadId === undefined)
        throw new CodexHarnessError({ category: "protocol", message: "codex prepared thread is unavailable" });
      this.activeTurnId = await this.startTurnRpc(transport, threadId, request, rendered, request.signal, request.rootDispatch,
        () => {
          this.assertOpen();
          if (this.phaseModelVerificationRequired || this.phaseTransition?.current?.pending)
            this.verifyPreparedPhaseModel(request);
          if (this.resumedRoot) this.attemptedResumedRoot = {
            threadId, ordinal, transition: this.verifiedTransition?.pending ? this.verifiedTransition : undefined,
          };
        });
      // Local setup ends at the turn/start acknowledgment. The first model response gets its own
      // provider allowance, once per owned root (a present setup budget marks a fresh provider root).
      responseWait = codexInitialResponseWait(
        this.connectionBudget === undefined ? undefined : this.providerFirstResponseMs, threadId, this.activeTurnId);
      this.connectionBudget = undefined;
      // Issue #5115: the run notice is told once turn/start was accepted, like the report below, so it never
      // describes an effort that was not sent. The owner dedups per model; it never throws into the turn.
      try {
        const notice = this.leadEffortDecision(request, rendered).notice;
        if (notice) request.onProviderEffortNotice?.(notice);
      } catch (err) {
        this.log.warn("provider effort notice failed", { error: err instanceof Error ? err.message : String(err) });
      }
      // PRD #3244: report only once turn/start was accepted, so `codex_sent` never describes a turn
      // that was cancelled or refused before dispatch.
      if (this.runtimeConfigPending) {
        this.runtimeConfigPending = false;
        this.reportRuntimeConfig(request, rendered);
      }
      if (request.signal.aborted || this.stopRequested) {
        // A stop during launch/thread/turn setup could not name a turn earlier. Now
        // that activeTurnId exists, issue the best-effort interrupt and end cleanly.
        this.endTurnOnStop();
        return;
      }

      // Usage lineage is one row per executor claim leg, not per provider epoch. Emit the marker
      // explicitly after thread start/resume + turn/start so a resumed claim gets one even though
      // the pinned app-server emits no thread/started on thread/resume. Internal epoch recreations
      // pass emitClaimInit=false, and this latch prevents another marker on later turns in epoch 0.
      if (this.emitClaimInit && !this.claimInitEmitted) {
        this.claimInitEmitted = true;
        yield this.emitted({ kind: "initialized", model: this.currentModel, sessionId: this.threadId });
      }

      // One reader, one serial effect mapping, one Bash-only Read observation, and a bounded FIFO. Readiness is stamped
      // at handoff, including while the consumer is suspended at a yield.
      type ReadState = { promise: Promise<void>; source: Promise<IteratorResult<CodexNotification>>;
        ready?: number; step?: IteratorResult<CodexNotification>; error?: unknown; failed?: boolean };
      type Mapping = { promise: Promise<void>; bash?: boolean; bytes?: number; ready?: number; event?: HarnessEvent; error?: unknown; failed?: boolean };
      let read: ReadState | undefined;
      let mapping: Mapping | undefined;
      let observation: Mapping | undefined;
      let terminal: CodexNotification | undefined;
      let terminalSeen = false;
      // Eligibility is scheduling only; routeToolCall still owns identity, grants and replies.
      const activeTool = (note: CodexNotification): string | undefined => {
        if (note.kind !== "activity" || note.requestId === undefined || note.method !== "item/tool/call")
          return undefined;
        const p = asObject(note.params);
        if (!p || asString(p.threadId) !== this.threadId || asString(p.turnId) !== this.activeTurnId)
          return undefined;
        const tool = asString(p.tool);
        return tool === undefined ? undefined : canonicalizeCodexToolName(tool);
      };
      const beginMapping = (note: CodexNotification, bytes?: number): void => {
        const state: Mapping = { promise: Promise.resolve(), bash: activeTool(note) === "Bash", bytes };
        state.promise = this.mapNote(transport, note, request.signal).then(
          event => { state.event = event; state.ready = ++this.readinessOrdinal; },
          error => { state.error = error; state.failed = true; state.ready = ++this.readinessOrdinal; },
        );
        if (bytes !== undefined) observation = state;
        else mapping = state;
      };
      for (;;) {
        if (this.turnClosed || request.signal.aborted || this.stopRequested) {
          this.endTurnOnStop();
          refuseDeferred();
          this.closeOpenDispatches(ordinal, DISPATCH_STOPPED);
          yield* this.drainOutbox();
          return;
        }
        responseWait.assertOpen();
        // A retained read can fail while the consumer is suspended at a yield.
        // Keep normal readiness/drain ordering, but never admit a queued callback
        // once EOF or failure is already known.
        const readEnded = read?.ready !== undefined && (read.failed || read.step?.done);
        if (!mapping && !observation && deferred.length > 0 && !readEnded) {
          const entry = deferred.shift()!;
          deferredBytes -= entry.bytes;
          beginMapping(entry.note);
        }
        // Search the single bounded collection for the oldest Read only while Bash
        // is pending. Keep its budget charged until settlement; failures block siblings.
        if (mapping?.bash && mapping.ready === undefined && !observation && !readEnded) {
          const index = deferred.findIndex(entry => activeTool(entry.note) === "Read");
          if (index >= 0) {
            const entry = deferred.splice(index, 1)[0]!;
            beginMapping(entry.note, entry.bytes);
          }
        }
        if (!read && !terminalSeen) {
          const source = this.pendingNote ?? notes.next();
          this.pendingNote = source;
          const state: ReadState = { source, promise: Promise.resolve() };
          state.promise = source.then(
            step => {
              if (!step.done) responseWait?.observe(step.value);
              state.step = step; state.ready = ++this.readinessOrdinal;
            },
            error => { state.error = error; state.failed = true; state.ready = ++this.readinessOrdinal; },
          );
          read = state;
        }
        if (terminal && !mapping && !observation && deferred.length === 0) {
          beginMapping(terminal);
          terminal = undefined;
          // The active terminal is mapped without starting another notification read.
        }
        const readReady = read?.ready ?? Infinity;
        const outboxReady = this.outbox[0]?.ready ?? Infinity;
        const effectReady = mapping?.ready ?? Infinity;
        const observationReady = observation?.ready ?? Infinity;
        const mappedReady = Math.min(effectReady, observationReady);
        if (outboxReady < readReady && outboxReady < mappedReady) {
          yield this.emitted(this.outbox.shift()!.event);
          continue;
        }
        if (mappedReady < readReady) {
          const completed = observationReady < effectReady ? observation! : mapping!;
          if (completed === observation) {
            deferredBytes -= completed.bytes!;
            observation = undefined;
          } else mapping = undefined;
          if (completed.failed) {
            refuseDeferred();
            yield* this.closeDispatchesOnFailure(ordinal);
            throw completed.error;
          }
          const mapped = completed.event!;
          if (mapped.kind === "turn_finished") {
            // The executor stops at its first terminal. Give already-admitted callbacks
            // one event-loop turn to publish delayed bindings/usage before closing dispatches.
            // Do not wait for child completion here: the executor cancels open children
            // only after receiving the terminal. Each callback remains independently owned
            // by the broker; a still-unproved lane is discarded at this boundary.
            if (this.pendingToolCalls.size > 0) {
              let flush: ReturnType<typeof setImmediate> | undefined;
              try {
                await Promise.race([
                  Promise.allSettled(this.pendingToolCalls), abortPromise,
                  new Promise<void>(resolve => { flush = setImmediate(resolve); }),
                ]);
              } finally {
                if (flush !== undefined) clearImmediate(flush);
              }
            }
            if (this.turnClosed || request.signal.aborted || this.stopRequested) {
              this.endTurnOnStop();
              this.closeOpenDispatches(ordinal, DISPATCH_STOPPED);
              yield* this.drainOutbox();
              return;
            }
            this.closeOpenDispatches(ordinal, DISPATCH_OPEN_AT_TURN_END);
            yield* this.drainOutbox();
            this.pendingChildUsage.clear();
            yield this.emitted(mapped);
            if (this.pendingToolCalls.size > 0)
              await Promise.race([Promise.allSettled(this.pendingToolCalls), abortPromise]);
            yield* this.drainOutbox();
            return;
          }
          yield this.emitted(mapped);
          continue;
        }
        if (readReady === Infinity) {
          await Promise.race([
            abortPromise, this.outboxReady(), responseWait.ready,
            ...(read ? [read.promise] : []),
            ...(mapping ? [mapping.promise] : []),
            ...(observation ? [observation.promise] : []),
          ]);
          continue;
        }
        const consumed = read!;
        read = undefined;
        if (this.pendingNote === consumed.source) this.pendingNote = undefined;
        if (consumed.failed) {
          refuseDeferred();
          yield* this.closeDispatchesOnFailure(ordinal);
          throw consumed.error;
        }
        const step = consumed.step!;
        if (step.done) {
          refuseDeferred();
          yield* this.closeDispatchesOnFailure(ordinal);
          throw new CodexHarnessError({
            category: "protocol",
            message: "codex app-server stream ended before turn completion",
          });
        }
        // The explicit claim init above replaces the root thread/started event without adding a
        // second neutral activity. Child/foreign thread starts still flow through demux/mapNote.
        if (step.value.kind === "thread_started" && step.value.threadId === this.threadId) {
          continue;
        }
        // PRD #1332 C4a: reconcile every typed token-usage note into the per-model accountant
        // BEFORE the demux, so BOTH root and demuxed-child usage is captured off this single
        // consumer. An unknown/unregistered thread id is dropped inside record() (never
        // attributed to root). Adopted complete responses also queue accounting records before
        // demux; the original note still routes to the child sink or root `activity` below.
        // Rate-limit account snapshots have no thread identity. Observe before child demux;
        // those snapshots remain pure liveness, without rate-limit metadata in the run feed.
        if (step.value.kind === "rate_limits_updated") this.rateLimits.observe(step.value.rateLimits);
        this.recordUsageNote(step.value);
        await this.deliverIncompleteNotice();
        // CHILD-THREAD DEMUX (part C). A frame carrying a REGISTERED child thread id is a
        // delegated child's frame: route its CONTENT to the child controller's sink and
        // NEVER map/yield that content on the root loop. But routing must still count as
        // LIVENESS for the root's idle watchdog: while the parent callback is admitted,
        // the watchdog is suspended. Outside that interval, the root driveCodexTurn
        // re-arms idle on every event it consumes (codex-executor.ts). After routing,
        // yield a CONTENT-FREE `activity` carrying ONLY the ROOT thread id (no items,
        // no child text) so child traffic remains visible to the root watchdog without leaking any child
        // content onto the root frame stream. The reducer treats `activity` as pure
        // liveness (no message, no frame). The `size > 0` guard keeps the non-delegation
        // path (no child sinks) BYTE-IDENTICAL to before this edit.
        if (this.childSinks.size > 0) {
          const childId = noteThreadId(step.value);
          if (childId !== undefined) {
            const sink = this.childSinks.get(childId);
            if (sink !== undefined) {
              sink.push(step.value);
              yield this.emitted({ kind: "activity", sessionId: this.threadId });
              continue;
            }
          }
        }
        if (step.value.kind === "turn_completed" &&
            step.value.threadId === this.threadId && step.value.turnId === this.activeTurnId) {
          terminalSeen = true;
          terminal = step.value;
          continue;
        }
        if (step.value.kind === "activity" && step.value.requestId !== undefined) {
          if (mapping || observation || deferred.length > 0) {
            let bytes: number;
            try {
              bytes = deferred.length + (observation ? 1 : 0) >= 4096 ? Infinity : boundedJsonBytes(step.value, 64 * 1024 * 1024 - deferredBytes);
            } catch {
              // This request is not yet in deferred: refuse it explicitly before
              // failing siblings; routeToolCall still owns the active callback's reply.
              refuse(transport, step.value);
              refuseDeferred();
              yield* this.closeDispatchesOnFailure(ordinal);
              throw new CodexHarnessError({ category: "protocol", message: "codex deferred request accounting failed" });
            }
            // Bound before admission. Overflow refuses this request and all queued siblings;
            // the already-dispatched callback retains routeToolCall's sole reply ownership.
            if (deferred.length + (observation ? 1 : 0) >= 4096 || bytes > 64 * 1024 * 1024 - deferredBytes) {
              refuse(transport, step.value);
              refuseDeferred();
              yield* this.closeDispatchesOnFailure(ordinal);
              throw new CodexHarnessError({ category: "protocol", message: "codex deferred request queue overflow" });
            }
            deferred.push({ note: step.value, bytes });
            deferredBytes += bytes;
          } else {
            beginMapping(step.value);
          }
          continue;
        }
        yield this.emitted(await this.mapNote(transport, step.value, request.signal));
      }
    } finally {
      responseWait?.clear();
      refuseDeferred();
      // An attempted resumed turn may persist new work before its RPC reply or replay boundary.
      // A later epoch must not baseline that work away as history of this same claim.
      this.settleResumeAttempt(ordinal);
      if (onAbort) request.signal.removeEventListener("abort", onAbort);
      if (this.stopTurn === settleStop) this.stopTurn = undefined;
      // Close the outbox for this turn: a callback settling after the stream ended drops its
      // projection rather than leaking it into a later turn. Only the turn that still owns the
      // outbox clears it, so a late finally (an abandoned iterator returned after a newer turn
      // went live) cannot wipe the newer turn's queue or wake slot.
      if (this.liveProjectionTurn === ordinal) {
        this.liveProjectionTurn = undefined;
        this.outbox = [];
        this.childUsageLanes.clear();
        this.pendingChildUsage.clear();
        this.wakeOutbox = undefined;
      }
      await this.deliverIncompleteNotice();
    }
  }

  private async deliverIncompleteNotice(): Promise<void> {
    if (this.closed || !this.onTokenUsageIncomplete || !this.accountant.takeIncompleteNotice()) return;
    // One attempt per shared claim. A rejected diagnostic is nonfatal, with no retry.
    const notice = this.accountant.incompleteNoticeText!;
    const text = this.phaseTransition?.current?.boundaryUncertain
      ? notice.replace("Execution continues.", "Implementation is stopped. Resume retries; Cancel ends the run.")
      : notice;
    try { await this.onTokenUsageIncomplete(text); } catch { /* diagnostic delivery is nonfatal */ }
  }

  private connectionBudget?: () => number;

  private async ensureRoot(signal?: AbortSignal): Promise<void> {
    this.registry.assertWorkAdmission();
    if (this.transport) {
      // A prior startup may have failed after the root was registered. Re-enter the
      // pinned auth owner so its poison state remains the explicit failure, and never
      // proceed merely because a transport object exists.
      await this.appServerAuth?.authenticate(this.transport, signal, this.connectionBudget);
      this.assertOpen();
      if (!this.notes) this.notes = this.transport.notifications();
      return;
    }
    this.connectionBudget = codexConnectionBudget(this.authMode);
    const reservation = this.registry.reserveLaunch("provider");
    if (reservation.kind !== "reserved") {
      throw new CodexHarnessError({ category: "protocol", message: "codex provider launch admission is closed" });
    }
    let launched: CodexLaunchRootResult;
    try {
      launched = await this.launchRootSeam({
        kind: "provider",
        provider: this.provider,
        model: this.currentModel ?? this.provider.model,
        cwd: this.workspace,
        ownedDataRoot: this.homeDir,
        credentialValue: this.appServerAuth === undefined ? this.credentialValue : undefined,
      });
    } catch (error) {
      if (!(error instanceof ProviderLaunchPrevented)) {
        // A failed native startup has no exact-attempt cleanup certificate.
        this.registry.markLaunchCleanupUnconfirmed();
      }
      this.registry.cancelReservation(reservation.reservation);
      throw error instanceof ProviderLaunchPrevented ? error.control : error;
    }
    // No await may separate the retirement fence from work registration. A late root
    // still belongs to this registry, but only through rejected-root cleanup custody.
    const admission = !this.closed && this.registry.registerRoot(reservation.reservation, launched.root);
    if (!admission || !admission.ok) {
      this.registry.retainRejectedRoot(reservation.reservation, launched.root);
      const deadlineAt = Date.now() + REGISTRY_ADMISSION_TEARDOWN_DEADLINE_MS;
      const remaining = () => Math.max(0, deadlineAt - Date.now());
      const bounded = async (work: Promise<unknown>): Promise<void> => {
        // Expiry revokes authority, never ownership of a started close/disposal.
        try { await work; }
        catch { this.registry.markLaunchCleanupUnconfirmed(); }
        if (remaining() <= 0) this.registry.markLaunchCleanupUnconfirmed();
      };
      // Three attempts share one deadline; a failed channel does not skip root settlement.
      await this.registry.retainCleanup((async () => {
        await bounded(launched.transport.close());
        const reaped = await this.registry.reapRoot(launched.root, remaining()).catch(() => undefined);
        if (!reaped?.ok) this.registry.markLaunchCleanupUnconfirmed();
        await bounded(this.registry.disposeTools(remaining()).then(outcome => {
          if (outcome.kind !== "disposed") this.registry.markLaunchCleanupUnconfirmed();
        }));
      })());
      this.assertOpen();
      throw new CodexHarnessError({ category: "protocol", message: "codex provider root failed registry admission" });
    }
    const raw = launched.transport;
    const registry = this.registry;
    this.rawTransport = raw;
    this.transport = {
      get protocolFailure() { return raw.protocolFailure; },
      request: (method, params, opts) => registry.admitWork(() => raw.request(method, params, opts)),
      notify: (method, params) => { registry.assertWorkAdmission(); raw.notify(method, params); },
      respond: (id, response) => { registry.assertWorkAdmission(); raw.respond(id, response); },
      notifications: () => {
        registry.assertWorkAdmission();
        const notes = raw.notifications();
        return {
          [Symbol.asyncIterator]() { return this; },
          // A parked read has no bound of its own (it ends only when the transport closes, which is
          // itself retained), so closure refuses new reads but a seal does not join a pending one.
          next: async () => { registry.assertWorkAdmission(); return notes.next(); },
          return: notes.return ? value => registry.retainCleanup(notes.return!(value)) : undefined,
        };
      },
      installServerRequestInterceptor: raw.installServerRequestInterceptor?.bind(raw),
      close: () => registry.retainCleanup(raw.close()),
    };
    // The pinned initialize/initialized/login sequence completes before any thread/model
    // work. The auth owner has no reference to the model callback broker.
    await this.registry.admitWork(() => this.appServerAuth?.authenticate(this.transport!, signal, this.connectionBudget) ?? Promise.resolve());
    this.assertOpen();
    // Single-consumer: obtain the notifications iterator exactly once for the root.
    this.notes = this.transport.notifications();
    this.log.debug("codex provider root launched", { supervisorPid: launched.supervisorPid });
  }

  /** The thread/start (and thread/resume) config, pinned fail-closed ON THE WIRE: the
   *  canonical project is EXPLICITLY untrusted and `project_doc_max_bytes = 0`, and there
   *  is NEVER a hook-trust bypass. The stock config.toml (config.ts) already pins these;
   *  re-asserting them on start/resume is defense-in-depth against a promoted trust. */
  private threadConfig(): Record<string, unknown> {
    return {
      project_doc_max_bytes: 0,
      projects: { [this.workspace]: { trust_level: "untrusted" } },
    };
  }

  /** The raw `model` / `reasoningEffort` of the last thread/start or thread/resume response; every
   *  other field is ignored. Used by reportRuntimeConfig and verifyPreparedPhaseModel. */
  private threadResponse: { model?: unknown; reasoningEffort?: unknown } | undefined;
  /** Set when a thread is established; cleared when its runtime config is reported after the first
   *  accepted turn/start on it. */
  private runtimeConfigPending = false;

  /** PRD #3244 M2: report the thread's resolved model and effort to the owner. Effort is the value
   *  sent on turn/start when there is one (`codex_sent`), else the thread's configured effort
   *  (`codex_runtime_default`; absent or null is `unknown`). Never throws into the turn. */
  private reportRuntimeConfig(request: RunTurnRequest, rendered: RenderedCodexRun): void {
    const cb = request.onRuntimeConfig;
    if (!cb) return;
    try {
      const response = this.threadResponse;
      const model = decodeObservedModel(response?.model);
      // An `off` slot sends nothing, so the thread's own configured level is not evidence of what was sent. A mapped
      // level that replaced a built-in request is what was sent (the requested effort reports separately).
      const off = this.leadEffortOff(request);
      const sent = this.leadEffortDecision(request, rendered).effort;
      const reported = off ? undefined : mapObservedEffort(response?.reasoningEffort);
      const obs: RuntimeConfigObservation = {
        ...(model !== undefined ? { model } : {}),
        modelEvidence: model !== undefined ? "codex_thread_response" : "unknown",
        ...(sent !== undefined
          ? { effort: mapObservedEffort(sent), effortEvidence: "codex_sent" as const }
          : reported !== undefined
            ? { effort: reported, effortEvidence: "codex_runtime_default" as const }
            : { effortEvidence: "unknown" as const }),
      };
      cb(obs);
    } catch (err) {
      this.log.warn("runtime config callback failed", { error: err instanceof Error ? err.message : String(err) });
    }
  }

  private async startThread(
    transport: CodexTransport,
    rendered: RenderedCodexRun,
    signal: AbortSignal,
  ): Promise<string> {
    // issue #2213: synchronous, immediately before the provider dispatch (also checked in the transport).
    assertResidueQuarantineOpen("provider_turn");
    const res = await transport.request<{ thread?: { id?: string }; model?: unknown; reasoningEffort?: unknown }>(
      "thread/start",
      {
        model: this.currentModel,
        modelProvider: this.provider.name,
        cwd: this.workspace,
        approvalPolicy: "never",
        // Run roots must persist their rollout under CODEX_HOME so approval and
        // cooperative-checkpoint root recreation can adopt it and thread/resume.
        // Child and advice threads remain ephemeral because they are never resumed.
        ephemeral: false,
        environments: [],
        dynamicTools: buildCodexDynamicTools(rendered.leadGrants),
        config: this.threadConfig(),
        developerInstructions: rendered.leadPrompt.systemPrompt,
      },
      { signal, deadlineMs: this.connectionBudget?.() },
    );
    const id = res?.thread?.id;
    if (typeof id !== "string" || id.length === 0) {
      throw new CodexHarnessError({ category: "protocol", message: "codex thread/start returned no thread id" });
    }
    this.threadResponse = { model: res.model, reasoningEffort: res.reasoningEffort };
    return id;
  }

  private async resumeThread(
    transport: CodexTransport,
    request: RunTurnRequest,
    rendered: RenderedCodexRun,
  ): Promise<string> {
    const resumeId = request.resumeSessionId;
    let res: { thread?: { id?: string }; model?: unknown; reasoningEffort?: unknown };
    // issue #2213: before the try, so the typed refusal is never read by the resume-remap catch.
    assertResidueQuarantineOpen("provider_turn");
    try {
      res = await transport.request<{ thread?: { id?: string }; model?: unknown; reasoningEffort?: unknown }>(
        "thread/resume",
        {
          threadId: resumeId,
          excludeTurns: true,
          model: this.currentModel,
          modelProvider: this.provider.name,
          cwd: this.workspace,
          approvalPolicy: "never",
          config: this.threadConfig(),
          developerInstructions: rendered.leadPrompt.systemPrompt,
        },
        { signal: request.signal, deadlineMs: this.connectionBudget?.() },
      );
    } catch (error) {
      // Only a provider rejection of thread/resume is a lost lineage. Transport
      // timeouts, EOF, and cancellation must retain their original failure path.
      if (request.signal.aborted || !(error instanceof CodexTransportError) ||
          error.failure.category !== "protocol" ||
          !error.message.startsWith("codex app-server returned a JSON-RPC error")) throw error;
      throw new CodexResumeError();
    }
    const id = res?.thread?.id;
    if (typeof id !== "string" || id.trim().length === 0)
      throw new CodexHarnessError({ category: "protocol", message: "codex thread/resume returned no thread id" });
    this.threadResponse = { model: res.model, reasoningEffort: res.reasoningEffort };
    return id;
  }

  private async startTurnRpc(
    transport: CodexTransport,
    threadId: string,
    request: RunTurnRequest,
    rendered: RenderedCodexRun,
    signal: AbortSignal,
    dispatch?: RunTurnRequest["rootDispatch"],
    onDispatch?: () => void,
  ): Promise<string> {
    const params: Record<string, unknown> = {
      threadId,
      input: [{ type: "text", text: rendered.leadPrompt.prompt }],
      // A cold thread/resume in pinned Codex does not restore the thread/start
      // environment selection. Reassert the empty selection on every turn so a
      // resumed root cannot inherit the provider's native execution environment.
      environments: [],
    };
    if (this.currentModel !== undefined) params.model = this.currentModel;
    // Issue #5115: the provider model-map rule decides the effort. `off` sends none (the runtime then adds no
    // reasoning.effort for the gateway name); a level replaces a request that is uzi's own built-in default.
    const sentEffort = this.leadEffortDecision(request, rendered).effort;
    if (sentEffort !== undefined) params.effort = sentEffort;
    // Retry only preparation when negotiation invalidates an unsent permit.
    // Cancellation and the executor's run wall or owner revision admission deadline
    // bound preparation before any provider attempt starts.
    do {
      await dispatch?.prepare();
      signal.throwIfAborted();
    } while (dispatch?.check() === false);
    // No await separates the final local controls/source/capture guard from send.
    signal.throwIfAborted();
    this.assertOpen();
    // issue #2213: synchronous, immediately before the provider dispatch (also checked in the transport).
    assertResidueQuarantineOpen("provider_turn");
    onDispatch?.();
    this.admissionAttempt = this.admissionReporter?.begin(threadId);
    this.dispatchStartedAt = this.nowMs();
    // A sent RPC can spend even if its acknowledgement never arrives.
    this.assertOpen();
    const res = await transport.request<{ turn?: { id?: string } }>("turn/start", params, { signal, deadlineMs: this.connectionBudget?.() });
    const id = res?.turn?.id;
    if (typeof id !== "string" || id.length === 0) {
      throw new CodexHarnessError({ category: "protocol", message: "codex turn/start returned no turn id" });
    }
    this.admissionAttempt?.bind(id);
    return id;
  }

  // --- frame → neutral event ----------------------------------------------------

  /** Map one decoded {@link CodexNotification} to exactly one {@link HarnessEvent}.
   *  Server→client tool-call requests are intercepted here (routed to the broker and
   *  answered via `transport.respond`) and surfaced as `activity`, never as a frame. */
  private async mapNote(
    transport: CodexTransport,
    note: CodexNotification,
    signal?: AbortSignal,
  ): Promise<HarnessEvent> {
    this.admissionAttempt?.observe(note);
    switch (note.kind) {
      case "rate_limits_updated":
        return { kind: "activity", sessionId: this.threadId };
      case "thread_started":
        // The active root's notification is consumed in runTurn because its explicit claim init
        // already carried the same session. Only a child/foreign start reaches here as liveness.
        return { kind: "activity", sessionId: note.threadId };
      case "turn_started":
        return { kind: "activity", sessionId: note.threadId };
      case "token_usage_updated":
        // PRD #1332 C4a: the token accounting already happened in the run loop before the
        // demux; on the event stream this is pure liveness (no frame, no items). A child's
        // token-usage note never reaches here (the demux routes it to the child sink first).
        return { kind: "activity", sessionId: note.threadId };
      case "codex_error": {
        // Final-non-retrying wins even without a known classification. Retry context is
        // independent of terminal selection and contains no raw provider text.
        if (note.threadId === this.threadId && note.turnId === this.activeTurnId) {
          const rawInfo = asObject(asObject(note.params)?.error)?.codexErrorInfo;
          if (note.willRetry === false) {
            this.finalCodexErrorSeen = true;
            this.retryCodexError = undefined;
            this.pendingCodexError = normalizeCodexErrorInfo(rawInfo);
          } else if (note.willRetry === true && !this.finalCodexErrorSeen) {
            this.retryCodexError = normalizeCodexErrorInfo(rawInfo);
          }
        }
        return { kind: "activity", sessionId: note.threadId };
      }
      case "turn_completed": {
        // The harness serves ONLY the ACTIVE root turn. A terminal for a stale turn id or
        // a child/foreign thread is liveness ONLY — it must never end the active stream
        // or emit `turn_finished`, or a stale/child completion could end the root turn.
        // Keeping the loop waiting also means a later clean EOF without the REAL terminal
        // still protocol-throws (unexpected-EOF), never a fabricated success.
        if (note.threadId !== this.threadId || note.turnId !== this.activeTurnId) {
          return { kind: "activity", sessionId: note.threadId };
        }
        // A same-chunk refresh is intercepted before this terminal reaches the queue.
        // Do not publish success until every accepted auth operation settles; a sticky
        // protocol poison throws here instead of allowing the terminal through.
        await this.appServerAuth?.drainInterceptedRequests();
        const terminal = this.decodeTerminal(note);
        return { kind: "turn_finished", terminal, sessionId: note.threadId };
      }
      case "activity": {
        if (note.requestId !== undefined) {
          // Refresh is the only non-tool request admitted here. It is consumed by the
          // narrow auth owner before the broker lane, so no credential authority becomes
          // model-visible through a callback.
          if (await this.appServerAuth?.handleServerRequest(transport, note, signal)) {
            return { kind: "activity", sessionId: this.threadId };
          }
          // A server→client request. Only the tool-call lane routes to the broker; any
          // other server-initiated request is answered fail-closed as unsupported.
          if (note.method === "item/tool/call") {
            const routed = await this.routeToolCall(transport, note.requestId, note.params);
            if (routed !== undefined) {
              // A TRUSTED ROOT signal callback the broker ACCEPTED (submit_plan/signal_done/
              // checkpoint/report_progress/questions): surface its scanned signals as a
              // main-origin frame so the run-lane reducer's foldSignals fires. The model reply
              // already went out via routeToolCall (replyOf) — this frame is IN ADDITION, never
              // instead. Every other tool call (denied, non-signal, delegation, or a child/
              // foreign/stale identity) returns undefined and falls through to the
              // `activity` below; an active-turn non-signal root call's projected tool
              // frames (issue #1583) travel separately, on the outbox.
              return {
                kind: "frame",
                origin: { kind: "main" },
                attribution: {},
                items: [],
                signals: routed.signals,
                assistantAuthored: true,
                model: this.currentModel,
                sessionId: this.threadId,
              };
            }
          } else {
            try {
              transport.respond(note.requestId, { error: { code: -32601, message: "unsupported request" } });
            } catch {
              // The owner may close the run-scoped transport while this reply is
              // being prepared. An undeliverable fail-closed response is dropped.
            }
          }
          return { kind: "activity", sessionId: this.threadId };
        }
        const frame = this.decodeItemFrame(note);
        if (frame !== undefined) return frame;
        // A model-issued tool item on the root thread (issue #1800 inclusion evidence); any other
        // item update / unknown method is liveness only.
        if (this.isModelIssuedItem(note)) {
          // issue #3139: native command/file/MCP items count as a lead tool call; a dynamic tool
          // call is projected as a main-origin tool frame (non-signal only) and counted by the reducer.
          if (this.isNativeLeadToolItem(note)) {
            return { kind: "activity", sessionId: this.threadId, modelInitiated: true, leadToolCall: true };
          }
          return { kind: "activity", sessionId: this.threadId, modelInitiated: true };
        }
        return { kind: "activity", sessionId: this.threadId };
      }
    }
  }

  /** Route one `item/tool/call` server→client request to the broker and reply with the
   *  neutral result. The harness FIRST binds the request fail-closed to the ACTIVE
   *  (threadId, activeTurnId): only a callback for the active root turn reaches the broker
   *  (origin `"root"`); any other identity is denied here with a bounded FAILED tool result
   *  and the broker is never called. When the broker IS called, the reply is sent ONLY AFTER
   *  it settles (a broker deny is a FAILED tool RESULT — `success:false` — not a JSON-RPC
   *  error, mirroring the M0 policy-broker). Authority over WHAT a matched callback may do
   *  stays the broker's; the harness only gates WHICH turn's callbacks reach it.
   *
   *  RETURN: a {@link RoutedRootSignal} ONLY when the accepted callback was a TRUSTED ROOT
   *  workflow signal (the caller surfaces its scanned signals on a main-origin frame the
   *  reducer folds); `undefined` for every other outcome — a stale/foreign/absent identity, a
   *  denied signal, a backgrounded DELEGATION, or a non-signal effect (shell/file/mcp) — none
   *  of which may move the run's workflow, so none emits a signals frame. The model reply is
   *  identical in every case (via {@link replyOf}); the return only carries the fold input. */
  private async routeToolCall(
    transport: CodexTransport,
    requestId: number | string,
    params: unknown,
  ): Promise<RoutedRootSignal | undefined> {
    const p = asObject(params) ?? {};
    // A callback is served ONLY for the ACTIVE root turn. We bind on BOTH the raw thread
    // id AND the raw turn id (never folded to this.threadId/activeTurnId), so an absent/
    // stale/foreign identity fails CLOSED. Binding on the turn as well as the thread closes
    // TWO gaps at once: a stale-turn root-signal latch (right thread, wrong turn) and a
    // child/foreign-thread effect running under the root's grants. On ANY mismatch we do
    // NOT call the broker (no effect ever runs) and reply with a bounded FAILED tool result.
    const rawThreadId = asString(p.threadId);
    const rawTurnId = asString(p.turnId);
    const threadId = rawThreadId ?? "";
    const turnId = rawTurnId ?? "";
    const callId = asString(p.callId) ?? "";
    const matchesActive =
      rawThreadId !== undefined &&
      rawThreadId === this.threadId &&
      rawTurnId !== undefined &&
      rawTurnId === this.activeTurnId;
    if (!matchesActive) {
      this.safeRespond(transport, requestId, { ok: false, code: "not_active_turn", message: "callback does not match the active turn" });
      return undefined;
    }
    // `beforeReply` runs once the broker settled (or threw → broker_error) and BEFORE the model
    // reply, so a projected `finished` frame is queued ahead of anything the reply triggers.
    const runAndReply = async (beforeReply?: (result: CallbackResult) => void): Promise<CallbackResult> => {
      let result: CallbackResult;
      try {
        // A matched callback is, by construction, the root turn's — origin is "root".
        result = await this.broker.handleToolCall({ threadId, turnId, callId }, p.tool, p.arguments, "root");
      } catch {
        result = { ok: false, code: "broker_error", message: "the callback failed" };
      }
      try {
        beforeReply?.(result);
      } catch {
        /* projection is best-effort (issue #1583): it never blocks the reply */
      }
      const reply = canonical === "save_draft_plan" && result.ok
        ? { ok: true as const, output: DRAFT_PLAN_ACK } : result;
      this.safeRespond(transport, requestId, reply);
      return result;
    };
    const toolName = asString(p.tool);
    const canonical = toolName !== undefined ? canonicalizeCodexToolName(toolName) : undefined;
    const isSignal = canonical !== undefined && CODEX_SIGNAL_TOOLS.has(canonical);
    // A DELEGATION callback (spawn_agent / the collaboration*/Subagent* family) drives a
    // CHILD turn whose frames THIS root loop demuxes off the SAME transport
    // (registerChildSink). It therefore MUST run CONCURRENTLY with continued note
    // consumption — awaiting it inline would deadlock, because the child's frames would
    // never be read. It runs in the background, tracked in `pendingToolCalls`, and the
    // turn stream flushes it before ending; the broker's own delegate seam guarantees the
    // child settles before this callback (the parent spawn_agent) resolves. A delegation is
    // never a workflow signal, so it emits NO signals frame. runTurn serializes other
    // request mappings locally while its sole reader continues consuming commentary.
    //
    // Issue #1583: the delegation is recorded as a pending dispatch. The lead dispatch frame is
    // emitted only once its child actually starts (bindChildDispatch), and its lead completion
    // is queued once the broker settles, BEFORE the reply; the record is dropped on settle.
    if (canonical !== undefined && CODEX_DELEGATE_TOOLS.has(canonical)) {
      const dispatch = this.recordDispatch(threadId, turnId, callId, p.arguments);
      const task = runAndReply(dispatch === undefined ? undefined : (result) => this.completeDispatch(dispatch, result));
      this.pendingToolCalls.add(task);
      void task.finally(() => {
        this.pendingToolCalls.delete(task);
        if (dispatch !== undefined) this.dispatches.delete(dispatch);
      });
      return undefined;
    }
    // Issue #1583: project every other ACTIVE-TURN root callback (shell/file/mcp/unknown) as a
    // lead tool_use/tool_result pair — Codex hands uzi no tool blocks of its own, so without
    // this the lanes see no tool activity at all. Signal tools are NOT projected (their
    // signals-frame path below stays byte-identical, and the reducer drops signal tool_use
    // anyway); a denied/stale/foreign identity already returned above, unprojected.
    const project = isSignal ? undefined : this.beginToolProjection(callId, canonical, p.arguments);
    const result = await runAndReply(project);
    // Route a TRUSTED ROOT SIGNAL callback's scanned result into the run-lane reducer: when
    // the tool canonicalizes to a signal tool AND the broker ACCEPTED it, `result.output` is
    // the scanned Partial<TurnSignals> (broker.dispatchSignal returns `{ok:true, output:
    // scanned}`), which the caller surfaces on a main-origin signals frame. A DENIED signal
    // (result.ok === false) folds nothing; a non-signal effect (shell/file/mcp) is undefined.
    if (isSignal && result.ok) {
      const signals = result.output as Readonly<Partial<TurnSignals>>;
      // Scrub accepted drafts with the live runtime-token/claim-secret projection
      // seam before the reducer emits them. Sanitize the full text first so a
      // control-split secret matches; MessageBatcher owns the later UTF8 cap.
      return { signals: signals.draftPlans === undefined ? signals : {
        ...signals,
        draftPlans: signals.draftPlans.map((plan) => this.scrubProjected(sanitizeText(plan, emptyCounts()))),
      } };
    }
    return undefined;
  }

  /** Issue #1583: queue the projected `started` tool frame for one root callback NOW (before the
   *  broker is awaited) and return the hook that queues its `finished` frame once the broker
   *  settles. Both frames are main-origin, lead-attributed, share one namespaced id (unique
   *  within the turn), and carry only scrubbed + bounded input/output (see projection.ts). They
   *  carry NO `signals`.
   *
   *  FAIL-SAFE: projection is observability only, so it never throws into the callback path.
   *  A failure projecting the input falls back to `{ truncated: true }`, one projecting the
   *  output to "[projection failed]", and anything else drops the frame; the broker call and
   *  the model reply proceed regardless. */
  private beginToolProjection(
    callId: string,
    canonical: string | undefined,
    args: unknown,
  ): ((result: CallbackResult) => void) | undefined {
    try {
      const ordinal = this.turnOrdinal;
      const id = this.issueProjectionId(ordinal, callId);
      let name: string;
      try {
        name = projectToolName(canonical, this.scrubProjected);
      } catch {
        name = "unknown";
      }
      const frame = (item: HarnessItem): HarnessEvent => this.leadFrame(item);
      let input: unknown;
      try {
        input = projectToolInput(args, this.scrubProjected);
      } catch {
        input = { truncated: true };
      }
      this.emitProjected(frame({ kind: "tool", phase: "started", id, name, input }), ordinal);
      return (result) => {
        let output: string;
        try {
          output = projectToolOutput(!result.ok && result.policyRefusal
            ? { ok: true, output: { code: result.code, message: result.message, policyRefusal: result.policyRefusal } } : result, this.scrubProjected);
        } catch {
          output = "[projection failed]";
        }
        this.emitProjected(frame({ kind: "tool", phase: "finished", id, name, output, isError: !result.ok }), ordinal);
      };
    } catch {
      return undefined;
    }
  }

  /** One projected main-origin, lead-attributed frame carrying `item` (never `signals`). Only a
   *  tool START is marked `assistantAuthored` (the model issued that call); a finished frame is a
   *  result, possibly worker-synthesized, and is never model-processing evidence. */
  private leadFrame(item: HarnessItem): HarnessEvent {
    return {
      kind: "frame",
      origin: { kind: "main" },
      attribution: { agent: "lead" },
      items: [item],
      ...(item.kind === "tool" && item.phase === "started" ? { assistantAuthored: true as const } : {}),
      model: this.currentModel,
      sessionId: this.threadId,
    };
  }

  /** Issue #1583: record one active-turn root delegation callback as a pending dispatch. Its id
   *  comes from the same namespaced, per-turn-unique helper as every projected id; its label is
   *  the `description` arg (scrubbed + bounded) or "". The normalized assignment is
   *  projected separately under the same bound. The role is NOT read here: it is bound
   *  later from what the broker admitted. Fail-safe: undefined on any failure. */
  private recordDispatch(threadId: string, turnId: string, callId: string, args: unknown): DelegationDispatch | undefined {
    try {
      const ordinal = this.turnOrdinal;
      const dispatchId = this.issueProjectionId(ordinal, callId);
      let label = "";
      let instructions: string | undefined;
      try {
        const description = asObject(args)?.description;
        if (typeof description === "string") label = projectLabel(description, this.scrubProjected);
      } catch {
        label = "";
      }
      try {
        const task = delegationTaskInput(args);
        if (task !== undefined) instructions = projectLabel(task, this.scrubProjected);
      } catch {
        // Projection failure must neither disclose raw instructions nor block the child.
      }
      const dispatch: DelegationDispatch = {
        threadId, turnId, callId, dispatchId, label, instructions, ordinal, openedAt: Date.now(), state: "pending",
      };
      this.dispatches.add(dispatch);
      return dispatch;
    } catch {
      return undefined;
    }
  }

  /** Queue the lead completion (`tool_result` for the dispatch id) of a BOUND dispatch whose
   *  broker call settled, and close it. A child tool still open (the child timed out or aborted
   *  mid-tool) first gets its synthesized error `finished` (see {@link closeOpenChildTools}), so
   *  the child frames precede the completion. Runs before the reply; an unbound or already-closed
   *  dispatch (child never started, or the turn stopped first) projects nothing. */
  private completeDispatch(dispatch: DelegationDispatch, result: CallbackResult): void {
    if (dispatch.state !== "bound") return;
    dispatch.state = "closed";
    this.closeOpenChildTools(dispatch);
    let output: string;
    try {
      output = projectToolOutput(!result.ok && result.policyRefusal
        ? { ok: true, output: { code: result.code, message: result.message, policyRefusal: result.policyRefusal } } : result, this.scrubProjected);
    } catch {
      output = "[projection failed]";
    }
    this.emitProjected(
      this.leadFrame({ kind: "tool", phase: "finished", id: dispatch.dispatchId, name: DISPATCH_TOOL_NAME, output, isError: !result.ok }),
      dispatch.ordinal,
    );
  }

  /** Close every dispatch of turn `ordinal`: a BOUND one first gets a synthesized error `finished`
   *  ({@link CHILD_TOOL_UNCONFIRMED}) for each child tool still open, in one child frame, then a
   *  synthesized error completion carrying `content` (its child's settlement is not confirmed); a
   *  pending one can no longer bind. A later real settlement of a closed dispatch projects nothing,
   *  so there is never a duplicate completion. Fail-safe: never throws. */
  private closeOpenDispatches(ordinal: number, content: string): void {
    try {
      for (const dispatch of this.dispatches) {
        if (dispatch.ordinal !== ordinal || dispatch.state === "closed") continue;
        const wasBound = dispatch.state === "bound";
        dispatch.state = "closed";
        // Issue #1864: a still-pending dispatch (reserved, child never bound) is warned too, since
        // it is the likeliest unsettled reservation; only a bound one is projected.
        if (content === DISPATCH_OPEN_AT_TURN_END) this.warnOpenAtTurnEnd(dispatch, wasBound ? "bound" : "pending");
        if (!wasBound) continue;
        this.closeOpenChildTools(dispatch);
        this.emitProjected(
          this.leadFrame({
            kind: "tool",
            phase: "finished",
            id: dispatch.dispatchId,
            name: DISPATCH_TOOL_NAME,
            output: content,
            isError: true,
          }),
          ordinal,
        );
      }
    } catch {
      /* projection is best-effort */
    }
  }

  /** Issue #1864: one worker-log warn for a delegation still open when the lead's turn finished,
   *  naming the dispatch, its `state` (`pending`: reserved but no child bound, so role "" and no
   *  open child tools; `bound`), the child's projected role, its age and the child tools still
   *  open (a count plus at most five sanitized names). Never child text or arguments. Called
   *  BEFORE {@link closeOpenChildTools} clears the open tools. Fail-safe. */
  private warnOpenAtTurnEnd(dispatch: DelegationDispatch, state: "pending" | "bound"): void {
    try {
      const binding = dispatch.child;
      let openCount = 0;
      const names: string[] = [];
      for (const queue of binding?.openTools.values() ?? []) {
        for (const open of queue) {
          openCount += 1;
          if (names.length >= 5) continue;
          const name = String(open.name).replace(/[^A-Za-z0-9_.-]/g, "_").slice(0, 64);
          if (name !== "") names.push(name);
        }
      }
      this.log.warn("codex delegation open at turn end", {
        dispatch_id: dispatch.dispatchId,
        state,
        role: binding?.role ?? "",
        age_ms: Math.max(0, Date.now() - dispatch.openedAt),
        open_child_tools: openCount,
        open_child_tool_names: names,
      });
    } catch {
      /* diagnostics are best-effort */
    }
  }

  /** Emit a synthesized error `finished` for every child tool of `dispatch` still open (oldest
   *  first per raw id), so none is left running once its dispatch closes. Fail-safe. */
  private closeOpenChildTools(dispatch: DelegationDispatch): void {
    try {
      const binding = dispatch.child;
      if (binding === undefined || binding.openTools.size === 0) return;
      const closers: HarnessItem[] = [];
      for (const queue of binding.openTools.values()) {
        for (const open of queue) {
          closers.push({ kind: "tool", phase: "finished", id: open.id, name: open.name, output: CHILD_TOOL_UNCONFIRMED, isError: true });
        }
      }
      binding.openTools.clear();
      this.emitChildItems(binding, closers);
    } catch {
      /* projection is best-effort */
    }
  }

  /** A namespaced projected id not yet issued this turn: a colliding id (a reused call id, or
   *  two that sanitise identically) gets a `-n<counter>` suffix until it is unique. */
  private issueProjectionId(ordinal: number, callId: string): string {
    this.projectionCounter += 1;
    let base: string;
    try {
      base = projectedId(this.idNonce, ordinal, callId, this.projectionCounter, this.scrubProjected);
    } catch {
      // A throwing scrub must not drop the projection: fall back to the counter id, which
      // carries no provider-supplied text at all.
      base = projectedId(this.idNonce, ordinal, "", this.projectionCounter);
    }
    let id = base;
    while (this.issuedProjectionIds.has(id)) {
      this.projectionCounter += 1;
      id = `${base}-n${this.projectionCounter}`;
    }
    this.issuedProjectionIds.add(id);
    return id;
  }

  /** Reply to a server→client tool-call with a broker {@link CallbackResult}, mapped to the
   *  app-server reply shape. Best-effort: an undeliverable reply into a closed transport
   *  (an owner abort/close raced this pending callback) is dropped, NEVER thrown. */
  private safeRespond(transport: CodexTransport, requestId: number | string, result: CallbackResult): void {
    try {
      transport.respond(requestId, this.replyOf(result));
    } catch {
      /* transport closed underneath a late reply; the run settles via its terminal/abort */
    }
  }

  /** Map a broker {@link CallbackResult} to the app-server tool reply shape
   *  (`{ result: { success, contentItems } }`, mirroring e2e/codex-m0/policy-broker.mjs).
   *  The stable machine `code` and human `message` are already bounded by the broker; a
   *  denial is returned as `success:false` so it lands as a failed tool result. */
  private replyOf(result: CallbackResult): { result: unknown } {
    const text = result.ok ? this.stringifyOutput(result.output)
      : result.memoryPressure ? JSON.stringify(result.memoryPressure)
      : result.policyRefusal ? JSON.stringify({ code: result.code, message: result.message, policyRefusal: result.policyRefusal }) : result.message;
    return { result: { success: result.ok, contentItems: [{ type: "inputText", text }] } };
  }

  private stringifyOutput(output: unknown): string {
    if (typeof output === "string") return output;
    try {
      return JSON.stringify(output) ?? "";
    } catch {
      return "";
    }
  }

  /** Decode an `item/completed` note carrying assistant content into a `frame`; return
   *  undefined for a non-assistant item OR a non-active-thread item (the caller yields
   *  `activity`). Usage and model ride the frame (call basis), bounded/redacted through
   *  {@link normalizeCodexUsage} so no raw provider blob is retained. */
  private decodeItemFrame(note: Extract<CodexNotification, { kind: "activity" }>): HarnessEvent | undefined {
    if (note.method !== "item/completed") return undefined;
    const params = asObject(note.params);
    // Bind the frame to the ACTIVE root thread. `item/completed` carries NO turnId (only a
    // threadId), so we bind on threadId ONLY: the item's own thread id must be PRESENT and
    // EQUAL to this.threadId. A child/foreign/absent thread id yields undefined so the
    // caller surfaces `activity`, never a {origin:{kind:"main"}} frame for a non-root thread.
    if (params === undefined || params.threadId !== this.threadId) return undefined;
    const item = asObject(params.item);
    if (!item) return undefined;
    const items = this.decodeItemContent(item);
    if (items.length === 0) return undefined;
    const usage = normalizeCodexUsage(item.usage, "call");
    return {
      kind: "frame",
      origin: { kind: "main" },
      attribution: {},
      items,
      usage,
      assistantAuthored: true,
      model: this.currentModel,
      sessionId: this.threadId,
    };
  }

  /** True for an item/started note (never item/completed) of a model-issued tool item type on
   *  the ACTIVE root thread. userMessage and unknown types are not model-issued. */
  private isModelIssuedItem(note: Extract<CodexNotification, { kind: "activity" }>): boolean {
    // Issue #1800: only a tool START proves the model issued it this turn; a completion is a result
    // (possibly of an item started before this turn) and is never inclusion evidence.
    if (note.method !== "item/started") return false;
    const params = asObject(note.params);
    if (params === undefined || params.threadId !== this.threadId) return false;
    const type = asString(asObject(params.item)?.type);
    return type === "commandExecution" || type === "fileChange" || type === "mcpToolCall" || type === "dynamicToolCall";
  }

  private isNativeLeadToolItem(note: Extract<CodexNotification, { kind: "activity" }>): boolean {
    const type = asString(asObject(asObject(note.params)?.item)?.type);
    return type === "commandExecution" || type === "fileChange" || type === "mcpToolCall";
  }

  // VERIFIED 2026-09-10: the native both-image packaged proof drove pinned Codex
  // 0.153.2 and confirmed its active agent-message form decodes to a non-empty public
  // frame. The alternate spellings and reasoning arm remain compatibility cases; do
  // not add or rename a type on a guess. An unrecognized type intentionally falls
  // through to `[]`, which the caller surfaces as `activity` (never a frame).
  private decodeItemContent(item: Record<string, unknown>): HarnessItem[] {
    const type = asString(item.type);
    if (type === "agentMessage" || type === "assistantMessage" || type === "agent_message") {
      return extractText(item).map((text) => ({ kind: "text", text }));
    }
    if (type === "reasoning") {
      return extractText(item).map((text) => ({ kind: "thinking", text }));
    }
    return [];
  }

  /** Observe usage in inbound order. Outbound turn/start is not a replay boundary. */
  private recordUsageNote(note: CodexNotification): void {
    if (this.closed) return;
    this.assertPhaseBoundaryCertain();
    const root = noteThreadId(note) === this.threadId;
    if (this.resumedRoot && root &&
        ((note.kind === "turn_started" && note.turnId === this.activeTurnId) ||
         (note.kind === "turn_completed" && note.turnId === this.activeTurnId))) {
      if (!this.resumeBoundarySeen) {
        // A matching completion without a start cannot prove the historical boundary.
        if (note.kind === "turn_completed" && this.attemptedResumedRoot?.transition?.pending) {
          this.settleResumeAttempt();
          this.assertPhaseBoundaryCertain();
        }
        if (note.kind === "turn_started" && this.resumeReplay)
          this.accountant.record(this.threadId!, this.resumeReplay, true);
        else if (!this.accountant.hasBaseline(this.threadId!))
          this.accountant.markIncomplete(this.threadId!, "missing_replay_boundary");
        if (note.kind === "turn_started") {
          const transition = this.phaseTransition?.current;
          if (transition?.pending && transition === this.verifiedTransition &&
              transition.verifiedHarness === this && transition.threadId === this.threadId) {
            this.accountant.beginModelSegment(transition.threadId, transition.model);
            transition.pending = false;
          }
        }
        this.resumeBoundarySeen = true;
      }
    }
    if (note.method !== "thread/tokenUsage/updated") return;
    if (this.resumedRoot) {
      const threadId = noteThreadId(note);
      const turnId = note.kind === "token_usage_updated"
        ? note.turnId : asString(asObject(note.params)?.turnId);
      // Unknown thread identity or malformed root turn identity cannot establish root
      // usage. Foreign/child turn IDs do not taint root; retain opaque nonblank IDs as-is.
      if (threadId === undefined || threadId.trim() === "" ||
          (root && (turnId === undefined || turnId.trim() === ""))) {
        this.accountant.markIncomplete(this.threadId!, "invalid_identity",
          !this.resumeBoundarySeen && (turnId === this.activeTurnId || turnId === undefined || turnId.trim() === ""));
        return;
      }
    }
    if (this.resumedRoot && root) {
      if (this.resumeBoundarySeen && note.kind === "token_usage_updated" &&
          note.turnId !== this.activeTurnId) return;
      if (note.kind !== "token_usage_updated") {
        const turnId = asString(asObject(note.params)?.turnId);
        this.accountant.markIncomplete(this.threadId!, "invalid_raw_usage",
          !this.resumeBoundarySeen && turnId === this.activeTurnId,
          { predicate: "untyped usage notification" });
        return;
      }
      const validation = validResumedUsage(note);
      if (!validation.ok) {
        // A malformed current-live note is attempted work, not recoverable history.
        const turnId = note.turnId;
        this.accountant.markIncomplete(this.threadId!, "invalid_raw_usage",
          !this.resumeBoundarySeen && turnId === this.activeTurnId, validation.diagnostic);
        return;
      }
      if (!this.resumeBoundarySeen) {
        if (note.turnId === this.activeTurnId) {
          this.accountant.markIncomplete(this.threadId!, "missing_replay_boundary");
          return;
        }
        // Multiple/stale replay snapshots may precede the boundary. Pick the largest full
        // snapshot before registering it; never move an existing claim baseline.
        if (!this.resumeReplay || note.usage.total.totalTokens > this.resumeReplay.total.totalTokens)
          this.resumeReplay = note.usage;
        return;
      }
      // Late historical/duplicate replay is not new work.
      if (note.turnId !== this.activeTurnId) return;
    }
    if (note.kind !== "token_usage_updated") return;
    const adopted = this.accountant.record(note.threadId, note.usage);
    if (!adopted || !adopted.pricingEvidenceComplete) return;
    const { last, model } = adopted;
    if (last.cachedInputTokens + last.cacheWriteInputTokens > last.inputTokens) return;
    const lane = root ? { agent: "lead" } : this.childUsageLanes.get(note.threadId);
    const event: Extract<HarnessEvent, { kind: "usage_record" }> = {
      kind: "usage_record",
      attribution: lane ?? {},
      responseId: randomUUID(),
      model,
      usage: Object.freeze({
        input_tokens: Math.max(0, last.inputTokens - last.cachedInputTokens - last.cacheWriteInputTokens),
        cache_read_input_tokens: last.cachedInputTokens,
        cache_creation_input_tokens: last.cacheWriteInputTokens,
        output_tokens: last.outputTokens,
      }),
      sessionId: this.threadId,
    };
    if (lane) this.emitProjected(event, this.turnOrdinal);
    else if (this.childSinks.has(note.threadId)) {
      // Only adopted responses of an active harness child await startup binding.
      // A failed startup/unregister, terminal, abort or stream failure discards them.
      const pending = this.pendingChildUsage.get(note.threadId) ?? [];
      pending.push(event);
      this.pendingChildUsage.set(note.threadId, pending);
    }
  }

  /** Decode a `turn/completed` note into a neutral {@link HarnessTerminal}. Outcome is
   *  success only for status `completed`; anything else (incl. absent) is fail-closed
   *  `failed`. A terminal PROVIDER failure is DATA here — it is never also thrown. */
  private decodeTerminal(note: Extract<CodexNotification, { kind: "turn_completed" }>): HarnessTerminal {
    const turn = asObject(asObject(note.params)?.turn);
    const rawStatus = note.status ?? asString(turn?.status);
    // Normalize through the single-source-of-truth module so no raw provider field
    // (arbitrary status, secret-bearing turn.error, or a multi-megabyte usage blob) is
    // ever retained: subtype/outcome come from the CLOSED vocabulary, errors are provider-
    // text-free, and usage is a bounded numeric-only subset.
    const { subtype, outcome } = normalizeCodexStatus(rawStatus);
    // PRD #1534: prefer the active turn's final non-retrying method:"error" classification,
    // falling back to the terminal turn.error's codexErrorInfo. Both go through the same
    // single-source normalizer, so only a CLOSED classification token + a bounded httpStatus
    // are ever surfaced — no raw provider text (message/additionalDetails/misalignment).
    const fromTerminal = normalizeCodexErrorInfo(asObject(turn?.error)?.codexErrorInfo);
    const classification = pickCodexClassification(this.pendingCodexError, fromTerminal);
    const errors = normalizeCodexTerminalErrors(subtype, outcome, classification);
    const policyRefusal = outcome === "failed" && isPolicyRefusalTag(classification?.classification) && this.policyAdmission
      ? validatePolicyRefusal({
        ...this.policyAdmission, event: "provider_policy_refusal", provider: "codex",
        category: "policy_refusal", origin: "root", policy_tag: classification.classification,
      })
      : undefined;
    // PRD #1332 C4a/C4b: attach the per-model token accounting as the result-frame `modelUsage`,
    // now carrying each model's closed `costStatus` (and `costUSD` when metered) projected from
    // the run's auth mode against the D5 price table (C4b). The reducer emits
    // `terminal.usage.wire.modelUsage`, so the reconciled deltas + cost ride out there. When no
    // usage was reconciled and no model is incomplete, aggregateByModel() is undefined and the
    // terminal usage is left byte-identical to before C4a. `now` is the real clock at the terminal point; the price
    // table keeps the injectable-clock seam (D5) so the Sol boundary is deterministic in tests.
    // Custom providers remain unpriced even when their model IDs match vendor IDs.
    const pricing = this.authMode === undefined || this.authMode === "provider"
      ? undefined : { authMode: this.authMode, now: new Date() };
    const modelUsage = this.accountant.aggregateByModel(pricing);
    // An ambiguous base turn usage must not bypass the incomplete claim accounting.
    const usage = attachModelUsage(this.accountant.usageIncomplete
      ? undefined : normalizeCodexUsage(turn?.usage, "turn"), modelUsage);
    // The RUN-level API-equivalent cost: metered/unreported, folded with D5's unreported
    // dominance. Undefined auth mode leaves it `unreported` (price-free), matching `modelUsage`.
    const cost = pricing === undefined ? { kind: "unreported" as const } : deriveCodexRunCost(modelUsage);
    const usageLimit = outcome === "failed" && classification?.classification === "usageLimitExceeded";
    // Only the selected closed classification can identify a provider gateway limit.
    // Normalized HTTP status exists only on accepted structured transport variants.
    const gatewayLimit = isCodexProviderGatewayLimit(outcome, this.authMode, classification);
    const limitEvidence = usageLimit && this.authMode !== "provider" ? this.rateLimits.classify(this.authMode) : undefined;
    const durationMs = Math.max(0, Math.floor(this.nowMs() - (this.dispatchStartedAt ?? this.nowMs())));
    return {
      outcome,
      subtype,
      errors,
      ...(limitEvidence ? { limitEvidence } : {}),
      ...(policyRefusal ? { policyRefusal } : {}),
      usage,
      metrics: { cost, durationMs, wire: { duration_ms: durationMs } },
      failure: {
        // Deferred, invoked only at the owner's classification point. The category now comes
        // from the CLOSED classification MAP (never invented from a raw provider status), and
        // the message suffix is the CLOSED display token plus a bounded http status only — no
        // raw provider text (message/additionalDetails/misalignment) is ever retained. When
        // there is no classification the message stays based on the CLOSED subtype alone and
        // the category defaults to "unknown", byte-identical to before #1534.
        materialize: (limit): HarnessThrownFailure => {
          if (gatewayLimit) {
            const original = new LimitReachedError({ rateLimitType: PROVIDER_GATEWAY_LIMIT });
            return { failure: { category: "rate_limit", message: original.message }, original };
          }
          if (usageLimit && limit !== undefined) {
            const original = new LimitReachedError({ resetsAtMs: limit.resetsAtMs, rateLimitType: limit.window });
            return { failure: { category: "rate_limit", message: original.message, limit }, original };
          }
          const suffix = classification !== undefined ? ` (${formatCodexClassification(classification)})` : "";
          const original = policyRefusal
            ? new ProviderPolicyRefusal(policyRefusal)
            : new CodexTurnFailedError(usageLimit ? "codex turn failed: failed (usageLimitExceeded)" : `codex turn failed: ${subtype}${suffix}`, classification, usageLimit ? "rate_limited" : undefined);
          const category = classification?.category ?? "unknown";
          return { failure: { category, message: original.message }, original };
        },
      },
    };
  }
}
