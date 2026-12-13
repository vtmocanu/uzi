import path from "node:path";
import { fileURLToPath } from "node:url";
import { loadConfig, memoryGuardTimingOf, MAX_CONCURRENT_RUNS_SOFT_CEILING, type ExecutorKind, type Config } from "./config.js";
import { configureGoConcurrency } from "./go-concurrency.js";
import { acquireWorkerLifetime } from "./authority-lock.js";
import { installWorkerLifetime, requireWorkerLifetime } from "./completion-authority.js";
import { establishProcessBoundary } from "./restore-boundary.js";
import { AuthorityRuntime } from "./authority-runtime.js";
import { createLogger, type Logger } from "./log.js";
import { startMainWatchdog } from "./main-watchdog.js";
import {
  hibernationWriters, HibernationInventoryController,
} from "./hibernation-inventory.js";
import { createHibernationCensus } from "./hibernation-census.js";
import { scratchLayout } from "./pod-epoch-scratch.js";
import { maintenanceBootstrapRoots, readMaintenancePosture, recordMaintenanceBootstrap, snapshotMaintenanceBootstrap, terminalMaintenanceProof } from "./run-quiescence.js";
import { MaintenanceWriterExclusion } from "./maintenance-exclusion.js";
import { WorkerClient, RequestError } from "./client.js";
import { GitCache, readRetireScratchOutcomesActivation, readRetireScratchReclaimActivation, type GitCacheOptions } from "./git.js";
import { StubExecutor, waitForStubOutboxCut } from "./executor.js";
import { SdkExecutor } from "./sdk-executor.js";
import { createCodexProviderExecutionAuthority, selectCodexBinding, CodexSelectionError } from "./codex/select.js";
import { currentEvalOutputGuard } from "./eval-output-guard.js";
import { CodexExecutor, FailClosedExecutor, CODEX_PRODUCTION_PROVIDER, makeProductionCodexAdviceHarnessFactory } from "./codex/codex-executor.js";
import { ChatExecutor, type ChatExecutorLike } from "./chat-executor.js";
import { StubChatExecutor } from "./chat-executor-stub.js";
import { CredentialSwitchOpLedger } from "./credential-switch-op-ledger.js";
import { RecoveryMaintenance } from "./recovery-maintenance.js";
import { RunRunner, type ExecutorFactory, type RunExecution, type RunExecutorAddress, type RunnerOptions } from "./runner.js";
import { ChatRunner } from "./chat-runner.js";
import { Outbox, deriveTerminalReserveBytes } from "./outbox.js";
import { ActiveRunRegistry } from "./active-run-registry.js";
import { JudgeRunner } from "./judge-runner.js";
import { IsolatedExecutor } from "./isolated-executor.js";
import { IsolatedRunner } from "./isolated-runner.js";
import { ReviewRunner } from "./review-runner.js";
import { CrossCheckRunner } from "./cross-check-runner.js";
import { runEvalGrade } from "./eval-grade.js";
import { CodexCrossCheck } from "./codex/cross-check.js";
import { ClaudeCrossCheck, stubClaudeCrossCheckQueryFn } from "./claude-cross-check.js";
import { SummaryRunner } from "./summary-runner.js";
import { stubJudgeQueryFn } from "./judge-runner-stub.js";
import { defaultQueryFn } from "./sdk-messages.js";
import { JobRunner } from "./job-runner.js";
import { stubJobQueryFn } from "./job-runner-stub.js";
import { Worker } from "./worker.js";
import { WorkerMemoryRuntime } from "./worker-memory-runtime.js";
import { createDindPrune, DindPruneGate } from "./dind-prune.js";
import { createDindVolumePrune } from "./dind-volume-prune.js";
import { createDindBuilderPrune } from "./dind-builder-prune.js";
import { RetainedSourceServer } from "./ops/retained-source-server.js";
import { DindMaintenanceController } from "./dind-maintenance.js";
import { HibernationCachePruneController } from "./hibernation-cache-prune.js";
import { reclaimStrandedRunHomes, type RunStatusLookup } from "./home-reclaim.js";
import { CachesDroppedMemo, DiskPressureController, modelPassMinAgeMs, runDiskReclaimPass } from "./disk-reclaim.js";
import { RunDiskSampler } from "./run-disk.js";
import { DataVolumeGuard } from "./disk-full.js";
import { RunDiskLocks } from "./run-disk-locks.js";
import { TerminalRejectionCoordinator } from "./terminal-rejections.js";
import { DiskGovernor } from "./cache-cap.js";
import { sampleVolume } from "./stats.js";
import { errMessage, runDirKey } from "./util.js";
import { uidSplitActive } from "./runner-uid.js";
import { probeRunnerGroupTrust, type ManagedBareGroupTrust } from "./runner-group-trust.js";
import { resolveDockerWiring, dockerSidecarExpected, type DockerWiring } from "./docker-wiring.js";
import { probeCodexRuntime } from "./codex/codex-runtime-probe.js";
import { landlockProbeForMode, resolveCodexHarnessAvailability } from "./codex/codex-capability.js";
import { reapCodexCommandOrphans, type ReapOrphansResult } from "./codex/launcher.js";
import { SECRET_PATH_PREFIXES, workerSecretDenyPaths } from "./guardrails.js";
import type { ClaimCodexSecrets } from "./protocol.js";
import type { CommandSandboxMode } from "./config.js";
import { ensureRunnerTmpdir } from "./runner-tmpdir.js";
import { createPodEpoch, restoreEpochRuntimeTmpdir } from "./pod-epoch-lock.js";
import { inspectPodEpochBootstrap } from "./pod-epoch-bootstrap.js";
import { PodEpochSettlementError, readEpochReclaimDeletionActivation, readEpochScratchDeletionActivation, runPodEpochShadow, type PodEpochDeletionDeps, type PodEpochRetireDeps, type PodEpochScratchDeps } from "./pod-epoch-reclaim.js";
import { armShutdownResultDeadline, finishWorkerShutdown, type ShutdownGate, type ShutdownLog } from "./shutdown-barrier.js";

export function buildWorkerGitCache(
  config: Pick<Config, "dataDir" | "recoveryDecodedLimitBytes">,
  log: Logger,
  terminalRecordProtection: GitCacheOptions["terminalRecordProtection"],
  /** issue #3404 M2: the production GitCache always asks the completion authority before a hooked
   *  effect; with no active transaction a hooked effect refuses before it runs. */
  authority: Pick<AuthorityRuntime, "hooks">,
  /** The once-per-process runner-group probe result; absent means the allowance is off. */
  managedBareGroupTrust?: ManagedBareGroupTrust,
): GitCache {
  return new GitCache(config.dataDir, log, undefined, {
    recoveryDecodedLimitBytes: config.recoveryDecodedLimitBytes,
    terminalRecordProtection,
    managedBareGroupTrust,
    authority: authority.hooks,
    authorityRequired: true,
  });
}

/**
 * Issue #4201: the ONE write-ahead ledger for the in-place credential switch on `dataDir` (its per-run lock
 * and entry cache live in the instance, so every runner of this process shares this one). The worker
 * advertises credential_switch_in_place_v1 unconditionally, so a RunRunner built without this ledger would
 * advertise the apply route and silently run the v1 release path: startup passes this result to the runner.
 */
export function buildCredentialSwitchLedger(dataDir: string): NonNullable<RunnerOptions["credentialSwitchLedger"]> {
  return new CredentialSwitchOpLedger(dataDir);
}

/** The publication fixture is inert outside the stub lane and its exclusive sentinel. */
export function buildAfterPublicationEnrolled(
  executor: ExecutorKind,
  log: Logger,
): RunnerOptions["afterPublicationEnrolled"] {
  if (executor !== "stub") return undefined;
  return async ({ runId, claimGeneration, issueDescription, signal }) => {
    if (!issueDescription.includes("UZI_STUB_OUTBOX_PUBLICATION_CUT_BARRIER")) return;
    await waitForStubOutboxCut(runId, signal, () => {
      log.info("stub: outbox publication enrolled waiting for API cut", {
        run_id: runId, claim_generation: claimGeneration,
      });
    });
  };
}

/**
 * The production dependencies of the pod-epoch deletion phase. The phase stays inert unless `activation` (the
 * startup opt-in parsed by readEpochReclaimDeletionActivation) is true; this binds what it will use. It carries
 * no test override.
 * `quiesce` is the worker-wide deny-only capture-mode proof: it never tears down Docker or retains a source boundary.
 */
export function buildPodEpochDeletionDeps(parts: {
  authority: Pick<AuthorityRuntime, "withTransaction" | "active" | "endSourceUse">;
  runner: Pick<RunRunner, "withSourceReservation">;
  git: PodEpochDeletionDeps["git"];
  dockerHost: string | undefined;
  /** The startup opt-in; absent means off. */
  activation?: boolean;
}): PodEpochDeletionDeps {
  return {
    activation: parts.activation === true,
    authority: parts.authority,
    reserve: (runId, action) => parts.runner.withSourceReservation(runId, action),
    quiesce: () => terminalMaintenanceProof(3, parts.dockerHost),
    git: parts.git,
  };
}

/**
 * The production dependencies of the pod-epoch runner-scratch reclaim (issue #4043). The startup opt-in
 * permits phase entry only; these dependencies carry no test sentinel or seam.
 */
export function buildPodEpochScratchDeps(parts: {
  git: PodEpochScratchDeps["git"];
  dockerHost: string | undefined;
  activation?: boolean;
  /** Issue #4420: the read-only authority slot accessor and the (already initialised) outbox, for `run-<uuid>` leaves. */
  authority?: PodEpochScratchDeps["authority"];
  outbox?: PodEpochScratchDeps["outbox"];
}): PodEpochScratchDeps {
  return {
    activation: parts.activation === true, git: parts.git, quiesce: () => terminalMaintenanceProof(3, parts.dockerHost),
    ...(parts.authority ? { authority: parts.authority } : {}),
    ...(parts.outbox ? { outbox: parts.outbox } : {}),
  };
}

/**
 * The production dependencies of the pod-epoch retire-scratch reclaim (issue #4263). The switch permits phase entry only;
 * these dependencies carry no test sentinel or seam. `runnerRoot` is the same `<dataDir>/runner` the GitCache uses.
 */
export function buildPodEpochRetireDeps(parts: {
  authority: PodEpochRetireDeps["authority"];
  runner: Pick<RunRunner, "withSourceReservation">;
  git: PodEpochRetireDeps["git"];
  dockerHost: string | undefined;
  dataDir: string;
  activation?: boolean;
}): PodEpochRetireDeps {
  return {
    activation: parts.activation === true,
    authority: parts.authority,
    reserve: (runId, action) => parts.runner.withSourceReservation(runId, action),
    quiesce: bound => terminalMaintenanceProof(3, parts.dockerHost, bound),
    git: parts.git,
    runnerRoot: path.join(parts.dataDir, "runner"),
  };
}

