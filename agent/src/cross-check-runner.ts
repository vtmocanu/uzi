import { crossCheckDiagnostic, crossCheckExecutionError } from "./cross-check-diagnostic.js";
import { acquireCodexOperationScope, codexOperationAuthorityIdentity } from "./codex-operation-scope.js";
import fs from "node:fs/promises";
import { CODE_COVERAGE_LIMITS, collectCodeInventory, normalizeCodeCoverage, type CodeInventory } from "./code-cross-check-coverage.js";
import { boundedWalk, PAYLOAD_WALK_LIMITS } from "./bounded-json.js";
import { makeProviderSerializationCheck, providerKeyShapeRefusal } from "./provider-verdict-guard.js";
import { emptyCounts, sanitizePayload } from "./sanitize.js";
import { decodeCrossCheckClaim, decodeCodeSnapshotCleanup } from "./code-cross-check-contract.js";
import { planRepoInstructionsConsent, readPlanRepoInstructions } from "./plan-cross-check-instructions.js";
import os from "node:os";
import path from "node:path";
import { RequestError, type WorkerClient, type PlanCrossCheckFindings } from "./client.js";
import type { ClaimResponse } from "./protocol.js";
import type { GitCache, CodeSnapshotBootCandidate } from "./git.js";
import type { LogGuard, Logger } from "./log.js";
import type { ActiveRunRegistry } from "./active-run-registry.js";
import type { Outbox } from "./outbox.js";
import { CODEX_USAGE_CHECKPOINT_EVENT, CodexCrossCheck, CrossCheckMalformedError, guardedProviderVerdict, validateCodeVerdict } from "./codex/cross-check.js";
import type { SdkQueryFn } from "./sdk-executor.js";
import { ClaudeCrossCheck } from "./claude-cross-check.js";
import { SECRET_PATH_PREFIXES } from "./guardrails.js";
import { selectCodexExecutionAuthority } from "./codex/select.js";
import { CrossCheckCheckerUnavailableError } from "./codex/model-rejection.js";
import { ChatSteering } from "./steering.js";
import { makeTerminalOutboxDeps, postTerminalState, isStaleClaimRefusal } from "./terminal-resolve.js";
import { CrossCheckConfinementError } from "./cross-check-confinement.js";
import { crossCheckErrorIdentity, crossCheckMalformedDetails } from "./cross-check-error-identity.js";
import { errMessage } from "./util.js";
import { rmHomeTree } from "./rmtree.js";
import { uidSplitActive } from "./runner-uid.js";
import { MessageBatcher } from "./batcher.js";
import { makeRedactor, makeTextRedactor, providerKeyForms, redactStrings, type PayloadRedactor, type TextRedactor } from "./redact.js";
import { RUN_ENV_FORMS_OVER_BUDGET, runEnvClaimForms } from "./run-env-forms.js";
import { CheckActivityRecorder } from "./cross-check-activity.js";

// The verdict route uses reason-class refusals, whereas ordinary state routes use disposition.
function checkerClaimRefused(err: unknown): boolean {
  if (isStaleClaimRefusal(err)) return true;
  if (!(err instanceof RequestError) || err.status !== 409) return false;
  try {
    const body = JSON.parse(err.body) as { reason?: unknown };
    return body.reason === "cross_check_refused" || body.reason === "interrupted";
  } catch { return false; }
}

/** The plan verdict byte cap of both checker engines (claude-cross-check.ts MAX_VERDICT_BYTES, codex/cross-check.ts verdictLimit). */
const PLAN_VERDICT_BYTES = 64 * 1024;

/** The diagnostic codes of the worker's own provider-key refusals of a verdict, a frame or a record. */
const PROVIDER_KEY_REFUSALS: ReadonlySet<string> = new Set(["provider_redaction_withheld", "provider_key_residual", "provider_key_sink"]);

/** The msg of the fixed record a field-checking logger writes in place of a record that carried a form of the provider key. */
const LOG_KEY_WITHHELD_MSG = "log record withheld: provider key form";

/**
 * PRD #4322 D38: the key of a provider binding has a shape providerKeyShapeRefusal refuses, so the worker would not be able to say
 * whether a serialization it never sees spells it. The checker is unavailable for such a claim: nothing was sent to a model or a gateway.
 */
class ProviderKeyShapeError extends CrossCheckCheckerUnavailableError {
  constructor() {
    super();
    this.name = "ProviderKeyShapeError";
  }
}

/**
 * The logger of one provider-bound claim: `base.guarded` when it has one (the real logger checks every record it writes, after its own
 * scrub), else a wrapper that does the same over the fields it is handed. A logger that cannot guard is never used bare.
 */
function guardedClaimLog(base: Logger, guard: LogGuard): Logger {
  return base.guarded?.(guard) ?? fieldGuardedLogger(base, guard, {}, base);
}

/**
 * One data-only copy of `value`, or undefined when it does not fit PAYLOAD_WALK_LIMITS, cannot be serialized, or does not round-trip
 * to a plain, non-array object. The walk comes first, so nothing serializes a value past the limits; the copy is a JSON round trip,
 * which reads each member once more and leaves plain data (no getter, proxy or class instance of the caller's), and the copy is walked
 * again, because a getter may answer a second read with more than it answered the first. A `toJSON` (even a non-enumerable one, which
 * the walk does not see) can make the round trip a string or an array: spread into a record it would be checked as one thing
 * (a string spreads one character per member) and handed to the base logger as another, so it is no snapshot.
 */
function dataSnapshot(value: Record<string, unknown>): Record<string, unknown> | undefined {
  if (!boundedWalk(value, PAYLOAD_WALK_LIMITS).ok) return undefined;
  let copy: unknown;
  try { copy = JSON.parse(JSON.stringify(value)); } catch { return undefined; }
  if (typeof copy !== "object" || copy === null || Array.isArray(copy)) return undefined;
  return boundedWalk(copy, PAYLOAD_WALK_LIMITS).ok ? copy as Record<string, unknown> : undefined;
}

