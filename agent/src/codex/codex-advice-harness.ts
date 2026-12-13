// PRD #1171 (M3, milestone 3) — the Codex isolated advice pass with no worker callbacks.
// #1566: native async questions and read-only UTC were characterized at 0.160.1.
//
// This is the `AdviceHarness` for `kind:"codex"`: it runs ONE isolated judge/review/
// summary turn against an isolated Codex provider root and returns the accumulated
// assistant text. It is the SEPARATELY-GATED advice ceiling by construction — mirror
// `ClaudeAdviceHarness` (claude-advice-harness.ts) in SEMANTICS, not shape:
//   - it has NO broker, NO callback/handler registry, NO run worktree, NO agents/tools
//     and NO run working directory as a construction input, so the model has NO worker tool
//     surface (harness-contract.md §"Rate limits and advice" / §"Skills and policy
//     inputs": "An advice constructor must not accept agents, MCP handlers, general
//     tools or a run working directory");
//   - the advice turn is built by `renderCodexAdvice` (render.ts) — model + effort +
//     prompt + output ONLY — which ALSO enforces the ceiling at runtime (it throws if
//     the request carries agents/tools/toolServers/cwd);
//   - the isolated thread/turn is started with native effectful tools/agents/MCP
//     disabled (except #1566 async questions and read-only UTC), the canonical project EXPLICITLY untrusted, `project_doc_max_bytes = 0`
//     and NEVER a hook-trust bypass (mirrors config.ts).
//
// FULLY UNIT-TESTABLE, NO REAL CODEX: every external effect is an INJECTED SEAM.
//   - `launchRoot(spec)` launches an ISOLATED provider root with its OWN disposable
//     HOME and returns an in-memory {@link CodexTransport} plus a best-effort
//     `dispose()`; production wires an advice launcher, tests inject a fake returning a
//     scripted in-memory transport. Executor summaries bind external registry custody;
//     the advice harness has no broker or worker callbacks.
//
// SECURITY: pinned app-server auth receives the provider credential only through its
// private construction input and exchanges it on the initialize/login/refresh transport
// lane. The transitional env credential path is mutually exclusive. Neither path exposes
// auth to a thread/turn param, model tool/callback surface or log line. This module NEVER
// logs raw frames, tokens or bodies, and it exposes NO credential to the model.
//
// POLICY + TIMEOUT (harness-contract.md §"Rate limits and advice"):
//   - the synchronous uzi `policy.onTerminal` runs ONCE inside terminal consumption,
//     BEFORE the iterator is closed and BEFORE HOME cleanup (mirror ClaudeAdviceHarness
//     ordering); it MAY throw to override the default;
//   - the wall-clock timeout ABORTS the in-flight work AND rejects the race with the
//     EXACT `${label} model call exceeded ${timeoutMs}ms` message; it then waits for the
//     streaming work to settle OR the grace (default 500ms) before best-effort HOME
//     disposal; a cleanup warning NEVER replaces the primary failure; partial text is
//     NEVER returned after a timeout.

import { createHash } from "node:crypto";
import type { ClaimCodexProviderBinding } from "../protocol.js";
import { codexSlotEffortEntry, providerEntryEffortDecision, resolveCodexProviderModelSlot, type SdkEffortDecision } from "../provider-binding.js";
import { ownedSummaryHarnesses } from "./summary-ownership.js";
import { renderCodexAdvice } from "./render.js";
import {
  formatCodexClassification,
  normalizeCodexErrorInfo,
  normalizeCodexStatus,
  normalizeCodexTerminalErrors,
  normalizeCodexUsage,
  pickCodexClassification,
  type CodexErrorClassification,
} from "./terminal-normalize.js";
import { CodexUsageAccountant } from "./token-accounting.js";
import { errMessage } from "../util.js";

import type { Logger } from "../log.js";
import type {
  AdviceHarness,
  AdviceRequest,
  AdviceResult,
  AdviceResultPolicy,
  AdviceModelUsage,
  AdviceUsageSnapshot,
  HarnessEffort,
  HarnessError,
  HarnessTerminal,
  HarnessThrownFailure,
} from "../harness.js";
import type { CodexProviderConfig } from "./codex-harness.js";
import { CODEX_PROVIDER_FIRST_RESPONSE_MS, codexInitialResponseWait, codexConnectionBudget, type CodexAppServerAuthSession } from "./appserver-auth.js";
import type { CodexNotification, CodexTransport } from "./transport.js";
import type { RenderedCodexAdvice } from "./render.js";
import { assertResidueQuarantineOpen } from "../residue-quarantine.js";

// --- typed advice error -------------------------------------------------------

/**
 * A neutral, typed error carrying a reusable {@link HarnessError}, mirroring
 * `CodexHarnessError` / `CodexTransportError`. The advice harness throws one for its OWN
 * classifications — a setup/protocol violation, its Codex-specific unexpected-EOF
 * `protocol` throw, an abort, or the fail-closed unsupported-output-schema refusal — so a
 * caller inspects `.failure.category` rather than a message.
 */
