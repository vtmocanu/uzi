// Neutral harness contract (PRD #1146 / #1106 M2, milestone m1).
//
// The provider-neutral type surface the run lane is being extracted behind. It
// has NO provider SDK import. Domain shapes stay type-only; the shared local
// refusal vocabulary imports only trusted worker errors. The
// Claude adapter (`claude-harness.ts`) and the pure reducer (`harness-reducer.ts`)
// speak these types; `sdk-executor.ts` remains the workflow owner that drives
// them. See `e2e/codex-m0/harness-contract.md` §Contracts for the accepted design
// (this file authors the M2 subset with a live referent; the process-safety and
// delegation surface is deferred to M3/M4 and intentionally omitted here so knip's
// zero-unused-export gate stays green).

import type { Readable, Writable } from "node:stream";
import { TrustedExecutionRefusal } from "./trusted-execution-refusal.js";
import type { CodeCrossCheckToolAccess } from "./code-cross-check-tools.js";
import type { EmittedMessage } from "./executor.js";
import type { PrSummaryClaim } from "./signals.js";
import type { PluginLoadError } from "./plugin-errors.js";
import type {
  AskUserQuestion,
  Milestone,
  MilestoneProgress,
  Proposal,
} from "./protocol.js";

// Process-local capture provenance. Only safety.captureOperation records it;
// consumers cannot reconstruct it from error text, copied fields or JSON.
const captureFailures = new WeakMap<object, Readonly<{
  deadlineExpired: boolean; childCleanupFailed: boolean; externallyAborted: boolean; actionRevoked?: true;
}>>();

export function recordCaptureFailure(error: object, failure: {
  deadlineExpired: boolean; childCleanupFailed: boolean; externallyAborted: boolean; actionRevoked?: true;
}): void {
  captureFailures.set(error, Object.freeze({ ...failure }));
}

export function captureFailureOf(error: unknown) {
  return error !== null && typeof error === "object" ? captureFailures.get(error) : undefined;
}

/** Local identity of the epoch whose cleanup could not be proven. */
export class EpochCleanupUnprovenError extends TrustedExecutionRefusal {
  readonly #safety: CodexExecutionSafety;

  constructor(safety: CodexExecutionSafety) {
    super("prior Codex epoch cleanup unproven");
    this.#safety = safety;
  }

