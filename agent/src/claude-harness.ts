// The Claude run-lane adapter (PRD #1146 / #1106 M2, milestone m1).
//
// Implements the neutral {@link RunHarness}/{@link HarnessTurn} contract for the
// Claude Agent SDK: it owns the SDK-aware side of the run lane the pure reducer
// deliberately does not — decoding raw SDK frames into neutral {@link HarnessEvent}s,
// the lead context read, process ownership (spawnClaudeCodeProcess + the recorded
// pid set), session inspection, and building the terminal record whose deferred
// `materialize` reconstructs today's exact typed exception. It throws NOTHING
// during decode; a terminal provider failure is neutral data (`HarnessTerminal`),
// materialized only at the owner's classification point.
//
// This adapter ASSEMBLES the per-turn SdkOptions from the owner-computed ingredients
// (`ClaudeTurnConfig`): the workflow owner (`sdk-executor.ts`) still computes every
// ingredient — agents via agents.ts, hooks, in-process MCP server INSTANCES, sparse
// env, skills plugin, model/effort/attribution — but the actual `SdkOptions` object
// (including the literal `settingSources: []` isolation) is built here in
// `buildSdkOptions`, keeping the SDK-shape construction inside the Claude adapter.
// Those live Claude bindings ride the private `ClaudeTurnConfig` construction input,
// NOT the neutral `RunTurnRequest`: agents.ts's live in-process MCP server INSTANCE
// references and the concrete SDK AgentDefinitions cannot be round-tripped through a
// neutral `readonly string[]` surface, which is why they travel on the private config
// rather than the neutral request. `prepareTurn` takes that config; this adapter then
// finalizes each turn (resume, the shared abort controller, the pid-recording spawn)
// and runs the query.

import { claudeSdkSettings } from "./sdk-plugin-policy.js";
import { TrustedExecutionRefusal } from "./trusted-execution-refusal.js";
import type {
  Options as SdkOptions,
  SDKMessage,
  SpawnOptions,
  SpawnedProcess,
} from "@anthropic-ai/claude-agent-sdk";
import type { Logger } from "./log.js";
import { decodeClaudeEffort, decodeObservedModel } from "./runtime-observation.js";
import type { ContextUsageReading, SdkQueryFn } from "./sdk-executor.js";
import {
  assistantModelOf,
  assistantUsageOf,
  decodeAssistantItems,
  decodeAttribution,
  decodeResult,
  decodeUserItems,
  orphanInstanceKind,
  gatedPromptStream,
  promptStream,
  providerErrorMessage,
  sessionIdOf,
} from "./sdk-messages.js";
import { isSignalToolName, isSubagentFrame, scanSignals } from "./signals.js";
import {
  isExplicitLimitReason,
  LimitReachedError,
  RateLimitObserver,
  type RateLimitObservation,
} from "./limit.js";
import { isResumeRefusalResultFrame, sessionTranscriptResolvable } from "./sdk-session.js";
import { expectedAppliedModel, expectedOmittedEffort } from "./claude-canonical-models.js";
import { sdkEffortDecision, type EffortModelMap, type SdkEffortDecision } from "./provider-binding.js";
import { PhaseSwitchUnverifiedError, type PhaseSettings, type PhaseSwitchCause } from "./phase-switch-unverified.js";
import type { UsageLeg, UsageSink } from "./usage-recorder.js";
import { ASYNC_DEFERRAL_TOOLS } from "./guardrails.js";
import { GUARDED_COMMAND_TOOL } from "./claude-command/grants.js";
import { parsePluginErrors } from "./plugin-errors.js";
import type {
  HarnessContext,
  HarnessContextHook,
  HarnessEvent,
  HarnessItem,
  HarnessLimitEvidence,
  HarnessLimitFailure,
  HarnessSignalName,
  HarnessTerminal,
  HarnessThrownFailure,
  HarnessTurn,
  RunHarness,
  RuntimeConfigObservation,
  RunTurnRequest,
  SessionPresence,
  TurnSignals,
} from "./harness.js";
import { assertResidueQuarantineOpen } from "./residue-quarantine.js";

function asRecord(v: unknown): Record<string, unknown> | undefined {
  return v && typeof v === "object" ? (v as Record<string, unknown>) : undefined;
}

function asString(v: unknown): string | undefined {
  return typeof v === "string" ? v : undefined;
}

/** The signalling bare names are exactly the HarnessSignalName members, so a
 *  qualified `mcp__uzi__<bare>` recognized by isSignalToolName maps back to its
 *  neutral name. The reducer only checks presence; the value keeps it honest. */
function signalNameOf(name: string | undefined): HarnessSignalName | undefined {
  if (!isSignalToolName(name)) return undefined;
  const bare = String(name).split("__").pop();
  return bare as HarnessSignalName;
}

/**
 * PRD #516 M1: read the lead session's live context-window fill via the SDK
 * Query's `getContextUsage()` control method, mapped to the pinned payload
 * contract `{ used, window, pct }`. Returns `undefined` — never throws — when the
 * method is absent (existing fakes, older CLI), the call errors, or it hangs past
 * the timeout, so the caller simply attaches no `context` and the turn is
 * unaffected (Risk R1/R2, Success Criteria 5). Moved here from sdk-executor.ts as
 * part of the run-lane extraction; the 2000ms bound and swallow-to-undefined
 * contract are unchanged. Issue #1300: always asks for `detail: "summary"`, which
 * answers from the last response's usage plus local estimates; the default "full"
 * mode makes one token-count API call per category, and uzi reads only the totals.
 */
async function readLeadContext(
  queryInstance: {
    getContextUsage?(opts?: { detail?: "summary" | "full" }): Promise<ContextUsageReading>;
  },
  timeoutMs: number,
): Promise<HarnessContext | undefined> {
  const getContextUsage = queryInstance.getContextUsage;
  if (typeof getContextUsage !== "function") return undefined;
  let timer: NodeJS.Timeout | undefined;
  try {
    const reading = await Promise.race([
      getContextUsage.call(queryInstance, { detail: "summary" }),
      new Promise<never>((_, reject) => {
        timer = setTimeout(
          () => reject(new Error("getContextUsage timed out")),
          timeoutMs,
        );
        timer.unref?.();
      }),
    ]);
    return {
      used: reading.totalTokens,
      window: reading.rawMaxTokens,
      pct: reading.percentage,
    };
  } catch {
    return undefined;
  } finally {
    if (timer) clearTimeout(timer);
  }
}