/** Only the stub lane may accelerate retry spacing. No predicates or pass cap change. */
export function buildRecoveryLiveTiming(
  executor: ExecutorKind,
  log: Logger,
  env: NodeJS.ProcessEnv = process.env,
): RunnerOptions["recoveryLiveTiming"] {
  if (env.UZI_E2E_RECOVERY_FAST_REDRIVE !== "1") return undefined;
  if (executor !== "stub") {
    log.warn("UZI_E2E_RECOVERY_FAST_REDRIVE ignored outside the stub executor");
    return undefined;
  }
  return { liveBackoffBaseMs: 1_000, liveBackoffCapMs: 5_000 };
}

/**
 * Issue #1598: the worker-startup pass of the Codex command orphan reaper (command tmps
 * and per-run command caches left behind by a retained cleanup, an unconfirmed drain, or
 * a killed supervisor/holder). Gated only by the uid split, the one profile with a
 * command uid, a cache root and the supervisor. It never throws: a missing binary or a
 * failed pass is logged and startup continues (see {@link startupReapVerdict} for the
 * two results that stop it).
 *
 * `signal` is the worker's shutdown signal: an abort kills the reaper (as on its own
 * deadline) and returns promptly.
 *
 * INVARIANT: call this BEFORE the worker launches ANY run (before `worker.run()`). The
 * reaper's no-command-user proof assumes a fresh container PID namespace in which no new
 * command-uid process can start during the pass.
 */
export async function reapCodexOrphansAtStartup(
  log: Pick<Logger, "info" | "warn" | "error">,
  deps: {
    readonly splitActive?: boolean;
    readonly reap?: (signal?: AbortSignal) => Promise<ReapOrphansResult>;
    readonly signal?: AbortSignal;
  } = {},
): Promise<ReapOrphansResult | undefined> {
  if (!(deps.splitActive ?? uidSplitActive())) return undefined;
  let result: ReapOrphansResult;
  try {
    result = await (deps.reap ?? ((signal?: AbortSignal) => reapCodexCommandOrphans({ signal })))(deps.signal);
  } catch (err) {
    // reapCodexCommandOrphans never throws; an injected one might.
    result = { ok: false, reason: "protocol", detail: errMessage(err) };
  }
  if (result.ok) {
    const fields = {
      scanned: result.scanned,
      live: result.live,
      removed: result.removed,
      retained: result.retained,
      foreign: result.foreign,
      proof: result.proof,
      truncated: result.truncated,
      dirents_examined: result.direntsExamined,
    };
    // A truncated pass (the pass budget ran out or a removal hit its deadline), a retained
    // or live candidate, or an unproven pass leaves disk behind for the next startup. None
    // of them blocks startup.
    if (result.truncated) log.warn("codex command orphan reap was truncated; orphans may remain until a later startup", fields);
    else if (result.retained > 0 || result.live > 0 || result.proof !== "held") log.warn("codex command orphan reap left candidates", fields);
    else log.info("codex command orphan reap", fields);
  } else if (result.reason === "timeout_unkilled") {
    log.error("codex command orphan reaper could not be stopped; no run may start while it may still run", {
      reason: result.reason,
      ...(result.detail ? { detail: result.detail } : {}),
    });
  } else if (result.reason === "aborted") {
    log.info("codex command orphan reap aborted by shutdown");
  } else {
    log.warn("codex command orphan reap failed", { reason: result.reason, ...(result.detail ? { detail: result.detail } : {}) });
  }
  return result;
}

/**
 * Issue #1598: what main() does after the startup reap.
 *   - "exit": the reaper timed out or was aborted and did not close after its kill, so it
 *     may still be scanning. Starting a run would break the reaper's proof (doc.go: the
 *     reaper must never overlap a run), so the worker exits non-zero instead: the
 *     container restart ends every process in its PID namespace, the reaper included,
 *     and the next start takes a fresh pass.
 *   - "shutdown": the worker was signalled during the pass; it is stopping anyway, so it
 *     does not start the claim loops.
 *   - "run": start the worker (a failed but finished pass only leaves disk behind).
 */
export function startupReapVerdict(result: ReapOrphansResult | undefined, aborted: boolean): "run" | "shutdown" | "exit" {
  if (result !== undefined && !result.ok && result.reason === "timeout_unkilled") return "exit";
  if (aborted) return "shutdown";
  return "run";
}

// Set once the logger exists so the last-resort fatal handler can scrub through
// the SecretRegistry instead of writing a raw (unredacted) line.
let fatalLog: Logger | undefined;
let lifecyclePhase: "config" | "startup" | "reap" | "worker" | "stopped" = "config";
let shutdownSignal: "SIGINT" | "SIGTERM" | undefined;
/** issue #4066: how long after the first signal (or barrier entry, when no signal came) the worker has to report its shutdown result (k8s grace is longer). */
const SHUTDOWN_RESULT_DEADLINE_MS = 35_000;

/** Dependencies {@link buildRunExecutor} needs, factored out of `main()`'s closure so
 *  the seam is callable in isolation (PRD #1429 M6 test). Production always supplies
 *  the real `log`/`client` and the live-resolved `sdkHomeRoot`/`dockerWiring`; a test
 *  supplies lightweight stand-ins (a `nullLogger()`, a throwaway `WorkerClient`, a
 *  temp dir, a fabricated `DockerWiring`). */
export interface BuildRunExecutorDeps {
  codexExtraCa?: import("./codex/extra-ca.js").ValidatedExtraCa;
  codexAdviceHarnessFactory?: import("./codex/codex-executor.js").CodexAdviceHarnessFactory;
  log: Logger;
  client: WorkerClient;
  sdkHomeRoot: string;
  executorKind: ExecutorKind;
  stubPlanGate: boolean;
  workerTokenFile?: string;
  dockerWiring: DockerWiring;
  /** PRD #1493 M3: the worker-configured command-sandbox mode, threaded into the
   *  CodexExecutor so its command/fileop argv carries the `--mode` token. */
  codexCommandSandbox: CommandSandboxMode;
  /** PRD #1493 M3: true when the sandbox is running degraded (mode off, or
   *  best-effort on a Landlock-less kernel); the CodexExecutor writes one feed line per run. */
  codexSandboxDegraded: boolean;
  /** Issue #3675: per-run command-cache rotation threshold in bytes (0 disables;
   *  absent leaves the executor's rotation off). */
  codexCommandCacheRunBytes?: number;
  /** Provider first-response allowance override for the baked private-CA fixture only;
   *  `main()` never sets it, so production keeps the 120 s default. */
  codexProviderFirstResponseMs?: number;
}

/**
 * Build a per-execution executor for a run id. Factored out of `main()`'s
 * `makeExecutor` closure (PRD #1429 M6) ONLY so a test can call it directly without
 * importing `main.ts`'s side-effecting `main()` entrypoint (guarded below); the
 * construction logic and its ordering are otherwise untouched.
 *
 * PRD #1171 M3 — the claim-aware DARK selection seam. `selectCodexBinding` is a pure,
 * fail-closed discriminator: ABSENCE of the block takes the LITERAL current Claude/stub
 * path below (Claude byte-for-byte); a COMPLETE server-owned block selects Codex; a
 * PRESENT-but-BROKEN block throws a bounded, secret-free CodexSelectionError. We wrap
 * the select so that throw becomes a FailClosedExecutor whose run() re-throws the
 * message (routing through the runner's failed-run catch), NEVER a Claude fallback and
 * NEVER a crash of executeClaim itself.
 */
/**
 * The ordered message sink one eval grade posts through: usage frames and provider-effort notices share one
 * `seq` counter and one post chain, so they land in order. Exported so the chain is testable. `post` sends one
 * frame; `guard` is the run's output guard check, run before each post.
 *
 * Issue #5115: a notice is its own `status` text message (no event or leg fields, so the api's usage fold skips
 * it). A failed notice never poisons the usage chain: `tail` keeps the outcome it had before the notice, and
 * the failure is returned to the (best-effort) caller only.
 */
export function evalGradeMessageSink(
  post: (frame: { kind: "status"; agent: string; seq: number; payload: Record<string, unknown> }) => Promise<void>,
  guard: () => void,
): { postUsage: (payload: Record<string, unknown>) => Promise<void>; postNotice: (text: string) => Promise<void> } {
  let seq = 0;
  let tail: Promise<void> = Promise.resolve();
  return {
    postUsage(payload) {
      guard();
      const frame = { kind: "status" as const, agent: "eval-grader", seq: ++seq, payload };
      tail = tail.then(() => post(frame));
      return tail;
    },
    postNotice(text) {
      guard();
      const frame = { kind: "status" as const, agent: "eval-grader", seq: ++seq, payload: { text } };
      const prior = tail;
      const posted = prior.then(() => post(frame));
      tail = posted.catch(() => prior);
      return posted;
    },
  };
}

/**
 * Build one chat session's executor (PRD #39). Exported so the wiring is testable: the real
 * ChatExecutor must get the SAME worker-credential deny set as a run, including a
 * relocated join-token Secret's directory (issue #1761, workerSecretDenyPaths).
 */
export function buildChatExecutor(deps: {
  log: Logger;
  sdkHomeRoot: string;
  executorKind: ExecutorKind;
  workerTokenFile?: string;
}): ChatExecutorLike {
  return deps.executorKind === "stub"
    ? new StubChatExecutor(deps.log)
    : new ChatExecutor(deps.log, deps.sdkHomeRoot, {
        secretPaths: workerSecretDenyPaths(deps.workerTokenFile),
      });
}

/**
 * Build the isolated research lane's executor (PRD #1906 M4). Exported so the stub seam is
 * testable. Under UZI_EXECUTOR=stub it gets the stub judge queryFn, exactly as the judge and
 * review lanes do, so a stub/e2e worker never starts a real SDK session (the stub stream
 * carries no init frame, so the isolated session fails closed). Its path guard gets the same
 * worker-credential deny set as a run's Bash screen: the built-in secrets prefix plus the
 * configured UZI_WORKER_TOKEN_FILE and its dir. The prefix keeps the set non-empty when no
 * token file is configured, which IsolatedExecutor requires.
 */
export function buildIsolatedExecutor(deps: { log: Logger; executorKind: ExecutorKind; workerTokenFile?: string }): IsolatedExecutor {
  return new IsolatedExecutor(deps.log, {
    secretPaths: [...SECRET_PATH_PREFIXES, ...workerSecretDenyPaths(deps.workerTokenFile)],
    ...(deps.executorKind === "stub" ? { queryFn: stubJudgeQueryFn } : {}),
  });
}

