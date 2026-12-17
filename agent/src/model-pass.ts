// The read-only model pass (PRD #920 M2): the ONE place uzi's advice lane (judge,
// review, summary) runs its tool-less, repo-isolated SDK query, races it against
// a wall-clock timeout, and accumulates the model's text.
//
// ClaudeAdviceHarness in claude-advice-harness.ts owns SDK options, the literal
// settingSources: [] and the deny-all hook. This file owns timeout/HOME lifecycle
// and the text-returning compatibility boundary for judge/review/summary.
//
// FAILURE HANDLING. review/summary get the helper's DEFAULT: an error result frame
// throws a generic `${label} model call returned an error result`, a success frame
// returns the accumulated text. The judge injects rate-limit classification via
// `onResult` (it throws LimitReachedError on a usage-limit death, else the same generic
// error; on success it captures the terminal frame). The helper ALWAYS runs a
// RateLimitObserver so `onResult` always has the latest observation — it is inert for
// review/summary (zero behavior impact) and supplies `latest` to the judge.
//
// PRD #1429 M3: the pass now chooses the advice harness by CLAIM SHAPE. When the caller
// supplies `opts.codex` (a Codex judge/review claim carrying secrets.codex), it builds a
// CodexAdviceHarness through the INJECTED factory (`opts.codex.buildHarness` — produced by
// `makeProductionCodexAdviceHarnessFactory` in codex/codex-executor.ts, one of the two
// sites `semgrep/codex-fixed-constructor.yml` allows to construct one) instead of
// `ClaudeAdviceHarness`. This file never constructs a Codex class itself. The Claude path
// below is otherwise BYTE-IDENTICAL to before this change.

import { promises as fs } from "node:fs";
import path from "node:path";

import type { EffortLevel } from "@anthropic-ai/claude-agent-sdk";

import { ownedSummaryFactories, summaryCallDeadlines } from "./codex/summary-ownership.js";
import { ClaudeAdviceHarness } from "./claude-advice-harness.js";
import { uidSplitActive } from "./runner-uid.js";
import { rmTeardownTree, type TeardownTestDeps } from "./rmtree.js";
import { LimitReachedError, type RateLimitObservation } from "./limit.js";
import { errMessage } from "./util.js";
import { makeTextRedactor, providerKeyForms, redactStrings, type TextRedactor } from "./redact.js";
import type { Logger } from "./log.js";
import { codexDeferralReason, type WorkerClient } from "./client.js"; // client.ts imports no runner/model-pass, so the value import of codexDeferralReason adds no cycle
import { postTerminalState, type TerminalOutboxDeps } from "./terminal-resolve.js";
import type { ClaimProviderBinding, StateRequest } from "./protocol.js";
import { ProviderLaneUnsupportedError, sdkCredentialFromBinding } from "./provider-binding.js";
import type { SdkQueryFn } from "./sdk-executor.js"; // type-only — erased at runtime, so no import cycle
import type { CodexExecutionAuthority } from "./codex/select.js"; // type-only — erased at runtime, no construction here
import type { CodexAdviceHarnessFactory } from "./codex/codex-executor.js"; // type-only — the injected seam, never constructed here
import { AdviceCallTimeoutError } from "./codex/codex-advice-harness.js";
import type {
  AdviceRequest,
  AdviceResultPolicy,
  AdviceUsageSnapshot,
  HarnessTerminal,
} from "./harness.js"; // type-only — erased at runtime; harness.ts has no SDK import, so no cycle