export class CodexAdviceError extends Error {
  readonly failure: HarnessError;
  constructor(failure: HarnessError) {
    super(failure.message);
    this.name = "CodexAdviceError";
    this.failure = failure;
  }
}

/**
 * Issue #4574: the harness wall-clock timer's rejection. Its message is byte-identical to the plain
 * Error it replaced and `name` stays "Error" (never set), so String(err) and errMessage consumers
 * are unchanged; the provider judge's settlement recognizes it by `instanceof` only.
 */
export class AdviceCallTimeoutError extends Error {}

// --- construction inputs / seams ---------------------------------------------

/** The spec the harness hands to {@link LaunchAdviceRootSeam}. It carries ONLY trusted,
 *  launcher-fixed values plus the private credential; it NEVER carries a run worktree, a
 *  broker/handler registry, agents or tools — the advice ceiling by construction. */
export interface CodexAdviceLaunchSpec {
  readonly codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa;
  readonly providerBinding?: ClaimCodexProviderBinding;
  readonly providerSlot?: keyof ClaimCodexProviderBinding["model_map"];
  readonly kind: "advice";
  /** The advice lane label (judge/review/summary); used only for the launcher's own
   *  isolation naming/diagnostics, never model-visible. */
  readonly label: AdviceRequest["label"];
  readonly provider: CodexProviderConfig;
  /** The resolved model; the launcher points the isolated app-server at it. */
  readonly model: string;
  /** The provider credential; PRIVATE — the seam forwards it to the isolated launcher
   *  env ONLY, never anywhere model-visible. */
  readonly credentialValue?: string;
  /** OPTIONAL deadline/cancel signal for the launch itself. The harness passes its internal
   *  abort signal (fired by the external request.signal OR the wall-clock timeout) so a slow
   *  launcher can be cancelled instead of running uncancellable past the timeout. The
   *  production launcher wiring is a deferred seam; honoring this is additive/best-effort. */
  readonly signal?: AbortSignal;
}

/** What {@link LaunchAdviceRootSeam} returns: the app-server transport over the isolated
 *  root's stdio, the isolated (launcher-chosen, throwaway) project dir the harness pins
 *  untrusted, and a best-effort teardown of the root + its OWN disposable HOME. There is
 *  NO registry root and NO supervisor pid here — advice owns no callback lane. */
export interface CodexAdviceLaunchResult {
  readonly transport: CodexTransport;
  /** The isolated, launcher-chosen project dir (a throwaway, NOT a run worktree), pinned
   *  EXPLICITLY untrusted on thread/start (an unset trust promotes to trusted). */
  readonly cwd: string;
  /** Best-effort teardown of the isolated provider root and its disposable HOME. */
  dispose(): Promise<void>;
}

/** The injected advice-launch seam. Production wires an advice launcher (an isolated
 *  provider root with its own disposable HOME and NO worker-callback/broker registry);
 *  tests inject a fake returning an in-memory transport (NO real Codex process). */
export type LaunchAdviceRootSeam = (spec: CodexAdviceLaunchSpec) => Promise<CodexAdviceLaunchResult>;

/** Construction inputs — the SEPARATELY-GATED advice surface. Deliberately NARROW: NO
 *  agents, NO tools, NO broker, NO registry, NO run worktree, NO handler registry. The
 *  app-server authentication is a PRIVATE, narrow transport seam for the selected
 *  credential, not a general callback registry. */
interface AdviceOperation {
  prepare(signal: AbortSignal, check: () => void): Promise<() => boolean | void>;
  close(): void;
}
export interface CodexAdviceHarnessOptions {
  readonly codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa;
  readonly providerBinding?: ClaimCodexProviderBinding;
  readonly operationScope?: () => AdviceOperation;
  readonly admissionReporter?: import("./admission-signal.js").CodexAdmissionReporter;
  readonly launchRoot: LaunchAdviceRootSeam;
  readonly provider: CodexProviderConfig;
  /** Pinned auth owner for this isolated app-server. It has no run callback registry. */
  readonly appServerAuth?: CodexAppServerAuthSession;
  /** Transitional pre-auth integration input. Mutually exclusive with appServerAuth. */
  readonly credentialValue?: string;
  /** PRD #2603: the credential mode the price table projects usage cost under. Absent ⇒ the
   *  usage snapshot carries tokens with an `unreported` cost. */
  readonly authMode?: "subscription" | "api_key" | "provider";
  /** Provider first-response allowance (default {@link CODEX_PROVIDER_FIRST_RESPONSE_MS}).
   *  Internal test seam only: no env, claim or provider configuration reaches it. */
  readonly providerFirstResponseMs?: number;
  /** Injected clock for the price table's promotional boundary. Defaults to the wall clock. */
  readonly now?: () => Date;
  readonly log: Logger;
}

/** Default bounded grace (ms) for the aborted app-server to settle before its isolated
 *  HOME is disposed — mirrors model-pass.ts `DEFAULT_ABORT_GRACE_MS`. Best-effort: the
 *  grace only ever elapses on the timeout path when the work does not settle promptly
 *  after abort (the success path settles first, so no grace is waited). */