type SdkQueryInstance = AsyncIterable<SDKMessage> & {
  getContextUsage?(opts?: { detail?: "summary" | "full" }): Promise<ContextUsageReading>;
  /** Feature-detected only: the pinned SDK implements it at runtime but its d.ts does not type it. */
  getSettings?(): Promise<unknown>;
};

/** PRD #3244 M2 settings probe bound, in ms. */
const SETTINGS_PROBE_TIMEOUT_MS = 2000;

/** PRD #3252 D8: bound of the pre-prompt settings barrier (one `getSettings` while the prompt is withheld). */
const PHASE_BARRIER_TIMEOUT_MS = 30_000;

/** Issue #5065: bound of the single read of the query's first frame after the barrier's `getSettings` was
 *  rejected on a post-switch resume (see {@link refusalEvidence}). */
const RESUME_REFUSAL_EVIDENCE_MS = 5_000;

export interface SettingsProbeTimers {
  setTimeout(fn: () => void, ms: number): unknown;
  clearTimeout(handle: unknown): void;
}

const realProbeTimers: SettingsProbeTimers = {
  setTimeout: (fn, ms) => {
    const h = setTimeout(fn, ms);
    h.unref?.();
    return h;
  },
  clearTimeout: (h) => clearTimeout(h as ReturnType<typeof setTimeout>),
};

/**
 * PRD #3244 M2: the one Claude settings probe. Used only when the init frame carried no `effort`
 * key. Feature-detects `getSettings` on the live query, bounds it by `timeoutMs`, and strictly
 * decodes only `response.applied.effort`; the response is never logged. Absence, a throw, a
 * timeout or any other shape gives `unknown`. Never throws.
 */
async function probeAppliedEffort(
  qi: SdkQueryInstance,
  timeoutMs: number,
  timers: SettingsProbeTimers,
): Promise<Pick<RuntimeConfigObservation, "effort" | "effortEvidence">> {
  const unknown = { effortEvidence: "unknown" as const };
  const getSettings = qi.getSettings;
  if (typeof getSettings !== "function") return unknown;
  let handle: unknown;
  try {
    const response = await Promise.race([
      getSettings.call(qi),
      new Promise<never>((_, reject) => {
        handle = timers.setTimeout(() => reject(new Error("getSettings timed out")), timeoutMs);
      }),
    ]);
    const applied = asRecord(asRecord(response)?.["applied"]);
    if (!applied || !("effort" in applied)) return unknown;
    if (applied["effort"] === null) return { effort: null, effortEvidence: "claude_get_settings" };
    const level = decodeClaudeEffort(applied["effort"]);
    return level === undefined ? unknown : { effort: level, effortEvidence: "claude_get_settings" };
  } catch {
    return unknown;
  } finally {
    if (handle !== undefined) timers.clearTimeout(handle);
  }
}

/**
 * The private Claude-specific construction input for a turn (PRD #1146 M2). The
 * workflow owner computes every ingredient — roster, prompts, hooks, LIVE in-process
 * MCP server instances, env, model, effort, attribution — and hands them here; the
 * adapter turns them into the actual `SdkOptions` via {@link buildSdkOptions}. This is
 * deliberately distinct from the neutral `RunTurnRequest`: the live SDK bindings
 * (concrete AgentDefinitions, in-process MCP server INSTANCE references) ride this
 * config because no neutral surface could carry them. It is a TYPE, so knip's
 * `ignoreExportsUsedInFile: {interface,type}` spares the cross-file export.
 */
export interface ClaudeTurnConfig {
  cwd: string;
  env: Record<string, string | undefined>;
  skillsPluginPath: string;
  /** Already plugin-qualified by the owner. */
  skills: readonly string[];
  systemPrompt: SdkOptions["systemPrompt"];
  agents: SdkOptions["agents"];
  mcpServers: SdkOptions["mcpServers"];
  preToolUse: NonNullable<SdkOptions["hooks"]>["PreToolUse"];
  model?: string;
  effort?: SdkOptions["effort"];
  /** Issue #5115: the bound provider's model map, set on a provider run. `buildSdkOptions` applies the
   *  provider effort rule to `effort` through it: `off` sends no `options.effort`, and a mapped level
   *  replaces a request that is uzi's built-in default (`effortBuiltin`). */
  providerModelMap?: EffortModelMap;
  /** Issue #5115: `effort` is uzi's own built-in default (the claim's `*_builtin` flag), so a mapped level may
   *  replace it. Absent: the effort is an explicit choice (or the Runtime default) and stands. */
  effortBuiltin?: boolean;
  attributionSettings?: SdkOptions["settings"];
  /** Issue #2471: route native Bash to the guarded in-process command tool (GUARDED_COMMAND_TOOL). */
  guardedCommand?: true;
}

/** Issue #4149: the run lane's query-level deny list, shared by both `buildSdkOptions`
 *  branches so they cannot drift. Native `AskUserQuestion` is denied as defense in depth:
 *  nobody on a headless worker answers it, and run-lane clarification goes through uzi's
 *  MCP `ask_user` (PRD #88), which parks the run at `awaiting_input`. */
const RUN_LANE_DISALLOWED_TOOLS = [...ASYNC_DEFERRAL_TOOLS, "AskUserQuestion"] as const;

/** Issue #5115: the effort one lead turn sends (and the run notice for it), after the provider model-map
 *  rule. The single computation `buildSdkOptions`, the phase barrier's expectation and the notice share. */
export function claudeTurnEffortDecision(
  config: Pick<ClaudeTurnConfig, "model" | "effort" | "providerModelMap" | "effortBuiltin">,
): SdkEffortDecision<NonNullable<SdkOptions["effort"]>> {
  return sdkEffortDecision(config.providerModelMap, config.model, config.effort, config.effortBuiltin === true);
}