/**
 * The guard for a logger with no `guarded` of its own (a test fake). A record whose fields do not fit the payload walk (it refuses a
 * Date, an Error or any class instance), or hold a form of the key in a decoded string, a member name or the serialized record
 * (makeProviderSerializationCheck), is replaced by a fixed record that names none of it, and the guard is told. The fields are taken
 * ONCE as a data-only snapshot, the snapshot is what is checked and the snapshot is what is written, so an accessor that answers
 * the check with one value cannot answer the write with another; a child's fields are snapshotted once too, and the same copy is
 * handed to the base logger and kept as the child's `bound`. A child whose fields cannot be bounded has `bound` null: every record of
 * it is withheld. Its secret registry and child loggers are the base logger's; the fixed record is written through `root`, the logger as
 * it was handed in, never through a child whose own fields would be written beside it. It cannot see what the base logger's own scrub
 * does to a record afterwards.
 */
function fieldGuardedLogger(base: Logger, guard: LogGuard, bound: Record<string, unknown> | null, root: Logger): Logger {
  const hit = makeProviderSerializationCheck(guard.forms);
  const write = (level: "debug" | "info" | "warn" | "error", msg: string, fields?: Record<string, unknown>): void => {
    const snapshot = fields === undefined ? undefined : dataSnapshot(fields);
    const record = bound === null || (fields !== undefined && snapshot === undefined) ? undefined : { msg, ...bound, ...snapshot };
    if (record !== undefined && boundedWalk(record, PAYLOAD_WALK_LIMITS).ok && !hit(record)) base[level](msg, snapshot);
    else { guard.onRefusal(); root[level](LOG_KEY_WITHHELD_MSG); }
  };
  return {
    debug: (msg, fields) => { write("debug", msg, fields); },
    info: (msg, fields) => { write("info", msg, fields); },
    warn: (msg, fields) => { write("warn", msg, fields); },
    error: (msg, fields) => { write("error", msg, fields); },
    addSecret: (secret) => { base.addSecret(secret); },
    removeSecret: (secret) => { base.removeSecret(secret); },
    child: (fields) => {
      const snapshot = dataSnapshot(fields);
      return fieldGuardedLogger(base.child(snapshot ?? {}), guard, snapshot === undefined || bound === null ? null : { ...bound, ...snapshot }, root);
    },
    guarded: (extra) => fieldGuardedLogger(base, { forms: [...guard.forms, ...extra.forms], onRefusal: () => { guard.onRefusal(); extra.onRefusal(); } }, bound, root),
  };
}

interface CrossCheckRunnerOptions {
  homeRoot?: string;
  modelTimeoutMs?: number;
  /** Test-only: budget for the plan-stage repository-instructions read (default 15s). */
  planInstructionsReadMs?: number;
  pollMs?: number;
  activeRuns?: ActiveRunRegistry;
  outbox?: Outbox;
  outboxTerminalMaxBytes?: number;
  gapFillMax?: number;
  model?: Pick<CodexCrossCheck, "run">;
  /** The Claude checker (PRD #2460), used for a claim that carries only an Anthropic credential. */
  claudeModel?: Pick<ClaudeCrossCheck, "run">;
  /** Worker credential paths the Claude checker's path guard denies (default: the built-in prefix). */
  secretPaths?: readonly string[];
  /** Test seam for the default Claude checker's SDK query (UZI_EXECUTOR=stub injects the canned one). */
  claudeQueryFn?: SdkQueryFn;
  /** Debounce window of the per-execute message batcher (config.messageBatchMs). Default 500. */
  batchMs?: number;
  /** Test seam: the batcher's transient-failure trip window (default: the batcher's own). */
  transientTripMs?: number;
  /** Test seam: how often a pending (not yet eligible) usage checkpoint is retried. Default 300. */
  checkpointRetryMs?: number;
  /** Registry of live runs' batcher rearm() hooks, shared with the other runners. */
  rearm?: Map<string, () => void>;
  /** Validated private-CA bundle (config.codexExtraCa); reaches only a provider-bound Codex checker's launch. */
  codexExtraCa?: import("./codex/extra-ca.js").ValidatedExtraCa;
  /**
   * TEST ONLY: main.ts never sets it. Replaces the production redactors (makeRedactor and makeTextRedactor over the claim's
   * secrets) behind the claim's batcher and its verdict body, so a test can show what a final sink (the batcher's envelope check, the
   * checkpoint check, the verdict check) refuses when the production redaction has not already masked the value.
   */
  redactorsForTest?: (secrets: Array<string | undefined | null>) => { payload: PayloadRedactor; text: TextRedactor };
}

/** Report-only plan checker. The child owns its checkout, usage and terminal journal. */
export class CrossCheckRunner {
  private readonly model: Pick<CodexCrossCheck, "run">;
  private readonly claudeModel: Pick<ClaudeCrossCheck, "run">;
  private readonly terminalDeps;
  constructor(private readonly client: WorkerClient, private readonly git: GitCache,
    private readonly log: Logger, private readonly opts: CrossCheckRunnerOptions = {}) {
    this.model = opts.model ?? new CodexCrossCheck(client, log, opts.codexExtraCa ? { codexExtraCa: opts.codexExtraCa } : {});
    this.claudeModel = opts.claudeModel ?? new ClaudeCrossCheck(log, {
      secretPaths: opts.secretPaths ?? SECRET_PATH_PREFIXES,
      ...(opts.claudeQueryFn ? { queryFn: opts.claudeQueryFn } : {}),
    });
    this.terminalDeps = makeTerminalOutboxDeps(opts.outbox, client, {
      gapFillMax: opts.gapFillMax ?? 10_000,
      terminalMaxBytes: opts.outboxTerminalMaxBytes ?? Math.round(1.25 * 1024 * 1024), log,
    });
  }

  async snapshotBootCodeSnapshots(signal?: AbortSignal): Promise<CodeSnapshotBootCandidate[]> {
    return await this.git.discoverCodeSnapshots(signal);
  }