export function buildRunExecutor(runId: string, codex: ClaimCodexSecrets | undefined, deps: BuildRunExecutorDeps, addr: RunExecutorAddress = {}): RunExecution {
  // Provider authority is exclusive and cannot fall back to vendor credentials.
  if (addr.provider && (!(["claude", "codex"] as string[]).includes(addr.provider.engine) || codex !== undefined)) {
    return { executor: new FailClosedExecutor("provider_lane_unsupported") };
  }
  const dirKey = runDirKey(runId, addr.generation);
  const keyOpt = addr.generation === undefined ? {} : { dirKey };
  const { log, client, sdkHomeRoot, executorKind, stubPlanGate, workerTokenFile, dockerWiring, codexCommandSandbox, codexSandboxDegraded } = deps;
  let selection;
  try {
    selection = addr.provider?.engine === "codex"
      ? { kind: "codex" as const, binding: createCodexProviderExecutionAuthority(addr.provider) }
      : selectCodexBinding({ codex });
  } catch (err) {
    if (err instanceof CodexSelectionError) {
      return { executor: new FailClosedExecutor(err.message) };
    }
    throw err;
  }

  // PRD #1429 M6: the harness-neutral e2e stub seam. This MUST run before the
  // `selection.kind === "codex"` branch below, or a stub-configured worker would
  // still build the production CodexExecutor for a Codex-bound claim and call/
  // release the real credential — defeating the point of the stub. The stub
  // simulates plan/implement and calls no provider; it never reads
  // `selection.binding`, never claims/releases the Codex credential and
  // constructs no Codex class, so it is safe to return for EITHER
  // `selection.kind`. The stub has no SDK $HOME (no session transcript to
  // isolate); its only homeDir use is the provisioning subprocess HOME, which
  // stays SHARED (warm-start) like the SDK executor's. So the stub keeps the
  // shared root and there is nothing per-run to clean (homeDir omitted from the
  // RunExecution).
  //
  // Production is unchanged: `parseExecutor` (config.ts) only ever returns
  // "stub" or "sdk" ("sdk" is the default for undefined/omitted), and only
  // e2e/tests set UZI_EXECUTOR=stub — so `config.executor` is never "stub" in
  // production and this branch is inert there. A real (non-stub) Codex claim
  // still falls through to the `selection.kind === "codex"` branch below
  // unchanged.
  if (executorKind === "stub") {
    return { executor: new StubExecutor(log, { planGate: stubPlanGate, homeDir: sdkHomeRoot }) };
  }

  if (selection.kind === "codex") {
    // A validated Codex binding: the production CodexExecutor over the M3a launcher, the
    // dark core and the M1 credential bridge. Per-run owned HOME (like SdkExecutor).
    const runHome = path.join(sdkHomeRoot, dirKey);
    const executor = new CodexExecutor(
      log,
      runHome,
      {
        binding: selection.binding,
        codexExtraCa: deps.codexExtraCa,
        summaryClaimCodex: codex,
        codexAdviceHarnessFactory: deps.codexAdviceHarnessFactory,
        client,
        provider: CODEX_PRODUCTION_PROVIDER,
        // The nix/devbox provisioning HOME + root stay SHARED worker-lifetime paths
        // (Decision 5): only the per-run Codex $HOME (runHome) is per-run, so warm-start
        // state doesn't fragment per run — and the provisioning subprocess never
        // materializes the per-run HOME with the wrong gid. provisionRoot takes its
        // computed default (path.dirname(provisionHomeDir)/provision).
        provisionHomeDir: sdkHomeRoot,
        ...keyOpt,
        dockerWiring,
        // PRD #1493 M3: the worker-configured command-sandbox mode (never run/repo/model
        // input). Threaded into commandSandboxArgv's `--mode` token; degraded drives the
        // per-run feed line.
        commandSandbox: codexCommandSandbox,
        commandSandboxDegraded: codexSandboxDegraded,
        // Issue #1761: the same worker-credential deny set the Claude path gets.
        workerSecretPaths: workerSecretDenyPaths(workerTokenFile),
      },
      {
        // PRD #1171 m4 (F1): the RUNNER owns the terminal registry teardown. Its post-run
        // durability sinks (park/shutdown/finalize) reap the provider root through
        // withBoundary AFTER run() returns, and executeClaim's finally calls safety.dispose
        // once the last sink settles — so run()'s finally must leave the registry ALIVE.
        deferRegistryTeardown: true,
        ...(deps.codexCommandCacheRunBytes === undefined ? {} : { commandCacheRunBytes: deps.codexCommandCacheRunBytes }),
        ...(deps.codexProviderFirstResponseMs === undefined ? {} : { providerFirstResponseMs: deps.codexProviderFirstResponseMs }),
      },
    );
    return { executor, homeDir: runHome };
  }

  // selection.kind === "claude": the EXACT legacy path, unchanged.
  const runHome = path.join(sdkHomeRoot, dirKey);
  const executor = new SdkExecutor(log, runHome, {
    ...keyOpt,
    // Deny a Bash `cat` of the join-token file (a read-only secret mount
    // persists it); the built-in /run/secrets/ prefix already covers the
    // shipping default, this adds a non-default UZI_WORKER_TOKEN_FILE path AND its
    // directory (a relocated kube Secret, issue #1761; see workerSecretDenyPaths).
    secretPaths: workerSecretDenyPaths(workerTokenFile),
    // The nix/devbox provisioning HOME + root stay SHARED worker-lifetime paths
    // (Decision 5): only the SDK $HOME (runHome) is per-run, so warm-start state
    // doesn't fragment per run. The per-run provision DIR still isolates the
    // synthesized devbox.json.
    provisionHomeDir: sdkHomeRoot,
    // Docker wiring (PRD #83 M1): the same startup-resolved wiring for every run —
    // gates the Bash guardrail's docker rule and supplies DOCKER_HOST to the SDK env.
    dockerWiring,
    // PRD #90: the worker→API client, so the lead's save_memory MCP tool can POST a
    // cross-run learning (the server derives (user, repo) from the run claim).
    client,
  });
  return { executor, homeDir: runHome };
}

/** The run lane's executor factory: {@link buildRunExecutor} bound to this process's deps. The optional third argument is the
 *  per-attempt address (issue #3644); the runner's restore decision rebuilds the executor with it. */
export function makeRunExecutorFactory(deps: BuildRunExecutorDeps): (runId: string, codex?: ClaimCodexSecrets, addr?: RunExecutorAddress) => RunExecution {
  return (runId, codex, addr) => buildRunExecutor(runId, codex, deps, addr);
}

async function main(): Promise<void> {
  // #3031 E1: the FIRST statement, after the static import graph and before any app spawn or
  // claim. It pins the exact tsx esbuild child (or none); nothing is ever enrolled later.
  recordMaintenanceBootstrap(snapshotMaintenanceBootstrap());
  // #3896: observe-only main-thread watchdog; failure-isolated, never throws.
  const watchdog = startMainWatchdog();
  try {
    await mainBody();
  } finally {
    await watchdog.stop();
  }
}