/**
 * Assemble the per-turn `SdkOptions` from the owner-computed ingredients. Existing fields
 * keep their order; inline settings merge the worker's builtin-plugin denials with attribution.
 */
export function buildSdkOptions(config: ClaudeTurnConfig): SdkOptions {
  const options: SdkOptions = {
    cwd: config.cwd,
    env: config.env,
    // 🔴 GUARDRAIL INVARIANT #6 — keep this a LITERAL here (Semgrep
    // semgrep/settings-sources-isolation.yml enforces it in agent/src): repo-borne
    // prompt-injection defense, nothing from the cloned repo's .claude can grant the
    // agent permissions.
    settingSources: [],
    // Issue #1563: deliver the prompt as written. The CLI otherwise expands `@path`
    // mentions and dispatches a leading slash command before any PreToolUse hook runs.
    verbatimPrompts: true,
    settings: claudeSdkSettings(config.attributionSettings),
    settingsDelivery: "argv",
    plugins: [
      { type: "local", path: config.skillsPluginPath, skipMcpDiscovery: true },
    ],
    skills: [...config.skills],
    systemPrompt: config.systemPrompt,
    agents: config.agents,
    mcpServers: config.mcpServers,
    permissionMode: "bypassPermissions",
    allowDangerouslySkipPermissions: true,
    disallowedTools: [...RUN_LANE_DISALLOWED_TOOLS],
    hooks: { PreToolUse: config.preToolUse },
    // issue #2014 (ADR-2014 D1/D2): the run lane asks for stream_event frames so each message's
    // FINAL usage (message_delta) and any message that never arrives as an assistant frame reach the
    // usage recorder. decode drops them from the event stream, so liveness, session latches and
    // projection never see them. Every other lane keeps this false.
    includePartialMessages: true,
  };
  if (config.model) options.model = config.model;
  const { effort } = claudeTurnEffortDecision(config);
  if (effort) options.effort = effort;
  if (config.guardedCommand) {
    options.toolAliases = { Bash: GUARDED_COMMAND_TOOL };
    options.disallowedTools = [...RUN_LANE_DISALLOWED_TOOLS, "Bash", "Monitor"];
  }
  return options;
}

export interface ClaudeHarnessDeps {
  queryFn: SdkQueryFn;
  spawn: (opts: SpawnOptions) => { pid?: number };
  kill: (pid: number | undefined) => boolean;
  log: Logger;
  contextUsageTimeoutMs: number;
  /** The run's recorded pid set — shared with the owner, which reaps it in
   *  killAgentTree on the done path (the legacy path stays in the owner). */
  spawnedPids: Set<number>;
  /** issue #1783 (R0): told of every CLI root pid right after its spawn, so the owner can record
   *  the root's start time before the pid could be recycled. */
  onRootSpawned?: (pid: number) => void;
  /** Per-run SDK HOME, for session inspection. */
  homeDir: string;
  /** PRD #3244 M2: bound and timers of the single settings probe (tests inject the timers). */
  settingsProbe?: { timeoutMs?: number; barrierTimeoutMs?: number; refusalEvidenceTimeoutMs?: number; timers?: SettingsProbeTimers };
}

export class ClaudeHarness implements RunHarness {
  readonly kind = "claude" as const;
  private readonly draftCallIds = new Set<string>();

  /** The base SdkOptions and current-child sink set before each turn (see
   *  prepareTurn). The options are ASSEMBLED here from the owner's ClaudeTurnConfig. */
  private nextOptions: SdkOptions | undefined;
  private nextChild: { pid?: number } | undefined;

  /** Object-reuse cache: the assembled SdkOptions for the last distinct config, so a
   *  config reused across turns (the plan config across the first plan + re-plan) is
   *  built ONCE and the same SdkOptions instance is reused — matching today's
   *  "baseOptions is the ONE instance". */
  private lastConfig: ClaudeTurnConfig | undefined;
  private lastOptions: SdkOptions | undefined;

  /** issue #1562: the session id the OWNER requested this turn resume (undefined =
   *  no resume requested). Recorded per turn in startTurn and read by `decode`'s
   *  init branch to decide `freshSession`. Turns run strictly sequentially. */
  private requestedResumeId: string | undefined;

  /** Per-turn lead context read state, re-pointed at each turn's query. The hook is
   *  a stable per-run object the reducer holds; turns run strictly sequentially so
   *  request()/get() always route to the active turn. */
  private ctxReader: (() => Promise<HarnessContext | undefined>) | undefined;
  private ctxPending: Promise<HarnessContext | undefined> | undefined;

  readonly contextHook: HarnessContextHook = {
    request: () => {
      if (this.ctxPending === undefined && this.ctxReader) {
        this.ctxPending = this.ctxReader();
      }
    },
    get: () => this.ctxPending ?? Promise.resolve(undefined),
  };

  /** issue #2014: where each leg's per-message usage is recorded; set by the owner per run
   *  (RunContext.usage). Absent ⇒ nothing recorded and no usage stamps on init/result frames. */
  private usageSink: UsageSink | undefined;

  constructor(private readonly deps: ClaudeHarnessDeps) {}

  setUsageSink(sink: UsageSink | undefined): void {
    this.usageSink = sink;
  }

  async inspectSession(id: string): Promise<SessionPresence> {
    const resolvable = await sessionTranscriptResolvable(
      this.deps.homeDir,
      id,
      this.deps.log,
    );
    return resolvable ? "present" : "absent";
  }

  /**
   * The owner supplies the per-turn ingredients (plan or implement) as a
   * ClaudeTurnConfig plus the current-child sink trip() kills, immediately before
   * startTurn. This adapter assembles the SdkOptions from the config and finalizes
   * them per turn (resume/abort/spawn) in startTurn.
   */
  prepareTurn(config: ClaudeTurnConfig, currentChild: { pid?: number }): void {
    this.draftCallIds.clear();
    // Object reuse: the plan config is reused across both plan turns (first plan +
    // re-plan), so assemble ONCE per distinct config object and reuse the same
    // SdkOptions instance — matching today's "baseOptions is the ONE instance".
    if (config !== this.lastConfig) {
      this.lastConfig = config;
      this.lastOptions = buildSdkOptions(config);
    }
    this.nextOptions = this.lastOptions;
    this.nextChild = currentChild;
  }