  get safety(): CodexExecutionSafety { return this.#safety; }
}

export type HarnessKind = "claude" | "codex";
/** Closed set of effort levels a claim may carry. Keep in lockstep with Go `agenttmpl.EffortLevels`.
 *  `runtime` is a server-side preference token that is resolved before the claim and never appears
 *  on one, so it is deliberately absent here. */
export const HARNESS_EFFORTS = ["low", "medium", "high", "xhigh", "max"] as const;
export type HarnessEffort = (typeof HARNESS_EFFORTS)[number];
export function isHarnessEffort(value: unknown): value is HarnessEffort {
  return typeof value === "string" && (HARNESS_EFFORTS as readonly string[]).includes(value);
}
/** The closed set of a custom-provider model-map entry's optional `effort` (issue #5115): the
 *  claim effort levels plus `off`, which asks the worker to send no reasoning effort for that
 *  model. Keep in lockstep with the api `providers.ModelEntry.Effort` validation. */
export const PROVIDER_MODEL_EFFORTS = [...HARNESS_EFFORTS, "off"] as const;
export type ProviderModelEffort = (typeof PROVIDER_MODEL_EFFORTS)[number];
export type SessionPresence = "present" | "absent" | "unknown";
export type JsonObject = Readonly<Record<string, unknown>>;

// Missing measurements mean unavailable, never zero. These are independent,
// non-overlapping input buckets; output includes reasoning when reported.
// An adapter must leave a bucket absent if it cannot establish its semantics.
export interface HarnessTokens {
  inputUncachedTokens?: number;
  inputCacheReadTokens?: number;
  inputCacheWriteTokens?: number;
  inputTotalTokens?: number;
  outputTokens?: number;
  reasoningOutputTokens?: number; // subset of outputTokens, never added again
}

export type HarnessCost =
  | { kind: "metered"; usd: number; source: "provider" | "price_table" }
  | { kind: "unreported" };

export interface HarnessModelUsage {
  tokens: HarnessTokens;
  cost: HarnessCost;
}

export interface HarnessUsage {
  basis: "call" | "turn" | "session";
  tokens: HarnessTokens;
  models?: Readonly<Record<string, HarnessModelUsage>>;
  // Exact existing uzi output fields. These are not used for lifecycle logic.
  // Call wire: attach as payload.usage to one surviving item.
  // Result wire: attach as payload.usage and payload.modelUsage respectively.
  wire?: { usage: unknown; modelUsage?: unknown };
}

export interface HarnessContext {
  used: number;
  window: number;
  pct: number;
}

// The reducer requests the lead context read (fire-and-forget) and later awaits
// it; the adapter owns the bounded, never-throwing read (Claude: 2000ms). This is
// the neutral seam that keeps the reducer SDK-free while the placement decision —
// "which item survived signal filtering" — stays in the reducer.
export interface HarnessContextHook {
  request(): void;
  get(): Promise<HarnessContext | undefined>;
}

export interface HarnessMetrics {
  turnCount?: number;
  durationMs?: number;
  cost: HarnessCost;
  // Optional normalized measurements do not replace D0's exact wire values.
  wire?: {
    num_turns?: unknown;
    duration_ms?: unknown;
    total_cost_usd?: unknown;
  };
}

export interface HarnessRateLimit {
  status: string; // preserve an unknown status; it is not implicitly rejected
  resetsAtMs?: number;
  window?: string; // unvalidated provider vocabulary; API owns its allowlist
}

export interface HarnessLimitEvidence {
  explicitExhaustion: boolean;
  latest?: HarnessRateLimit;
}

export interface HarnessLimitFailure {
  resetsAtMs?: number;
  window?: string;
}

export type HarnessErrorCategory =
  | "aborted"
  | "timeout"
  | "authentication"
  | "authorization"
  | "policy_refusal"
  | "rate_limit"
  | "model"
  | "effort"
  | "transport"
  | "tool"
  | "protocol"
  | "session_missing"
  | "unknown";

export interface HarnessError {
  category: HarnessErrorCategory;
  message: string;
  limit?: HarnessLimitFailure;
}

// In-memory exception only. Never serialize original or spread it into a frame.
// The Claude compatibility boundary may rethrow the original Error unchanged.
export interface HarnessThrownFailure {
  failure: HarnessError;
  original: unknown;
}

export type HarnessOrigin =
  | { kind: "main" }
  | { kind: "subagent"; role?: string; instanceId?: string }
  | { kind: "unknown" };

// A separate presentation contract. Claude intentionally projects some replay
// frames to agent="lead" even when their origin is a subagent invocation.
export interface HarnessAttribution {
  agent?: string;
  agentInstance?: string;
  agentLabel?: string;
}

export type HarnessSignalName =
  | "save_draft_plan"
  | "submit_plan"
  | "signal_done"
  | "ask_user"
  | "report_progress"
  | "checkpoint"
  | "park_run";

export type HarnessItem =
  | { kind: "text"; text: string }
  | { kind: "thinking"; text: string }
  | {
      kind: "tool";
      phase: "started";
      id?: string;
      name?: string;
      input?: unknown;
      signal?: HarnessSignalName;
    }
  | {
      kind: "tool";
      phase: "finished";
      id?: string;
      name?: string;
      output?: unknown;
      isError?: boolean;
    };

export interface HarnessTerminal {
  policyRefusal?: import("./provider-policy-refusal.js").PolicyRefusalPayload;
  outcome: "success" | "failed";
  // Exact uzi display subtype and String-mapped provider error array.
  subtype: string;
  errors: readonly string[];
  // issue #1088: the raw provider-error signal threaded from decodeResult so the
  // executor can classify a transient provider outage (429/500/502/503/529, or a 403
  // Cloudflare edge block page whose title is in `resultText`, issue #4271) and PARK
  // via recovery_wait rather than terminal-fail. A 529 arrives as an api-error frame
  // whose `errors` array is EMPTY (the text is in `resultText`), so these are the only
  // signal available. All optional: absent on any non-provider-error terminal.
  apiErrorStatus?: number | null;
  resultText?: string;
  terminalReason?: string;
  // Issue #3767: the result frame's literal `is_error === true` (Claude lane only).
  isError?: boolean;
  // Deferred compatibility construction, independent of display subtype.
  // Invoke only at the lane's existing terminal-classification point.
  failure?: HarnessTerminalFailure;
  // Issue #5065 (Claude lane only): the raw result frame is the CLI's local refusal to resume a
  // session whose transcript it never saved (`isResumeRefusalResultFrame` against the requested
  // resume id). Shape evidence only; the executor still requires `rawFramesBefore === 0`.
  resumeRefusalShape?: true;
  // Issue #5065 (Claude lane only): how many raw SDK messages this query yielded before the result
  // frame, counting partial `stream_event` frames that are consumed without being decoded into an
  // event and init/system frames. 0 means the result was the query's very first frame.
  rawFramesBefore?: number;
  // Issue #5065: set only by the Claude barrier probe, which holds a resume-refusal verdict it could
  // not verify; the executor threads it into the refusal error so an unrecovered refusal rethrows it.
  barrierHold?: Error;
  usage?: HarnessUsage;
  metrics: HarnessMetrics;
  limitEvidence?: HarnessLimitEvidence;
  // Issue #4574: the CLOSED Codex error classification the selected terminal carried (the same
  // value the failure message suffix is built from; never raw provider text). Set ONLY by the
  // Codex advice decoder (codex-advice-harness.ts decodeTerminal); the provider judge reads it
  // through its pass-owned settlement record.
  readonly codexClassification?: {
    readonly classification: string;
    readonly category: HarnessErrorCategory;
    readonly httpStatus?: number;
  };
}

export interface HarnessTerminalFailure {
  // No raw provider event escapes this closure. It privately retains values
  // whose truthiness/conversion cannot be reconstructed from display fields.
  // With limit facts, construct the original typed limit exception; without
  // them, construct the existing generic terminal exception. May itself throw
  // during malformed-value conversion, at this call site, never during decode.
  materialize(limit?: HarnessLimitFailure): HarnessThrownFailure;
}

export interface HarnessEventMeta {
  // Every input event is liveness, including ignored/partial provider frames.
  // IDs are accepted lazily and may occur on otherwise ignored frames.
  sessionId?: string;
  rateLimit?: HarnessRateLimit;
  // Existing detector runs on every raw message, including ignored kinds.
  orphanInstanceFrameKind?: string;
}

export type HarnessEvent = HarnessEventMeta &
  (
    // `modelInitiated` (Codex only): the model itself issued a tool or item on the active root
    // thread (command, file change, MCP/dynamic tool call). Absent on pure lifecycle liveness.
    // `leadToolCall` (Codex only): a root native command/file/MCP item started this turn (issue
    // #3139 stall signal); dynamic tool calls reach the reducer as main-origin tool frames instead.
    | { kind: "activity"; modelInitiated?: true; leadToolCall?: true }
    // issue #1562 (ADR-1562): `freshSession` marks that this SDK process did NOT
    // continue the requested session (no resume requested, or the init session_id
    // differed). Threaded to projectInit so the persisted init frame gains
    // `fresh_session: true`. Optional and absent on a Codex init (unflagged).
    // issue #1888: `pluginErrors` carries the init frame's decoded `plugin_errors`
    // (parsePluginErrors, fail-closed); the key is omitted when none were reported.
    | {
        kind: "initialized";
        model?: string;
        freshSession?: boolean;
        pluginErrors?: readonly PluginLoadError[];
        // issue #2014: the usage leg (one query()) this init opens; stamped on the persisted init
        // frame with the SDK session id. Claude run lane only; absent on a Codex init.
        legId?: string;
      }
    | {
        kind: "frame";
        origin: HarnessOrigin;
        attribution: HarnessAttribution;
        items: readonly HarnessItem[];
        usage?: HarnessUsage; // call basis only on assistant-derived frames
        model?: string;
        // Neutral scanned-signal carrier: the workflow signals the adapter read
        // off this raw frame's tool_use blocks (scanSignals), main-thread-gated by
        // the adapter. This is NOT an EmittedMessage transport — persisted output
        // travels through `items` — it is the reducer's signal-fold input.
        signals?: Readonly<Partial<TurnSignals>>;
        // Issue #1800: model-authored output (an assistant message / root model item).
        // Never set on a user, tool_result or replay frame. Read by evidencesModelProcessing.
        assistantAuthored?: true;
      }
    | {
        kind: "usage_record";
        attribution: HarnessAttribution;
        responseId: string;
        model: string;
        usage: Readonly<{
          input_tokens: number;
          cache_read_input_tokens: number;
          cache_creation_input_tokens: number;
          output_tokens: number;
        }>;
      }
    | {
        kind: "turn_finished";
        terminal: HarnessTerminal;
        // issue #2014: the usage leg and its highest ordinal when this result was decoded,
        // stamped on the persisted result frame (`leg_id`, `usage_through`). Claude run lane only.
        usageStamp?: { legId: string; usageThrough: number };
      }
  );

/** The SDK's placeholder model name on a worker-synthesized assistant frame (e.g. the
 *  "you've hit your limit" notice): such a frame was never produced by the model. */
const SYNTHETIC_MODEL = "<synthetic>";

/**
 * Issue #1800: the ONE definition of "the model processed this turn", shared by both harnesses.
 * An owner follow-up is stamped included only when the turn carrying it reaches this point, so a
 * turn that starts and then dies before the model answered (provider-transient exhaustion, a
 * rate-limit-rejected empty turn, a transport error) keeps the follow-up for the next claim.
 *
 * True only for a MAIN-thread, assistant-authored frame (`assistantAuthored`) carrying model
 * output (items), usage or a scanned signal (a signal-only tool call is still the model acting).
 * A subagent frame, a user/tool_result frame and a replayed user frame never count: they do not
 * show the lead model read the follow-up, so a failing lead turn must keep it for retry. Also
 * excluded: a synthetic frame (a worker-written notice such as
 * the usage-limit message). A terminal NEVER counts: its num_turns is positive even for a
 * limit-rejected turn ([rate_limit_event rejected, synthetic assistant, result is_error
 * num_turns 1]), and the executors run this before the reducer classifies the terminal, so
 * trusting it would stamp a follow-up the model never read.
 * Codex also counts an `activity` marked `modelInitiated`: a turn that acts only through
 * commands, file changes or MCP/dynamic tool items (no agent message) still proves the model read
 * the prompt, since the model issued them. Codex has no synthetic limit frame, so this is safe
 * there; Claude never sets the marker, so its rule is unchanged.
 * False for lifecycle events: `initialized` (Claude system/init, Codex claim init), unmarked
 * `activity` (rate_limit_event, thread/started, turn/started, token usage) and `turn_finished`.
 */
export function evidencesModelProcessing(event: HarnessEvent): boolean {
  if (event.kind === "activity") return event.modelInitiated === true;
  if (event.kind === "frame") {
    if (event.origin.kind !== "main" || event.assistantAuthored !== true) return false;
    if (event.model === SYNTHETIC_MODEL) return false;
    return event.items.length > 0 || event.usage !== undefined || Object.keys(event.signals ?? {}).length > 0;
  }
  return false;
}

// Tool inheritance is distinct from an explicitly empty allowlist. Conversion
// of today's absent/null/empty template tools to inherit occurs upstream once.
export type HarnessToolSet =
  | { kind: "inherit" }
  | { kind: "allow"; names: readonly string[] };

export interface HarnessAgent {
  description: string;
  prompt: string;
  model?: string;
  /** The template's per-agent effort pin; absent = follow the run's effort. */
  effort?: HarnessEffort;
  tools: HarnessToolSet;
  deniedTools: readonly string[];
  toolServers: readonly string[];
  skills: readonly string[]; // canonical bare names, explicit [] disables all
}

/** A level the runtime reported, in the stored vocabulary (`other` for an unrecognized one). */
export type ObservedEffort =
  | "none" | "minimal" | "low" | "medium" | "high" | "xhigh" | "max" | "ultra" | "other";

/** PRD #3244 M2: what the runtime itself reported for the lead's model and effort. `effort: null`
 *  with real evidence means the runtime sent no effort; `undefined` plus `unknown` means no reading. */
export interface RuntimeConfigObservation {
  model?: string;
  modelEvidence: "claude_init" | "codex_thread_response" | "unknown";
  effort?: ObservedEffort | null;
  effortEvidence: "claude_init" | "claude_get_settings" | "codex_sent" | "codex_runtime_default" | "unknown";
}

export interface RunTurnRequest {
  /** Called at most once per turn from the adapter's own path; the adapter never lets it throw into
   *  the turn. Absent when the owner does not want a reading for this turn. */
  onRuntimeConfig?: (obs: RuntimeConfigObservation) => void;
  /** Worker-owned lazy root dispatch boundary, after all asynchronous setup. */
  rootDispatch?: { prepare(): Promise<void>; check(): boolean | void };
  semanticPlanning?: import("./semantic-plan.js").SemanticPlanning;
  /** Worker has materialized and bound the current claim evidence reader. */
  ciEvidencePrepared?: boolean;
  /** Worker-derived eligibility for owner-decision requests, never a model declaration. */
  ownerDecisionRequested?: boolean;
  /** The run's text redactor, applied to agent-authored signal text before the parse-time clamps. */
  redactText?: (text: string) => string;
  /** Worker-derived park admission; never supplied by the model. */
  parkRunSupported?: boolean;
  /** Worker-derived, phase-independent run eligibility (issue kind, non-interactive); phase authority stays with the broker. */
  nonInteractiveIssue?: boolean;
  /** Opted-in root registration persists; the broker checks live repair authority per call. */
  codeCrossCheck?: CodeCrossCheckToolAccess;
  prompt: string;
  systemPrompt: string;
  /** Codex-only: the effective per-child turn budget (ms), rendered into each subagent's
   *  developer instructions. The Claude harness ignores it. */
  childTurnBudgetMs?: number;
  /** PRD #4416 M2: the run-variables prompt block, appended to every subagent's prompt on both phases
   *  (the lead's own prompt carries it separately). Absent or empty leaves every prompt unchanged. */
  runEnvAppend?: string;
  resumeSessionId?: string;
  /** Policy-held (preserve-only) conversation: this root lead turn may continue `resumeSessionId` but must
   *  never start a fresh provider thread. Set by the executor on every root lead request of such a claim. */
  preserveConversation?: boolean;
  /** With preserveConversation and no resumeSessionId: the compatible-lane one-claim Fresh allowance. The
   *  harness spends it (remaining = 0) before sending thread/start; an exhausted or absent allowance re-holds. */
  policyFreshAllowance?: { remaining: number };
  signal: AbortSignal;
  model?: string;
  /** PRD #1551 (D4/D5): trusted provenance for `model`. `"worker_default"` means the
   *  executor copied it from the server claim's resolved worker default (owner default
   *  or a frozen schedule model), which is the ONLY source permitted to carry a
   *  non-curated (custom) Codex root ID. Absent for any other source (a per-role pin,
   *  the fixed provider fallback, an advice model), which stays closed to the curated
   *  set. It never widens judge/summary/task-review advice or per-role agent pins. */
  modelSource?: "worker_default";
  effort?: HarnessEffort;
  /** Issue #5115 (Codex): `effort` (or its absence) is uzi's own built-in default (the claim's `*_builtin` flag), so a
   *  provider model-map level may replace it for the lead's model and a role with no pin of its own; an explicit
   *  request stands. Read by the Codex adapter only. */
  effortBuiltin?: boolean;
  /** Issue #5115 (Codex): called with the gateway model and the notice text when the provider model-map rule
   *  changed a lead turn's effort, once the turn was accepted. The caller owns the once-per-model dedup. */
  onProviderEffortNotice?(notice: { model: string; text: string }): void;
  phase: "plan" | "implement";
  /** PRD #3252 D8 (Claude only): withhold the prompt until the runtime's applied settings match this
   *  requested pair; a pre-release failure throws PhaseSwitchUnverifiedError without sending a prompt.
   *  A later contradictory init also stops the turn, but a request may already have been admitted.
   *  Absent = today's behaviour.
   *  Issue #5115: `effortOff` (exclusive with `effort`) says the requested model's provider map entry has effort
   *  `off`, so the runtime must report NO applied effort (`applied.effort` null) and an init frame that names none. */
  verifyApplied?: { model?: string; effort?: string; effortOff?: true };
  /** Called once when the barrier's verdict admitted the turn (the owner latches "verified" on it). */
  onPhaseVerified?: () => void;
  /** Issue #5065 (Claude only, meaningful with `verifyApplied` and a non-empty `resumeSessionId`): the owner
   *  asks for a bounded, read-only look at the query's first frame when the barrier's `getSettings` is
   *  REJECTED, because the CLI rejects it when it refuses to resume a transcript it never saved and queues
   *  that refusal as a result frame. The prompt is never released on this path. An eligible refusal frame is
   *  yielded as a failed `turn_finished` whose terminal carries `barrierHold`; anything else keeps the
   *  barrier's PhaseSwitchUnverifiedError. Codex ignores it. */
  resumeRefusalProbe?: true;
  agents: Readonly<Record<string, HarnessAgent>>;
  leadSkills: readonly string[];
  // false suppresses attribution; true/absent preserve today's SDK default.
  attributionEnabled?: boolean;
}

export interface HarnessTurn {
  events: AsyncIterable<HarnessEvent>;
  // Immediate cancellation request; not a stopped-process assertion.
  requestStop(reason: "terminal" | "cancel" | "timeout"): void;
  // Bounds and swallows absent/unsupported/error/hang to undefined. In Claude,
  // triggered exactly when the existing reducer first attaches lead usage.
  readContext(timeoutMs: number): Promise<HarnessContext | undefined>;
  // Idempotent root iterator/transport closure only. May throw a distinct
  // transport/iterator-close exception. Does not drain children or kill groups.
  close(): Promise<void>;
}

// ---------------------------------------------------------------------------
// M3/M4 process-safety surface (PRD #1171). These types were deliberately omitted
// from the M2 subset (see the file header, lines 9-11) so knip's zero-unused-export
// gate stayed green; they are added here for the Codex adapter's fail-closed
// execution spine. Shapes are the accepted contract's, implemented EXACTLY
// (harness-contract.md §Contracts, lines 270-332). `HarnessError` (above) is reused.
// ---------------------------------------------------------------------------

export type SafeBoundary =
  | "checkpoint"
  | "park"
  | "shutdown"
  | "terminal"
  | "finalize"
  | "credentialed_git";

/** Which sink asked for a checkpoint boundary. The runner selects a done-only scheduling
 *  allowance from this label; safety also uses it to attribute failures. Scheduling only:
 *  the label grants no lifecycle or credential authority. */
export type BoundarySink = "milestone_checkpoint" | "done_checkpoint";

/** Issues #1900 and #1914: fixed finalize/checkpoint steps reported to a boundary.
 *  Diagnostic only: it names the step that was active when the boundary deadline fired and
 *  never changes what the boundary does. */
export type BoundaryStep =
  | "run_quiescence"
  | "fetch_back"
  | "default_fetch"
  | "secret_scan"
  | "base_align"
  | "push"
  | "completion_permit"
  | "pr_description_prepare"
  | "mr_create"
  | "post_mr"
  | "checkpoint_lock_wait"
  | "checkpoint_overlay"
  | "scratch_preflight"
  | "checkpoint_pack"
  | "checkpoint_upload"
  | "checkpoint_report"
  | "checkpoint_sink_wait"
  | "checkpoint_import_context"
  | "checkpoint_import_lock_wait"
  | "checkpoint_import_transport"
  | "checkpoint_import_poststage"
  | "checkpoint_import_premutation"
  | "checkpoint_import_mutation"
  | "checkpoint_import_readback"
  | "checkpoint_code_head"
  | "checkpoint_code_head_runner_tip"
  | "checkpoint_code_head_tracking"
  | "checkpoint_code_head_default_tip"
  | "checkpoint_code_head_pin"
  | "checkpoint_code_head_changed_files"
  | "checkpoint_bridge"
  | "checkpoint_post_import"
  | "checkpoint_steer"
  | "checkpoint_post_bridge";

/** Runner-supplied cause for the actual shutdown checkpoint; credential reauthorization is still required. */
export interface GracefulShutdownCheckpoint {
  readonly stopSignal: AbortSignal;
  readonly deadlineAt: number;
}

/**
 * Issue #5142: a boundary deadline its owner may move LATER while the boundary runs (an eval trial's wall the owner
 * extended). Eval-neutral: the safety owner and the registry see only these three members and never the wall behind
 * them. `current()` only ever grows; `cut(x)` reports that a step bounded by the value `x` (a value `current()` once
 * returned) failed on that bound, and returns an opaque token the failure then carries so its owner can tell a bound's
 * own failure from an unrelated one.
 */
export interface RaisableDeadline {
  current(): number;
  subscribe(listener: (deadlineAt: number) => void): () => void;
  cut(deadlineAt: number): unknown;
}

type BoundaryRequestBase = {
  /** Internal done-only cooperative cancellation; never grants credential authority. */
  checkpointStop?: import("./checkpoint-stop.js").CheckpointStop;
  /** Issue #5142: the boundary's deadline follows this live value (see {@link RaisableDeadline}). Refused together
   *  with `checkpointStop` or `gracefulShutdownCheckpoint`: an eval finalize carries neither. */
  raisableDeadline?: RaisableDeadline;
  deadlineMs: number; // total wall-clock budget, converted once to an absolute deadline
  /** Scheduling policy only; this label grants no lifecycle or credential authority. */
  sink?: BoundarySink;
  /** Issue #1900: optional probe of the caller's active step. Diagnostic only: the safety
   *  owner reads it synchronously when the boundary deadline fires, to name that step. */
  activeStep?: () => BoundaryStep | undefined;
};

export type BoundaryRequest = BoundaryRequestBase & (
  | { boundary: "shutdown"; gracefulShutdownCheckpoint?: GracefulShutdownCheckpoint }
  | { boundary: SafeBoundary; gracefulShutdownCheckpoint?: never }
);

export type ChildQuiescence =
  | { kind: "quiescent"; epoch: number }
  | { kind: "legacy_unobserved" }
  | { kind: "incomplete"; errors: readonly HarnessError[] };

export type ProcessReap =
  | {
      kind: "observed_empty";
      // The safety owner supplies this only after every registered supervisor
      // root has reaped its descendants, including process-group escapees.
      evidence: "supervisor_echild";
      epoch: number; // must match the quiescent epoch held by the safety owner
    }
  | { kind: "legacy_dispatched" }
  | { kind: "incomplete"; errors: readonly HarnessError[] };

export type ToolDisposal =
  | { kind: "disposed" }
  | { kind: "legacy_in_process" }
  | { kind: "incomplete"; errors: readonly HarnessError[] };

export interface RunHarness {
  readonly kind: HarnessKind;
  inspectSession(id: string): Promise<SessionPresence>;
  startTurn(request: RunTurnRequest): HarnessTurn;
  // The three process-safety methods below are OPTIONAL here, UNLIKE the contract's
  // non-optional listing (harness-contract.md:298-315). This divergence is deliberate
  // and load-bearing: making them optional keeps the existing `ClaudeHarness` and the
  // test stub byte-for-byte unchanged — they simply never implement these, so their
  // legacy `killAgentTree` cleanup branch stays literal and Claude behavior is
  // preserved. ONLY `CodexHarness` (a later M3 unit) implements them. Do not remove
  // or reorder the three members above.
  //
  // Closes admission to spawn/tool callbacks, settles accepted callbacks,
  // resolves all owned child turns,
  // cancels/settles owned provider cells/terminals, accounts for discovery races.
  // Successful quiescence freezes the epoch until an explicit later startTurn.
  quiesceChildren?(request: BoundaryRequest): Promise<ChildQuiescence>;
  // OS operation over recorded ownership only; cannot establish remote child
  // quiescence. Every registered supervisor must observe ECHILD, using __WALL where
  // required, rather than infer emptiness from CLI exit or its original PGID.
  // Must never select unrelated processes by namespace/glob.
  reapProcesses?(request: BoundaryRequest, closedEpoch: number): Promise<ProcessReap>;
  // Revokes per-run callback authorization, rejects pending admissions, drains
  // handlers, closes listeners/transports, and drops token/handler references.
  disposeTools?(request: BoundaryRequest): Promise<ToolDisposal>;
}

// Module-private brand; callers cannot manufacture a permit from observations.
declare const boundaryPermitBrand: unique symbol;

export interface BoundaryPermit {
  readonly [boundaryPermitBrand]: true;
  readonly epoch: number;
  readonly boundary: SafeBoundary;
  /** Aborts at the boundary's wall deadline. Permit-held subprocesses and
   * shutdown publication must consume it; timeout never authorizes abandonment. */
  readonly signal: AbortSignal;
}

declare const credentialFreeCaptureBrand: unique symbol;
declare const completedCaptureBrand: unique symbol;

/** Bounded capture scope; only GitCache can bind its restricted subprocess lane. */
export interface CredentialFreeCaptureContext {
  readonly [credentialFreeCaptureBrand]: true;
  readonly signal: AbortSignal;
  readonly deadlineAt: number;
}

/** Exact completed acquisition evidence, not permission for ordinary admission. */
export interface CompletedCredentialFreeCapture {
  readonly [completedCaptureBrand]: true;
}

export interface BoundaryProcessRequest {
  /** argv[0] is a trusted absolute executable path; relative/PATH resolution is forbidden. */
  readonly argv: readonly string[];
  readonly cwd: string;
  readonly env: NodeJS.ProcessEnv;
  readonly identity: "command" | "worker_pat";
  /** Per-child wall clock deadline; the spawner terminates the whole owned process group. */
  readonly timeoutMs?: number;
  /** Only a checkpoint permit may treat a child deadline as a recoverable skip,
   * and only after its supervisor root has been disposed and reaped cleanly. */
  readonly recoverableTimeout?: true;
}

/** A checkpoint child missed startup, but its exact attempt's cleanup was verified.
 * Recovery result only; this error grants no cleanup authority. */
export class CheckpointChildStartupTimeoutError extends Error {
  readonly classification = "started_deadline";
  readonly cleanupStatus = "verified";