async function mainBody(): Promise<void> {
  // Register cancellation before bounded lock waits, config/token reads or any
  // protected startup access. Runtime shutdown hooks are installed once built.
  const controller = new AbortController();
  let shutdownRuntime: (() => void) | undefined;
  // PRD #4208: the hibernation inventory controller (DinD lane with epoch participation only).
  let hibernation: HibernationInventoryController | undefined;
  // issue #4066: the shutdown budget starts at the FIRST signal, or at barrier entry when no signal came; a repeated
  // signal resets nothing. The observer is
  // armed with a lazily bound snapshot: the authority runtime (and the git cache) may not exist yet at an early signal.
  let shutdownDeadlineAt: number | undefined;
  let shutdownBarrierStarted = false;
  let shutdownAuthority: AuthorityRuntime | undefined;
  let shutdownGit: GitCache | undefined;
  const shutdownLog: ShutdownLog = {
    info: (message, fields) => {
      if (fatalLog) fatalLog.info(message, fields);
      else process.stderr.write(JSON.stringify({ level: "info", msg: message, ...fields }) + "\n");
    },
    warn: (message, fields) => {
      if (fatalLog) fatalLog.warn(message, fields);
      else process.stderr.write(JSON.stringify({ level: "warn", msg: message, ...fields }) + "\n");
    },
  };
  // Idempotent: the first call fixes the deadline and arms the one observer; a later call (a repeated signal, or the
  // barrier after a signal) changes nothing.
  const armShutdownObserver = (): number => {
    const deadlineAt = (shutdownDeadlineAt ??= Date.now() + SHUTDOWN_RESULT_DEADLINE_MS);
    armShutdownResultDeadline({
      deadlineAt, log: shutdownLog,
      snapshot: () => shutdownAuthority?.snapshot({
        unsettled_delete: shutdownGit?.unsettledDeleteCount() ?? 0,
        pin_continuation: shutdownGit?.pendingArchivedPinContinuations() ?? 0,
      }),
    });
    return deadlineAt;
  };
  for (const sig of ["SIGINT", "SIGTERM"] as const) {
    process.on(sig, () => {
      shutdownSignal = sig;
      if (!shutdownBarrierStarted) armShutdownObserver();
      fatalLog?.info("shutting down", { signal: sig, phase: lifecyclePhase, cause: "signal" });
      try { shutdownRuntime?.(); } finally { controller.abort(); }
    });
  }
  if (process.env.UZI_EPOCH_LOCK !== undefined && process.env.UZI_EPOCH_LOCK !== "1") {
    throw new Error("UZI_EPOCH_LOCK must be unset or 1");
  }
  const epochReclaimDeletion = readEpochReclaimDeletionActivation(process.env);
  const epochScratchDeletion = readEpochScratchDeletionActivation(process.env);
  // Read here so an invalid value refuses startup, like the activation switches above.
  const retireScratchOutcomes = readRetireScratchOutcomesActivation(process.env);
  // Issue #4263: on unless `UZI_RETIRE_SCRATCH_RECLAIM=0`; it permits the verified pass's retire-scratch phase and proves nothing.
  const retireScratchReclaim = readRetireScratchReclaimActivation(process.env);
  const epochEnabled = process.env.UZI_EPOCH_LOCK === "1";
  if (epochEnabled && process.env.UZI_DATA_DIR !== "/data") {
    throw new Error("epoch workers require UZI_DATA_DIR=/data");
  }
  const epochRuntime = epochEnabled ? createPodEpoch() : undefined;
  const epochBootstrap = epochRuntime ? inspectPodEpochBootstrap({
    UZI_POD_UID: process.env.UZI_POD_UID,
    UZI_POD_EPOCH_RUNTIME: process.env.UZI_POD_EPOCH_RUNTIME,
    UZI_POD_EPOCH_EVIDENCE_FILE: process.env.UZI_POD_EPOCH_EVIDENCE_FILE,
  }, epochRuntime) : undefined;
  const epochOwnership = epochRuntime && epochBootstrap
    ? await epochRuntime.acquire({ firstMode: epochBootstrap.firstMode, signal: controller.signal })
    : undefined;
  const epochConsumption = epochOwnership && epochBootstrap
    ? await epochOwnership.consume(epochBootstrap.podUid)
    : undefined;
  if (epochOwnership) restoreEpochRuntimeTmpdir(epochOwnership);
  // The raw Node descriptor stays open until process exit, including every
  // shutdown writer. It is CLOEXEC and never handed to run children.
  // PRD #51 M4: under the uid split, run the worker with umask 002 so (a) the runner-owned
  // /data subtrees the worker mkdirs (runner clone parents, per-run SDK HOME, provision)
  // are group-`runner`-writable — runner and runner-cmd children can then create/access their per-run
  // dirs — and (b) the runner children inherit umask 002 (it crosses fork/exec/setpriv),
  // so their files are group-writable and the worker/runner-cmd (`runner`-group members) can tear
  // them down on terminal. This never widens a WORKER-owned path to the runner: those are
  // group `worker` (which the runner is not in), so 002 only adds group-`worker` write
  // there (inert). Single-uid (#58): unchanged (default umask, no separate runner).
  if (uidSplitActive()) process.umask(0o002);
  const config = loadConfig();
  const log = createLogger(config.logLevel);
  // Scrub the join token from all output before it can appear anywhere.
  log.addSecret(config.workerToken);
  fatalLog = log;
  lifecyclePhase = "startup";
  if (epochOwnership) log.info("pod epoch participation", {
    mode: epochOwnership.mode, consumption: epochConsumption?.result,
  });
  if (epochOwnership) log.info("pod_epoch_reclaim_activation", { deletion_requested: epochReclaimDeletion, scratch_requested: epochScratchDeletion });
  // Issue #3382: optional Go build concurrency defaults for every scrubbed command env.
  configureGoConcurrency(config.goConcurrency);
  log.info("go concurrency defaults", {
    build_parallelism: config.goConcurrency.buildParallelism ?? "unset",
    max_procs: config.goConcurrency.maxProcs ?? "unset",
    mem_limit: config.goConcurrency.memLimit ?? "unset",
  });
  // #3031 E6: bounded, non-gating posture diagnostics; the producer never gates on them.
  const bootstrap = maintenanceBootstrapRoots();
  log.info("terminal maintenance bootstrap posture", { ...readMaintenancePosture(),
    bootstrap: bootstrap === undefined ? "refused" : bootstrap.length });

  // Issue #3404 M1a: take the process-lifetime worker lock W before ensureRunnerTmpdir, any
  // registration, sweep or admission. A second compatible worker, a missing util-linux flock,
  // an unsupported filesystem, untrusted lock metadata, or an unavailable descriptor path
  // (/proc/self/fd, needed to create the lock through a held directory) refuses startup (fatal handler). The
  // descriptor is retained for the whole process; nothing here can release it.
  installWorkerLifetime(await acquireWorkerLifetime(config.dataDir, { signal: controller.signal }));
  log.info("worker lifetime lock acquired");
  // Issue #3644 Gate B: the write-once boundary record (hostname cross-check for compose). A failure never
  // crashes startup; it disables independent restore for this process and successors refuse at R2.
  const boundary = await establishProcessBoundary({ dataDir: config.dataDir, workerToken: config.workerToken,
    podUid: process.env.UZI_POD_UID, ...(process.env.UZI_POD_CONTAINER ? { container: process.env.UZI_POD_CONTAINER } : {}) });
  if (boundary.ok) log.info("restore boundary record written", { slot: boundary.record.slot.kind });
  else log.warn("restore boundary record not written; independent restore disabled", { reason: boundary.reason });

  // Issue #3153: when TMPDIR lives under the (now persistent) `<dataDir>/runner`, confirm it is a
  // real, worker-owned, writable directory BEFORE anything uses a temp path. A symlink or
  // non-directory there refuses startup (fatal handler); nothing is deleted.
  const runnerTmp = ensureRunnerTmpdir({ dataDir: config.dataDir });
  if (runnerTmp.created) log.info("runner tmpdir created", { path: runnerTmp.path });

  // Docker wiring keystone (PRD #83 M1): resolve ONCE at startup with a bounded liveness
  // probe (loadConfig can't — it's sync). The single result feeds the register capability
  // report, the guardrail's allow-when-wired decision, and the SDK's DOCKER_HOST. M2
  // (compose socket) / M3 (k8s DOCKER_HOST) supply a real sidecar to it. M2 follow-up: when
  // a sidecar is EXPECTED (DOCKER_HOST/UZI_DIND_SOCKET set) the probe is RETRIED up to the
  // readiness budget so a daemon container slightly slower than the worker does not cost the
  // capability; a non-docker worker (neither set) does one fast probe and never blocks.
  config.dockerWiring = await resolveDockerWiring(process.env, {
    readyIntervalMs: config.dockerReadyIntervalMs,
    readyTimeoutMs: config.dockerReadyTimeoutMs,
  });
  // Degrade-to-unwired is silent for a normal non-docker worker, but LOUD when a sidecar was
  // expected and never came up — that is a misconfig/timing bug an operator must see.
  if (dockerSidecarExpected(process.env) && config.dockerWiring.dockerHost === undefined) {
    log.warn(
      "docker sidecar EXPECTED (DOCKER_HOST/UZI_DIND_SOCKET set) but no daemon became reachable within the readiness timeout; continuing WITHOUT docker (capability unreported, guardrail denies docker, DOCKER_HOST not injected)",
      { docker_ready_timeout_ms: config.dockerReadyTimeoutMs },
    );
  }

  // Codex runtime-probe keystone (PRD #1332 D3 / M5A C2): resolve ONCE at startup,
  // mirroring the docker-wiring resolve-once above. It reads the root-owned Codex receipt
  // and recomputes member digests WITHOUT executing Codex, searching PATH, starting
  // app-server or using the network; the single boolean result feeds the register
  // protocol-capability report (worker.ts appends codex_harness_v1 only when capable). A
  // stripped/hand-built/corrupt/mismatched/old image resolves to not-capable and keeps
  // serving Claude. The probe never throws, but a defensive catch degrades to not-capable
  // so a probe fault can never break startup.
  config.codexProbe = await probeCodexRuntime().catch((err) => {
    log.warn("codex runtime probe threw unexpectedly; advertising no codex capability", {
      error: errMessage(err),
    });
    return { capable: false as const };
  });
  // PRD #1493 M3: honest advertisement. The receipt probe alone no longer decides
  // codex_harness_v1 — combine it with the uid-split state AND a Landlock availability
  // probe (with the configured sandbox mode). A split-less worker, and a split worker on
  // a Landlock-less kernel in `required` mode, stop advertising a Codex run they were
  // going to fail; those runs queue with the api's existing reason instead. The Landlock
  // probe invokes `uzi-codex-command-sandbox --probe` (never Codex, never the network), so
  // probeCodexRuntime keeps its no-exec contract. Each failing precondition logs a
  // distinct reason.
  const uidSplit = uidSplitActive();
  const landlock = landlockProbeForMode(config.codexCommandSandbox);
  config.codexHarness = resolveCodexHarnessAvailability({
    receiptCapable: config.codexProbe.capable,
    receiptReason: config.codexProbe.reason,
    uidSplit,
    mode: config.codexCommandSandbox,
    landlock,
  });
  if (config.codexHarness.advertise && config.codexHarness.degraded) {
    // Log the DEGRADED mode ONCE here at startup (no per-command model-visible warning;
    // the executor writes one line into each Codex run's feed).
    log.warn(config.codexCommandSandbox === "off"
      ? "codex_harness_v1 advertised DEGRADED: command sandbox mode off (Landlock disabled) — commands run WITHOUT filesystem confinement (uid split still enforced)"
      : "codex_harness_v1 advertised DEGRADED: best-effort mode on a kernel without Landlock — commands run WITHOUT filesystem confinement (uid split still enforced)", {
      sandbox_mode: config.codexCommandSandbox,
      landlock,
    });
  } else if (config.codexHarness.advertise) {
    log.info("codex runtime probe OK — advertising codex_harness_v1", {
      sandbox_mode: config.codexCommandSandbox,
      landlock,
    });
  } else {
    log.info("codex_harness_v1 NOT advertised (serving Claude)", {
      reason: config.codexHarness.reason ?? "not capable",
      landlock,
      uid_split: uidSplit,
      sandbox_mode: config.codexCommandSandbox,
    });
  }

  log.info("uzi-agent starting", {
    version: config.version,
    api_url: config.apiUrl,
    data_dir: config.dataDir,
    worker_name: config.workerName,
    executor: config.executor,
    max_concurrent_runs: config.maxConcurrentRuns,
    docker_wired: config.dockerWiring.dockerHost !== undefined,
    codex_capable: config.codexProbe.capable,
    codex_advertise: config.codexHarness.advertise,
    codex_sandbox_mode: config.codexCommandSandbox,
    codex_sandbox_degraded: config.codexHarness.degraded,
  });
  // Soft-ceiling warn (PRD #42 Decision 3): the cap is honored as configured, but a
  // value above the documented ceiling is almost certainly a fat-finger — each slot
  // is ~one SDK CLI + git ops + optional devbox provisioning, and they share one
  // container cgroup, so shout before the OOM killer does. Warn here (not in
  // loadConfig) because the logger is only built after the config parse.
  if (config.maxConcurrentRuns > MAX_CONCURRENT_RUNS_SOFT_CEILING) {
    log.warn("WORKER_MAX_CONCURRENT_RUNS above the soft ceiling; size the container for that many concurrent runs", {
      max_concurrent_runs: config.maxConcurrentRuns,
      soft_ceiling: MAX_CONCURRENT_RUNS_SOFT_CEILING,
    });
  }

  const client = new WorkerClient(config.apiUrl, config.workerToken, config.version, log, {
    httpTimeoutMs: config.httpTimeoutMs,
  });
  const memory = config.memoryGuard?.enabled
    ? new WorkerMemoryRuntime(config.memoryGuard, client, log, { secrets: [config.workerToken] })
    : undefined;
  // Probed once per process, outside any epoch scope, before the authority runtime and GitCache are built (so the
  // shutdown snapshot never sees an authority without its GitCache) and before
  // runPodEpochShadow. Never throws; anything unproven yields state "off".
  const managedBareGroupTrust = await probeRunnerGroupTrust();
  log.info("managed_bare_group_trust", managedBareGroupTrust.state === "trusted"
    ? { state: managedBareGroupTrust.state, gid: managedBareGroupTrust.gid }
    : { state: managedBareGroupTrust.state, reason: managedBareGroupTrust.reason });
  // Issue #3404 M2 U3: the authority runtime over the W capability acquired at startup. Every
  // production path that reaches a hooked GitCache effect opens its transaction through it.
  const authority = new AuthorityRuntime({ lifetime: requireWorkerLifetime(), workerToken: config.workerToken, log });
  const git = buildWorkerGitCache(config, log, (runId) => outbox.hasPhysicalTerminalProtection(runId), authority, managedBareGroupTrust);
  shutdownAuthority = authority;
  shutdownGit = git;
  // issue #4066: every graceful exit below runs this barrier before its stop log (join, seal, drain, one decision).
  const finishShutdown = async (): Promise<ShutdownGate> => {
    // Every barrier entry is observed, including worker_returned with no signal.
    const deadlineAt = shutdownBarrierStarted ? (shutdownDeadlineAt as number) : armShutdownObserver();
    shutdownBarrierStarted = true;
    return finishWorkerShutdown({ authority, git, deadlineAt, log });
  };

  // PRD #1809 D6: the data-volume guard. It classifies a failed write as data-volume disk-full
  // (the bare clone/fetch, the fetch-back, the outbox reserve), preflights the volume at claim and
  // resume, and runs one D7 reclaim before the one retry. The reclaim is the DiskPressureController
  // built further down (after the runner it needs); bound late through `reclaimNow`, which stays
  // undefined when the reclaim is off (UZI_DISK_RECLAIM=0): the retry then runs without a pass.
  let reclaimNow: (() => Promise<void>) | undefined;
  const dataVolume = new DataVolumeGuard({
    dataDir: config.dataDir,
    reclaim: () => reclaimNow?.() ?? Promise.resolve(),
    log,
  });

  // PRD #1391 M2: the worker-owned message outbox and the shared re-arm registry,
  // built + initialised BEFORE the runners/worker so a boot backlog is already
  // loadable and every batcher can spill into the same store. `init()` mints/loads the
  // worker-local HMAC key, scans the run tree and captures the spill-unclean flags;
  // it fails closed (disables the store) rather than throwing, so a broken /data never
  // blocks startup. The registry maps a live run's id to its batcher's rearm() so the
  // drainer can return a still-running run to the network once its segments retire.
  const outbox = new Outbox({
    root: config.outboxDataDir,
    log,
    // PRD #1809 D6: say when a reserve that cannot be (re)written failed because the data volume
    // is full. The outbox keeps its custody; a park still goes through the claim-fenced state call.
    classifyWriteFailure: (err, destination) => dataVolume.classify(err, destination),
    runMaxBytes: config.outboxRunMaxBytes,
    maxBytes: config.outboxMaxBytes,
    retentionMs: config.outboxRetentionMs,
    terminalMaxBytes: config.outboxTerminalMaxBytes,
    // PRD #1391 M3 (Run B, D2): size the physical `.reserve` for the terminal journals, derived from
    // ONE source — the per-record cap times how many hard-max journals must survive a full volume,
    // plus a per-record overhead. init() grows a deployed Run A worker's 64 KiB reserve up to this.
    reserveBytes: deriveTerminalReserveBytes(config.outboxReserveTerminals, config.outboxTerminalMaxBytes),
  });
  await outbox.init();
  const rearm = new Map<string, () => void>();
  // PRD #1390 M2a: the shared active-run registry the run lane + judge/review runners write
  // as they start/transition/finish, and the worker reads to build the ActiveSnapshot that
  // rides every heartbeat and run-lane claim. ONE instance so the snapshot epoch is a single
  // process-monotonic counter across the heartbeat and claim loops.
  // Include retained physical source identities in snapshots; the terminal sender
  // continues to use the installed-only listPendingTerminals inventory.
  // PRD #1391 Run B M4: thread the outbox pending-source lister + the live server quota
  // into the registry (function seams, so the registry stays decoupled from Outbox/WorkerClient).
  // The live cap getter reads the latest valid register or ordinary heartbeat response, so each
  // snapshot uses the current quota; before register it reads undefined (cap 0), which matters if a build
  // ran that early (it does not — snapshots build after register).
  const activeRuns = new ActiveRunRegistry(
    () => outbox.listPendingOutcomeSources(),
    () => client.workerOutboxMaxPending,
    () => outbox.policyInventoryCoverageAvailable(),
  );
  // Pin the SDK's HOME (session transcripts under $HOME/.claude/projects) onto
  // the persistent data volume so `docker compose down && up` doesn't wipe
  // sessions and resume still works.
  const sdkHomeRoot = path.join(config.dataDir, "agent-home");
  // Per-execution executor factory (PRD #42 Decisions 4/5): each RUN builds its OWN
  // executor — so SdkExecutor.spawnedPids and killAgentTree are private to the run,
  // never shared across two concurrent runs (the B1 pre-push reap) — and gets its
  // OWN HOME `agent-home/<runId>` so the SDK's process-global $HOME/.claude state
  // (history, todos and shell-snapshots live under HOME/.claude; the worker-prepared CLI config dir
  // is HOME/.uzi-claude-config) can't race or leak between runs.
  // The runner removes it on terminal.
  //
  // This comment used to end "the runId keeps it stable across resume (a requeue keeps
  // the run_id)". The run id is stable, but the PATH is only stable ON THIS WORKER: it
  // lives on the claiming worker's own data volume, and a requeued run whose affinity
  // grace lapsed can be claimed by a different worker (or by this one on a fresh
  // volume), where `agent-home/<runId>` has never existed. The claim still carries the
  // session id, but the transcript it names does not — and the SDK resolves a resume
  // LOCALLY, so that used to kill the run on its first turn. The wording is arguably
  // what hid it: "stable across resume" reads as a guarantee it cannot make. The
  // runner now preflights the transcript and drops an unresolvable resume with an
  // honest run message (issue #105, sdk-session.ts).
  // The construction logic (dark Codex selection, the stub short-circuit, real
  // Codex/SdkExecutor wiring) lives in the top-level `buildRunExecutor` above,
  // factored out so a test can call it directly. This closure only binds it to
  // this process's live config/log/client/sdkHomeRoot.
  // Built once, on first use: `codexAdviceHarnessFactory` below is declared after this closure.
  let runExecutorFactory: ExecutorFactory | undefined;
  const makeExecutor: ExecutorFactory = (runId, codex, addr?: RunExecutorAddress) => (runExecutorFactory ??= makeRunExecutorFactory({
    log,
    client,
    sdkHomeRoot,
    executorKind: config.executor,
    codexExtraCa: config.codexExtraCa,
    codexAdviceHarnessFactory,
    stubPlanGate: config.stubPlanGate,
    workerTokenFile: config.workerTokenFile,
    dockerWiring: config.dockerWiring,
    codexCommandSandbox: config.codexCommandSandbox,
    codexSandboxDegraded: config.codexHarness.degraded,
    codexCommandCacheRunBytes: config.codexCommandCacheRunBytes,
  }))(runId, codex, addr);
  // PRD #1429 M3: the Codex advice-harness factory judge/review thread into
  // runReadOnlyModelPass (model-pass.ts) so a Codex judge/review claim (secrets.codex
  // present) gets a REAL Codex advice pass instead of the missing-token fallback. PRD #1798 M5
  // also hands it to the run lane's PR-description editor pass (the RunRunner below), which,
  // unlike judge/review, is skipped outright under the stub executor. Built
  // HERE — one of the two sites semgrep/codex-fixed-constructor.yml allows to construct a
  // Codex class (the other is codex/codex-executor.ts itself) — and injected as an option.
  //
  // UNLIKE the run lane's `buildRunExecutor` (PRD #1429 M6, above this function): this
  // factory is always built, and a codex-bound judge/review claim always constructs the
  // REAL CodexAdviceHarness, regardless of `config.executor`. The judge/review e2e path
  // proves itself through the packaged-only LOOPBACK app-server provider
  // (`CODEX_M3B_LOOPBACK_PROVIDER_NAME`, wired via `appServerAuthOpenAIBaseUrlForTest`),
  // not through a generic stub — so there is no judge-lane equivalent of the run lane's
  // stub-before-codex short-circuit. `stubJudgeQueryFn` below only ever gates the CLAUDE
  // judge's `queryFn`; the Codex judge/review path (`runCodexAdviceModelPass`) takes no
  // `queryFn` at all and is unaffected by it.
  //
  // (This comment used to say makeExecutor "unconditionally" selected the real
  // CodexExecutor the same way, with UZI_EXECUTOR=stub "only ever" affecting the Claude
  // path. That was the M6 bug this PRD fixes, not an intended parallel: the run lane's
  // stub now DOES short-circuit a codex-bound claim to StubExecutor before it ever
  // reaches the codex branch. Only this judge/review advice lane keeps the old
  // always-real-CodexAdviceHarness shape.)
  const codexAdviceHarnessFactory = makeProductionCodexAdviceHarnessFactory(client, log, sdkHomeRoot, { codexExtraCa: config.codexExtraCa });

  // PRD #1809 D7: the per-run lock the runner and the disk reclaim share (run-disk-locks.ts).
  const diskLocks = new RunDiskLocks();
  const terminalRejections = new TerminalRejectionCoordinator(outbox, client, log, diskLocks,
    (runId) => activeRuns.has(runId) || runner.isExecuting(runId));
  // The reclaim's memo of runs whose caches it found gone; the runner forgets a run there
  // each time it starts executing it (disk-reclaim.ts CachesDroppedMemo).
  const cachesDropped = new CachesDroppedMemo();
  // PRD #1809 D4: the per-run cache cap (UZI_RUN_CACHE_CAP_ENABLED) and the mid-turn pressure stop
  // (UZI_DISK_HARD_STOP_ENABLED). The cap reads the data volume's size at each check; the pressure
  // stop is fed every stats tick through the DiskPressureController below, and runs the D7 reclaim
  // (bound late, like the data-volume guard's) after the run it stopped has parked.
  const diskGovernor = new DiskGovernor({
    config: {
      capEnabled: config.runCacheCapEnabled,
      capFraction: config.runCacheCapFraction,
      capMaxBytes: config.runCacheCapMaxBytes,
      lowWater: config.runCacheLowWater,
      maxConcurrentRuns: config.maxConcurrentRuns,
      hardStopEnabled: config.diskHardStopEnabled,
      hardMargin: config.diskHardMargin,
    },
    log,
    volumeTotalBytes: () => sampleVolume(config.dataDir)?.bytesTotal,
    thresholdOf: () => client.diskPressureThreshold,
    reclaim: () => reclaimNow?.() ?? Promise.resolve(),
  });
  // issue #1786: the runner's stopped-source retention exits notify the operator channel (built below
  // from the runner), which logs the bounded retained count and bytes. Late-bound for that reason.
  let notifyRetained: (() => void) | undefined;
  // The claim gate and the late-bound worker are shared by the DinD prune, the operator retained
  // channel and the #3031 terminal producer's writer exclusion (built here, before the runner).
  let worker: Worker | undefined;
  const dindGate = new DindPruneGate();
  const maintenanceExclusion = new MaintenanceWriterExclusion({
    gate: dindGate,
    isIdle: () => worker?.isIdle() ?? false,
    proof: scans => terminalMaintenanceProof(scans, config.dockerWiring.dockerHost),
    log,
  });
  const memoryGuardTiming = memoryGuardTimingOf(config.memoryGuard);
  const runner = new RunRunner(client, git, makeExecutor, log, config.messageBatchMs, config.workerToken, {
    authority,
    maintenanceExclusion,
    // Issue #4201: the ONE write-ahead ledger for the in-place credential switch on this data dir.
    credentialSwitchLedger: buildCredentialSwitchLedger(config.dataDir),
    memoryRuntime: memory,
    // issue #3639: the guard timing the memory-receipt gate derives its sample wait from.
    ...(memoryGuardTiming ? { memoryGuardTiming } : {}),
    recoveryLiveTiming: buildRecoveryLiveTiming(config.executor, log),
    afterPublicationEnrolled: buildAfterPublicationEnrolled(config.executor, log),
    pollMs: config.pollIntervalMs,
    onSourceRetained: () => notifyRetained?.(),
    planApprovalTimeoutMs: config.planApprovalTimeoutMs,
    checkpointIntervalMs: config.checkpointIntervalMs,
    // issue #1597 M2: the mid-turn checkpoint tick cadence (CHECKPOINT_TICK_INTERVAL; 0 disables).
    checkpointTickIntervalMs: config.checkpointTickIntervalMs,
    // PRD #1391 M2: spill collaborators for every run's batcher.
    outbox,
    rearm,
    transientTripMs: config.transientTripMs,
    outboxSpillBufferBytes: config.outboxSpillBufferBytes,
    // PRD #1391 Run B M3: the terminal-journal send-path knobs (canonicaliser cap + gap-fill bound).
    outboxTerminalMaxBytes: config.outboxTerminalMaxBytes,
    gapFillMax: config.gapFillMax,
    // PRD #1390 M2a: the shared active-run registry the worker reads to build snapshots.
    activeRuns,
    // issue #1783: the Docker endpoint the run-quiescence teardown removes clone-bound containers on.
    dockerHost: config.dockerWiring.dockerHost,
    // PRD #1798 M5: the PR-description editor pass, on the same HOME root as the executor's own
    // SummaryRunner and the judge (the uid split needs its setgid agent-home parent), with the
    // production Codex factory for a Codex claim.
    summaryRunner: new SummaryRunner(log, { homeRoot: sdkHomeRoot, codexAdviceHarnessFactory }),
    // Under the stub executor the pass never runs: the e2e spends nothing on either harness (the
    // Codex advice path takes no queryFn, so a stub queryFn could not neutralize it).
    skipDeliverySummary: config.executor === "stub",
    // PRD #2603: the model-written "Now" summary shares the advice passes' HOME root and the
    // production Codex factory. Omitted under the stub executor (an e2e spends nothing); a missing
    // value means off.
    ...(config.executor === "stub" ? {} : { nowSummary: { homeRoot: sdkHomeRoot, queryFn: defaultQueryFn, codexAdviceHarnessFactory } }),
    diskLocks,
    queueTerminalRejectionReconciliation: (runId, generation) => terminalRejections.queueReconciliation(runId, generation),
    cachesDropped,
    dataVolume,
    diskGovernor,
  });

  // The chat lane (PRD #39). Per-session executor factory (PRD #42 Decision 4): each
  // chat session builds its OWN executor so its spawnedPids/reap are private (no
  // sharing at WORKER_CHAT_SESSIONS>1) — the same isolation the run lane got above.
  // Under UZI_EXECUTOR=stub each session is a StubChatExecutor (no live Anthropic
  // session) so the M6 chat e2e runs on the isolated stack with dummy creds (task
  // #15); otherwise the real ChatExecutor, which gets the SAME join-token secret path
  // as the run executor (task #9) so the Bash + path-guard hooks deny a read of it.
  //
  // HOME divergence from runs (PRD #42 Decision 5): a RUN gets a per-run HOME
  // (agent-home/<runId>, above), but every chat session shares the SDK HOME
  // (sdkHomeRoot). A chat "Continue" creates a NEW run (new run_id) that resumes the
  // SAME SDK session by session_id, and that transcript resolves within the HOME it
  // was written under — a per-run HOME would file it under the new run_id and break
  // resume. Chat is read-only (no clone, no PAT, no Bash), so the process-global
  // $HOME/.claude races that per-run HOME closes for runs don't apply the same way.
  const makeChatExecutor = (): ChatExecutorLike =>
    buildChatExecutor({ log, sdkHomeRoot, executorKind: config.executor, workerTokenFile: config.workerTokenFile });
  const chatRunner = new ChatRunner(client, makeChatExecutor, log, config.messageBatchMs, {
    maxTurns: config.chatMaxTurns,
    turnTimeoutMs: config.chatTurnTimeoutMs,
    idleTimeoutMs: config.chatIdleTimeoutMs,
    pollMs: config.chatPollMs,
  }, config.workerToken, {
    // Issue #105: the HOME a Continue's transcript would have to live under, so the
    // runner can tell a resumable session from one written on another worker. The check
    // globs this HOME's project dirs (sdk-session.ts), so only the HOME is passed — the
    // chat executor's cwd is invariant (the baked source snapshot), so the shared chat
    // HOME holds exactly one project dir. Omitted for the stub (it persists no real SDK
    // session) — the same discriminator the run lane gets for free from the stub's
    // absent per-run HOME above.
    //
    // The conditional-spread idiom is the point (PRD #103 M3): it OMITS the key
    // rather than setting it to undefined, which is what lets the stub be told apart
    // from a worker whose sdkHomeDir happens to be unset. (No oxlint
    // unicorn/no-useless-spread disable is needed here: the PRD #1391 M2 fields below
    // give the object sibling keys, so the rule no longer reads the spread as useless.)
    ...(config.executor === "stub" ? {} : { sdkHomeDir: sdkHomeRoot }),
    // PRD #1391 M2: chat keeps the message outbox (Run A), spilling into the same store
    // and re-arm registry as the run lane.
    outbox,
    rearm,
    transientTripMs: config.transientTripMs,
    outboxSpillBufferBytes: config.outboxSpillBufferBytes,
  });

  // The judge lane (PRD #46): a slim runner for `judge` claims. It reuses the SDK
  // HOME root but needs no executor/clone — it fetches the trace, calls the model
  // once, and posts a verdict. Under UZI_E2E_EXECUTOR=stub the model call is the
  // stub judge queryFn (no live Anthropic, deterministic fallback), mirroring the
  // run/chat stub executors above so the e2e can drive the judge lane with a dummy
  // token and zero spend.
  const judgeRunner = new JudgeRunner(client, log, {
    homeRoot: sdkHomeRoot,
    // The configured cap, so the disk reclaim's model-pass age bound is derived from it.
    modelTimeoutMs: config.judgeModelTimeoutMs,
    // PRD #1390 M2a: a judge attempt holds a run slot, so it is listed in the snapshot.
    activeRuns,
    // PRD #1391 Run B M3b (D6): journal the judge's terminal STATE write-ahead (never the verdict).
    outbox,
    outboxTerminalMaxBytes: config.outboxTerminalMaxBytes,
    gapFillMax: config.gapFillMax,
    codexAdviceHarnessFactory,
    ...(config.executor === "stub" ? { queryFn: stubJudgeQueryFn } : {}),
  });

  const crossCheckRunner = new CrossCheckRunner(client, git, log, {
    homeRoot: sdkHomeRoot, modelTimeoutMs: config.crossCheckModelTimeoutMs,
    pollMs: config.pollIntervalMs, activeRuns, outbox, rearm, batchMs: config.messageBatchMs,
    outboxTerminalMaxBytes: config.outboxTerminalMaxBytes, gapFillMax: config.gapFillMax,
    // PRD #2460: the Claude checker's path guard denies the same worker-credential set as the other
    // read-only Claude lanes. Under UZI_EXECUTOR=stub its model call is a canned APPROVE (no network).
    secretPaths: [...SECRET_PATH_PREFIXES, ...workerSecretDenyPaths(config.workerTokenFile)],
    // Issue #4574 M2: the private-CA bundle a provider-bound Codex checker's launch carries (as advice does).
    codexExtraCa: config.codexExtraCa,
    ...(config.executor === "stub" ? { claudeQueryFn: stubClaudeCrossCheckQueryFn } : {}),
  });

  // The review lane (PRD #400 M4b): a slim runner for a `task` claim carrying a
  // review_target_run_id. Like the judge it reuses the SDK HOME root, but it also needs
  // `git` (RunRunner-style) to clone the reviewed branch and compute the diff before the
  // text-only model call. Under UZI_EXECUTOR=stub the model call is the stub judge queryFn
  // (no live Anthropic — it yields an error result, so the runner posts a graceful `failed`
  // review), mirroring the judge lane so the e2e can drive it with a dummy token.
  const reviewRunner = new ReviewRunner(client, git, log, {
    homeRoot: sdkHomeRoot,
    modelTimeoutMs: config.reviewModelTimeoutMs,
    // PRD #1390 M2a: a review attempt holds a run slot, so it is listed in the snapshot.
    activeRuns,
    // PRD #1391 Run B M3b (D6): journal the review's terminal STATE write-ahead (never the review POST).
    outbox,
    outboxTerminalMaxBytes: config.outboxTerminalMaxBytes,
    gapFillMax: config.gapFillMax,
    codexAdviceHarnessFactory,
    // issue #2213: the worker-wide residue check before the review's credentialed fetch.
    preFetchCheck: (runId, site) => runner.checkWorkerResidueBeforeFetch(runId, site),
    ...(config.executor === "stub" ? { queryFn: stubJudgeQueryFn } : {}),
  });

  // The job lane (PRD #1908 M4): a slim runner for `job` claims, the repo-less run kind. Its
  // per-run workspaces live under `<dataDir>/jobs`, outside the clone and attempt roots. Under
  // UZI_E2E_EXECUTOR=stub the model call is the stub job queryFn (no live Anthropic).
  const jobsRoot = path.join(config.dataDir, "jobs");
  const jobRunner = new JobRunner(client, log, {
    jobsRoot,
    secretPaths: workerSecretDenyPaths(config.workerTokenFile),
    joinToken: config.workerToken,
    activeRuns,
    outbox,
    outboxTerminalMaxBytes: config.outboxTerminalMaxBytes,
    gapFillMax: config.gapFillMax,
    outboxSpillBufferBytes: config.outboxSpillBufferBytes,
    transientTripMs: config.transientTripMs,
    // PRD #1976 lane mode: the same fetcher config the IsolatedRunner gets. Without it a
    // profile-bound job fails closed.
    fetcherUrl: config.fetcherUrl,
    fetcherCaFile: config.fetcherCaFile,
    ...(config.executor === "stub" ? { queryFn: stubJobQueryFn } : {}),
  });

  // PRD #1906 M4: the isolated research lane's slim runner. Always built: on a worker without
  // UZI_FETCHER_URL / UZI_FETCHER_CA_FILE it fails every isolated claim closed (and the worker
  // does not advertise isolated_fetch_v1, so the api should never send one). Its executor
  // comes from buildIsolatedExecutor (the stub queryFn under UZI_EXECUTOR=stub).
  const isolatedRunner = new IsolatedRunner(client, log, {
    executor: buildIsolatedExecutor({ log, executorKind: config.executor, workerTokenFile: config.workerTokenFile }),
    dataDir: config.dataDir,
    fetcherUrl: config.fetcherUrl,
    fetcherCaFile: config.fetcherCaFile,
    batchMs: config.messageBatchMs,
    joinToken: config.workerToken,
    pollMs: config.pollIntervalMs,
    activeRuns,
    outbox,
    rearm,
    outboxTerminalMaxBytes: config.outboxTerminalMaxBytes,
    gapFillMax: config.gapFillMax,
  });

  // PRD #1391 M2: the Worker owns the per-worker outbox drainer + the heartbeat outbox
  // report, so it takes the same outbox + re-arm registry the runners spill into. The
  // `undefined` preserves the default boot toolchain preflight (only tests inject one).
  // issue #1759 M3: the DinD prune, built only on a docker worker with
  // UZI_DIND_PRUNE_ENABLED=true. Server maintenance shares its gate even when cache prune is off. Its idle
  // probe reads the worker's own active sets, hence the late-bound `worker` reference: the
  // probe is called from the controller loops, which the worker itself starts.
  // issue #3891: the pressure-only anonymous-volume leg rides on the same enablement
  // predicate and runs inside the controller's loop; it only reads the gate and needs no
  // idle probe or custody (it runs on busy and custody-held workers by design).
  // issue #4291: the BuildKit regular-cache leg is the third such leg; it additionally needs
  // UZI_DIND_BUILDER_PRUNE_ENABLED (absent means on) and likewise only reads the gate.
  const dindPrune = createDindPrune(config, {
    gate: dindGate,
    isIdle: () => worker?.isIdle() ?? false,
    log,
    volumeLeg: createDindVolumePrune(config, { gate: dindGate, log }),
    builderLeg: createDindBuilderPrune(config, { gate: dindGate, log }),
  });
  if (dindPrune) log.info("dind prune enabled", { docker_host_wired: true });
  const dindMaintenance = config.dockerWiring.dockerHost !== undefined
    ? new DindMaintenanceController({
        gate: dindGate,
        dockerHost: config.dockerWiring.dockerHost,
        heartbeatIntervalMs: config.heartbeatIntervalMs,
        isIdle: () => worker?.isIdle() ?? false,
        log,
        threshold: () => client.diskPressureThreshold,
      })
    : undefined;
  // PRD #4206: the hibernation cache prune shares the claim gate; same enablement as the pressure prune.
  const hibernationPrune = config.dindPruneEnabled === true && config.dockerWiring.dockerHost !== undefined
    ? new HibernationCachePruneController({
        gate: dindGate,
        dockerHost: config.dockerWiring.dockerHost,
        heartbeatIntervalMs: config.heartbeatIntervalMs,
        isIdle: () => worker?.isIdle() ?? false,
        log,
      })
    : undefined;
  // A run's api status for both HOME reclaims. A 404 is the API ANSWERING not-found (the
  // run's row is gone, which is exactly what the oldest stranded HOMEs look like): return
  // undefined so a sweep SKIPS without counting it toward the outage bail; every other error
  // (down / 5xx / timeout) propagates as a genuine could-not-ask that DOES count (PRD #108
  // B2/B3, home-reclaim.ts RunStatusLookup contract).
  const runStatusOf: RunStatusLookup = async (runId) => {
    try {
      return (await client.getChatRun(runId)).status;
    } catch (err) {
      if (err instanceof RequestError && err.status === 404) return undefined;
      throw err;
    }
  };
  // PRD #1809 D5/D7: the running disk reclaim (off with UZI_DISK_RECLAIM=0) and the admission
  // stop (off with UZI_DISK_ADMISSION=0), independently. The startup sweep below is separate
  // and stays.
  // A stranded model-pass HOME is collected only once it is older than the longest pass
  // can live (disk-reclaim.ts modelPassMinAgeMs), derived from the configured caps.
  const passMinAgeMs = modelPassMinAgeMs([
    config.judgeModelTimeoutMs,
    config.reviewModelTimeoutMs,
    config.summaryModelTimeoutMs,
  ]);
  const diskPressure =
    config.diskReclaimEnabled || config.diskAdmissionEnabled || config.diskHardStopEnabled
      ? new DiskPressureController({
          softMargin: config.diskSoftMargin,
          thresholdOf: () => client.diskPressureThreshold,
          intervalMs: config.diskReclaimIntervalMs,
          admission: config.diskAdmissionEnabled,
          admissionMaxWaitMs: config.diskAdmissionMaxWaitMs,
          log,
          // PRD #1809 D4: the hard pressure stop sees every stats tick's sample.
          onSample: (usedFraction, sampledAtMs) => diskGovernor.observe(usedFraction, sampledAtMs),
          ...(config.diskReclaimEnabled
            ? {
                reclaim: () =>
                  runDiskReclaimPass({
                    homeRoot: sdkHomeRoot,
                    provisionRoot: path.join(config.dataDir, "provision"),
                    statusOf: runStatusOf,
                    isRunLive: (runId) => runner.isExecuting(runId),
                    locks: diskLocks,
                    log,
                    cachesDropped,
                    modelPassMinAgeMs: passMinAgeMs,
                  }),
              }
            : {}),
        })
      : undefined;
  if (diskPressure && config.diskReclaimEnabled) reclaimNow = () => diskPressure.reclaimNow();
  // PRD #1809 D8: the per-run HOME size on the heartbeat, measured in the background at most
  // every UZI_RUN_DISK_SAMPLE_INTERVAL (0 turns it off).
  const runDisk =
    config.runDiskSampleIntervalMs > 0
      ? new RunDiskSampler({
          homeRoot: sdkHomeRoot,
          intervalMs: config.runDiskSampleIntervalMs,
          isRunLive: (runId) => runner.isExecuting(runId),
          statusOf: runStatusOf,
          log,
        })
      : undefined;
  // issue #1786: the operator retained-source channel (a local 0600 Unix socket, started and closed
  // by Worker.run). Its idle probe reads the worker's own active sets, hence the late-bound `worker`.
  const retainedSource = new RetainedSourceServer({
    dataDir: config.dataDir, git, client, gate: dindGate, runner, log, authority,
    isIdle: () => worker?.isIdle() ?? false,
  });
  notifyRetained = () => { void retainedSource.reportRetained(); };
  // PRD #4208 M1: the hibernation inventory runs its exclusion only where a mechanism is
  // proven: the DinD lane (Docker wired, not the isolated lane) holding the pod-epoch lock in a
  // supported mode (`laneSupported`). Its presence is what advertises `hibernation_inventory_v1`.
  // A Docker-scoped worker without that mechanism (degraded wiring: sidecar expected but no daemon
  // reachable, or epoch mode unsupported/undefined) still builds the controller and answers
  // `unsupported` naming dind_prune (#4369), taking no gate, latch or EX. The census seam walks the
  // whole data volume (hibernation-census.ts); the shutdown seam recomputes only the walk fingerprint.
  const hibWiring = hibernationControllerWiring(config, process.env, epochOwnership?.mode);
  if (hibWiring) {
    // The volume census (hibernation-census.ts): top-level names come from the same config the writers use, the worker's
    // own TMPDIR is walked like everything else (a non-empty one is unknown), and the scratch root is the shipped layout's.
    const scratch = scratchLayout(process.env);
    const volumeCensus = createHibernationCensus({
      dataDir: config.dataDir,
      layout: { outbox: path.basename(config.outboxDataDir), agentHome: path.basename(sdkHomeRoot), jobs: path.basename(jobsRoot) },
      workerTmpDirs: process.env.TMPDIR ? [process.env.TMPDIR] : [],
      ...("refused" in scratch ? {} : { scratchRoot: scratch.root }),
      ...(config.dockerWiring.dockerHost !== undefined ? { dockerHost: config.dockerWiring.dockerHost } : {}),
      git, client, ownership: epochOwnership,
    });
    hibernation = new HibernationInventoryController({
      registry: hibernationWriters,
      gate: dindGate,
      client,
      ownership: epochOwnership,
      laneSupported: hibWiring.laneSupported,
      dockerStorage: hibWiring.dockerStorage,
      podUid: () => process.env.UZI_POD_UID,
      isIdle: () => worker?.isIdle() ?? false,
      proof: () => terminalMaintenanceProof(3, config.dockerWiring.dockerHost),
      census: volumeCensus.census,
      recomputeFingerprint: volumeCensus.fingerprint,
      fatalExit: (reason) => {
        log.error("uzi-agent exiting", { cause: reason, phase: lifecyclePhase, exit_code: 1 });
        process.exit(1);
      },
      log,
    });
  }
  const gradeClaude = new ClaudeCrossCheck(log, {
    secretPaths: [...SECRET_PATH_PREFIXES, ...workerSecretDenyPaths(config.workerTokenFile)],
    ...(config.executor === "stub" ? { queryFn: stubClaudeCrossCheckQueryFn } : {}),
  });
  const gradeCodex = new CodexCrossCheck(client, log, { codexExtraCa: config.codexExtraCa });
  const executeEvalGrade = config.executor === "stub" ? undefined : async (
    claim: Parameters<typeof runEvalGrade>[0],
    signal: AbortSignal,
  ) => {
    const sink = evalGradeMessageSink(
      frame => client.postMessages(claim.run_id, [frame], claim.claim_generation, signal),
      () => currentEvalOutputGuard(claim.run_id)?.check(),
    );
    await runEvalGrade(claim, {
      client, git, claude: gradeClaude, codex: gradeCodex, log, homeRoot: sdkHomeRoot,
      pairwise: { queryFn: defaultQueryFn, buildCodex: codexAdviceHarnessFactory },
      deadline: Date.parse(claim.eval_grade?.wall_deadline_at ?? ""), signal,
      ...sink,
    });
  };

  worker = new Worker(
    config,
    client,
    runner,
    chatRunner,
    judgeRunner,
    reviewRunner,
    log,
    undefined,
    outbox,
    rearm,
    activeRuns,
    undefined,
    dindPrune,
    diskPressure,
    runDisk,
    undefined,
    isolatedRunner,
    jobRunner,
    dindMaintenance,
    terminalRejections,
    crossCheckRunner,
    // issue #1786: the claim gate is shared with the operator retained-source channel on every
    // worker, DinD or not.
    dindGate,
    retainedSource,
    memory,
    undefined,
    hibernationPrune,
    hibernation,
    executeEvalGrade,
  );

  // Preserve shutdown ordering: revoke memory, initiate run-lane drain, then
  // abort loops. The early signal handler also cancels startup lock waits.
  shutdownRuntime = () => {
    hibernation?.stop();
    if (shutdownDeadlineAt !== undefined) authority.beginShutdown(shutdownDeadlineAt);
    void worker.shutdownMemory();
    runner.shutdown();
    isolatedRunner.shutdown();
  };
  if (controller.signal.aborted) shutdownRuntime();

  // PRD #108 M6: one-off reclaim of HOMEs stranded by the pre-fix cleanup, which
  // could not remove the Go module cache's 0555 directories (167.3 MB measured for
  // one run). It never throws, and it deletes only run ids the API positively
  // reports terminal — every kind of not-knowing skips (home-reclaim.ts).
  //
  // It runs before worker.run() for defence in depth, NOT because it has to: a run
  // this worker later claims reads `claimed`/`running` (non-terminal, skipped) and
  // has a fresh mtime, so the ordering is not what makes the sweep safe. What the
  // ordering DOES cost is startup latency, since worker.run() is where the
  // toolchain preflight, registration, orphan recovery and both claim loops live.
  // The sweep therefore bails out after a few consecutive status-lookup failures
  // and holds a wall-clock deadline: when the api is unreachable nothing can be
  // reclaimed anyway, and a worker restarting while the api is unhealthy is a
  // CORRELATED failure, not an exotic one — they roll together.
  if (config.homeReclaimEnabled) {
    await reclaimStrandedRunHomes(
      sdkHomeRoot,
      runStatusOf,
      log,
    ).catch((err) => log.warn("run HOME reclaim failed", { error: errMessage(err) }));
  }

  // PRD #1908 M4: remove job workspaces a hard kill left under `<dataDir>/jobs`. Before
  // worker.run(), so no entry can belong to a live run. Never throws.
  await jobRunner.reapStaleWorkspaces();

  // Issue #1598: reap Codex command orphans (tmps + per-run caches) from a previous
  // container. MUST run here, before worker.run(): nothing may launch a run (and so no
  // command-uid process may start) while the reaper's proof is being taken.
  lifecyclePhase = "reap";
  const reap = await reapCodexOrphansAtStartup(log, { signal: controller.signal });
  const verdict = startupReapVerdict(reap, controller.signal.aborted);
  if (verdict === "exit") {
    // A reaper that may still run must never overlap a run: exit non-zero so the
    // container restarts (its PID namespace, and the reaper with it, goes away). The
    // error was logged above. An explicit exit, not exitCode: the reaper's still-open
    // child handle would otherwise keep the event loop alive.
    log.error("uzi-agent exiting", { cause: "startup_reap_incomplete", phase: lifecyclePhase, exit_code: 1 });
    process.exit(1);
  }
  if (verdict === "shutdown") {
    const gate = await finishShutdown();
    lifecyclePhase = "stopped";
    log.info("uzi-agent stopped during the startup reap; the worker was not started", {
      cause: "signal", signal: shutdownSignal ?? null, exit_code: gate.exitCode, shutdown_result: gate.result,
    });
    return;
  }

  let retireReport;
  if (epochBootstrap && epochOwnership && epochConsumption) {
    const result = await runPodEpochShadow({
      bootstrap: epochBootstrap, ownership: epochOwnership, consumption: epochConsumption,
      dockerHost: config.dockerWiring.dockerHost, git, client, signal: controller.signal, log,
      deletion: buildPodEpochDeletionDeps({ authority, runner, git, dockerHost: config.dockerWiring.dockerHost, activation: epochReclaimDeletion }),
      scratch: buildPodEpochScratchDeps({
        git, dockerHost: config.dockerWiring.dockerHost, activation: epochScratchDeletion,
        authority: {
          peekSlot: (clonePath, bound) => authority.peekSlot(clonePath, bound), peekAllSlots: (max, bound) => authority.peekAllSlots(max, bound),
          inspectMaintenance: (runId, bound) => new RecoveryMaintenance({
            root: path.join(config.dataDir, "recovery-maintenance"), workerToken: config.workerToken,
          }).inspectRun(runId, bound),
        }, outbox,
      }),
      retire: buildPodEpochRetireDeps({ authority, runner, git, dockerHost: config.dockerWiring.dockerHost, dataDir: config.dataDir, activation: retireScratchReclaim }),
    });
    if (result !== undefined) {
      // The per-parent report is for the retire-scratch inspector below, not for the operator log line.
      const { retire_report, ...logged } = result;
      retireReport = retire_report;
      log.info("pod_epoch_reclaim", { ...logged });
    }
  }
  if (controller.signal.aborted) {
    const gate = await finishShutdown();
    lifecyclePhase = "stopped";
    log.info("uzi-agent stopped before the worker started", {
      cause: "signal", signal: shutdownSignal ?? null, exit_code: gate.exitCode, shutdown_result: gate.result,
    });
    return;
  }

  // Issue #3153: `<dataDir>/runner` persists across pod replacements, so inspect the `.retire-*` scratch parents that
  // remain. Strictly before worker.run() (the claim loop and every retire/recovery path), and since issue #4263 AFTER the
  // verified pod-epoch pass: the pass is the only thing that removes a bound parent, and this inspection reports what it
  // reclaimed and why it kept the rest. The inspector itself removes nothing and never throws. Parents newer than this
  // process are not counted as retained. Unless UZI_RETIRE_SCRATCH_OUTCOMES=0 it adds read-only, bounded observation
  // records (one absolute 30 s budget, the abort signal of this process).
  await git.inspectRetireScratchAtStartup(Date.now() - process.uptime() * 1000,
    { outcomes: retireScratchOutcomes, signal: controller.signal,
      reclaim: { enabled: retireScratchReclaim, ...(retireReport ? { report: retireReport } : {}) } })
    .catch((err) => log.warn("runner retire scratch inspection threw", { error: errMessage(err) }));

  lifecyclePhase = "worker";
  await worker.run(controller.signal);
  const gate = await finishShutdown();
  // PRD #4208: only now, after every other shutdown writer has joined (run lanes, outbox,
  // recoveries, the shutdown barrier), recompute the content fingerprint and report the held
  // exclusion. It must finish by the barrier deadline, so it is skipped when too little of that
  // deadline remains and otherwise capped at 15 s (see hibernationFinalizeBudgetMs).
  if (hibernation) {
    const left = hibernationFinalizeBudgetMs(shutdownDeadlineAt, Date.now());
    if (left !== undefined) {
      let timer: NodeJS.Timeout | undefined;
      await Promise.race([
        hibernation.finalizeAtShutdown(),
        new Promise<void>((resolve) => { timer = setTimeout(resolve, left); }),
      ]).finally(() => clearTimeout(timer));
    }
  }
  lifecyclePhase = "stopped";
  log.info("uzi-agent stopped", {
    cause: shutdownSignal ? "signal" : "worker_returned",
    signal: shutdownSignal ?? null,
    exit_code: gate.exitCode,
    shutdown_result: gate.result,
  });
}