  startTurn(request: RunTurnRequest): HarnessTurn {
    const base = this.nextOptions;
    const currentChild = this.nextChild;
    if (!base || !currentChild) {
      throw new TrustedExecutionRefusal("claude harness: prepareTurn was not called for this turn");
    }

    // The SDK reads this controller; link it to the owner's neutral signal (trip /
    // cancel) and to requestStop. Aborting either stops the query, exactly as the
    // pre-extraction driveTurn aborted its single controller.
    const sdkAbort = new AbortController();
    const onOwnerAbort = (): void => sdkAbort.abort();
    if (request.signal.aborted) sdkAbort.abort();
    else request.signal.addEventListener("abort", onOwnerAbort, { once: true });

    const turnOptions: SdkOptions = { ...base, settings: claudeSdkSettings(base.settings), settingsDelivery: "argv", abortController: sdkAbort };
    // issue #2014 (D1): the CLI never forwards a subagent's stream_events (its partial-message
    // emitter pins parent_tool_use_id to null and its nested-progress path takes only assistant and
    // user frames), so a text-only or thinking-only subagent message is visible ONLY as a forwarded
    // assistant frame. With a usage sink the turn asks for them; decode records their usage, then
    // strips the text/thinking items so the projected transcript is what it was without the flag.
    // Without a sink nothing records usage, so the option stays off and nothing changes.
    if (this.usageSink) turnOptions.forwardSubagentText = true;
    if (request.resumeSessionId) turnOptions.resume = request.resumeSessionId;
    else delete turnOptions.resume;
    // issue #1562: record the requested resume id for this turn so decode's init
    // branch can compare it against the SDK's own init session_id (fresh_session).
    this.requestedResumeId = request.resumeSessionId;
    // Spawn the CLI in its own process group (the owner's injected spawn is
    // detached) so a watchdog trip can group-kill the whole tree; record the pid
    // for the done-path reap and expose it to trip via the owner's currentChild.
    turnOptions.spawnClaudeCodeProcess = (
      spawnOpts: SpawnOptions,
    ): SpawnedProcess => {
      const proc = this.deps.spawn(spawnOpts);
      if (typeof proc.pid === "number") {
        currentChild.pid = proc.pid;
        this.deps.spawnedPids.add(proc.pid);
        this.deps.onRootSpawned?.(proc.pid);
      }
      return proc as unknown as SpawnedProcess;
    };

    this.ctxReader = undefined;
    this.ctxPending = undefined;

    let queryInstance: SdkQueryInstance | undefined;
    const deps = this.deps;
    const sink = this.usageSink;
    const decode = (
      msg: unknown,
      latest: RateLimitObservation | undefined,
      leg: UsageLeg | undefined,
      rawFramesBefore: number,
    ): HarnessEvent | undefined => this.decode(msg, latest, leg, request.ownerDecisionRequested === true, request.semanticPlanning, request.redactText, {
      rawFramesBefore,
      ...(request.resumeSessionId ? { resumeSessionId: request.resumeSessionId } : {}),
    });
    const setReader = (qi: SdkQueryInstance): void => {
      this.ctxReader = () => readLeadContext(qi, deps.contextUsageTimeoutMs);
    };

    async function* events(): AsyncGenerator<HarnessEvent> {
      // Created lazily on first iteration so a synchronous queryFn throw surfaces
      // to the owner's for-await (its trip>throw>terminal precedence handles it),
      // exactly where the pre-extraction loop created the query.
      // issue #2213: the last statement before the credential-bearing provider spawn.
      assertResidueQuarantineOpen("provider_turn");
      const verify = request.verifyApplied;
      let releasePrompt: (() => void) | undefined;
      queryInstance = deps.queryFn({
        prompt: verify
          ? gatedPromptStream(request.prompt, new Promise<void>((resolve) => { releasePrompt = resolve; }), sdkAbort.signal)
          : promptStream(request.prompt),
        options: turnOptions,
      });
      setReader(queryInstance);
      const rateLimits = new RateLimitObserver();
      // issue #2014: one usage leg per query(); its close marker is enqueued in the finally below.
      const leg = sink?.startLeg();
      let runtimeConfigPending = request.onRuntimeConfig;
      let admitted: PhaseSettings | undefined;
      const resumeProbeId =
        request.resumeRefusalProbe === true && typeof request.resumeSessionId === "string" && request.resumeSessionId !== ""
          ? request.resumeSessionId
          : undefined;
      try {
        if (verify) {
          try {
            admitted = await verifyAppliedSettings(
              queryInstance,
              verify,
              deps.settingsProbe?.barrierTimeoutMs ?? PHASE_BARRIER_TIMEOUT_MS,
              deps.settingsProbe?.timers ?? realProbeTimers,
              sdkAbort.signal,
              resumeProbeId !== undefined,
            );
          } catch (err) {
            // Issue #5065: a REJECTED `getSettings` on a post-switch resume may be the CLI refusing a
            // transcript it never saved. Read the query's first frame, bounded and without ever releasing
            // the prompt; the manual path releases the query itself, so nothing here aborts first.
            if (resumeProbeId !== undefined && err instanceof PhaseSwitchUnverifiedError && rejectionHolds.has(err)) {
              yield* refusalEvidence({
                qi: queryInstance,
                hold: err,
                requestedId: resumeProbeId,
                timeoutMs: deps.settingsProbe?.refusalEvidenceTimeoutMs ?? RESUME_REFUSAL_EVIDENCE_MS,
                timers: deps.settingsProbe?.timers ?? realProbeTimers,
                abort: sdkAbort,
                // The same decode path as the main loop: the first raw frame has no frames before it.
                decodeFirst: (frame) => {
                  rateLimits.observe(frame);
                  return decode(frame, rateLimits.latest, leg, 0);
                },
              });
              return;
            }
            sdkAbort.abort();
            throw err;
          }
          if (admitted !== undefined) {
            releasePrompt?.();
            try {
              request.onPhaseVerified?.();
            } catch (err) {
              deps.log.warn("phase verified callback threw", { error: err instanceof Error ? err.message : String(err) });
            }
          }
        }
        // Issue #5065: every raw message this query yields, including the `stream_event` partials that are
        // consumed and never yielded and the init/system frames, so a result's position in the stream is known.
        let rawFrames = 0;
        for await (const msg of queryInstance) {
          const rawFramesBefore = rawFrames++;
          if (admitted !== undefined && isLeadInitFrame(msg)) {
            const contradiction = initContradiction(asRecord(msg)!, admitted, verify!);
            if (contradiction) {
              sdkAbort.abort();
              throw contradiction;
            }
          }
          if (runtimeConfigPending && isLeadInitFrame(msg)) {
            const cb = runtimeConfigPending;
            runtimeConfigPending = undefined;
            reportRuntimeConfig(cb, asRecord(msg)!, queryInstance, deps);
          }
          // Feed the observer before decode: a rate_limit_event maps to an activity
          // event, so any later placement would never see one (as today).
          rateLimits.observe(msg);
          const event = decode(msg, rateLimits.latest, leg, rawFramesBefore);
          // A stream_event (partial message) is consumed by the usage recorder and never yielded.
          if (event !== undefined) yield event;
        }
      } finally {
        request.signal.removeEventListener("abort", onOwnerAbort);
        leg?.close();
      }
    }

    return {
      events: events(),
      requestStop: () => sdkAbort.abort(),
      readContext: (timeoutMs: number) =>
        queryInstance
          ? readLeadContext(queryInstance, timeoutMs)
          : Promise.resolve(undefined),
      close: async () => {
        sdkAbort.abort();
      },
    };
  }