const DEFAULT_ADVICE_GRACE_MS = 500;

/**
 * Hard ceiling on the TOTAL accumulated advice text, enforced as a running byte sum in
 * {@link CodexAdviceHarness.consume}. The transport's per-frame (4 MiB) and aggregate
 * inbound-queue (64 MiB) ceilings bound only momentary BUFFERING: because `consume` drains
 * notifications ONE at a time, the queue stays near-empty and never binds, so the running
 * `text` string it accumulates would otherwise be UNBOUNDED — a hostile or looping
 * app-server streaming near-cap frames within the timeout window could accrue arbitrary
 * text (100+ MiB observed) and OOM the worker, and the wall-clock timeout is not a memory
 * bound. 8 MiB is generous headroom for any judge/review/summary output (advice results are
 * model text, realistically kilobytes) yet well below Node's default old-space (~2 GB,
 * `--max-old-space-size`), so a genuine advice response never trips it while a runaway
 * stream fails closed long before OOM.
 */
const MAX_ADVICE_TEXT_BYTES = 8 * 1024 * 1024;

// --- small pure helpers -------------------------------------------------------

function asObject(v: unknown): Record<string, unknown> | undefined {
  return v !== null && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined;
}

function asString(v: unknown): string | undefined {
  return typeof v === "string" ? v : undefined;
}

/** Extract non-empty text off an item, from a bare `text` string and/or a `content`
 *  array of `{ text }` parts. Empty strings are omitted (mirrors CodexHarness decode). */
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

/** Wait for the streaming work to settle before the isolated HOME is disposed, bounded by
 *  `graceMs` so work that never settles after abort can never wedge cleanup. NEVER
 *  rejects: the work's own rejection was already surfaced to the caller by the race in
 *  {@link CodexAdviceHarness.run}, so it is swallowed here (attaching a rejection handler
 *  also keeps a post-abort rejection from surfacing as an unhandled rejection). Mirrors
 *  model-pass.ts `awaitQuerySettled`. */
async function awaitSettled(work: Promise<unknown>, graceMs: number): Promise<void> {
  let graceTimer: NodeJS.Timeout | undefined;
  const grace = new Promise<void>((resolve) => {
    graceTimer = setTimeout(resolve, graceMs);
    graceTimer.unref?.();
  });
  try {
    await Promise.race([work.then(() => {}, () => {}), grace]);
  } finally {
    if (graceTimer) clearTimeout(graceTimer);
  }
}

// --- the advice harness -------------------------------------------------------

export class CodexAdviceHarness implements AdviceHarness {
  readonly kind = "codex" as const;

  private readonly admissionReporter?: import("./admission-signal.js").CodexAdmissionReporter;
  private admissionAttempt?: import("./admission-signal.js").AdmissionAttempt;
  private readonly launchRoot: LaunchAdviceRootSeam;
  private readonly provider: CodexProviderConfig;
  private readonly providerBinding?: ClaimCodexProviderBinding;
  private readonly codexExtraCa?: import("./extra-ca.js").ValidatedExtraCa;
  private readonly appServerAuth?: CodexAppServerAuthSession;
  // Transitional private input; never combined with the pinned app-server auth path.
  private readonly credentialValue?: string;
  private readonly authMode?: "subscription" | "api_key" | "provider";
  private readonly providerFirstResponseMs: number;
  private readonly now: () => Date;
  private readonly log: Logger;

  private readonly operationScope?: () => AdviceOperation;

  constructor(opts: CodexAdviceHarnessOptions) {
    this.operationScope = opts.operationScope;
    this.admissionReporter = opts.admissionReporter;
    this.authMode = opts.authMode;
    this.providerFirstResponseMs = opts.providerFirstResponseMs ?? CODEX_PROVIDER_FIRST_RESPONSE_MS;
    this.now = opts.now ?? (() => new Date());
    this.launchRoot = opts.launchRoot;
    this.providerBinding = opts.providerBinding;
    this.codexExtraCa = opts.providerBinding ? opts.codexExtraCa : undefined;
    this.provider = opts.providerBinding ? { ...opts.provider,
      name: "uzi-provider-" + createHash("sha256").update(JSON.stringify([opts.providerBinding.provider_id, opts.providerBinding.revision])).digest("hex"),
      baseUrl: opts.providerBinding.base_url, model: opts.providerBinding.model_map.default.model,
    } : opts.provider;
    if (opts.appServerAuth !== undefined && opts.credentialValue !== undefined) {
      throw new CodexAdviceError({
        category: "protocol",
        message: "codex advice harness received conflicting authentication inputs",
      });
    }
    this.appServerAuth = opts.appServerAuth;
    this.credentialValue = opts.credentialValue;
    this.log = opts.log;
  }

  async run(request: AdviceRequest, policy: AdviceResultPolicy): Promise<AdviceResult> {
    const operation = this.operationScope?.();
    try { return await this.runCall(request, policy, operation); }
    finally { operation?.close(); }
  }