/**
 * Whether the hibernation lane supports exclusion (`laneSupported`): the DinD lane only (Docker
 * wired, not the isolated fetcher lane) holding the pod-epoch lock in a supported mode
 * (`ownershipMode` undefined = no epoch ownership). It does not decide whether the controller is
 * built or the capability advertised; that is `hibernationDockerScope`.
 */
export function hibernationParticipates(
  config: { dockerWiring: { dockerHost?: string }; fetcherUrl?: string; fetcherCaFile?: string },
  ownershipMode: string | undefined,
): boolean {
  return config.dockerWiring.dockerHost !== undefined && !(config.fetcherUrl && config.fetcherCaFile) &&
    ownershipMode !== undefined && ownershipMode !== "unsupported";
}

/**
 * The controller deps decision for mainBody: undefined when no controller is built (outside
 * Docker scope), else whether exclusion can run on this lane and that Docker storage is in scope.
 */
export function hibernationControllerWiring(
  config: { dockerWiring: { dockerHost?: string }; fetcherUrl?: string; fetcherCaFile?: string },
  env: NodeJS.ProcessEnv,
  ownershipMode: string | undefined,
): { laneSupported: boolean; dockerStorage: true } | undefined {
  if (!hibernationDockerScope(config, env)) return undefined;
  return { laneSupported: hibernationParticipates(config, ownershipMode), dockerStorage: true };
}