  /** Decode one raw SDK frame into exactly one neutral event (every input is
   *  liveness), except a `stream_event` partial message: that goes to the usage leg
   *  and yields NO event (issue #2014), so it is never liveness, never a session id
   *  source, never an orphan-instance candidate and never projected. IDs / the orphan
   *  detector run on every other frame, including ignored kinds. Throws nothing. */
  private decode(
    msg: unknown,
    latest: RateLimitObservation | undefined,
    leg: UsageLeg | undefined,
    ownerDecisionRequested: boolean,
    semanticPlanning?: RunTurnRequest["semanticPlanning"],
    redactText?: RunTurnRequest["redactText"],
    resume?: { rawFramesBefore: number; resumeSessionId?: string },
  ): HarnessEvent | undefined {
    const rec = asRecord(msg);
    if (rec?.["type"] === "stream_event") {
      leg?.observeStream(rec);
      return undefined;
    }
    const sessionId = sessionIdOf(msg);
    const orphanInstanceFrameKind = orphanInstanceKind(msg);
    if (!rec) return { kind: "activity", sessionId, orphanInstanceFrameKind };

    const type = rec["type"];
    if (type === "assistant") {
      // issue #2014: record the per-call usage BEFORE projection and signal filtering, so a
      // text-only, thinking-only, signal-only or subagent message is counted too.
      leg?.observeAssistant(rec);
      const subagent = isSubagentFrame(rec);
      let items = decodeAssistantItems(rec);
      if (subagent && leg) {
        // forwardSubagentText only ever ADDS subagent text/thinking blocks: strip them, and drop a
        // frame left with nothing, so a subagent frame the CLI would not have sent before (no
        // liveness, no latch, no persisted row) stays invisible. The usage was recorded above.
        items = items.filter((i) => i.kind === "tool");
        if (items.length === 0) return undefined;
      }
      // The adapter marks recognized signal tool_uses so the reducer can drop them
      // from persisted output (group-before-filter); results are never marked.
      markSignals(items);
      for (const item of items) {
        if (item.kind === "tool" && item.phase === "started" && item.signal === "save_draft_plan" && item.id) {
          this.draftCallIds.add(JSON.stringify([rec["parent_tool_use_id"] ?? null, item.id]));
        }
      }
      const usageObj = assistantUsageOf(msg);
      return {
        kind: "frame",
        origin: subagent ? { kind: "subagent" } : { kind: "main" },
        attribution: decodeAttribution(rec),
        items,
        usage:
          usageObj !== undefined
            ? { basis: "call", tokens: {}, wire: { usage: usageObj } }
            : undefined,
        model: assistantModelOf(msg),
        // Main-thread-gated raw signal envelope (scanSignals returns {} for a
        // subagent frame); the reducer additionally gates the fold on origin.
        signals: scanSignals(msg, { ownerDecisionRequested, semanticPlanning, redactText }) as Readonly<Partial<TurnSignals>>,
        assistantAuthored: true,
        sessionId,
        orphanInstanceFrameKind,
      };
    }
    if (type === "user") {
      const subagent = isSubagentFrame(rec);
      const items = decodeUserItems(rec).filter((item) => {
        if (item.kind !== "tool" || item.phase !== "finished") return true;
        // Consume only this invocation's pending ID; sibling/root IDs may coincide.
        const captured = item.id !== undefined && this.draftCallIds.delete(
          JSON.stringify([rec["parent_tool_use_id"] ?? null, item.id]),
        );
        return !captured && signalNameOf(item.name) !== "save_draft_plan";
      });
      // A forwarded subagent user frame with no tool_result (its prompt text) never existed before
      // issue #2014's forwardSubagentText: drop it, as above.
      if (subagent && leg && items.length === 0) return undefined;
      return {
        kind: "frame",
        origin: subagent ? { kind: "subagent" } : { kind: "main" },
        attribution: decodeAttribution(rec),
        items,
        // Non-assistant frames carry no signals (scanSignals returns {}).
        signals: scanSignals(msg, { ownerDecisionRequested, semanticPlanning, redactText }) as Readonly<Partial<TurnSignals>>,
        sessionId,
        orphanInstanceFrameKind,
      };
    }
    if (type === "result") {
      return {
        kind: "turn_finished",
        terminal: buildTerminal(rec, latest, redactText, resume),
        ...(leg ? { usageStamp: { legId: leg.legId, usageThrough: leg.maxOrdinal } } : {}),
        sessionId,
        orphanInstanceFrameKind,
      };
    }
    if (type === "system" && rec["subtype"] === "init") {
      // issue #1562 (ADR-1562): flag a FRESH session — the SDK process did NOT
      // continue the requested session — when (a) no resume was requested, OR (b) a
      // resume was requested but this init frame's session_id differs from it. When
      // the requested id matches, the SDK continued the session (not fresh). An
      // ABSENT init session_id is UNKNOWN and treated as NOT fresh (flag omitted),
      // since we cannot prove the SDK started a different session.
      const requested = this.requestedResumeId;
      let freshSession: boolean | undefined;
      if (requested === undefined) {
        freshSession = true;
      } else if (sessionId !== undefined && sessionId !== requested) {
        freshSession = true;
      }
      // issue #1888: decode plugin load errors fail-closed; omit the key when none.
      const pluginErrors = parsePluginErrors(rec["plugin_errors"]);
      return {
        kind: "initialized",
        model: asString(rec["model"]),
        freshSession,
        ...(pluginErrors !== undefined ? { pluginErrors } : {}),
        ...(leg ? { legId: leg.legId } : {}),
        sessionId,
        orphanInstanceFrameKind,
      };
    }
    return { kind: "activity", sessionId, orphanInstanceFrameKind };
  }
}