  private async runCall(request: AdviceRequest, policy: AdviceResultPolicy, operation?: AdviceOperation): Promise<AdviceResult> {
    // 1. Render (pure). renderCodexAdvice ENFORCES the advice ceiling at runtime: a
    //    request carrying agents/tools/toolServers/cwd throws here — a programming error,
    //    not a silently-ignored field.
    const rendered = renderCodexAdvice(request);

    // 2. Output schema: FAIL-CLOSED. Codex native outputSchema enforcement is not yet
    //    lane-specific/measured (harness-contract.md §"Rate limits and advice": "Codex's
    //    output schema support must be lane-specific and measured"). A {kind:"json"}
    //    request is REFUSED rather than run as unenforced text — we never silently pretend
    //    native outputSchema enforcement. All existing advice callers use {kind:"text"}.
    if (request.output.kind !== "text") {
      throw new CodexAdviceError({
        category: "protocol",
        message:
          `codex advice does not support output {kind:"${request.output.kind}"}: `
          + `native outputSchema enforcement is unmeasured (fail-closed)`,
      });
    }

    const providerSlot = this.providerBinding ? resolveCodexProviderModelSlot(request.model, this.providerBinding.model_map) : undefined;
    const model = this.providerBinding ? this.providerBinding.model_map[providerSlot!]!.model : rendered.model ?? this.provider.model;
    // Issue #5115 (D3): the pass's slot decides its effort: `off` sends none, a level replaces a request that is uzi's
    // own built-in default (`request.effortBuiltin`: a claim flag, or a pass uzi configures itself, such as the
    // summary and Now `low`). An explicit request stands. Judge, task review, summary, Now and grading share this sink.
    const effortDecision = providerEntryEffortDecision(
      this.providerBinding ? codexSlotEffortEntry(this.providerBinding.model_map, providerSlot!) : undefined,
      rendered.modelReasoningEffort, request.effortBuiltin === true);

    // Internal abort: fired by the external request.signal OR the wall-clock timeout. It
    // bounds the thread/turn RPCs and the notifications race so a hung pass settles.
    const internalAbort = new AbortController();
    const onExternalAbort = (): void => internalAbort.abort();
    if (request.signal.aborted) internalAbort.abort();
    else request.signal.addEventListener("abort", onExternalAbort, { once: true });

    // Wall-clock cap: abort the in-flight work AND hard-reject the race with the EXACT
    // label/timeout message (mirror the Claude advice message format), so a hung/retrying
    // advice call can never wedge the caller. Partial text is never returned after this.
    let timer: NodeJS.Timeout | undefined;
    const timeout = new Promise<never>((_, reject) => {
      timer = setTimeout(() => {
        internalAbort.abort();
        reject(new AdviceCallTimeoutError(`${request.label} model call exceeded ${request.timeoutMs}ms`));
      }, request.timeoutMs);
    });

    // Launch + stream is ONE raced unit so the timeout bounds setup too. `disposeSeam` is
    // captured once the launch resolves. Disposal is funneled through the idempotent
    // `disposeOnce` so it runs EXACTLY ONCE regardless of race ordering.
    let disposeSeam: (() => Promise<void>) | undefined;
    let transportSeam: CodexTransport | undefined;
    let disposePromise: Promise<void> | undefined;
    const disposeOnce = (): Promise<void> => {
      if (disposePromise !== undefined) return disposePromise;
      const d = disposeSeam;
      if (d === undefined) return Promise.resolve(); // a launch failure leaves nothing to dispose
      disposePromise = Promise.resolve().then(d).catch((e) => {
        const failed = ownedSummaryHarnesses.get(this);
        failed?.();
        if (failed) throw e;
        this.log.warn(`${request.label} codex advice HOME cleanup failed`, { error: errMessage(e) });
      });
      return disposePromise;
    };
    const connectionBudget = codexConnectionBudget(this.authMode);
    const work = (async (): Promise<AdviceResult> => {
      const launched = await this.launchRoot({
        kind: "advice",
        label: request.label,
        provider: this.provider,
        providerBinding: this.providerBinding,
        ...(this.codexExtraCa ? { codexExtraCa: this.codexExtraCa } : {}),
        providerSlot,
        model,
        // PRIVATE → the isolated launcher env ONLY; never a thread/turn param or frame.
        credentialValue: this.appServerAuth === undefined ? this.credentialValue : undefined,
        // Bound the launch itself by the same deadline: a slow launcher can be aborted
        // instead of resolving uncancellable past the timeout and leaking its root.
        signal: internalAbort.signal,
      });
      disposeSeam = launched.dispose;
      transportSeam = launched.transport;
      return this.consume(launched.transport, launched.cwd, rendered, model, policy, internalAbort.signal, request.usageObserver, operation, connectionBudget,
        effortDecision, request.onProviderEffortNotice?.bind(request));
    })();

    // Late-disposal owner: a launch that resolves AFTER the finally already ran (a slow
    // launch that outlives the grace on the timeout path) still gets disposed here. Idempotent
    // with the finally's `disposeOnce`, so the root is torn down EXACTLY ONCE whichever wins;
    // `work`'s own rejection is swallowed (it was already surfaced by the race).
    const owned = ownedSummaryHarnesses.get(this);
    if (!owned) void work.then(() => disposeOnce(), () => disposeOnce());
    const settleOwned = async (failOwnership: () => void, preservePrimary: boolean): Promise<void> => {
      let cleanupFailed = false;
      const failed = () => { cleanupFailed = true; failOwnership(); };
      try { this.appServerAuth?.closeAdmissionAndCancel(); } catch { failed(); }
      try { await transportSeam?.close(); } catch { failed(); }
      // Launch/setup and consume stay joined even when they outlive both grace windows.
      await work.then(() => {}, () => {});
      try { await transportSeam?.close(); } catch { failed(); }
      try { await this.appServerAuth?.drainInterceptedRequests(); } catch { failed(); }
      try { await disposeOnce(); } catch { failed(); }
      if (cleanupFailed) {
        const error = new Error("summary auth, transport or root cleanup failed");
        // The registry records cleanup independently of the action's exact failure.
        if (!preservePrimary) throw error;
        this.log.warn("summary cleanup failed after advice failure", { error: errMessage(error) });
      }
    };

    let primaryFailed = false;
    try {
      return await Promise.race([work, timeout]);
    } catch (error) {
      primaryFailed = true;
      throw error;
    } finally {
      if (timer) clearTimeout(timer);
      request.signal.removeEventListener("abort", onExternalAbort);
      if (owned) await settleOwned(owned, primaryFailed);
      else {
        // Shutdown ordering is load-bearing for a refresh intercepted while login is still
        // pending: close admission/cancel first, close transport to reject the login RPC,
        // then drain the auth owner. Draining before transport close creates a cycle.
        this.appServerAuth?.closeAdmissionAndCancel();
        try {
          await transportSeam?.close();
        } finally {
          // Wait for streaming work to settle (bounded by grace after abort) before HOME
          // disposal. Closing transport above lets pending setup unwind inside this grace.
          await awaitSettled(work, request.graceMs ?? DEFAULT_ADVICE_GRACE_MS);
          try {
            await this.appServerAuth?.drainInterceptedRequests();
          } catch (e) {
            // The terminal path drains before it returns, so an auth poison that affects
            // the verdict already surfaced as the primary error there. Cleanup evidence
            // must not replace a completed result or the exact timeout/abort rejection.
            this.log.warn(`${request.label} codex advice auth cleanup failed`, {
              error: errMessage(e),
            });
          } finally {
            // Best-effort HOME/root disposal, exactly once, even when authentication draining
            // fails. A late launch remains owned by work.then(disposeOnce) above.
            await disposeOnce();
          }
        }
      }
    }
  }