/** Options for runReadOnlyModelPass — one tool-less, repo-isolated model turn. */
export interface ReadOnlyModelPassOpts {
  /** The Anthropic token for the CLAUDE path. Omit ONLY when `codex` is set — a Codex
   *  judge/review claim carries no Anthropic token at all (PRD #1429 M3, D4's auditor
   *  invariant: no anthropic_oauth_token, no run_credential_epochs row). */
  token?: string;
  /** PRD #4320: the decoded provider binding of a provider-bound claim. When set, the pass runs under
   *  it (never `token`) and its model resolves through the bound map (`provider_model_unmapped`). */
  provider?: ClaimProviderBinding;
  /** The model id; applied to the query only when non-empty. */
  model?: string;
  /** Reasoning effort; applied to the query only when set. */
  effort?: EffortLevel;
  /** Issue #5115: `effort`, or its absence when the pass sends none, is uzi's own built-in default
   *  (the claim's `*_builtin` flag, or a pass uzi configures itself), so a provider model-map level may replace
   *  it and `off` suppresses it. Absent: the effort is an explicit choice and stands. */
  effortBuiltin?: boolean;
  /** Issue #5115: told once when the provider model-map rule changed this pass's effort, with
   *  the gateway model and the notice text. The caller owns where (and how often per model) it is reported. */
  onProviderEffortNotice?(notice: { model: string; text: string }): void;
  systemPrompt: string;
  prompt: string;
  /** Root under which the per-pass ephemeral SDK HOME is created. */
  homeRoot: string;
  /** mkdtemp prefix, e.g. "uzi-judge-" | "uzi-review-" | "uzi-summary-". */
  homePrefix: string;
  /** "judge" | "review" | "summary" | "now" — used in the timeout + generic-error messages. */
  label: string;
  timeoutMs: number;
  /** PRD #2603: output-token cap for this one call. Applied to the request only when set;
   *  the Claude harness enforces it through CLAUDE_CODE_MAX_OUTPUT_TOKENS. Existing callers
   *  pass none. */
  maxOutputTokens?: number;
  /** PRD #2603: "disabled" turns extended thinking off. Applied only when set. */
  thinking?: "disabled";
  /** PRD #2603: an EXTERNAL abort. Linked into the pass's own AbortController so aborting it
   *  cancels the SDK query and rejects the pass at once (the same path as the wall-clock
   *  timeout), after which the bounded `graceMs` settle and the HOME teardown still run. Never
   *  waits for the timeout. Existing callers pass none. */
  signal?: AbortSignal;
  /** PRD #2603: called EXACTLY ONCE, in the finally after the bounded settle, with the latest
   *  non-empty per-model usage snapshot the harness observed, on success, error, timeout and
   *  abort alike. Not called when no usage evidence arrived. A throw is logged, never raised.
   *  Existing callers pass none. */
  onUsage?(modelUsage: AdviceUsageSnapshot): void;
  /** Bounded grace, after the wall-clock abort, to wait for the SDK query to settle
   *  before the ephemeral HOME is removed — so cleanup does not race the aborted CLI
   *  while it is still exiting and may still touch $HOME. Defaults to
   *  DEFAULT_ABORT_GRACE_MS; the three runners omit it. Tests inject a value to drive
   *  the timeout path deterministically. */
  graceMs?: number;
  /** Test-only teardown seams; production retains the pinned deadline and refusal policy. */
  teardownTestDeps?: TeardownTestDeps;
  queryFn: SdkQueryFn;
  /** The deny-hook reason string (verbatim per runner). */
  denyReason: string;
  log: Logger;
  /** Judge-only seam. Invoked once on the TERMINAL result frame (error OR success). It
   *  MAY throw to override the default failure (the judge throws LimitReachedError on a
   *  usage-limit death); on a success frame it is a capture side-effect. When omitted
   *  (review/summary), the helper's default applies: throw a generic
   *  `${label} model call returned an error result` on an error frame, return the
   *  accumulated text on success. It receives the raw SDK message OUTSIDE the provider redaction
   *  seam, so a provider-pass caller must scrub frames upstream, before onResult sees them (as
   *  judgeProvider's wrapped queryFn does). */
  onResult?(msg: unknown, ctx: { isError: boolean; latest: RateLimitObservation | undefined }): void;
  /** PRD #1429 M3: when set, this pass runs the ISOLATED CODEX advice harness (built via
   *  the injected `buildHarness` factory — never constructed in this file, per
   *  semgrep/codex-fixed-constructor.yml) instead of ClaudeAdviceHarness. Set by the caller
   *  when the claim carries a validated `secrets.codex` block
   *  (codex/select.ts's selectCodexBinding). Mutually exclusive with the Claude path below
   *  in practice — `token` is simply unused when this is set. */
  codex?: {
    readonly runId: string;
    readonly claimGeneration?: number;
    readonly binding: CodexExecutionAuthority;
    readonly buildHarness: CodexAdviceHarnessFactory;
    /** PRD #2603: "deny" ⇒ the call may not refresh the shared credential (see
     *  CodexAdviceHarnessBuildParams.refresh). Existing callers pass none. */
    readonly refresh?: "deny";
    /** Issue #4574, judge only: the pass-owned settlement record the provider judge settles from.
     *  Every other caller passes none, and the pass then behaves exactly as before. */
    readonly settlement?: ModelPassSettlement;
  };
}

/**
 * Issue #4574: the pass-owned settlement record of one provider-bound Codex JUDGE pass. The judge
 * creates it with every presence flag false and passes it in `codex.settlement`; runCodexAdviceModelPass
 * is the only writer. The judge settles from it by IDENTITY (the raw advice terminal, the exact error
 * its policy threw, the exact run-promise rejection, the exact value the pass threw), never from
 * message text, so a cleanup failure, a finally-block throw, a timeout or an abort can never be read
 * as the classified provider outcome. The presence flags exist because `undefined` is a throwable value.
 */
export interface ModelPassSettlement {
  terminalSeen: boolean;
  terminal?: { isError: boolean; classification?: HarnessTerminal["codexClassification"] };
  policyErrorSet: boolean;
  policyError?: unknown;
  rejectionSet: boolean;
  rejection?: unknown;
  stop?: "timeout" | "aborted";
  escapedSet: boolean;
  escaped?: unknown;
}

/** The closed reasons a Codex model pass failed because its credential could not be used
 *  (issue #3248 M3). Each is decided from typed evidence only, never from message text. */
export type ModelPassCredentialReason = "refresh_denied" | "vault_locked" | "account_unavailable" | "credential_rejected";

/** Thrown by the Codex path of {@link runReadOnlyModelPass} when the failure is a typed
 *  credential-state refusal. The message is exactly the one the pass threw before this class
 *  existed, so judge, review, plan-contract-review and Now callers see identical text. */
export class ModelPassCredentialError extends Error {
  constructor(readonly reason: ModelPassCredentialReason, message: string, options?: { cause?: unknown }) {
    super(message, options);
    this.name = "ModelPassCredentialError";
  }
}

/** Slack (ms) under which a failure at the wall-clock deadline is still read as a timeout: the
 *  advice harness arms its own timer a moment after the pass's, so it can reject first. It
 *  applies only to failures out of harness.run (terminal and throw paths), never to a
 *  buildHarness rejection, which runs before that timer exists. */
const DEADLINE_SLACK_MS = 25;