/**
 * PRD #3252 D8: the pre-prompt settings barrier. Reads the runtime's applied settings once (feature-
 * detected, bounded) and compares them with the requested pair; only a match returns the admitted pair.
 * Every other outcome throws a {@link PhaseSwitchUnverifiedError}, so the caller aborts the query before
 * the withheld prompt is ever released. An unknown expectation or a malformed answer is a failure, never
 * a pass. Returns undefined, throwing nothing, when the turn itself was already aborted: the owner's
 * trip then decides the outcome. Issue #5065 exception: with `rejectionProbe`, a `getSettings` REJECTION
 * throws its marked hold even on an aborted turn, so the caller's refusal probe sees the abort and returns
 * without reading a frame (the trip still decides).
 */
async function verifyAppliedSettings(
  qi: SdkQueryInstance,
  verify: NonNullable<RunTurnRequest["verifyApplied"]>,
  timeoutMs: number,
  timers: SettingsProbeTimers,
  signal: AbortSignal,
  rejectionProbe = false,
): Promise<PhaseSettings | undefined> {
  const { effortOff } = verify;
  // `requested` keeps `effortOff` so a hold names it (phaseSwitchHoldText), not an unknown effort value.
  const requested: PhaseSettings = verify;
  const fail = (cause: PhaseSwitchCause, observed: PhaseSettings = {}): never => {
    throw new PhaseSwitchUnverifiedError(cause, requested, observed);
  };
  const getSettings = qi.getSettings;
  if (typeof getSettings !== "function") return fail("method_missing");
  if (signal.aborted) return undefined;
  let handle: unknown;
  let onAbort: (() => void) | undefined;
  let response: unknown;
  try {
    response = await Promise.race([
      getSettings.call(qi),
      new Promise<never>((_, reject) => {
        handle = timers.setTimeout(() => reject(new TimeoutMarker()), timeoutMs);
      }),
      new Promise<never>((_, reject) => {
        onAbort = () => reject(new TurnAbortedMarker());
        signal.addEventListener("abort", onAbort, { once: true });
      }),
    ]);
  } catch (err) {
    // Issue #5065: `getSettings` itself rejected (neither the deadline nor the turn abort). The hold keeps
    // the existing "malformed" cause and is only marked, so a caller that asked for the refusal probe can
    // tell it from a timeout or a malformed answer. With the probe requested the hold is thrown even when
    // the turn is already aborted, so the probe sees the abort and ends the turn without reading a frame.
    const rejected = !(err instanceof TimeoutMarker) && !(err instanceof TurnAbortedMarker);
    if (signal.aborted && !(rejected && rejectionProbe)) return undefined;
    if (err instanceof TimeoutMarker) return fail("timeout");
    const hold = new PhaseSwitchUnverifiedError("malformed", requested, {});
    if (rejected) rejectionHolds.add(hold);
    throw hold;
  } finally {
    if (handle !== undefined) timers.clearTimeout(handle);
    if (onAbort) signal.removeEventListener("abort", onAbort);
  }
  const applied = asRecord(asRecord(response)?.["applied"]);
  if (!applied) return fail("malformed");
  const observed: PhaseSettings = {
    ...(typeof applied["model"] === "string" ? { model: applied["model"] } : {}),
    ...(typeof applied["effort"] === "string" ? { effort: applied["effort"] } : {}),
  };
  const expectation = expectedAppliedModel(requested.model);
  if (expectation.kind === "uncharacterized") return fail("no_characterized_expectation", observed);
  if (expectation.kind === "id") {
    if (observed.model === undefined) return fail("malformed", observed);
    if (observed.model !== expectation.id) return fail("model_mismatch", observed);
  }
  if (effortOff === true) {
    // Issue #5115: the model's provider map entry has effort `off`; the runtime must report no effort at all.
    // A level is a mismatch; an absent key proves nothing (malformed), the same as for a level.
    if (applied["effort"] === null) return observed;
    return fail(observed.effort !== undefined ? "effort_mismatch" : "malformed", observed);
  }
  let expectedEffort = requested.effort;
  if (expectedEffort === undefined) {
    if (observed.model === undefined) return fail("malformed", observed);
    expectedEffort = expectedOmittedEffort(observed.model);
    if (expectedEffort === undefined) return fail("no_characterized_expectation", observed);
  }
  if (observed.effort === undefined) return fail("malformed", observed);
  if (observed.effort !== expectedEffort) return fail("effort_mismatch", observed);
  return observed;
}

class TimeoutMarker extends Error {}
class TurnAbortedMarker extends Error {}

/** Issue #5065: the barrier holds whose cause was a `getSettings` REJECTION (module-private; the public
 *  shape of PhaseSwitchUnverifiedError and the PhaseSwitchCause vocabulary are unchanged). */
const rejectionHolds = new WeakSet<PhaseSwitchUnverifiedError>();