  // --- setup + stream -----------------------------------------------------------

  /** Start the isolated thread + turn and consume the notification stream, accumulating
   *  assistant text. On the terminal, invoke `policy.onTerminal` SYNCHRONOUSLY before the
   *  iterator is closed, then return. Server→client requests are REFUSED fail-closed (no
   *  broker, no worker tool surface). An abort ends the stream without partial text; an
   *  unexpected EOF is a Codex protocol throw. */
  private async consume(
    transport: CodexTransport,
    cwd: string,
    rendered: RenderedCodexAdvice,
    model: string | undefined,
    policy: AdviceResultPolicy,
    signal: AbortSignal,
    usageObserver?: AdviceRequest["usageObserver"],
    operation?: AdviceOperation,
    connectionBudget?: () => number,
    effortDecision?: SdkEffortDecision<HarnessEffort>,
    onProviderEffortNotice?: AdviceRequest["onProviderEffortNotice"],
  ): Promise<AdviceResult> {
    // Authentication is setup, so it completes before any thread/model work.
    await this.appServerAuth?.authenticate(transport, signal, connectionBudget);
    const threadId = await this.startThread(transport, cwd, rendered, model, signal, connectionBudget);
    // PRD #2603: a fresh accountant per call, one fresh (non-resumed) thread, so a duplicate or
    // stale `thread/tokenUsage/updated` note is never counted twice (the accountant's magnitude
    // gate) and nothing carries over from another call.
    const accountant = new CodexUsageAccountant();
    accountant.registerThread(threadId, model ?? this.provider.model, false);
    const turnId = await this.startTurnRpc(transport, threadId, rendered, model, signal, operation, connectionBudget, effortDecision);
    // Issue #5115: told once the turn was accepted, so it never describes an effort that was not sent. The caller
    // dedups per model; a callback failure never reaches the pass.
    try { if (effortDecision?.notice) onProviderEffortNotice?.(effortDecision.notice); } catch { /* telemetry only */ }

    // Single-consumer: obtain the notifications iterator exactly once.
    const notes = transport.notifications();
    // Local setup ended at the turn/start acknowledgment; the first model response gets its own
    // provider allowance. The request's own timeout and owner abort keep their outcomes.
    const responseWait = codexInitialResponseWait(
      connectionBudget === undefined ? undefined : this.providerFirstResponseMs, threadId, turnId);
    let text = "";
    // Running byte sum of the accumulated advice text, so the total is bounded against an
    // unbounded/looping stream (see MAX_ADVICE_TEXT_BYTES). Kept O(n) total: each appended
    // chunk is measured EXACTLY ONCE here, never a re-scan of the whole `text`.
    let textBytes = 0;
    // PRD #1534: the classification captured from the active advice turn's final non-retrying
    // provider method:"error" frame, folded into the terminal at decode. A local var is
    // correct here — advice is single-turn/single-thread, so there is no instance field.
    let pendingCodexError: CodexErrorClassification | undefined;

    // Abort race: an aborted signal (timeout OR external) ends the stream promptly rather
    // than blocking forever on notes.next().
    let onAbort: (() => void) | undefined;
    const aborted = new Promise<"aborted">((resolve) => {
      if (signal.aborted) {
        resolve("aborted");
        return;
      }
      onAbort = (): void => resolve("aborted");
      signal.addEventListener("abort", onAbort, { once: true });
    });

    try {
      for (;;) {
        // One outstanding read; expiry never starts a second reader or closes custody.
        const step = await Promise.race([notes.next().then(step => {
          if (!step.done) responseWait.observe(step.value);
          return step;
        }), aborted, responseWait.ready.then(() => "deadline" as const)]);
        if (signal.aborted || step === "aborted") {
          // Owner/timeout abort wins. End the stream WITHOUT a terminal and WITHOUT
          // returning partial text: the race's rejection is the primary failure and this
          // throw is swallowed by awaitSettled.
          throw new CodexAdviceError({ category: "aborted", message: `codex advice ${rendered.label} aborted` });
        }
        responseWait.assertOpen();
        if (step === "deadline") throw new CodexAdviceError({ category: "protocol", message: "unexpected response deadline wake" });
        if (step.done) {
          // Clean EOF with no terminal is Codex's own unexpected-EOF → a protocol throw
          // (a transport failure is thrown, not returned; mirrors CodexHarness rule 9).
          throw new CodexAdviceError({
            category: "protocol",
            message: "codex advice stream ended before turn completion",
          });
        }
        const note = step.value;
        this.admissionAttempt?.observe(note);

        // A server→client request: the narrow provider-auth owner is the only admitted
        // seam. It has no workspace or run callback registry; everything else is refused.
        if (note.kind === "activity" && note.requestId !== undefined) {
          if (await this.appServerAuth?.handleServerRequest(transport, note, signal)) continue;
          this.refuseServerRequest(transport, note.requestId);
          if (rendered.label === "eval_grade") throw new CodexAdviceError({
            category: "protocol", message: "eval pairwise grading refuses tool requests",
          });
          continue;
        }

        if (note.kind === "codex_error") {
          // PRD #1534: bind the provider ErrorNotification to the ACTIVE advice turn and
          // retain its classification ONLY on an explicit non-retrying frame (willRetry ===
          // false) — final-non-retrying-wins. A stale/foreign identity is ignored. Parsing
          // stays in the single-source normalizer; no raw provider text is kept.
          if (note.threadId === threadId && note.turnId === turnId && note.willRetry === false) {
            pendingCodexError = normalizeCodexErrorInfo(asObject(asObject(note.params)?.error)?.codexErrorInfo);
          }
          continue;
        }

        if (note.kind === "token_usage_updated") {
          // Bound to the active thread; a foreign thread or turn is ignored. The snapshot is the
          // reconciled per-model view after EVERY accepted note, so an abort that never reaches
          // a terminal still leaves the tokens and cost observed so far with the observer.
          if (usageObserver && note.threadId === threadId && note.turnId === turnId) {
            accountant.record(threadId, note.usage);
            const snapshot = this.usageSnapshot(accountant);
            if (snapshot) usageObserver(snapshot);
          }
          continue;
        }

        if (note.kind === "turn_completed") {
          // A same-chunk refresh is owned by the auth interceptor. Advice cannot return a
          // terminal verdict until it settles, and a sticky auth poison fails closed.
          await this.appServerAuth?.drainInterceptedRequests();
          const terminal = this.decodeTerminal(note, pendingCodexError);
          const isError = terminal.outcome === "failed";
          // The synchronous uzi policy runs HERE, inside terminal consumption, BEFORE the
          // iterator is closed and BEFORE HOME cleanup (mirror ClaudeAdviceHarness). It
          // MAY throw to override the default; a throw propagates out of run(). Codex M3
          // carries no rate-limit facts yet, so `latest` is undefined (measured/deferred).
          policy.onTerminal(terminal, { isError, latest: undefined });
          return { text, end: { kind: "terminal", terminal }, usage: terminal.usage };
        }

        // Assistant text accumulation (item/completed agentMessage). Everything else
        // (thread/started, turn/started, item deltas, unknown methods) is liveness only.
        if (note.kind === "activity") {
          const chunk = this.extractAdviceText(note);
          if (chunk.length > 0) {
            const chunkBytes = Buffer.byteLength(chunk, "utf8");
            // FAIL-CLOSED when appending WOULD exceed the ceiling: throw the bounded
            // overflow error (mirroring the transport's own {category:"transport"} inbound
            // overflow discipline) rather than return a silently-truncated verdict — a
            // truncated judge/review result is worse than a thrown failure, which advice
            // callers already handle. The throw propagates through run()'s settlement /
            // grace / HOME-dispose finally like any other stream failure.
            if (textBytes + chunkBytes > MAX_ADVICE_TEXT_BYTES) {
              throw new CodexAdviceError({
                category: "transport",
                message: "advice response exceeded the maximum size",
              });
            }
            textBytes += chunkBytes;
            text += chunk;
          }
        }
      }
    } finally {
      responseWait.clear();
      if (onAbort) signal.removeEventListener("abort", onAbort);
      // The outer run owner closes auth admission, transport, and owned auth tasks in
      // cycle-free order after this work settles. Policy still runs before that closure.
    }
  }