/** Default bounded grace (ms) for the aborted SDK CLI to finish exiting before its
 *  ephemeral HOME is removed. Generous versus the near-immediate ProcessTransport.close()
 *  termination scheduling, and it is a best-effort cleanup guard, not a correctness
 *  guarantee — the grace only ever elapses on the timeout path when the query does not
 *  settle promptly after abort (the normal success path settles the query before cleanup,
 *  so no grace is waited). */
const DEFAULT_ABORT_GRACE_MS = 500;

/**
 * PRD #1809 D7: the ephemeral HOMEs of the model passes live in THIS process, by absolute
 * path. A dir is added right after its `mkdtemp` and removed only after its cleanup has been
 * attempted, so while a pass can still touch its HOME the dir is in here. The disk reclaim
 * never removes a dir listed here, whatever its age; see disk-reclaim.ts for how it treats a
 * dir this process does not list (one a previous worker process left behind).
 */
const liveModelPassHomes = new Set<string>();

/** PRD #1809 D7: whether a model pass in this process still owns `dir` (an absolute path). */
export function isLiveModelPassHome(dir: string): boolean {
  return liveModelPassHomes.has(dir);
}

/** Wait for the (possibly aborted) SDK query to settle before its HOME is removed, so the
 *  ephemeral HOME is not rm'd while the aborted CLI is still exiting and may still touch
 *  $HOME (the SDK's abort handler terminates the CLI asynchronously). Bounded by graceMs
 *  so a query that never settles after abort can never wedge cleanup. NEVER rejects: the
 *  query's own rejection was already surfaced to the caller by the race in
 *  runReadOnlyModelPass, so it is swallowed here (attaching a rejection handler also keeps
 *  a post-abort rejection from surfacing as an unhandled rejection) — cleanup must never
 *  fail a run. */
async function awaitQuerySettled(query: Promise<unknown>, graceMs: number): Promise<void> {
  let graceTimer: NodeJS.Timeout | undefined;
  const grace = new Promise<void>((resolve) => {
    graceTimer = setTimeout(resolve, graceMs);
    graceTimer.unref?.();
  });
  try {
    await Promise.race([query.then(() => {}, () => {}), grace]);
  } finally {
    if (graceTimer) clearTimeout(graceTimer);
  }
}

/** PRD #2603: link an external AbortSignal into a pass. Returns a promise that rejects the
 *  moment the signal aborts (after aborting the pass's own controller, which cancels the SDK
 *  query), plus the unlink step. Undefined when no signal was supplied, so the race of a caller
 *  without one is exactly what it was. */
function linkExternalAbort(
  signal: AbortSignal | undefined,
  abort: AbortController,
  label: string,
  onExternalAbort?: () => void,
): { aborted: Promise<never>; unlink(): void } | undefined {
  if (!signal) return undefined;
  let onAbort: (() => void) | undefined;
  const aborted = new Promise<never>((_, reject) => {
    onAbort = () => {
      onExternalAbort?.();
      abort.abort();
      reject(new Error(`${label} model call aborted`));
    };
    if (signal.aborted) onAbort();
    else signal.addEventListener("abort", onAbort, { once: true });
  });
  // The race may already have settled when the signal fires; never an unhandled rejection.
  aborted.catch(() => {});
  return { aborted, unlink: () => onAbort && signal.removeEventListener("abort", onAbort) };
}

/** PRD #2603: the usage-evidence latch of one pass. `observe` keeps the latest snapshot until
 *  `flush`, which delivers it to `onUsage` at most once and closes the latch, so a late
 *  observation after the pass returned can never produce a second delivery. */
function usageLatch(opts: ReadOnlyModelPassOpts, scope?: ProviderScope): {
  observe: ((snapshot: AdviceUsageSnapshot) => void) | undefined;
  flush(): void;
} {
  const onUsage = opts.onUsage;
  if (!onUsage) return { observe: undefined, flush: () => {} };
  const log = scope?.log ?? opts.log;
  let latest: AdviceUsageSnapshot | undefined;
  let closed = false;
  return {
    observe: (snapshot) => {
      if (!closed && Object.keys(snapshot).length > 0) latest = snapshot;
    },
    flush: () => {
      if (closed) return;
      closed = true;
      if (latest === undefined) return;
      try {
        onUsage(scope ? redactStrings(latest, scope.text) : latest);
      } catch (e) {
        log.warn(`${opts.label} usage callback failed`, { error: errMessage(e) });
      }
    },
  };
}

// Provider output redaction (issue #4505). A provider pass runs under a gateway key the worker
// log may not have registered, and a gateway can echo that key into the model's text, the model
// ids of the usage evidence, thrown errors and the pass's own log lines. Everything the pass hands
// back is scrubbed of the key in every form providerKeyForms builds (raw, JSON-escaped, `\/`, HTML-safe
// \u00XX, percent-encoded). Vendor passes never build a scope.

interface ProviderScope {
  readonly text: TextRedactor;
  /** The pass's logger: redacts the message, member names and string fields of plain objects and arrays (up to depth 6)
   *  before delegating. */
  readonly log: Logger;
  /** The value to throw in place of `err`: `err` itself when it carries no key form. */
  thrown(err: unknown): unknown;
}

function providerScope(key: string, base: Logger, label: string): ProviderScope {
  const text = makeTextRedactor(providerKeyForms(key));
  return { text, log: redactingLogger(base, text), thrown: (err) => sanitizeThrown(err, text, label) };
}

const MAX_LOG_FIELD_DEPTH = 6;