/**
 * Issue #5065: the bounded, read-only evidence read behind a rejected barrier `getSettings` on a post-switch
 * resume. The pinned SDK's CLI rejects `getSettings` when it refuses to resume a transcript it never saved
 * and queues that refusal as the query's first result frame. This reads that one frame, never releases the
 * withheld prompt, and either yields the refusal as a failed `turn_finished` carrying `barrierHold` (the
 * executor decides whether it may restart fresh) or throws `hold`, the barrier's own error, so missing or
 * ambiguous evidence keeps today's phase-switch hold.
 *
 * Exactly one `next()` is ever started, and the read is bounded by the deadline and the abort. The
 * `finally` is the release step: it aborts the query (ending the gated prompt reader without a message)
 * and fires the iterator's `return()` without awaiting it, at most once. The raw rejection text is never
 * logged or rethrown.
 */
async function* refusalEvidence(p: {
  qi: SdkQueryInstance;
  hold: PhaseSwitchUnverifiedError;
  requestedId: string;
  timeoutMs: number;
  timers: SettingsProbeTimers;
  abort: AbortController;
  decodeFirst: (frame: unknown) => HarnessEvent | undefined;
}): AsyncGenerator<HarnessEvent> {
  const { hold, abort } = p;
  // `abort` links the owner's signal (onOwnerAbort) and requestStop, so it reflects an owner trip.
  const signal = abort.signal;
  let handle: unknown;
  let onAbort: (() => void) | undefined;
  let pendingRead: Promise<unknown> | undefined;
  let iterator: AsyncIterator<SDKMessage> | undefined;
  let cleaned = false;
  let released = false;
  // Clears the deadline, removes the abort listener and swallows a late read result. Idempotent and never
  // awaits; every exit runs it.
  const cleanup = (): void => {
    if (cleaned) return;
    cleaned = true;
    if (handle !== undefined) p.timers.clearTimeout(handle);
    if (onAbort) signal.removeEventListener("abort", onAbort);
    pendingRead?.catch(() => {});
  };
  // The release step: kill the query and drop the iterator, fire-and-forget, at most once.
  const release = (): void => {
    if (released) return;
    released = true;
    abort.abort();
    try {
      const returned = iterator?.return?.();
      if (returned) void Promise.resolve(returned).catch(() => {});
    } catch {
      // best effort: the query is already aborted
    }
  };
  try {
    const deadline = new Promise<"deadline">((resolve) => {
      handle = p.timers.setTimeout(() => resolve("deadline"), p.timeoutMs);
    });
    // Listener first, then the synchronous check, so no abort is lost between them.
    const aborted = new Promise<"aborted">((resolve) => {
      if (signal.aborted) resolve("aborted");
      else {
        onAbort = () => resolve("aborted");
        signal.addEventListener("abort", onAbort, { once: true });
      }
    });
    if (signal.aborted) {
      // The owner's trip decides: no iterator is acquired and nothing is thrown.
      cleanup();
      return;
    }
    let read: Promise<IteratorResult<SDKMessage>>;
    try {
      iterator = p.qi[Symbol.asyncIterator]();
      read = iterator.next();
      pendingRead = read;
    } catch {
      cleanup();
      if (signal.aborted) return;
      throw hold;
    }
    const outcome = await Promise.race([
      read.then(
        (r) => ({ kind: "read" as const, r }),
        () => ({ kind: "rejected" as const }),
      ),
      deadline,
      aborted,
    ]);
    cleanup();
    if (outcome === "aborted") return;
    if (outcome === "deadline") throw hold;
    if (outcome.kind === "rejected") {
      if (signal.aborted) return;
      throw hold;
    }
    const { r } = outcome;
    if (r.done !== true && isResumeRefusalResultFrame(r.value, p.requestedId)) {
      let event: HarnessEvent | undefined;
      try {
        event = p.decodeFirst(r.value);
      } catch {
        event = undefined;
      }
      if (event?.kind === "turn_finished" && event.terminal.outcome === "failed" && event.terminal.resumeRefusalShape === true) {
        yield { ...event, terminal: { ...event.terminal, barrierHold: hold } };
        return;
      }
    }
    throw hold;
  } finally {
    cleanup();
    release();
  }
}

/** After release: an init frame that names a model or effort other than the admitted pair stops the turn.
 *  A missing optional init field is not a contradiction. */
function initContradiction(
  init: Record<string, unknown>,
  admitted: PhaseSettings,
  verify: NonNullable<RunTurnRequest["verifyApplied"]>,
): PhaseSwitchUnverifiedError | undefined {
  const { effortOff } = verify;
  const requested: PhaseSettings = verify;
  const model = typeof init["model"] === "string" ? init["model"] : undefined;
  const effort = typeof init["effort"] === "string" ? init["effort"] : undefined;
  const observed: PhaseSettings = { ...(model !== undefined ? { model } : {}), ...(effort !== undefined ? { effort } : {}) };
  if (model !== undefined && admitted.model !== undefined && model !== admitted.model) {
    return new PhaseSwitchUnverifiedError("model_mismatch", requested, observed);
  }
  // Issue #5115: an `off` model admitted with no effort is contradicted by an init frame that names one.
  if (effort !== undefined && (effortOff === true || (admitted.effort !== undefined && effort !== admitted.effort))) {
    return new PhaseSwitchUnverifiedError("effort_mismatch", requested, observed);
  }
  return undefined;
}

/** The lead's own init frame (a subagent frame carries a parent tool-use id). */
function isLeadInitFrame(msg: unknown): boolean {
  const rec = asRecord(msg);
  return rec?.["type"] === "system" && rec["subtype"] === "init" && (rec["parent_tool_use_id"] ?? null) === null;
}

/** PRD #3244 M2: build the observation from the init frame and deliver it, never throwing into the
 *  turn and never blocking the event stream (the settings probe, when needed, runs detached). */