  async cleanupBootCodeSnapshots(candidates: CodeSnapshotBootCandidate[], signal: AbortSignal): Promise<void> {
    // Freeze pre-registration observations; at most 256 reads, no retries. A failed
    // candidate does not block siblings; the 30s deadline retains the remaining refs.
    const frozen = structuredClone(candidates.slice(0, 256));
    const deadline = Date.now() + 30_000;
    const passSignal = AbortSignal.any([signal, AbortSignal.timeout(30_000)]);
    let errors = 0;
    for (const candidate of frozen) {
      if (passSignal.aborted || Date.now() >= deadline) break;
      const { barePath, leadId, head, metadata } = candidate;
      // Missing proof keeps the ref: an open local reader, or anything below that fails to match.
      if (metadata.readers.some(r => r.state !== "CLOSED")) continue;
      try {
        const server = decodeCodeSnapshotCleanup(await this.client.getCodeSnapshotCleanup(leadId,
          AbortSignal.any([passSignal, AbortSignal.timeout(Math.min(3000, deadline - Date.now()))])));
        if (passSignal.aborted || Date.now() >= deadline) break;
        const leadTerminal = server.lead_status === "completed" || server.lead_status === "failed" || server.lead_status === "cancelled";
        // An owned, live lead keeps its ref, and so does an answer about another lead.
        if (server.lead_run_id !== leadId || (!leadTerminal && server.owned_by_worker !== false)) continue;
        const leadDisposition = leadTerminal ? "terminal" as const : "foreign" as const;
        if (!server.row_present) {
          // The server has no code row for this lead. Delete only when local metadata shows no
          // checker ever read the ref; a child history with no server row is inconclusive.
          if (metadata.latestChild || metadata.readers.length > 0) continue;
          await this.git.deleteCodeSnapshot(barePath, leadId, head, {
            sealedOutcome: { persisted: true, sealed: true, stage: "code", leadId, outcome: "no_row" },
            bootCandidate: candidate, leadDisposition,
          });
          continue;
        }
        // A decided row for exactly this snapshot: same head and the lead claim generation the
        // snapshot was pinned at. A pending row has a checker that can still run.
        if ((server.outcome !== "completed" && server.outcome !== "failed") || server.head_commit !== head ||
            server.lead_claim_generation !== metadata.pinGeneration) continue;
        const local = metadata.latestChild;
        let child: { childId: string; childGeneration: number; terminalStatus: "completed" | "failed" | "cancelled" } | undefined;
        if (server.child_present) {
          const status = server.checker_status;
          const terminal = status === "completed" || status === "failed" || status === "cancelled";
          if (local) {
            if (!terminal || server.checker_run_id !== local.childId ||
                server.checker_claim_generation !== local.childGeneration) continue;
            child = { childId: local.childId, childGeneration: local.childGeneration, terminalStatus: status };
          } else if (!terminal && !(status === "queued" && server.checker_claim_generation === 0)) {
            // No local reader, but the checker is claimed and live (or in limbo): it can still run.
            continue;
          }
        } else if (local) {
          continue; // A local reader ran, yet the server maps no child: inconclusive.
        }
        await this.git.deleteCodeSnapshot(barePath, leadId, head, {
          sealedOutcome: { persisted: true, sealed: true, stage: "code", leadId, head,
            pinGeneration: server.lead_claim_generation, outcome: server.outcome },
          ...(child ? { child } : {}),
          bootCandidate: candidate, leadDisposition,
        });
      } catch {
        errors++;
      }
    }
    if (errors) this.log.warn("code snapshot boot cleanup retained candidates after errors", { count: errors });
  }