  constructor(cause: unknown) {
    super("checkpoint child startup failed (started_deadline; cleanup verified)", { cause });
    this.name = "CheckpointChildStartupTimeoutError";
  }
}

export interface BoundaryProcessHandle {
  readonly stdin: Writable | null;
  readonly stdout: Readable | null;
  readonly stderr: Readable | null;
  /** Completion includes cleanup of the whole owned root or process group. */
  readonly completed: Promise<{ readonly code: number; readonly softTimedOut?: true; readonly signal?: string }>;
  /** Idempotently stop only this child and await its whole-root cleanup. */
  cancel(): Promise<void>;
}

export interface CodexExecutionSafety {
  readonly kind: "codex";
  /** Read-only repair admission; a facade without this capability fails closed. */
  registryState?(): "open" | "closing" | "closed" | "poisoned" | "disposed";
  withBoundary<T>(
    request: BoundaryRequest,
    action: (permit: BoundaryPermit) => Promise<T>,
  ): Promise<T>;
  /** Spawn one permit-held durability subprocess as a registered supervisor
   * root. Completion includes the primary status and the whole-root reap. */
  spawnBoundaryProcess(
    permit: BoundaryPermit,
    request: BoundaryProcessRequest,
  ): Promise<BoundaryProcessHandle>;
  // PRD #1171 m4 (F1): the terminal tool-disposal, delegated to the registry's
  // `disposeTools`. The executor's `run()` no longer disposes the registry on the
  // normal path — its post-run durability sinks (park/shutdown/finalize) still need
  // the roots alive to reap — so the runner calls this ONCE in `executeClaim`'s
  // `finally`, after every sink has settled, to drop the roots/handlers. Idempotent
  // (disposeTools is), so a backstop dispose in the executor never double-disposes.
  dispose(request: BoundaryRequest): Promise<ToolDisposal>;
  /** Exact successful terminal outcome, still backed by all cleanup evidence. */
  acceptsTerminalDisposal(outcome: ToolDisposal): boolean;
}

// M3 addition required on the existing outer Executor contract in executor.ts:
// safety?: CodexExecutionSafety;
// This facade is owned by uzi, so the adapter does not gain git/workflow policy.

export interface TurnSignals {
  semanticSubmission?: import("./semantic-plan.js").SemanticSubmission;
  ownerDecisionRequested?: { reason: string };
  draftPlans?: string[];
  plan?: string;
  done: boolean;
  prdDonePath?: string;
  milestonesCompleted?: string[];
  questions?: AskUserQuestion[];
  milestones?: Milestone[];
  /** Issue #1626: see ScannedSignals.rejectedMilestones (wire-only; exclusive with milestones). */
  rejectedMilestones?: Milestone[];
  progress?: MilestoneProgress;
  checkpoint?: boolean;
  parkRun?: boolean;
  summary?: string;
  reportOnly?: boolean;
  proposal?: Proposal;
  /** PRD #1798 M2: see ScannedSignals.prSummary (last-wins; never carries verifiedAtSha). */
  prSummary?: PrSummaryClaim;
  /** Issue #2083: see ScannedSignals.decisionsMemo (last-wins; never logged). */
  decisionsMemo?: string;
  /** Latest accepted declaration that an issue delivery leaves the issue open. */
  nonClosing?: { reason: string };
}

export interface ReducedTurnResult extends TurnSignals {
  sessionId?: string;
  finalText?: string;
  subagentActivity?: boolean;
  /** issue #3139: true when this turn had a root (lead, main-origin) non-signal tool start.
   *  Per-turn; subagent tool starts and signal tools never set it. */
  leadToolCall?: boolean;
  /** issue #1197 (D-RC2a): the SDK terminal's POSITIVELY-reported turn count
   *  (`terminal.metrics.wire.num_turns`), coerced to a number ONLY when it is a
   *  finite number (mirrors limit.ts normalizeResetsAt's shape). Missing or garbage
   *  metrics leave it `undefined` — NEVER defaulted to 0 — so a turn that ran but
   *  reported no count is never mistaken for a positively-empty (zero-turn) result. */
  numTurns?: number;
  /** issue #1197 (D-RC2a): true when ANY assistant/tool frame (items) or usage was
   *  folded this turn — the positive "the model did something" signal. Left false/
   *  undefined only when the turn streamed no model output at all. Paired with
   *  `numTurns === 0` it is the evidence a turn was positively empty. */
  sawModelActivity?: boolean;
  /** PRD #1349 M3: THIS turn's FINAL latest-wins rate-limit observation, carried
   *  through from the terminal's `HarnessLimitEvidence.latest` (built off the
   *  latest-wins `RateLimitObserver`, so the newest `rate_limit_event` of the turn).
   *  Undefined when the turn saw no rate-limit frame. Per-turn (cleared each
   *  `beginTurn`), so a prior turn's verdict never leaks into a later empty turn's
   *  routing. The empty-turn recovery arm reads `status === "rejected"` to route a
   *  positively-empty, rate-limited turn to the usage-limit wait path (LimitReachedError)
   *  rather than the generic recovery_wait park. */
  rateLimit?: HarnessRateLimit;
}

export interface TurnReduction {
  messages: EmittedMessage[];
  // Immediate effects, not deferred to turn completion. The owner delivers
  // onProgress without awaiting the network report, exactly as today.
  firstSessionId?: string;
  progress?: MilestoneProgress;
  diagnostics: readonly { kind: "orphan_instance"; frameKind: string }[];
}

export type TurnStreamEnd =
  | { kind: "terminal"; terminal: HarnessTerminal }
  | { kind: "exhausted" } // legacy Claude clean EOF; no fabricated success frame
  | { kind: "thrown"; thrown: HarnessThrownFailure; terminal?: HarnessTerminal };

export interface ReducedTurnCompletion {
  result: ReducedTurnResult;
  end: TurnStreamEnd;
}

export interface RunTurnReducer {
  // Turn lifecycle: the owner calls beginTurn() at the top of every turn, before
  // the first accept(), so per-turn state is cleared structurally regardless of
  // how the prior turn ended. Run-scoped state (e.g. the first-session-id latch)
  // persists across turns and is not reset here.
  beginTurn(): void;
  accept(event: HarnessEvent): Promise<TurnReduction>;
  finish(end: TurnStreamEnd): ReducedTurnCompletion;
}

/** One model's usage as it goes on the wire in a progress_note payload's `model_usage`
 *  (PRD #2603). The camelCase token keys are the result frame's own `modelUsage` spelling; the
 *  5m/1h split and the tier/speed/geo markers are what lets the api price a snapshot that has
 *  no provider costUSD. `costUSD` is set ONLY from a terminal provider report, never invented. */
export interface AdviceModelUsage {
  inputTokens: number;
  outputTokens: number;
  cacheReadInputTokens: number;
  cacheCreationInputTokens: number;
  cacheCreation5mInputTokens?: number;
  cacheCreation1hInputTokens?: number;
  costUSD?: number;
  costStatus?: string;
  service_tier?: string;
  speed?: string;
  inference_geo?: string;
}

/** The latest per-model usage evidence of one advice pass, keyed by the real model id. */
export type AdviceUsageSnapshot = Readonly<Record<string, AdviceModelUsage>>;

export interface AdviceRequest {
  label: "judge" | "review" | "summary" | "now" | "coverage" | "eval_grade";
  systemPrompt: string;
  prompt: string;
  model?: string;
  /** Reasoning effort; applied to the SDK query only when set. */
  effort?: HarnessEffort;
  /** Issue #5115: `effort` (or its absence, for a pass that sends none) is uzi's own built-in default, so a
   *  provider model-map level may replace it. Read by the Claude and the Codex advice adapters. */
  effortBuiltin?: boolean;
  /** Issue #5115: called once, with the gateway model and the notice text, when the provider model-map rule
   *  changed this pass's effort. Read by the Claude and the Codex advice adapters; the caller owns the once-per-model dedup. */
  onProviderEffortNotice?(notice: { model: string; text: string }): void;
  /** Output-token cap; applied only when set (PRD #2603: the Now summary passes 256). */
  maxOutputTokens?: number;
  /** "disabled" turns extended thinking off; applied only when set. */
  thinking?: "disabled";
  /** Called with the latest non-empty usage snapshot every time provider usage arrives, so the
   *  evidence survives an abort that never reaches a terminal frame. Optional; a harness that
   *  cannot observe usage never calls it. */
  usageObserver?(snapshot: AdviceUsageSnapshot): void;
  output: { kind: "text" } | { kind: "json"; schema: JsonObject };
  signal: AbortSignal;
  timeoutMs: number;
  graceMs?: number;
}

export interface AdviceResult {
  text: string;
  end: TurnStreamEnd;
  usage?: HarnessUsage;
}

export interface AdviceResultPolicy {
  onTerminal(
    terminal: HarnessTerminal,
    context: { isError: boolean; latest: HarnessRateLimit | undefined },
  ): void;
}

export interface AdviceHarness {
  readonly kind: HarnessKind;
  // One isolated pass, with its own disposable HOME and no run-tool authority.
  // Both permit isolated pure calculation; current Claude stays tool-less.
  // This interface requires no new Claude calculator. Terminal
  // provider failures are data; setup/transport/timeout failures are thrown.
  run(request: AdviceRequest, policy: AdviceResultPolicy): Promise<AdviceResult>;
}