/**
 * Whether the worker's inventory scope includes Docker daemon storage: a daemon is wired or the
 * DinD sidecar is expected, outside the isolated fetcher lane. Such a worker always builds the
 * hibernation controller so it can name `dind_prune` uncovered (or answer `unsupported`).
 */
export function hibernationDockerScope(
  config: { dockerWiring: { dockerHost?: string }; fetcherUrl?: string; fetcherCaFile?: string },
  env: NodeJS.ProcessEnv = process.env,
): boolean {
  return (config.dockerWiring.dockerHost !== undefined || dockerSidecarExpected(env)) &&
    !(config.fetcherUrl && config.fetcherCaFile);
}

/**
 * Time the shutdown hibernation finalize may take: at most 15 s and never past the shutdown barrier
 * deadline `deadlineAt` (epoch ms; undefined = no barrier, full 15 s). Undefined when under 3 s
 * remain, so the finalize is skipped rather than overrunning the barrier.
 */
export function hibernationFinalizeBudgetMs(deadlineAt: number | undefined, nowMs: number): number | undefined {
  const left = deadlineAt === undefined ? 15_000 : Math.min(15_000, deadlineAt - nowMs);
  return left >= 3_000 ? left : undefined;
}

// PRD #1429 M6: only auto-run `main()` when this module is the process ENTRYPOINT
// (npm run start -> `tsx src/main.ts`, so process.argv[1] resolves to this exact
// file), never when it is merely IMPORTED — e.g. by an agent/test/*.test.ts that
// wants `buildRunExecutor` without paying for the full worker bootstrap
// (loadConfig/resolveDockerWiring/probeCodexRuntime/worker.run(), none of which a
// unit test can satisfy). Production is unaffected: `npm run start`/`tsx
// src/main.ts` always sets argv[1] to this file, so the guard is true there.
const isEntrypoint = (() => {
  try {
    return process.argv[1] !== undefined && fileURLToPath(import.meta.url) === path.resolve(process.argv[1]);
  } catch {
    return false;
  }
})();

if (isEntrypoint) {
  main().catch((err) => {
    // Last-resort handler: config errors and unexpected fatals land here.
    const message = errMessage(err);
    if (fatalLog) {
      // Route through the logger so any registered secret is scrubbed.
      fatalLog.error("fatal", { error: message, cause: "exception", phase: lifecyclePhase, exit_code: 1 });
    } else {
      // Logger not up yet — config load failed before any secret was registered
      // (loadConfig errors carry only env key names / duration values, never the
      // token), so a raw line is safe here.
      process.stderr.write(JSON.stringify({ level: "error", msg: "fatal", error: message,
        cause: "exception", phase: lifecyclePhase, exit_code: 1 }) + "\n");
    }
    // Unsettled owned filesystem work can keep the event loop alive. Terminate
    // with EX still held; only process exit releases epoch ownership in this case.
    if (err instanceof PodEpochSettlementError) process.exit(1);
    process.exitCode = 1;
  });
}