function redactLogValue(v: unknown, text: TextRedactor): unknown {
  return redactStrings(v, text, (container, depth) => {
    if (depth >= MAX_LOG_FIELD_DEPTH) return false;
    const proto = Object.getPrototypeOf(container);
    return Array.isArray(container) || proto === Object.prototype || proto === null;
  });
}

/** A Logger over `base` that scrubs the message, member names and string fields of plain objects and arrays
 *  (to a depth of MAX_LOG_FIELD_DEPTH); class instances and deeper values pass through. It never
 *  touches `base`'s secret registry: addSecret/removeSecret only delegate what a caller explicitly asks. */
export function redactingLogger(base: Logger, text: TextRedactor): Logger {
  const emit = (level: "debug" | "info" | "warn" | "error") => (msg: string, fields?: Record<string, unknown>): void => {
    if (fields === undefined) base[level](text(msg));
    else base[level](text(msg), redactLogValue(fields, text) as Record<string, unknown>);
  };
  const out: Logger = {
    debug: emit("debug"),
    info: emit("info"),
    warn: emit("warn"),
    error: emit("error"),
    addSecret: (secret) => base.addSecret(secret),
    removeSecret: (secret) => base.removeSecret(secret),
    child: (fields) => redactingLogger(base.child(redactLogValue(fields, text) as Record<string, unknown>), text),
  };
  if (base.redactDiagnostic) out.redactDiagnostic = (t) => text(base.redactDiagnostic!(t));
  return out;
}

function sanitizeThrown(value: unknown, text: TextRedactor, label: string): unknown {
  try {
    return value instanceof Error ? sanitizeError(value, text) : sanitizeNonError(value, text);
  } catch {
    return new Error(`${label} model call failed`);
  }
}

function safeRead(obj: object, key: string): unknown {
  try {
    return (obj as Record<string, unknown>)[key];
  } catch {
    return undefined;
  }
}

/** Project only diagnostic data. Cycles become markers only when a scrub is needed;
 * key-free graphs keep their original identity. Unreadable edges fail closed. */
function sanitizeDiagnostic(value: object, text: TextRedactor): object {
  const active = new WeakSet<object>();
  const errors = new WeakSet<object>();
  let changed = false;
  const scrub: TextRedactor = (s) => {
    const out = text(s);
    if (out !== s) changed = true;
    return out;
  };
  const project = (v: unknown): unknown => {
    if (!v || typeof v !== "object") return v;
    if (active.has(v)) return "[circular diagnostic]";
    active.add(v);
    try {
      // Arrays have one serialized element projection. Walking their keys first
      // would duplicate every nested-array subtree before discarding that work.
      if (Array.isArray(v)) return Array.from(v, project);
      const keys = new Set(Object.keys(v));
      // SDKs may throw non-Error diagnostics with hidden or inherited messages.
      // Include that diagnostic surface even when Object.keys omits it.
      if ("message" in v) keys.add("message");
      if (v instanceof Error) {
        for (const k of ["message", "stack", "name", "cause"]) if (k in v) keys.add(k);
      }
      const projected = Object.fromEntries([...keys].map(k => [k, project((v as Record<string, unknown>)[k])]));
      if (v instanceof Error) errors.add(projected);
      return projected;
    } finally {
      active.delete(v);
    }
  };
  const projected = project(value) as object;
  const redacted = redactStrings(projected, scrub);
  if (!changed) return value;
  // Reattach Error prototypes and standard-field visibility without invoking constructors.
  const restore = (original: unknown, shape: unknown, clean: unknown): unknown => {
    if (!shape || typeof shape !== "object" || !clean || typeof clean !== "object") return clean;
    const out = errors.has(shape) ? Object.create(Object.getPrototypeOf(original)) : clean;
    const originalNames = new Map<string, string>();
    for (const name of Object.keys(shape)) {
      const scrubbed = text(name);
      if (!originalNames.has(scrubbed)) originalNames.set(scrubbed, name);
    }
    for (const [k, child] of Object.entries(clean)) {
      const oldKey = originalNames.get(k);
      const old = oldKey === undefined ? undefined : (shape as Record<string, unknown>)[oldKey];
      const originalChild = oldKey === undefined || !original || typeof original !== "object"
        ? undefined : (original as Record<string, unknown>)[oldKey];
      Object.defineProperty(out, k, { value: restore(originalChild, old, child),
        enumerable: errors.has(shape) ? (Object.getOwnPropertyDescriptor(original, oldKey ?? k)?.enumerable ?? false) : true,
        writable: true, configurable: true });
    }
    return out;
  };
  const clean = restore(value, projected, redacted) as object;
  if (value instanceof Error) {
    const keys = new Set([...Object.getOwnPropertyNames(value), ...Object.getOwnPropertyNames(clean)]);
    const safe = [...keys].every(k => {
      let owner: object | null = value;
      while (owner && !Object.hasOwn(owner, k)) owner = Object.getPrototypeOf(owner);
      const before = owner ? Object.getOwnPropertyDescriptor(owner, k) : undefined;
      const after = Object.getOwnPropertyDescriptor(clean, k);
      return !before || (after ? (("value" in before && before.writable) || (k === "stack" && before.configurable && typeof before.set === "function")) : before.configurable);
    });
    if (safe) {
      for (const k of keys) {
        const descriptor = Object.getOwnPropertyDescriptor(clean, k);
        if (descriptor) Object.defineProperty(value, k, { ...descriptor,
          configurable: Object.getOwnPropertyDescriptor(value, k)?.configurable ?? true });
        else Reflect.deleteProperty(value, k);
      }
      return value;
    }
  }
  return clean;
}