  /** The reconciled per-model usage as the wire `AdviceUsageSnapshot`. Cost comes from the price
   *  table under the claim's credential mode (the accountant leaves it `unreported` when the
   *  mode is unknown or the model cannot be priced), never invented. */
  private usageSnapshot(accountant: CodexUsageAccountant): AdviceUsageSnapshot | undefined {
    const byModel = accountant.aggregateByModel(
      this.authMode === undefined || this.authMode === "provider" ? undefined : { authMode: this.authMode, now: this.now() },
    );
    if (byModel === undefined) return undefined;
    const out: Record<string, AdviceModelUsage> = {};
    for (const [model, e] of Object.entries(byModel)) {
      out[model] = {
        inputTokens: e.inputTokens,
        outputTokens: e.outputTokens,
        cacheReadInputTokens: e.cacheReadInputTokens,
        cacheCreationInputTokens: e.cacheCreationInputTokens,
        costStatus: e.costStatus,
        ...(e.costUSD !== undefined ? { costUSD: e.costUSD } : {}),
      };
    }
    return out;
  }

  /** The isolated advice thread config: native effectful tools/agents/MCP disabled
   *  with #1566 async-question/UTC exceptions (mirrors config.ts), the
   *  canonical project EXPLICITLY untrusted, `project_doc_max_bytes = 0`, and NEVER a
   *  hook-trust bypass. The stock config.toml already pins these; re-asserting them here is
   *  defense-in-depth against a promoted trust. */
  private adviceThreadConfig(cwd: string, grading: boolean): Record<string, unknown> {
    return {
      project_doc_max_bytes: 0,
      web_search: "disabled",
      agents: { enabled: false },
      features: {
        goals: false,
        apps: false,
        plugins: false,
        shell_tool: false,
        view_image: false,
        sleep_tool: false,
        apply_patch_freeform: false,
        shell_snapshot: false,
        shell_snapshot_v2: false,
        code_mode: false,
        code_mode_only: false,
        code_mode_host: false,
        code_mode_prewarm: false,
        unified_exec: false,
        hooks: false,
        multi_agent: false,
        multi_agent_v2: false,
        enable_request_compression: false,
        ...(grading ? { default_mode_request_user_input: false, send_message_to_user_async: false } : {}),
      },
      projects: { [cwd]: { trust_level: "untrusted" } },
    };
  }