function reportRuntimeConfig(
  cb: (obs: RuntimeConfigObservation) => void,
  init: Record<string, unknown>,
  qi: SdkQueryInstance,
  deps: ClaudeHarnessDeps,
): void {
  const deliver = (obs: RuntimeConfigObservation): void => {
    try {
      cb(obs);
    } catch (err) {
      deps.log.warn("runtime config callback threw", { error: err instanceof Error ? err.message : String(err) });
    }
  };
  try {
    const model = decodeObservedModel(init["model"]);
    const base = { ...(model !== undefined ? { model } : {}), modelEvidence: model !== undefined ? "claude_init" as const : "unknown" as const };
    if ("effort" in init) {
      const raw = init["effort"];
      const level = raw === null ? null : decodeClaudeEffort(raw);
      deliver(level === undefined
        ? { ...base, effortEvidence: "unknown" }
        : { ...base, effort: level, effortEvidence: "claude_init" });
      return;
    }
    void probeAppliedEffort(qi, deps.settingsProbe?.timeoutMs ?? SETTINGS_PROBE_TIMEOUT_MS, deps.settingsProbe?.timers ?? realProbeTimers)
      .then((effort) => deliver({ ...base, ...effort }), () => deliver({ ...base, effortEvidence: "unknown" }));
  } catch {
    /* an observation is best-effort: it must never reach the turn */
  }
}

/** Mark started-tool items whose name is a recognized signal so the reducer drops
 *  them from persisted output. Mutates in place (the items were freshly decoded). */
function markSignals(items: HarnessItem[]): void {
  for (const item of items) {
    if (item.kind === "tool" && item.phase === "started") {
      const sig = signalNameOf(item.name);
      if (sig) item.signal = sig;
    }
  }
}

/**
 * Build the neutral terminal record for a result frame. The DISPLAY subtype and
 * the wire capsule come from the shared decode; the RAW `subtype ?? "unknown"`
 * value is retained ONLY inside the materialize closure (never the display-
 * stringified one), which reconstructs the typed exception at the owner's
 * classification point — the limit exception with facts, else (issue #1088) an
 * accurate message that is a readable `provider error: <status> <text>` for an
 * api-error terminal, `agent run failed: ${subtype}` for a genuine error subtype,
 * and NEVER the self-contradictory `agent run failed: success`. materialize may
 * throw during malformed-value conversion, at that call site, never here during decode.
 */
function buildTerminal(
  msg: Record<string, unknown>,
  latest: RateLimitObservation | undefined,
  redactText?: RunTurnRequest["redactText"],
  resume?: { rawFramesBefore: number; resumeSessionId?: string },
): HarnessTerminal {
  const decoded = decodeResult(msg);
  // Mirror the pre-extraction driveTurn's raw errorSubtype EXACTLY: the cast is
  // compile-time only, `??` catches null/undefined, so a non-string truthy subtype
  // (e.g. `false`) is retained verbatim for the presence/truthiness decision.
  const rawSubtype: string = (msg["subtype"] as string) ?? "unknown";
  // issue #1088 (defect 2): the NO-LIMIT materialize below must NEVER produce the
  // self-contradictory `agent run failed: success` — a 529 arrives as a
  // `subtype:"success"` api-error frame, so `rawSubtype` is literally "success". Capture
  // the raw provider signal (and the error array) so the message is composed accurately.
  const { resultText, apiErrorStatus, terminalReason, errors } = decoded;

  const limitEvidence: HarnessLimitEvidence = {
    explicitExhaustion: isExplicitLimitReason(msg["terminal_reason"]),
    latest:
      latest !== undefined
        ? {
            status: latest.status,
            resetsAtMs: latest.resetsAtMs,
            window: latest.rateLimitType,
          }
        : undefined,
  };

  return {
    outcome: decoded.outcome,
    subtype: decoded.subtype,
    errors: decoded.errors,
    // issue #1088: carry the raw provider-error signal so the executor can classify a
    // transient provider outage and route it to the recovery_wait park.
    apiErrorStatus: decoded.apiErrorStatus,
    resultText: decoded.resultText,
    terminalReason: decoded.terminalReason,
    isError: decoded.isError,
    // Issue #5065: where the result sat in the raw stream and whether its shape is the CLI's local resume
    // refusal for the id this query asked to resume.
    ...(resume !== undefined ? { rawFramesBefore: resume.rawFramesBefore } : {}),
    ...(resume?.resumeSessionId !== undefined && isResumeRefusalResultFrame(msg, resume.resumeSessionId)
      ? { resumeRefusalShape: true as const }
      : {}),
    usage: {
      basis: "session",
      tokens: {},
      wire: { usage: decoded.wire.usage, modelUsage: decoded.wire.modelUsage },
    },
    metrics: {
      cost: { kind: "unreported" },
      wire: {
        num_turns: decoded.wire.num_turns,
        duration_ms: decoded.wire.duration_ms,
        total_cost_usd: decoded.wire.total_cost_usd,
      },
    },
    limitEvidence,
    failure: {
      materialize(limit?: HarnessLimitFailure): HarnessThrownFailure {
        if (limit) {
          const original = new LimitReachedError({
            resetsAtMs: limit.resetsAtMs,
            rateLimitType: limit.window,
            detail: rawSubtype,
          });
          return {
            failure: { category: "rate_limit", message: original.message, limit },
            original,
          };
        }
        // issue #1088 (defect 2): compose an accurate message that can never be (or be
        // just) "success". Ordering:
        //  1. an api error → a readable `provider error: <status> <text>` (the 529 path);
        //  2. else a genuine, informative subtype → keep `agent run failed: ${rawSubtype}`
        //     (preserves the existing `error_max_turns` behavior);
        //  3. else the first String-mapped provider error, if any;
        //  4. else a non-empty fallback (never bare "unknown", never "success").
        const isApiError = terminalReason === "api_error" || apiErrorStatus != null;
        const message = isApiError
          ? providerErrorMessage(apiErrorStatus, resultText, redactText)
          : rawSubtype && rawSubtype !== "success" && rawSubtype !== "unknown"
            ? `agent run failed: ${rawSubtype}`
            : errors.length > 0
              ? `agent run failed: ${errors[0]}`
              : "agent run failed: unknown error";
        const original = new Error(message);
        return {
          failure: { category: "unknown", message: original.message },
          original,
        };
      },
    },
  };
}