function sanitizeError(err: Error, text: TextRedactor): Error {
  return sanitizeDiagnostic(err, text) as Error;
}

function sanitizeNonError(value: unknown, text: TextRedactor): unknown {
  switch (typeof value) {
    case "string":
      return text(value);
    case "number":
      return text(String(value)) === String(value) ? value : NaN;
    case "bigint":
      return text(String(value)) === String(value) ? value : 0n;
    case "symbol": {
      const description = value.description;
      return description !== undefined && text(description) !== description ? Symbol(text(description)) : value;
    }
    case "function": {
      const name = safeRead(value, "name");
      const shown = safeStringify(value);
      const redactedName = typeof name === "string" ? text(name) : name;
      if (shown === text(shown) && redactedName === name) return value;
      const substitute = function () {};
      Object.defineProperty(substitute, "name", { value: redactedName, configurable: true });
      Object.defineProperty(substitute, "toString", { value: () => text(shown), configurable: true, writable: true });
      return substitute;
    }
    case "object": {
      if (value === null) return value;
      const clean = sanitizeDiagnostic(value, text);
      const shown = safeStringify(value);
      if (clean === value && shown === text(shown)) return value;
      const substitute = clean === value ? Object.create(Object.getPrototypeOf(value), Object.getOwnPropertyDescriptors(value)) : clean;
      Object.defineProperty(substitute, "toString", { value: () => text(shown), enumerable: false });
      return Object.freeze(substitute);
    }
    default:
      return value;
  }
}

function safeStringify(value: unknown): string {
  try {
    return String(value);
  } catch {
    return "";
  }
}

/**
 * Run one read-only model pass: create an ephemeral SDK HOME, race the isolation-shaped
 * SDK query against a wall-clock timeout, accumulate the model's text, and clean up the
 * HOME. Returns the accumulated text (review/summary) — the judge captures its terminal
 * frame via `onResult` and reads the text from the return value.
 *
 * PRD #1429 M3: when `opts.codex` is set this delegates to {@link runCodexAdviceModelPass}
 * instead — an EARLY branch, before any of the Claude-specific HOME/timer setup below runs,
 * so the Claude path stays byte-identical to before this change.
 */