  private async startThread(
    transport: CodexTransport,
    cwd: string,
    rendered: RenderedCodexAdvice,
    model: string | undefined,
    signal: AbortSignal,
    connectionBudget?: () => number,
  ): Promise<string> {
    // issue #2213: synchronous, immediately before the provider dispatch (also checked in the transport).
    assertResidueQuarantineOpen("provider_turn");
    const res = await transport.request<{ thread?: { id?: string } }>(
      "thread/start",
      {
        model,
        modelProvider: this.provider.name,
        cwd,
        approvalPolicy: "never",
        ephemeral: true,
        environments: [],
        dynamicTools: [],
        config: { ...this.adviceThreadConfig(cwd, rendered.label === "eval_grade"),
          ...(this.providerBinding ? { model_context_window: this.providerBinding.model_map[resolveCodexProviderModelSlot(rendered.model, this.providerBinding.model_map)]!.context_window } : {}),
        },
        developerInstructions: rendered.systemPrompt,
      },
      { signal, deadlineMs: connectionBudget?.() },
    );
    const id = res?.thread?.id;
    if (typeof id !== "string" || id.length === 0) {
      throw new CodexAdviceError({ category: "protocol", message: "codex advice thread/start returned no thread id" });
    }
    return id;
  }

  private async startTurnRpc(
    transport: CodexTransport,
    threadId: string,
    rendered: RenderedCodexAdvice,
    model: string | undefined,
    signal: AbortSignal,
    operation?: AdviceOperation,
    connectionBudget?: () => number,
    effortDecision?: SdkEffortDecision<HarnessEffort>,
  ): Promise<string> {
    const params: Record<string, unknown> = {
      threadId,
      environments: [],
      input: [{ type: "text", text: rendered.prompt }],
    };
    if (model !== undefined) params.model = model;
    // Issue #5115: the provider model-map rule decided the effort (judge, task review, summary, now and eval grading
    // all run through here); no decision (a vendor run) sends the rendered request unchanged.
    const sentEffort = effortDecision !== undefined ? effortDecision.effort : rendered.modelReasoningEffort;
    if (sentEffort !== undefined) params.effort = sentEffort;
    const check = (): void => { signal.throwIfAborted(); assertResidueQuarantineOpen("provider_turn"); };
    let permit: (() => boolean | void) | undefined;
    do {
      permit = await operation?.prepare(signal, check);
      check();
    } while (permit?.() === false);
    this.admissionAttempt = this.admissionReporter?.begin(threadId);
    const res = await transport.request<{ turn?: { id?: string } }>("turn/start", params, { signal, deadlineMs: connectionBudget?.() });
    const id = res?.turn?.id;
    if (typeof id !== "string" || id.length === 0) {
      throw new CodexAdviceError({ category: "protocol", message: "codex advice turn/start returned no turn id" });
    }
    this.admissionAttempt?.bind(id);
    return id;
  }