  async execute(claim: ClaimResponse, signal?: AbortSignal): Promise<void> {
    const runId = claim.run_id;
    const generation = claim.claim_generation ?? 0;
    const cancel = new AbortController();
    const abort = (): void => cancel.abort(signal?.reason);
    signal?.addEventListener("abort", abort, { once: true });
    if (signal?.aborted) abort();
    let timer: NodeJS.Timeout | undefined;
    let timedOut = false;
    let timerDeadline = 0;
    const armTimer = (ms: number): void => {
      timerDeadline = Date.now() + ms;
      timer = setTimeout(() => { timedOut = true; cancel.abort(new Error("cross-check timed out")); }, ms);
    };
    let checkout: string | undefined;
    let home: string | undefined;
    let steering: ChatSteering | undefined;
    let steeringDrain: Promise<void> | undefined;
    let batcher: MessageBatcher | undefined;
    let batcherClosed = false;
    let rearmFn: (() => void) | undefined;
    let recorder: CheckActivityRecorder | undefined;
    let familyName = "unknown";
    let stageName = "unknown";
    const providerForms = claim.secrets.provider?.credential ? providerKeyForms(claim.secrets.provider.credential) : [];
    // A provider BINDING is present (the decoder's own test, an own `provider` member) whatever its credential holds: a binding whose
    // credential is empty (falsy) has no forms above, and is refused by the key-shape rule below as an unusable one, not run as a
    // vendor claim. decodeProviderBinding (provider-binding.ts, called from client.ts) refuses any credential that is not a string before
    // a claim reaches the runner. One that got here anyway: a truthy number or boolean, or a plain object, makes providerKeyForms throw
    // above, outside the try (a falsy one, 0, NaN or false, takes the empty-forms branch like an empty string); an array or a String
    // object does not throw, gets forms, reaches the rule and is refused as not_a_string. The binding is read once more, here, so that
    // the rule and the refusal's diagnostic read the same object.
    const providerBinding = claim.secrets.provider;
    const providerPresent = Object.hasOwn(claim.secrets, "provider");
    let providerRegistered = false;
    // PRD #4322 D36: every provider-bound check, on both engines and at both stages, is a final-sink check for the
    // key. The trigger is the key, so a vendor check and a grade are unchanged. One counter per claim is fed by the claim's
    // batcher (a message it refused), the checkpoint check and the claim's logger (a record it withheld); a non-zero
    // count fails the check, at the end of the model's run and again before the verdict leaves.
    const providerBound = providerForms.length > 0;
    let sinkRefusals = 0;
    const onSinkRefusal = (): void => { sinkRefusals++; };
    // The log lines of this claim that the checker, the batcher and the runner write through the claim's logger go through this one
    // logger: its fields stay plain (strings, numbers, booleans, frozen plain objects), since the guard's walk refuses a Date, an Error
    // or a class instance, and a refused pre-verdict record fails the check. The terminal outbox, GitCache and the vendor-only
    // operation scope log through the runner's base logger and carry no model text.
    const claimLog: Logger = providerBound ? guardedClaimLog(this.log, { forms: providerForms, onRefusal: onSinkRefusal }) : this.log;
    const sinkHit = providerBound ? makeProviderSerializationCheck(providerForms) : undefined;
    const usageSeqs: number[] = [];
    const checkpointSeqs = new Set<number>();
    // Latest checkpoint offer not yet emitted, and the unref'd timer that retries it.
    let pendingCheckpoint: Record<string, unknown> | undefined;
    let retryTimer: NodeJS.Timeout | undefined;
    const clearPending = (): void => {
      pendingCheckpoint = undefined;
      if (retryTimer) clearTimeout(retryTimer);
      retryTimer = undefined;
    };
    // Summary first (idempotent), then the one close: the terminal fence is batcher.currentSeq().
    let sessionEnded = false;
    const finishTelemetry = async (): Promise<void> => {
      clearPending();
      // Capture is whole only when the checker reported crossing into the model
      // (CheckActivityRecorder.modelStarted) and its session then ended: a check that failed
      // before the model started reports incomplete, never "0 reads, complete".
      recorder?.summary(familyName, stageName, sessionEnded);
      if (!batcher || batcherClosed) return;
      batcherClosed = true;
      await batcher.close().catch((err) => {
        claimLog.warn("cross-check message batcher close failed", { run_id: runId, error: errMessage(err) });
      });
    };
    const drainProviderSteering = async (active: ChatSteering): Promise<boolean> => {
      const drained = steeringDrain ??= active.stop();
      let onAbort!: () => void;
      const interrupted = new Promise<void>((resolve) => { onAbort = resolve; });
      cancel.signal.addEventListener("abort", onAbort, { once: true });
      try {
        if (cancel.signal.aborted) onAbort();
        // The resumed check timer bounds the join. Cleanup still joins the same poll.
        await Promise.race([drained, interrupted]);
        if (timedOut) cancel.signal.throwIfAborted();
        return !cancel.signal.aborted && !active.claimLost();
      } finally {
        cancel.signal.removeEventListener("abort", onAbort);
      }
    };
    const fence = (): number => batcher?.currentSeq() ?? claim.last_seq ?? 0;
    // A would-be success whose usage frames did not reach the run (or whose channel gave up) is a failed check.
    const usageUndelivered = (): boolean => {
      if (!batcher) return false;
      if (batcher.isTripped()) return true;
      const from = batcher.undeliveredFromSeq();
      const tombstones = batcher.tombstonedSeqs();
      const journaled = batcher.journalOnlySeqs();
      if (tombstones.overflow || journaled.overflow) return true;
      // Journaled to the outbox is not proof the original payload arrived (replay may tombstone it): fail closed.
      return usageSeqs.some((s) => (from !== undefined && s >= from) || tombstones.seqs.has(s) || journaled.seqs.has(s));
    };
    const runEnvClaim = runEnvClaimForms(claim.secrets.run_env, claim.secrets.run_env_redact);
    const runEnvForms = runEnvClaim.redaction;
    let runEnvRegistered = false;
    // Identity until the secrets are known; every verdict body passes through it before it is reported.
    let redactVerdict: <T>(v: T) => T = (v) => v;
    // The last gate of a provider-bound verdict body, after the redaction above (see makeProviderSerializationCheck): the redaction masks
    // the forge PAT and the other secrets without rescanning, so `<PAT><suffix>` leaves it as `***REDACTED***<suffix>`, which can itself
    // spell a key. The check reads this one body, one string token at a time; a key that could be spelled across tokens never gets here,
    // because the key-shape rule refused it before the model ran. A hit, or any refusal counted so far, is the fixed model error, raised
    // before the client call, so no success verdict is sent.
    const finalize = <T>(body: T): T => {
      if (sinkHit !== undefined && (sinkRefusals > 0 || sinkHit(body))) throw crossCheckExecutionError("provider_key_sink");
      return body;
    };
    let verdictDelivered = false;
    let modelInvoked = false;
    let nativeCleanupConfirmed = false;
    let readersClean = true;
    let snapshotOwned = false;
    let inventory: CodeInventory | undefined;
    const code = claim.cross_check?.stage === "code" ? claim.cross_check : undefined;
    const custodyLost = async (): Promise<boolean> => {
      try {
        const ack = await this.client.reportState(runId, { status: "running", claim_generation: claim.claim_generation });
        return ack?.staleClaim === true;
      } catch (err) { return isStaleClaimRefusal(err); }
    };
    let reason: "malformed" | "model_error" | "model_timeout" | "checker_unavailable" | "confinement_failed" = "checker_unavailable";
    let verdictParsed = false;
    const registration = this.opts.activeRuns?.add(runId, generation);
    const operation = claim.secrets.codex?.auth_mode === "subscription"
      ? acquireCodexOperationScope(this.client, runId, generation, {}, op => {
        if (registration === undefined || op.kind !== "checker") return undefined;
        const token = this.opts.activeRuns?.setAccountCooldown(runId, generation, op, registration);
        return token === undefined ? undefined : () => this.opts.activeRuns?.clearAccountCooldown(runId, generation, token);
      }, ["checker"], this.log, codexOperationAuthorityIdentity(claim.secrets.codex.capability)) : undefined;
    operation?.own();
    try {
      // Issue #4574 M2: the provider key forms are registered with the logger BEFORE the first awaited
      // call, so a failure of the initial state report (or anything after it) can never log the key.
      // Eviction is guarded by providerRegistered; SecretRegistry.remove is reference-counted because
      // chat and judge register the same forms, so one holder's eviction never un-scrubs another's.
      for (const s of providerForms) this.log.addSecret(s);
      providerRegistered = true;
      const ack = await this.client.reportState(runId, { status: "running", claim_generation: claim.claim_generation });
      if (ack?.staleClaim) return;
      // PRD #4416 M2: the lead's secret run variables (run_env_redact, versions the checker may quote)
      // are registered with the logger and the redactors, and evicted in the finally below.
      for (const s of runEnvForms) this.log.addSecret(s);
      runEnvRegistered = true;
      const secrets = [claim.secrets.forge_pat, claim.secrets.anthropic_oauth_token, ...providerForms, claim.secrets.codex?.capability, ...runEnvForms];
      const redactors = this.opts.redactorsForTest?.(secrets) ?? { payload: makeRedactor(secrets), text: makeTextRedactor(secrets) };
      redactVerdict = (v) => redactStrings(v, redactors.text);
      // An over-budget claim registered its raw values above and never runs: reported as an unavailable checker.
      if (runEnvClaim.overBudget) throw new Error(RUN_ENV_FORMS_OVER_BUDGET);
      // A provider-bound batcher is a final sink for the key: it refuses a message whose final envelope carries a form of it, takes
      // no seq for it, and tells the counter (see MessageBatcherOptions.providerKeyForms).
      const b = new MessageBatcher(this.client, runId, claim.last_seq ?? 0, this.opts.batchMs ?? 500, claimLog,
        redactors.payload, redactors.text, {
          ...(this.opts.outbox ? { outbox: this.opts.outbox } : {}),
          generation,
          ...(this.opts.transientTripMs !== undefined ? { transientTripMs: this.opts.transientTripMs } : {}),
          ...(providerBound ? { providerKeyForms: providerForms, onProviderRefusal: onSinkRefusal } : {}),
        });
      batcher = b;
      rearmFn = () => b.rearm();
      this.opts.rearm?.set(runId, rearmFn);
      // PRD #4322 D38: a provider binding whose key has a shape the per-token checks cannot answer for is refused here, before the
      // recorder starts, a clone is made or the checker is chosen, so no model or gateway request happens. The failure is classified
      // checker_unavailable (ProviderKeyShapeError), and the catch below writes the fixed code and diagnostic. The refusal's reason (a
      // category word from providerKeyShapeRefusal, never a part of the key) is not logged either: the one fixed line and diagnostic are the
      // whole record of the refusal.
      if (providerPresent && providerKeyShapeRefusal(providerBinding?.credential) !== undefined) throw new ProviderKeyShapeError();
      const rec = new CheckActivityRecorder((payload) => b.emit({ kind: "status", agent: "cross-checker", payload }),
        { generation });
      recorder = rec;
      rec.start();
      const candidate = decodeCrossCheckClaim(claim.cross_check);
      // Single-family custody: a Codex checker holds only a Codex credential, a Claude checker only
      // the Anthropic token (PRD #2460) or only a Claude-engine provider binding (PRD #4322); a claim carrying
      // both, or neither, is invalid. A binding next to a token or a Codex block is refused by the decoder inside the selection.
      const family = selectCodexExecutionAuthority(claim.secrets).kind;
      const hasAnthropic = Boolean(claim.secrets.anthropic_oauth_token);
      const hasClaudeProvider = claim.secrets.provider?.engine === "claude";
      const checker = family === "codex" ? (hasAnthropic ? undefined : this.model)
        : hasAnthropic !== hasClaudeProvider ? this.claudeModel : undefined;
      familyName = checker === this.model ? "codex" : checker === this.claudeModel ? "claude" : "unknown";
      if (candidate?.stage === "plan" || candidate?.stage === "code") stageName = candidate.stage;
      if (claim.kind !== "cross_check" || !checker || !candidate
        || (candidate.stage !== "plan" && candidate.stage !== "code")
        || !Number.isInteger(candidate.round) || candidate.round < 1 || candidate.round > 5
        || !/^[a-f0-9]{40}$/.test(candidate.base_commit)
        || (code && (candidate.round !== 1 || !/^[a-f0-9]{40}$/.test(code.head_commit))))
        throw new Error("invalid checker claim");
      // issue #2886: resolve (and identity-check) the code child's existing bare before the model
      // timer starts, so this await cannot race the timeout ahead of the snapshot reader.
      const codeBare = code ? await this.git.existingBarePathFor(claim.repo.clone_url) : undefined;
      const deadline = Date.parse(candidate.deadline_at);
      const timeout = Math.min(this.opts.modelTimeoutMs ?? 15 * 60_000, deadline - Date.now());
      if (!Number.isFinite(timeout) || timeout <= 0) {
        reason = "model_timeout";
        throw new Error("cross-check deadline expired");
      }
      const armedAt = Date.now();
      armTimer(timeout);
      cancel.signal.throwIfAborted();
      steering = new ChatSteering(this.client, runId, this.opts.pollMs ?? 1000, claimLog, cancel,
        { onFollowUp: () => claimLog.warn("cross-check ignores follow-up input", { run_id: runId }) }, generation);
      steering.start();
      const bare = code ? codeBare!
        : await this.git.ensureClone(claim.repo.clone_url, claim.secrets.forge_pat, claim.secrets.forge_username);
      cancel.signal.throwIfAborted();
      if (code) {
        // Only the existing local bare and exact lead ref admit a code reader. No origin fetch.
        checkout = await this.git.runnerCloneAtCommit(bare, code.head_commit, runId, code.lead_run_id, generation);
        snapshotOwned = true;
        inventory = await collectCodeInventory(this.git, bare, code.base_commit, code.head_commit,
          { timeoutMs: Math.max(1, Math.min(30_000, deadline - Date.now())), signal: cancel.signal });
        code.code_inventory = inventory;
        cancel.signal.throwIfAborted();
        const diff = await this.git.readBare(bare,
          ["diff", "--no-ext-diff", "--no-textconv", "--no-color", `${code.base_commit}...${code.head_commit}`],
          { maxBytes: 1024 * 1024, signal: cancel.signal });
        // Never present a truncated patch as a complete diff; file tools still see exact H.
        code.code_diff = diff.truncated ? (checker === this.claudeModel
          ? "Diff exceeds 1 MiB; inspect committed files through Read, Grep and Glob."
          : "Diff exceeds 1 MiB; inspect committed files through Read and Search.") : diff.text;
      } else {
        if (candidate.stage === "plan") {
          // Issue #4519: read the lead repository's CLAUDE.md from the bare repository at the frozen
          // base_commit, before the checkout exists, bounded by the model timer and the deadline.
          const timerRemaining = timeout - (Date.now() - armedAt);
          const budgetMs = Math.max(1, Math.min(this.opts.planInstructionsReadMs ?? 15_000, deadline - Date.now(), timerRemaining));
          const evidence = await readPlanRepoInstructions(this.git, bare, candidate, claim.repo,
            { budgetMs, signal: cancel.signal });
          candidate.repo_instructions_evidence = evidence;
          cancel.signal.throwIfAborted();
          if (planRepoInstructionsConsent(candidate, claim.repo)) {
            b.emit({ kind: "status", agent: "worker", payload: { text: `plan cross-check repository instructions read: ${evidence.status}` } });
          }
        }
        checkout = await this.git.runnerCloneAtCommit(bare, candidate.base_commit, runId);
      }
      cancel.signal.throwIfAborted();
      await fs.mkdir(this.opts.homeRoot ?? os.tmpdir(), { recursive: true });
      home = await fs.mkdtemp(path.join(this.opts.homeRoot ?? os.tmpdir(), "uzi-cross-check-"));
      if (uidSplitActive()) await fs.chmod(home, 0o2770);
      reason = "model_error";
      if (!checkout) throw new Error("checker checkout unavailable");
      modelInvoked = true;
      rec.attach(checkout, home);
      let initSeq: number | undefined;
      // A provider-bound checkpoint is bounded, then sanitized and redacted the way the batcher builds its envelope, and the
      // envelope goes through the same final-sink check as a verdict body, when it is OFFERED. The batcher refuses the same frame
      // again when it is emitted; this keeps one that could not pass out of the pending slot. A vendor claim has no such check.
      const checkpointRefused = (payload: Record<string, unknown>): boolean => {
        if (sinkHit === undefined) return false;
        if (!boundedWalk(payload, PAYLOAD_WALK_LIMITS).ok) return true;
        return sinkHit({ kind: "status", agent: "cross-checker", payload: redactors.payload(sanitizePayload(payload, emptyCounts())) });
      };
      const attemptPending = (): void => {
        if (!pendingCheckpoint) return;
        if (batcherClosed || b.isTripped() || b.hasEverSpilled()) { clearPending(); return; }
        const delivered = b.deliveredThroughSeq();
        if (initSeq !== undefined && (b.tombstonedSeqs().seqs.has(initSeq) || b.optionalTombstonedSeqs().seqs.has(initSeq)
          || b.journalOnlySeqs().seqs.has(initSeq))) { clearPending(); return; }
        const eligible = initSeq !== undefined && delivered >= initSeq && delivered === b.currentSeq()
          && !b.isSpilled() && b.undeliveredFromSeq() === undefined;
        if (!eligible) {
          if (!retryTimer) {
            retryTimer = setTimeout(() => { retryTimer = undefined; attemptPending(); }, this.opts.checkpointRetryMs ?? 300);
            retryTimer.unref?.();
          }
          return;
        }
        const payload = pendingCheckpoint;
        clearPending();
        b.emit({ kind: "status", agent: "cross-checker", payload, optional: true });
        // emit() drops an over-size or second-outstanding optional frame without assigning a seq.
        if (b.currentSeq() > delivered) checkpointSeqs.add(b.currentSeq());
      };
      const text = await checker!.run(claim, checkout, home, cancel.signal, async (payload) => {
        if (payload.event === CODEX_USAGE_CHECKPOINT_EVENT) {
          // Issue #4842: a checkpoint is best-effort and cumulative, so the latest offer wins. An
          // offer that is not yet eligible (init still in flight, channel busy) is kept pending and
          // retried until it is emitted, superseded, or dropped for good; it never joins usageSeqs,
          // so its loss cannot fail the check. A provider-bound offer that cannot pass the final-sink
          // check (see checkpointRefused) is never kept: the pending slot is left as it was, and the
          // counter fails the check.
          if (checkpointRefused(payload)) { onSinkRefusal(); return; }
          pendingCheckpoint = payload;
          attemptPending();
          return;
        }
        // The final result carries the totals: a still-pending checkpoint is stale and must not
        // follow it.
        if (payload.event === "result") clearPending();
        const refusedBefore = sinkRefusals;
        b.emit({ kind: "status", agent: "cross-checker", payload });
        // A provider-bound batcher refuses a frame it cannot send without taking a seq, and it tells the counter
        // before emit() returns: a refused frame has no seq to record, and the counter fails the check.
        if (sinkRefusals !== refusedBefore) return;
        usageSeqs.push(b.currentSeq());
        if (payload.event === "init") initSeq = b.currentSeq();
      }, code ?() => { nativeCleanupConfirmed = true; } : undefined, rec, providerBound ? claimLog : undefined).finally(() => { sessionEnded = true; });
      cancel.signal.throwIfAborted();
      // Summary, then the one close: every row is delivered (or journaled) before the verdict and the
      // fence. The model timer is paused across the close so a slow post cannot turn a finished
      // verdict into a timeout. It resumes with the time the model had left, never past the
      // check's deadline_at (the server refuses a verdict after it).
      if (timer) clearTimeout(timer);
      timer = undefined;
      const left = timerDeadline - Date.now();
      await finishTelemetry();
      const remaining = Math.min(left, deadline - Date.now());
      if (remaining > 0) armTimer(remaining);
      else { timedOut = true; cancel.abort(new Error("cross-check timed out")); }
      cancel.signal.throwIfAborted();
      // Only a provider check waits for its last guarded producer before the final verdict fence.
      // An in-flight poll can still log a refusal or deliver cancellation while it drains.
      if (providerBound && !await drainProviderSteering(steering)) return;
      // PRD #4322 D36: every record, frame and checkpoint the claim's final sinks refused fails the check, before the verdict is
      // read: a refused frame's row (CheckActivityRecorder.settle records its path as read) never reaches a verdict built from
      // recordedReads. Ahead of usageUndelivered, which does not see a frame that was refused and so never numbered.
      if (sinkRefusals > 0) throw crossCheckExecutionError("provider_key_sink");
      if (usageUndelivered()) throw new Error("cross-check usage frames were not delivered");
      if (code && !nativeCleanupConfirmed) throw new CrossCheckConfinementError("cleanup_callback_missing");
      // A provider-bound verdict text is screened here whatever the engine did with it: byte cap, bounded scan of the text as
      // returned, key mask, residual-key check of the decoded masked text. The validators and the JSON.parse below read the
      // screened text only. The guard's own errors are the verdict's: a malformed one is `malformed`, a residual key or a
      // redaction that was withheld is the fixed model error, which `reason` (still model_error here) keeps.
      const verdictText = providerBound
        ? guardedProviderVerdict(text, code ? CODE_COVERAGE_LIMITS.verdictBytes : PLAN_VERDICT_BYTES, providerForms) : text;
      reason = "malformed";
      if (code) {
        const verdict = validateCodeVerdict(verdictText);
        reason = "model_error";
        verdictParsed = true;
        const findings = verdict.findings;
        const activity = rec.coverageEvidence();
        // Best-effort checkpoint seqs never count against capture; a journal-only checkpoint is ignored,
        // and optional tombstones never appear in tombstonedSeqs().
        const journaled = b.journalOnlySeqs();
        const captureDelivered = !b.isTripped() && b.undeliveredRequiredFromSeq() === undefined
          && !b.tombstonedSeqs().overflow && b.tombstonedSeqs().seqs.size === 0
          && !journaled.overflow && [...journaled.seqs].every((s) => checkpointSeqs.has(s));
        const coverage = normalizeCodeCoverage(inventory ?? { paths: [], inventory_incomplete: true, omitted_paths: 0,
          omitted_count_exact: false, reasons: ["inventory_failed"] }, verdict.coverage, captureDelivered ? activity.reads : new Set(), activity.complete && captureDelivered);
        const probe = await this.client.reportState(runId, { status: "running", claim_generation: claim.claim_generation }, cancel.signal);
        cancel.signal.throwIfAborted();
        if (probe?.staleClaim || steering.claimLost()) return;
        await this.client.reportCodeCrossCheckVerdict(runId, generation, finalize(redactVerdict({ outcome: "completed" as const, findings, ...(code.coverage_supported === true ? { coverage } : {}) })), cancel.signal);
        verdictDelivered = true;
        await postTerminalState(this.terminalDeps, this.client, {
          runId, claimGeneration: generation, phase: "running", messagesThroughSeq: fence(),
          body: { status: "completed", claim_generation: claim.claim_generation },
        });
        return;
      }
      const parsed = JSON.parse(verdictText) as PlanCrossCheckFindings & { verdict: "approve" | "revise" | "block" };
      if (!parsed || !["approve", "revise", "block"].includes(parsed.verdict)
        || typeof parsed.summary !== "string" || !Array.isArray(parsed.items)
        || Object.keys(parsed).sort().join(",") !== "items,summary,verdict") throw new Error("invalid cross-check verdict");
      reason = "model_error";
      verdictParsed = true;
      const probe = await this.client.reportState(runId, { status: "running", claim_generation: claim.claim_generation }, cancel.signal);
      cancel.signal.throwIfAborted();
      if (probe?.staleClaim || steering.claimLost()) return;
      reason = "model_error";
      const decision = parsed.verdict === "approve" ? { verdict: "approve", reason_class: "approve" } as const
        : parsed.verdict === "revise" ? { verdict: "revise", reason_class: "revise" } as const
        : { verdict: "block", reason_class: "block" } as const;
      await this.client.reportCrossCheckVerdict(runId, generation, finalize(redactVerdict({ ...parsed, ...decision })), cancel.signal);
      verdictDelivered = true;
      await postTerminalState(this.terminalDeps, this.client, {
        runId, claimGeneration: generation, phase: "running", messagesThroughSeq: fence(),
        body: { status: "completed", claim_generation: claim.claim_generation },
      });
    } catch (err) {
      // Sampled at catch entry, before the custody recheck below can await.
      const localAbort = cancel.signal.aborted;
      if (isStaleClaimRefusal(err) || steering?.claimLost()) return;
      if (checkerClaimRefused(err) && await custodyLost()) return;
      // Classify before the close: a slow close must not relabel the failure.
      if (timedOut) reason = "model_timeout";
      else if (!cancel.signal.aborted && err instanceof CrossCheckCheckerUnavailableError) reason = "checker_unavailable";
      else if (err instanceof CrossCheckMalformedError) reason = "malformed";
      else if (err instanceof CrossCheckConfinementError || (!verdictParsed && reason !== "malformed" && /confinement|cleanup unconfirmed/.test(errMessage(err)))) reason = "confinement_failed";
      const identity = crossCheckErrorIdentity(err, localAbort);
      if (timer) clearTimeout(timer);
      timer = undefined;
      if (reason === "model_error") {
        // Once the telemetry has closed nothing is persisted and the log mirrors the unknown pair, whatever the error; but for the
        // worker's own provider-key refusals (the screening of the verdict text, the final sinks, all raised after the close), which
        // name no part of the data, the log carries the code: it is the one fact an operator needs about such a failure.
        const named = crossCheckDiagnostic(err, code ? "code" : "plan", familyName === "claude" ? "claude" : "codex");
        const diagnostic = batcherClosed && !PROVIDER_KEY_REFUSALS.has(named.code)
          ? crossCheckDiagnostic(undefined, code ? "code" : "plan", familyName === "claude" ? "claude" : "codex") : named;
        if (batcher && !batcherClosed) batcher.emit({ kind: "status", agent: "cross-checker", payload: diagnostic });
        claimLog.warn("cross-check execution incomplete", { run_id: runId, ...diagnostic, ...identity });
      } else if (err instanceof ProviderKeyShapeError) {
        // PRD #4322 D38: the one fixed line and the one fixed diagnostic of a refused key shape. Neither names the key or the clause it
        // broke, and the harness is the binding's engine, read only as one of two literals (the claim is not decoded yet).
        const refused = crossCheckDiagnostic(crossCheckExecutionError("provider_key_shape"), code ? "code" : "plan",
          providerBinding?.engine === "claude" ? "claude" : "codex");
        if (batcher && !batcherClosed) batcher.emit({ kind: "status", agent: "cross-checker", payload: refused });
        claimLog.warn("cross-check provider key shape refused", { run_id: runId, ...refused });
      }
      await finishTelemetry();
      if (reason === "malformed") {
        const typed = err instanceof CrossCheckMalformedError;
        const details = typed ? crossCheckMalformedDetails(err) : undefined;
        const shape = !code && familyName === "codex" ? details?.finalTextShape : undefined;
        claimLog.warn("cross-check verdict malformed", { run_id: runId, stage: code ? "code" : "plan",
          ...(shape ? {
            final_text_bytes: shape.final_text_bytes,
            final_text_empty: shape.final_text_empty,
            final_text_starts_with_code_fence: shape.final_text_starts_with_code_fence,
          } : {}),
          subreason: details ? details.subreason : "unclassified_error",
          ...identity,
        });
      }
      if (err instanceof CrossCheckConfinementError || reason === "confinement_failed") {
        // The Claude token has already left the secret registry. Do not log errMessage(err).
        claimLog.warn("cross-check confinement refused", { run_id: runId, stage: code ? "code" : "plan",
          subreason: err instanceof CrossCheckConfinementError ? err.subreason : "unknown",
          ...(err instanceof CrossCheckConfinementError && err.priorFailure ? { prior_failure: err.priorFailure } : {}),
        });
      }
      try {
        if (!verdictDelivered) {
          if (code) await this.client.reportCodeCrossCheckVerdict(runId, generation, { outcome: "failed", reason_class: reason, findings: [] });
          else await this.client.reportCrossCheckVerdict(runId, generation, {
            verdict: "failed", reason_class: reason, summary: "The cross-check did not complete.", items: [],
          });
          verdictDelivered = true;
        }
      } catch (delivery) {
        if (isStaleClaimRefusal(delivery) || (checkerClaimRefused(delivery) && await custodyLost())) return;
        claimLog.warn("cross-check failed verdict delivery failed", { run_id: runId, error: errMessage(delivery) });
      }
      const failureReason = reason === "checker_unavailable" && err instanceof CrossCheckCheckerUnavailableError
        ? "plan cross-check: checker unavailable" : "The cross-check did not complete.";
      try {
        await postTerminalState(this.terminalDeps, this.client, {
          runId, claimGeneration: generation, phase: "running", messagesThroughSeq: fence(),
          body: { status: "failed", failure_reason: failureReason, claim_generation: claim.claim_generation },
        });
      } catch (terminal) {
        claimLog.warn("cross-check failed-state delivery pending", { run_id: runId, error: errMessage(terminal) });
      }
    } finally {
      if (timer) clearTimeout(timer);
      clearPending();
      // A stale-claim return reports no terminal state; its batcher is still closed exactly once.
      await finishTelemetry();
      if (rearmFn && this.opts.rearm?.get(runId) === rearmFn) this.opts.rearm.delete(runId);
      cancel.abort();
      signal?.removeEventListener("abort", abort);
      await (steeringDrain ?? steering?.stop())?.catch((err) => {
        readersClean = false;
        claimLog.warn("cross-check steering cleanup failed", { error: errMessage(err) });
      });
      if (checkout) await this.git.removeRunnerClone(checkout).catch((err) => {
        readersClean = false;
        claimLog.warn("cross-check checkout cleanup failed", { error: errMessage(err) });
      });
      if (home) await rmHomeTree(home).catch((err) => {
        readersClean = false;
        claimLog.warn("cross-check home cleanup failed", { error: errMessage(err) });
      });
      if (code && snapshotOwned && checkout && readersClean && (!modelInvoked || nativeCleanupConfirmed)) {
        // One bounded server read; unknown responses retain the exact reader and ref.
        try {
          const metadata = await this.client.getCodeSnapshotCleanup(code.lead_run_id, AbortSignal.timeout(3000));
          const terminal = metadata.checker_status;
          if (metadata.lead_run_id === code.lead_run_id && metadata.row_present && metadata.head_commit === code.head_commit &&
            metadata.child_present && metadata.checker_run_id === runId &&
            metadata.checker_claim_generation === generation &&
            (metadata.outcome === "completed" || metadata.outcome === "failed") &&
            (terminal === "completed" || terminal === "failed" || terminal === "cancelled")) {
            await this.git.closeCodeSnapshotReader(this.git.barePathFor(claim.repo.clone_url),
              code.lead_run_id, checkout, { childId: runId, childGeneration: generation,
                terminalStatus: terminal, cleanupConfirmed: true });
            const bare = this.git.barePathFor(claim.repo.clone_url);
            const local = await this.git.codeSnapshotCandidate(bare, code.lead_run_id);
            if (local) await this.git.deleteCodeSnapshot(bare, code.lead_run_id, code.head_commit, {
              sealedOutcome: { persisted: true, sealed: true, stage: "code", leadId: code.lead_run_id,
                head: code.head_commit, pinGeneration: metadata.lead_claim_generation, outcome: metadata.outcome },
              child: { childId: runId, childGeneration: generation, terminalStatus: terminal },
            });
          }
        } catch (err) {
          claimLog.warn("code snapshot retained after cleanup error", { error: errMessage(err) });
        }
      }
      if (runEnvRegistered) for (const s of runEnvForms) this.log.removeSecret(s);
      if (providerRegistered) for (const s of providerForms) this.log.removeSecret(s);
      operation?.close();
      this.opts.activeRuns?.remove(runId);
    }
  }
}