export async function runReadOnlyModelPass(opts: ReadOnlyModelPassOpts): Promise<string> {
  // Internal Codex advice may carry only its own frozen provider authority.
  // Native Codex and mixed provider authorities refuse before setup.
  if (opts.provider && (opts.codex
    ? opts.provider.engine !== "codex" || opts.codex.binding.authMode !== "provider" || opts.codex.binding.providerBinding !== opts.provider || !Object.isFrozen(opts.provider)
    : opts.provider.engine !== "claude")) throw new ProviderLaneUnsupportedError();
  if (opts.codex) return runCodexAdviceModelPass(opts, opts.codex);

  const token = opts.token;
  if (!token && !opts.provider) {
    // Defensive, not a runtime condition to degrade from: every existing Claude caller
    // (judge-runner.ts/review-runner.ts) already checked for a non-empty token before ever
    // calling this function without `codex` set (see their own "no anthropic token" fallback
    // branches). Reaching here with neither is a programming error.
    throw new Error(`${opts.label} model pass requires a token or a codex claim`);
  }
  // Issue #4505: only a provider pass is scoped; a vendor pass uses opts.log and its text as-is.
  const scope = opts.provider ? providerScope(opts.provider.credential, opts.log, opts.label) : undefined;
  const log = scope?.log ?? opts.log;
  const homeDir = await fs.mkdtemp(path.join(opts.homeRoot, opts.homePrefix));
  // PRD #1809 D7: unregistered after the cleanup attempt in the finally below (or on the
  // chmod failure just after this).
  liveModelPassHomes.add(homeDir);
  // PRD #51 M4: the advice SDK CLI runs as the `runner` uid (spawnClaudeCodeProcess ->
  // runnerSpawn), but fs.mkdtemp FORCES mode 0700 (Node ignores umask) and this runner
  // runs in the WORKER process, so the HOME is worker-owned 0700 — the runner gets ZERO
  // access (the setgid /data/agent-home parent sets the dir's group `runner`, but 0700
  // grants the group nothing) and the CLI cannot write $HOME/.claude. Under the split,
  // widen it to 2770 (group `runner` rwx) so the runner can use it. Group membership
  // does NOT let the worker rm it: the CLI writes runner-owned private (0700) dirs
  // inside, which only a `runner`-uid helper can remove (rmTeardownTree). The unit-test / single-uid (#58)
  // path leaves 0700 (the pass runs as the worker — same uid, 0700 is correct + tighter).
  try {
    if (uidSplitActive()) await fs.chmod(homeDir, 0o2770);
  } catch (err) {
    // Not reached in practice (the worker just created this dir). Unregister so the reclaim
    // can collect the dir once it is old enough, then fail the pass exactly as before.
    liveModelPassHomes.delete(homeDir);
    throw err;
  }
  // Wall-clock cap: abort the SDK query (native cancellation) AND hard-reject the race,
  // so a hung/retrying model call can never wedge the run — the pass settles within
  // timeoutMs and the caller falls back.
  const abort = new AbortController();
  const external = linkExternalAbort(opts.signal, abort, opts.label);
  const usage = usageLatch(opts, scope);
  let timer: NodeJS.Timeout | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      abort.abort();
      reject(new Error(`${opts.label} model call exceeded ${opts.timeoutMs}ms`));
    }, opts.timeoutMs);
  });
  // The default neutral policy: throw the generic labeled error on a failed terminal,
  // do nothing on success. This is byte-identical to today's `else if (isError) throw`
  // branch. The judge's raw-msg shim REPLACES it (never called alongside), mirroring the
  // old if/else. Either callback fires synchronously inside the terminal iteration body,
  // before `break`, so a throw propagates out of run().
  const policy: AdviceResultPolicy = {
    onTerminal: (_t, { isError }) => {
      if (isError) throw new Error(`${opts.label} model call returned an error result`);
    },
  };
  const request: AdviceRequest = {
    label: opts.label as AdviceRequest["label"],
    systemPrompt: opts.systemPrompt,
    prompt: opts.prompt,
    model: opts.model,
    effort: opts.effort,
    ...(opts.effortBuiltin === true ? { effortBuiltin: true } : {}),
    ...(opts.onProviderEffortNotice ? { onProviderEffortNotice: opts.onProviderEffortNotice } : {}),
    output: { kind: "text" },
    signal: abort.signal,
    timeoutMs: opts.timeoutMs,
    graceMs: opts.graceMs,
    ...(opts.maxOutputTokens !== undefined ? { maxOutputTokens: opts.maxOutputTokens } : {}),
    ...(opts.thinking !== undefined ? { thinking: opts.thinking } : {}),
    ...(usage.observe ? { usageObserver: usage.observe } : {}),
  };
  const runPromise = new ClaudeAdviceHarness({
    credential: opts.provider ? sdkCredentialFromBinding(opts.provider) : { kind: "oauth", token: token! },
    homeDir,
    abort,
    queryFn: opts.queryFn,
    denyReason: opts.denyReason,
    log,
    rawResultShim: opts.onResult,
  })
    .run(request, policy)
    .then((r) => r.text);
  try {
    const text = await Promise.race(external ? [runPromise, timeout, external.aborted] : [runPromise, timeout]);
    return scope ? scope.text(text) : text;
  } catch (err) {
    throw scope ? scope.thrown(err) : err;
  } finally {
    if (timer) clearTimeout(timer);
    external?.unlink();
    // Defer HOME cleanup until the query settles (bounded by a grace after abort): on the
    // timeout path the race rejects as soon as `abort.abort()` fires, but the SDK
    // terminates the CLI asynchronously, so removing HOME here immediately could race the
    // aborted CLI while it is still exiting and may still touch $HOME. On the success path
    // the query has already settled, so this returns without waiting.
    await awaitQuerySettled(runPromise, opts.graceMs ?? DEFAULT_ABORT_GRACE_MS);
    // PRD #2603: the usage evidence gathered up to here, delivered once. After the bounded
    // settle so a result frame that arrives in the grace is still counted.
    usage.flush();
    // Best-effort HOME cleanup. The startup sweep (PRD #108 M6) never collects this
    // directory: it is named `uzi-<label>-*`, not a run UUID. The running disk reclaim
    // (PRD #1809 D7, disk-reclaim.ts) collects a stranded one once no pass in this process
    // owns it and it is older than any pass lives. Still best-effort: a cleanup must never
    // fail a run. Sibling writers can remain live even after this query settles, so
    // deletion stays descriptor-pinned; refusal warns and retains the tree.
    await rmTeardownTree(homeDir, opts.teardownTestDeps).catch((e) =>
      log.warn(`${opts.label} HOME cleanup failed`, { home_dir: homeDir, error: errMessage(e) }),
    );
    // PRD #1809 D7: the pass is over; a dir its cleanup could not remove is now the disk
    // reclaim's to collect.
    liveModelPassHomes.delete(homeDir);
  }
}

/**
 * PRD #1429 M3: the CODEX sibling of {@link runReadOnlyModelPass}'s Claude path above — the
 * SAME timeout/policy/request shape, but the harness is built via the INJECTED
 * `codex.buildHarness` factory (produced by
 * `codex/codex-executor.ts`'s `makeProductionCodexAdviceHarnessFactory`, one of the two
 * sites `semgrep/codex-fixed-constructor.yml` allows to construct a Codex class — this file
 * never constructs one itself) instead of `new ClaudeAdviceHarness(...)`.
 *
 * There is no ephemeral HOME for this function to create or clean up: the Codex advice
 * harness launches its own isolated, disposable provider root and disposes it inside its
 * own `run()` (codex-advice-harness.ts / codex-executor.ts's
 * `makeProductionLaunchAdviceRoot`), so unlike the Claude path there is nothing here for a
 * `finally` to `rm`.
 *
 * `opts.onResult` (the judge's raw-SDK-message rate-limit shim) is Claude-SDK-specific and
 * is NOT invoked on this path: Codex M3 carries no rate-limit facts yet
 * (codex-advice-harness.ts's `decodeTerminal`), so the neutral `policy` below is the whole
 * failure contract — an error terminal throws the same generic labeled error the
 * review/summary Claude callers get.
 *
 * Issue #3248 M3: a failure that is typed credential evidence is thrown as a
 * {@link ModelPassCredentialError} carrying the same message the pass threw before. The evidence
 * is: the factory's `onRefreshDenied` signal (the `refresh: "deny"` bridge refused a refresh
 * during this call), a `buildHarness` rejection that `codexDeferralReason` classifies, or an error
 * terminal whose materialized failure category is `authentication`. A denied refresh outranks the
 * other two when the call ends in an error terminal or a thrown failure. A timeout or abort never
 * classifies, and the `authorization` category is excluded (it is ambiguous).
 */