  /** Refuse a server→client request fail-closed — advice has no worker callbacks. There is no broker
   *  to route to, so the reply is a JSON-RPC method error and NO effect ever runs. The
   *  reply may fail if the transport is already closed (an abort/timeout raced it); a
   *  reply that can no longer be delivered is dropped, NEVER thrown. */
  private refuseServerRequest(transport: CodexTransport, requestId: number | string): void {
    try {
      transport.respond(requestId, { error: { code: -32601, message: "codex advice is tool-less" } });
    } catch {
      /* transport already closed: an undeliverable reply is dropped, never thrown */
    }
  }

  /** Extract assistant text off an `item/completed` agent-message note. Only text (never
   *  reasoning) is accumulated into AdviceResult.text. #2239 ignores items whose delivery
   *  is exactly "async": native questions remain available, but advice neither surfaces nor
   *  answers them. Mirrors CodexHarness item decode;
   *  the provisional item-type strings are the same current best guess and are verified in
   *  the packaged integration, not here. */
  private extractAdviceText(note: Extract<CodexNotification, { kind: "activity" }>): string {
    if (note.method !== "item/completed") return "";
    const item = asObject(asObject(note.params)?.item);
    if (!item) return "";
    if (item.delivery === "async") return "";
    const type = asString(item.type);
    if (type === "agentMessage" || type === "assistantMessage" || type === "agent_message") {
      return extractText(item).join("");
    }
    return "";
  }

  /** Decode a `turn/completed` note into a neutral {@link HarnessTerminal}. Outcome is
   *  success only for status `completed`; anything else (incl. absent) is fail-closed
   *  `failed`. Usage is labeled `basis:"turn"` (Codex declares turn usage). A terminal
   *  PROVIDER failure is DATA here — it is never also thrown. The optional `pending`
   *  classification is the active advice turn's final non-retrying method:"error" frame; it
   *  is preferred over the terminal `turn.error` fallback and folded into the errors, the
   *  failure category and the message suffix. */
  private decodeTerminal(
    note: Extract<CodexNotification, { kind: "turn_completed" }>,
    pending?: CodexErrorClassification,
  ): HarnessTerminal {
    const turn = asObject(asObject(note.params)?.turn);
    const rawStatus = note.status ?? asString(turn?.status);
    // Route through the single-source-of-truth normalizers so this advice decoder and the
    // run-lane decoder (codex-harness.ts) cannot diverge and no raw provider field is ever
    // retained: subtype/outcome come from the CLOSED vocabulary, and usage is a bounded
    // numeric-only subset (the raw, possibly multi-megabyte object is never kept).
    const { subtype, outcome } = normalizeCodexStatus(rawStatus);
    // PRD #1534: prefer the active turn's final non-retrying method:"error" classification,
    // else the terminal turn.error's codexErrorInfo. Single-source normalizer → only a CLOSED
    // display token + bounded httpStatus surface; no raw message/additionalDetails/misalignment.
    const fromTerminal = normalizeCodexErrorInfo(asObject(turn?.error)?.codexErrorInfo);
    const classification = pickCodexClassification(pending, fromTerminal);
    const errors = normalizeCodexTerminalErrors(subtype, outcome, classification);
    const usage = normalizeCodexUsage(turn?.usage, "turn");
    return {
      outcome,
      subtype,
      errors,
      usage,
      metrics: { cost: { kind: "unreported" } },
      ...(classification !== undefined ? { codexClassification: classification } : {}),
      failure: {
        // Deferred, invoked only at the owner's classification point. The category now comes
        // from the CLOSED classification MAP (never invented from a raw provider status), and
        // the message suffix is the CLOSED display token plus a bounded http status only — no
        // raw provider text (message/additionalDetails/misalignment) is ever retained. With no
        // classification the message stays based on the CLOSED subtype alone and the category
        // defaults to "unknown", byte-identical to before #1534.
        materialize: (_limit): HarnessThrownFailure => {
          const suffix = classification !== undefined ? ` (${formatCodexClassification(classification)})` : "";
          const original = new Error(`codex advice turn failed: ${subtype}${suffix}`);
          const category = classification?.category ?? "unknown";
          return { failure: { category, message: original.message }, original };
        },
      },
    };
  }
}