async function runCodexAdviceModelPass(
  opts: ReadOnlyModelPassOpts,
  codex: NonNullable<ReadOnlyModelPassOpts["codex"]>,
): Promise<string> {
  const owned = ownedSummaryFactories.has(codex.buildHarness);
  const deadlineAt = Date.now() + opts.timeoutMs;
  const abort = new AbortController();
  const settlement = codex.settlement;
  const external = linkExternalAbort(opts.signal, abort, opts.label, () => {
    if (settlement && settlement.stop === undefined) settlement.stop = "aborted";
  });
  const text = opts.log.redactDiagnostic ? (s: string) => opts.log.redactDiagnostic!(s) : undefined;
  const scope: ProviderScope | undefined = codex.binding.authMode === "provider"
    ? providerScope(codex.binding.providerBinding.credential, opts.log, opts.label) : text ? {
    text, log: redactingLogger(opts.log, text), thrown: err => sanitizeThrown(err, text, opts.label),
  } : undefined;
  const usage = usageLatch(opts, scope);
  let timer: NodeJS.Timeout | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      if (settlement && settlement.stop === undefined) settlement.stop = "timeout";
      abort.abort();
      reject(new Error(`${opts.label} model call exceeded ${opts.timeoutMs}ms`));
    }, opts.timeoutMs);
  });
  let refreshDenied = false;
  // Timeout and abort never classify: the pass's own abort covers its timer and the external
  // signal; the deadline check covers the harness's own timer rejecting a moment first (harness.run only).
  const stopped = (): boolean => abort.signal.aborted || Date.now() >= deadlineAt - DEADLINE_SLACK_MS;
  const policy: AdviceResultPolicy = {
    onTerminal: (t, { isError }) => {
      // Issue #4574: the settlement sees the raw terminal first, and records nothing once a stop is set.
      if (settlement && settlement.stop === undefined) {
        settlement.terminalSeen = true;
        settlement.terminal = { isError, ...(t.codexClassification ? { classification: t.codexClassification } : {}) };
      }
      if (!isError) return;
      const message = `${opts.label} model call returned an error result`;
      const failure = (): Error => {
        if (!stopped()) {
          if (refreshDenied) return new ModelPassCredentialError("refresh_denied", message);
          if (terminalCategory(t) === "authentication") return new ModelPassCredentialError("credential_rejected", message);
        }
        return new Error(message);
      };
      // The error is created, recorded and then thrown: the judge matches the run-promise rejection to it by identity.
      const error = failure();
      if (settlement && settlement.stop === undefined) {
        settlement.policyErrorSet = true;
        settlement.policyError = error;
      }
      throw error;
    },
  };
  const request: AdviceRequest = {
    label: opts.label as AdviceRequest["label"],
    systemPrompt: opts.systemPrompt,
    prompt: opts.prompt,
    model: opts.model,
    effort: opts.effort,
    // Issue #5115: the Codex advice harness applies the provider model-map rule to its turn effort, as the Claude
    // path above does for its SDK call.
    ...(opts.effortBuiltin === true ? { effortBuiltin: true } : {}),
    ...(opts.onProviderEffortNotice ? { onProviderEffortNotice: opts.onProviderEffortNotice } : {}),
    output: { kind: "text" },
    signal: abort.signal,
    timeoutMs: opts.timeoutMs,
    graceMs: opts.graceMs,
    ...(opts.maxOutputTokens !== undefined ? { maxOutputTokens: opts.maxOutputTokens } : {}),
    ...(opts.thinking !== undefined ? { thinking: opts.thinking } : {}),
    ...(usage.observe ? { usageObserver: usage.observe } : {}),
  };
  const runBody = async (): Promise<string> => {
    const params = {
      runId: codex.runId,
      claimGeneration: codex.claimGeneration,
      binding: codex.binding,
      ...(scope ? { log: scope.log } : {}),
      signal: abort.signal,
      ...(codex.refresh ? { refresh: codex.refresh } : {}),
      onRefreshDenied: () => { refreshDenied = true; },
    };
    if (owned) summaryCallDeadlines.set(params, deadlineAt);
    let harness: Awaited<ReturnType<typeof codex.buildHarness>>;
    try {
      harness = await codex.buildHarness(params);
    } catch (err) {
      // Only an abort suppresses the typed deferral here: the harness timer is not armed until
      // harness.run, so a build rejection is never a harness timeout and the slack must not hide it.
      const reason = abort.signal.aborted ? undefined : codexDeferralReason(err);
      throw reason ? new ModelPassCredentialError(reason, errMessage(err), { cause: err }) : err;
    }
    try {
      const result = await harness.run(owned
        ? { ...request, timeoutMs: Math.max(0, deadlineAt - Date.now()) } : request, policy);
      return result.text;
    } catch (err) {
      if (refreshDenied && !stopped() && !(err instanceof ModelPassCredentialError)) {
        throw new ModelPassCredentialError("refresh_denied", errMessage(err), { cause: err });
      }
      throw err;
    }
  };
  // Issue #4574: only the judge (a settlement) wraps the body; every other advice caller races runBody()
  // itself, so its promise-job ordering against the timer and an external abort is unchanged.
  const runPromise: Promise<string> = !settlement ? runBody() : (async (): Promise<string> => {
    // Record the exact rejection of the WHOLE body (factory build, harness.run, its cleanup, its policy
    // error). A timeout shaped rejection is a stop, however it arrived.
    try {
      return await runBody();
    } catch (err) {
      settlement.rejectionSet = true;
      settlement.rejection = err;
      if (settlement.stop === undefined && (err instanceof AdviceCallTimeoutError || stopped())) settlement.stop = "timeout";
      throw err;
    }
  })();
  try {
    const result = await Promise.race(external ? [runPromise, timeout, external.aborted] : [runPromise, timeout]);
    return scope ? scope.text(result) : result;
  } catch (err) {
    // The run promise has already classified credential evidence.
    const thrown = scope ? scope.thrown(err) : err;
    // The exact value thrown, computed once (sanitization may return a different object): the judge
    // matches its caught value to this by identity. A throw from the finally below is never recorded.
    if (settlement) {
      settlement.escapedSet = true;
      settlement.escaped = thrown;
    }
    throw thrown;
  } finally {
    if (timer) clearTimeout(timer);
    external?.unlink();
    // Executor-owned summaries join setup and full root cleanup. Ordinary advice retains
    // the bounded grace; ownership is selected only by factory composition.
    if (owned) await runPromise.then(() => {}, () => {});
    else await awaitQuerySettled(runPromise, opts.graceMs ?? DEFAULT_ABORT_GRACE_MS);
    usage.flush();
  }
}

/** The category of an error terminal's failure, read through its deferred materialization.
 *  Undefined when there is no failure or materialization throws; the pass then keeps its generic error. */
function terminalCategory(t: { failure?: { materialize(): { failure: { category: string } } } }): string | undefined {
  try {
    return t.failure?.materialize().failure.category;
  } catch {
    return undefined;
  }
}

/** The advice lane's failure_reason byte cap. Deliberately 500 — NOT runner.ts's
 *  MAX_FAILURE_REASON_LEN (512). The two lanes cap independently; unifying them would be
 *  a behavior change (a cap is behavior), so the advice lane keeps 500. See PRD #920 D5.
 *  Module-local (not exported): its only consumer is safeReportFailed below, and the agent
 *  knip gate (`exports: error`, ignoreExportsUsedInFile scoped to interface+type only)
 *  reddens on an exported constant used solely in its own file. */
const ADVICE_FAILURE_REASON_LEN = 500;

/** Best-effort "this advice run failed" report. NEVER throws into the caller — a
 *  state-report failure must not fail an advice run (judge/review — summary has no
 *  failed-state path and does not call this). The optional
 *  `cause` lets the judge map a LimitReachedError to the server's structured limit facts
 *  (PRD #35 Decision 8): failure_reason is OMITTED in that case so the server composes the
 *  sentence from its own allowlisted enum rather than the worker smuggling an unvalidated
 *  rateLimitType in as free text.
 *
 *  `claimGeneration` (PRD #1247 M2 fix round) is the run-lane claim generation this failed
 *  report is made against. The judge/review runners call this from OUTSIDE the RunRunner
 *  reportState stamping closure, so they thread the claim's generation through here to stamp
 *  it — UNCONDITIONALLY, mirroring that closure — on BOTH failed body shapes, so a
 *  credential_switch_v1 capability worker's failed advice report engages the server's
 *  per-query generation fence instead of being refused with a 409. Undefined on a pre-#1296
 *  claim, which leaves the field off the wire.
 *
 *  `terminalDeps` (PRD #1391 Run B M3b, D6) journals the terminal STATE write-ahead when an outbox
 *  is wired, so a lost judge/review terminal cannot leave the run `running` forever (the timeout
 *  sweep excludes judge runs, fact 12). NEVER the verdict/review POST — the caller posts that
 *  separately, before this. The message fence is 0: a judge/review trace is a single advisory usage
 *  frame that never gates api sub-work, so no fence is needed and none can strand the outcome.
 *  Undefined (a test without spill, or no outbox wired) ⇒ today's un-journaled, unclassified report. A store that
 *  is wired but unusable (disabled, not writable, full) still takes the write-ahead path, reaches reserve
 *  exhaustion and sends the report unjournaled; issue #5162 classifies that send's answer, so a refused or
 *  unconfirmed `failed` is logged once by terminal-resolve and the result, the final step here, is not read.
 *
 *  `scrub` (issue #4574, provider judge only) removes the gateway key's forms from the reported
 *  failure_reason and from the log line's error text; absent, both are byte-identical to before. */
export async function safeReportFailed(
  client: Pick<WorkerClient, "reportState">,
  log: Logger,
  label: string,
  runId: string,
  reason: string,
  cause?: unknown,
  claimGeneration?: number,
  terminalDeps?: TerminalOutboxDeps,
  scrub?: (s: string) => string,
): Promise<void> {
  try {
    const body: StateRequest =
      cause instanceof LimitReachedError
        ? {
            status: "failed",
            rate_limit_type: cause.rateLimitType,
            limit_resets_at: cause.resetsAtMs,
            claim_generation: claimGeneration,
          }
        : {
            status: "failed",
            failure_reason: (scrub ? scrub(reason) : reason).slice(0, ADVICE_FAILURE_REASON_LEN),
            claim_generation: claimGeneration,
          };
    // The result is deliberately not read (see the contract above): nothing follows the report.
    await postTerminalState(terminalDeps, client, {
      runId,
      claimGeneration: claimGeneration ?? 0,
      phase: "running",
      messagesThroughSeq: 0,
      body,
    });
  } catch (err) {
    log.warn(`${label} failed-state report failed`, { run_id: runId, error: scrub ? scrub(errMessage(err)) : errMessage(err) });
  }
}
