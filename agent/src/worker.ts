import { CODEX_PROVIDER_OPERATOR_EVAL_CAPABILITY, EvalOutputGuardError } from "./eval-output-guard.js";
import { EVAL_GRADE_PAIRWISE_CAPABILITY, EVAL_GRADE_PROVIDER_CAPABILITY } from "./eval-grade-contract.js";
import { policyOwnershipGeneration } from "./policy-resolve.js";
import { freshResumeCapabilities } from "./fresh-resume.js";
import { TASK_CHECKPOINT_COORDINATES_CAPABILITY } from "./checkpoint-coordinates.js";
import type { WorkerClient } from "./client.js";
import { RequestError } from "./client.js";
import { CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY, CLAUDE_PROVIDER_ISOLATED_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, CODEX_PROVIDER_CAPABILITY, CODEX_PROVIDER_CHECKER_CAPABILITY, CODEX_PROVIDER_JUDGE_CAPABILITY, CODEX_PROVIDER_OPERATOR_CAPABILITY, PROVIDER_MODEL_EFFORT_CAPABILITY } from "./provider-binding.js";
import { RUN_ENV_CAPABILITY, RUN_ENV_V2_CAPABILITY } from "./run-env-claim.js";
import { TerminalRejectionCoordinator } from "./terminal-rejections.js";
import { replaySegment } from "./batcher.js";
import type { Outbox, PendingFinalize } from "./outbox.js";
import type { RunRunner } from "./runner.js";
import type { ChatRunner } from "./chat-runner.js";
import type { JudgeRunner } from "./judge-runner.js";
import type { JobRunner } from "./job-runner.js";
import type { ReviewRunner } from "./review-runner.js";
import type { CrossCheckRunner } from "./cross-check-runner.js";
import type { IsolatedRunner } from "./isolated-runner.js";
import type { Logger } from "./log.js";
import type { Config } from "./config.js";
import { CLAUDE_PHASE_MODELS_CAPABILITY, CODEX_PHASE_MODELS_CAPABILITY } from "./lead-config-report.js";
import type { ActiveSnapshot, ClaimResponse, OutboxHeartbeatEntry, PublicationResumeEntry, StateAck, StateRequest, WorkerStats } from "./protocol.js";
import type { ActiveRunRegistry } from "./active-run-registry.js";
import type { DindPruneController, DindPruneGate } from "./dind-prune.js";
import type { DindMaintenanceController } from "./dind-maintenance.js";
import type { HibernationCachePruneController } from "./hibernation-cache-prune.js";
import { makeTerminalOutboxDeps, resolvePendingTerminal, type SendTerminalState } from "./terminal-resolve.js";
import { dataVolumeUsedFraction, StatsCollector } from "./stats.js";
import type { DiskPressureController } from "./disk-reclaim.js";
import type { RunDiskSampler } from "./run-disk.js";
import { uidSplitActive } from "./runner-uid.js";
import { errMessage, sleep } from "./util.js";
import { toolchainPreflight, type PreflightResult } from "./toolchain-preflight.js";
import { memoryLauncherPreflight, type MemoryLauncherPreflightResult } from "./claude-command/preflight.js";
import { CODEX_COMPLETION_INTERLOCK_CAPABILITY, CODEX_CUSTOM_MODEL_CAPABILITY, CODEX_HARNESS_CAPABILITY, CODEX_RUNTIME_V2_CAPABILITY, CODEX_RUNTIME_V3_CAPABILITY, CODEX_RUNTIME_V4_CAPABILITY } from "./codex/codex-runtime-probe.js";
import { residueQuarantine } from "./residue-quarantine.js";
import type { WorkerMemoryRuntime } from "./worker-memory-runtime.js";
import { reportProofTiming } from "./report-proof-timing.js";
import { asWriter, asWriterWhenOpen, hibernationWriters, type HibernationInventoryController } from "./hibernation-inventory.js";

class UnsupportedMemoryAPI extends Error {}

/** PRD #1906 M4: the protocol capability proving this image runs the isolated research lane
 *  (the IsolatedRunner, the fetch tool and the fixed tool set). The api's dedicated claim
 *  clause (M5) hands a profile-bound run only to a worker advertising it. */
export const ISOLATED_FETCH_CAPABILITY = "isolated_fetch_v1";

/** PRD #1976: the protocol capability proving this image runs a profile-bound JOB on the lane
 *  (the JobRunner's lane mode: fetch tool, result tool, input downloads and output uploads under
 *  the isolated surface). Advertised under exactly the isolated_fetch_v1 condition; the api sends
 *  a job claim carrying `isolated_fetch` only to a worker advertising it. */
export const ISOLATED_JOB_CAPABILITY = "isolated_job_v1";

/** issue #1582 M2: default re-sweep interval of the ancestry-settlement journal. */
const SETTLEMENT_SWEEP_MS = 5 * 60_000;

// Process-wide quarantine: even an authority call that ignores cancellation occupies its slot
// and exact key until settlement. Rejections are handled by both tracking and the bounded waiter.
const finalizeAuthorities = new Map<string, Promise<unknown>>();
type FinalizeCandidate = { entry: PendingFinalize; identity: Readonly<object> };
type FinalizeRetry = { entry: PendingFinalize; identity: Readonly<object>; logId: number; failures: number; nextEligible: number };
const finalizeKey = (entry: PendingFinalize): string => `${entry.run_id}:${entry.claim_generation}`;

/** Bound a wait without granting authority to a late result. Always remove the abort listener. */
async function waitForFinalize<T>(promise: Promise<T>, signal: AbortSignal): Promise<T> {
  if (signal.aborted) throw signal.reason;
  let aborted!: () => void;
  const cancellation = new Promise<never>((_, reject) => {
    aborted = () => reject(signal.reason);
    signal.addEventListener("abort", aborted, { once: true });
  });
  try {
    return await Promise.race([promise, cancellation]);
  } finally {
    signal.removeEventListener("abort", aborted);
  }
}

/**
 * Outbound-only worker loop (a daemon model): register once, heartbeat on
 * an interval, and poll for claims. No inbound ports.
 *
 * TWO independent, CONCURRENT claim lanes (PRD #39 Decision 4): the RUN lane
 * executes up to WORKER_MAX_CONCURRENT_RUNS issue/ci_fix runs at once, bounded by a
 * slot semaphore (PRD #42 Decision 1 — default cap 1, i.e. the pre-#42 serial
 * behavior), and the CHAT lane polls the disjoint `?lane=chat` queue at
 * WORKER_CHAT_POLL_MS and runs up to WORKER_CHAT_SESSIONS chat sessions alongside
 * the run slots. The two caps are deliberately distinct knobs (run lane vs chat
 * lane). The shared collaborators are audited for this concurrency (see
 * chatClaimLoop; the per-run executor/HOME isolation is PRD #42 M1).
 */
export class Worker {
  constructor(
    private readonly config: Config,
    private readonly client: WorkerClient,
    private readonly runner: RunRunner,
    private readonly chatRunner: ChatRunner,
    private readonly judgeRunner: JudgeRunner,
    private readonly reviewRunner: ReviewRunner,
    private readonly log: Logger,
    // PRD #92 M3: the boot toolchain preflight, injectable so the concurrency/semaphore
    // unit tests (which run on a non-image host with no `/opt/uzi-toolchain`) can pass a
    // stub; production uses the real check against the runner PATH.
    private readonly preflight: () => PreflightResult = () => toolchainPreflight(process.env),
    // PRD #1391 M2: the worker-owned message outbox (main.ts builds + inits it before
    // constructing the worker). The per-worker drainer replays every run's spilled
    // segments over the messages route on each successful heartbeat and once on boot,
    // and re-arms each run's live batcher (via `rearm`) once its segments retire.
    // Undefined only in the concurrency/semaphore unit tests that never spill.
    private readonly outbox?: Outbox,
    // PRD #1391 M2: the shared re-arm registry — runId → the live batcher's `rearm()`.
    // A RunRunner/ChatRunner registers its batcher here while it holds pending
    // segments; the drainer calls the hook once the run's segments retire so the live
    // batcher returns its flush target to the network.
    private readonly rearm?: Map<string, () => void>,
    // PRD #1390 M2a: the shared active-run registry the run lane + judge/review runners
    // write as they start/transition/finish. The worker READS it to build the
    // ActiveSnapshot that rides every heartbeat and run-lane claim. Undefined in the
    // concurrency/semaphore unit tests that never negotiate the feature — buildActiveSnapshot
    // then returns undefined and no snapshot is ever sent.
    private readonly activeRuns?: ActiveRunRegistry,
    // issue #1582 M2: the interval (ms) of the ancestry-settlement re-sweep. Test seam; production
    // uses the 5-minute default.
    private readonly settlementSweepMs: number = SETTLEMENT_SWEEP_MS,
    // issue #1759 M3: the DinD prune controller, present only on a docker worker with
    // UZI_DIND_PRUNE_ENABLED=true (createDindPrune). Its gate pauses BOTH claim loops while
    // a prune holds it; the heartbeat feeds it the custody flag; run() starts its loop.
    // Issue #3891: that loop also runs the optional anonymous-volume leg, and issue #4291's
    // BuildKit regular-cache leg; both ignore idleness and custody and never hold the gate.
    private readonly dindPrune?: DindPruneController,
    // PRD #1809 D5/D7: the disk-pressure controller, present when UZI_DISK_RECLAIM or
    // UZI_DISK_ADMISSION is on. The heartbeat feeds it each data-volume sample, the run lane
    // asks it before every claim, and run() starts its periodic reclaim loop.
    private readonly diskPressure?: DiskPressureController,
    // PRD #1809 D8: the background per-run HOME measure. The heartbeat attaches its latest
    // finished sample as `stats.run_disk` and never waits on it.
    private readonly runDisk?: RunDiskSampler,
    // issue #1863: builds the heartbeat's stats collector for the worker's data dir. Test seam
    // only: a test injects a collector whose `processRss` is stubbed, because the default RSS
    // read (process.memoryUsage) reads the proc filesystem, which a Landlock-confined test
    // sandbox denies. Production uses the default.
    private readonly newStatsCollector: (dataDir: string) => StatsCollector = (dataDir) =>
      new StatsCollector({ dataDir }),
    // PRD #1906 M4: the slim runner for a profile-bound research claim (`isolated_fetch`).
    // Undefined only in tests that never see one; an isolated claim then fails closed here
    // (see executeIsolated), never falling through to the RunRunner.
    private readonly isolatedRunner?: IsolatedRunner,
    // PRD #1908 M4: the repo-less `job` run lane's runner. Trailing so no existing positional
    // caller moves. The default rejects a job claim instead of running it (the rejection is only logged as a warning by the claim loop, the run is not reported failed): production
    // (main.ts) always passes the real runner, and the api only routes a job to a worker that
    // advertised job_runner_v1, which this image advertises unconditionally (main.ts always wires the real runner; a Worker built without one, as in tests, rejects the claim).
    private readonly jobRunner: Pick<JobRunner, "execute"> = {
      execute: () => Promise.reject(new Error("no job runner wired")),
    },
    private readonly dindMaintenance?: DindMaintenanceController,
    private readonly terminalRejections?: TerminalRejectionCoordinator,
    private readonly crossCheckRunner?: Pick<CrossCheckRunner, "execute"> & Partial<Pick<CrossCheckRunner, "snapshotBootCodeSnapshots" | "cleanupBootCodeSnapshots">>,
    // issue #1786: the shared claim gate, injected unconditionally (main.ts builds it for every
    // worker). All three claim lanes use it even when no DinD controller exists, so the operator
    // retained-source channel can close them. Falls back to a controller's gate only when none
    // is injected (older callers and tests).
    private readonly claimGate?: DindPruneGate,
    // issue #1786: the operator retained-source channel (a local 0600 Unix socket). `serve` is
    // started alongside the claim loops and settles after the signal aborts and the socket is closed.
    private readonly retainedSource?: { serve(signal: AbortSignal): Promise<void> },
    private readonly memory?: Pick<WorkerMemoryRuntime, "run" | "stop">,
    // issue #2471 M1: the guarded-command launcher preflight, run only when the memory guard is
    // enabled. Injectable so tests need no supervisor; production launches the real probe.
    private readonly launcherPreflight: () => Promise<MemoryLauncherPreflightResult> = () => memoryLauncherPreflight(),
    // PRD #4206: the hibernation cache prune; present only with Docker wiring and the prune flag on.
    private readonly hibernationPrune?: HibernationCachePruneController,
    // PRD #4208 M1: present only on the DinD lane with epoch participation. Its presence is what
    // advertises `hibernation_inventory_v1`; its heartbeat report and member handling live here.
    private readonly hibernation?: HibernationInventoryController,
    private readonly executeEvalGrade?: (claim: ClaimResponse, signal: AbortSignal) => Promise<void>,
  ) {
    // Existing constructor callers with a real outbox/client also reconcile after restart.
    if (!this.terminalRejections && outbox && typeof client.reportTerminalRejections === "function" &&
        typeof client.getTerminalRejectionCustody === "function" && typeof client.hasFeature === "function") {
      this.terminalRejections = new TerminalRejectionCoordinator(outbox, client, log, undefined,
        (runId) => this.admittedRunIds.has(runId) || (activeRuns?.has(runId) ?? false) ||
          (typeof runner.isExecuting === "function" && runner.isExecuting(runId)));
    }
  }

  private readonly admittedRunIds = new Map<string, number>();

  /** The run lane's in-flight executions (issue #1759: a field so {@link isIdle} can read it). */
  private readonly runActive = new Set<Promise<void>>();
  /** The chat lane's in-flight sessions (same reason). */
  private readonly chatActive = new Set<Promise<void>>();
  /** Cross-check executions consume only their dedicated lane's slots. */
  private readonly crossCheckActive = new Set<Promise<void>>();

  /**
   * issue #1759 M3: true only when this worker executes nothing: no run-lane execution
   * (issue/ci_fix/judge/review), no chat or cross-check session, and no entry in the active-run
   * registry (when wired). The DinD prune requires it while holding the claim gate.
   */
  isIdle(): boolean {
    return this.runActive.size === 0 && this.chatActive.size === 0 &&
      this.crossCheckActive.size === 0 && (this.activeRuns?.size ?? 0) === 0;
  }

  /** PRD #1391 M2: single-flight guard — never two outbox drains at once (a heartbeat
   *  tick must not start a drain while the boot drain, or a prior tick's drain, is
   *  still running). */
  private draining = false;

  /** Issue #1512: single-flight guard for {@link sweepPendingTerminals}, like `draining`. */
  private sweepingTerminals = false;
  private policyOwnershipCursor = 0;
  private sweepingFinalizes = false;
  // Only the exact 256-or-fewer wire offers accepted in this worker lifetime gain handoff.
  // Keep identities even while a terminal hides the record; replacements never inherit them.
  private readonly acceptedFinalizes = new Map<string, Readonly<object>>();
  private finalizeRegistrationAccepted = false;
  private finalizeAttemptSequence = 0;
  private readonly finalizeAttempts = new Map<string, { entry: PendingFinalize; identity: Readonly<object>; sequence: number }>();
  private readonly finalizeRetries = new Map<string, FinalizeRetry>();
  private finalizeRecordSequence = 0;

  private logFinalizeRetry(entry: PendingFinalize, state: FinalizeRetry, transition: string): void {
    this.log.info("outbox: finalize retry state changed", {
      run_id: entry.run_id, claim_generation: entry.claim_generation,
      record_identity: state.logId, attempt_count: state.failures,
      next_eligible_time: state.nextEligible, transition,
    });
  }

  /** Independent heartbeat retry: at most 16 checks/deletions, five seconds per pass and one
   * second per candidate (authority and queued deletion). A failed candidate never blocks its siblings. Enumeration is
   * uncapped; least recently attempted exact keys rotate past held old generations. Accepted
   * registration alone attempts its frozen count in waves of 16 within the same pass deadline;
   * its lower-original authority expires on return and is never added to acceptedFinalizes. */
  private async sweepPendingFinalizes(signal?: AbortSignal, frozen?: readonly FinalizeCandidate[],
    registrationLower?: ReadonlySet<Readonly<object>>): Promise<void> {
    const outbox = this.outbox;
    if (this.sweepingFinalizes || signal?.aborted || !outbox ||
        typeof outbox.listPendingFinalizeGenerations !== "function" ||
        typeof outbox.retireFinalizeIfEligible !== "function" ||
        typeof outbox.finalizeRecordIdentity !== "function" ||
        typeof this.runner.recoveryInventoryPending !== "function") return;
    this.sweepingFinalizes = true;
    const pass = new AbortController();
    const passMs = reportProofTiming.finalizePassMs();
    const deadline = Date.now() + passMs;
    const abort = () => pass.abort(signal?.reason);
    signal?.addEventListener("abort", abort, { once: true });
    const timer = setTimeout(() => pass.abort(new Error("finalize pass deadline")), passMs);
    try {
      // Hidden terminal records and records outside a frozen registration batch still own
      // their history. Only disappearance or a different authenticated identity resets it.
      const present = new Map(outbox.listPendingFinalizeGenerations(true).flatMap(entry => {
        const identity = outbox.finalizeRecordIdentity(entry.run_id, entry.claim_generation);
        return identity ? [[finalizeKey(entry), { entry, identity }] as const] : [];
      }));
      for (const [key, attempt] of this.finalizeAttempts) {
        if (outbox.finalizeRecordIdentity(attempt.entry.run_id, attempt.entry.claim_generation) !== attempt.identity)
          this.finalizeAttempts.delete(key);
      }
      for (const [key, state] of this.finalizeRetries) {
        const current = outbox.finalizeRecordIdentity(state.entry.run_id, state.entry.claim_generation);
        if (current !== state.identity) {
          this.logFinalizeRetry(state.entry, state,
            current ? "replaced" : "removed");
          this.finalizeRetries.delete(key);
        }
      }
      const candidates = frozen ?? this.captureFinalizes();
      const entries = candidates.map(candidate => candidate.entry);
      const identities = new Map(candidates.map(candidate => [finalizeKey(candidate.entry), candidate.identity]));
      entries.sort((a, b) =>
        (this.finalizeAttempts.get(finalizeKey(a))?.sequence ?? 0) - (this.finalizeAttempts.get(finalizeKey(b))?.sequence ?? 0) ||
        (a.run_id < b.run_id ? -1 : a.run_id > b.run_id ? 1 : 0) ||
        a.claim_generation - b.claim_generation);
      const tasks: Promise<void>[] = [];
      for (const entry of entries) {
        const key = finalizeKey(entry);
        const identity = identities.get(key)!;
        if (present.get(key)?.identity !== identity) continue;
        const retry = this.finalizeRetries.get(key);
        // Cooling candidates consume no attempt, authority slot, or predicate query.
        if (retry && Date.now() < retry.nextEligible) continue;
        if (tasks.length >= 16) {
          if (!registrationLower) break;
          await Promise.all(tasks);
          tasks.length = 0;
        }
        if (finalizeAuthorities.size >= 16 || pass.signal.aborted ||
            Date.now() >= deadline) break;
        if (finalizeAuthorities.has(key)) continue;
        try {
          if (this.isFinalizeRunLive(entry.run_id)) continue;
          // A registration wave may outlive this identity; stale candidates own no retry or fairness state.
          if (outbox.finalizeRecordIdentity(entry.run_id, entry.claim_generation) !== identity) continue;
          this.finalizeAttempts.set(key, { entry, identity, sequence: ++this.finalizeAttemptSequence });
          const state = retry ?? { entry, identity, logId: ++this.finalizeRecordSequence, failures: 0, nextEligible: 0 };
          if (!retry) {
            this.finalizeRetries.set(key, state);
            this.logFinalizeRetry(entry, state, "created");
          }
          tasks.push(this.retryPendingFinalize(outbox, entry, key, identity, pass.signal, deadline,
            state, signal, registrationLower?.has(identity) ?? false));
        } catch (err) {
          this.log.warn("outbox: finalize candidate retained after live fence error", {
            run_id: entry.run_id, claim_generation: entry.claim_generation, error: errMessage(err),
          });
        }
      }
      await Promise.all(tasks);
    } finally {
      clearTimeout(timer);
      signal?.removeEventListener("abort", abort);
      this.sweepingFinalizes = false;
    }
  }

  private isFinalizeRunLive(runId: string): boolean {
    return this.admittedRunIds.has(runId) || (this.activeRuns?.has(runId) ?? false) ||
      (typeof this.runner.isExecuting === "function" && this.runner.isExecuting(runId));
  }

  private captureFinalizes(runId?: string, through?: number): FinalizeCandidate[] {
    const outbox = this.outbox;
    if (!outbox || typeof outbox.finalizeRecordIdentity !== "function") return [];
    return outbox.listPendingFinalizeGenerations(runId !== undefined)
      .filter(entry => runId === undefined || (entry.run_id === runId && entry.claim_generation <= through!))
      .flatMap(entry => {
        const identity = outbox.finalizeRecordIdentity(entry.run_id, entry.claim_generation);
        return identity ? [{ entry, identity }] : [];
      });
  }

  private async hasFinalizeAuthority(entry: PendingFinalize, identity: Readonly<object>, registrationLower: boolean,
    step: (operation: string) => void, outbox?: Outbox): Promise<"cached" | "fresh" | false> {
    step("recovery-inventory pending");
    if (await this.runner.recoveryInventoryPending(entry.run_id, entry.claim_generation) !== false) return false;
    // Issue #5162: a held unjournaled selection for this generation makes the cached acceptance insufficient;
    // only a fresh terminal ownership read can settle it.
    const selectionHeld = outbox?.hasUnjournaledSelection?.(entry.run_id, entry.claim_generation) === true;
    if (!selectionHeld && (registrationLower || this.acceptedFinalizes.get(finalizeKey(entry)) === identity)) return "cached";
    step("ownership lookup");
    const ownership: unknown = await this.client.getRunOwnership(entry.run_id);
    if (!ownership || typeof ownership !== "object") return false;
    const proof = ownership as { status?: unknown; claim_generation?: unknown; inventory_guarded?: unknown };
    return (proof.status === "completed" || proof.status === "failed" || proof.status === "cancelled") &&
      typeof proof.claim_generation === "number" && Number.isSafeInteger(proof.claim_generation) &&
      proof.claim_generation >= 0 && proof.claim_generation >= entry.claim_generation &&
      (proof.inventory_guarded === undefined || typeof proof.inventory_guarded === "boolean") ? "fresh" : false;
  }

  private async retryPendingFinalize(
    outbox: Outbox, entry: PendingFinalize, key: string, identity: Readonly<object>, signal: AbortSignal, deadline: number,
    state: FinalizeRetry, shutdownSignal?: AbortSignal, registrationLower = false,
  ): Promise<void> {
    const authorityWait = new AbortController();
    const abort = () => authorityWait.abort(signal.reason);
    signal.addEventListener("abort", abort, { once: true });
    const attemptStarted = Date.now();
    let operation = "completion-retirement capture";
    let stepStarted = attemptStarted;
    const step = (next: string) => { operation = next; stepStarted = Date.now(); };
    let authorityDeadline: Readonly<{
      authority_step: string; authority_step_elapsed_ms: number; authority_attempt_elapsed_ms: number;
    }> | undefined;
    const timer = setTimeout(() => {
      if (authorityWait.signal.aborted) return;
      // Snapshot before abort: late progress in the quarantined authority cannot rewrite expiry.
      const expired = Date.now();
      authorityDeadline = Object.freeze({
        authority_step: operation, authority_step_elapsed_ms: expired - stepStarted,
        authority_attempt_elapsed_ms: expired - attemptStarted,
      });
      authorityWait.abort(new Error("finalize authority deadline"));
    }, reportProofTiming.finalizeAuthorityMs());
    try {
      const incarnation = this.client.capturePublicationCompletionRetirement?.();
      // Install quarantine before invoking the predicate, including synchronously throwing doubles.
      const authority = Promise.resolve().then(async () => {
        const reportEligible = () => !signal.aborted && !authorityWait.signal.aborted && Date.now() < deadline &&
          !this.admittedRunIds.has(entry.run_id) && !(this.activeRuns?.has(entry.run_id) ?? false);
        const retireWithExistingAuthority = async (): Promise<boolean> => {
          if (outbox.finalizeRecordIdentity(entry.run_id, entry.claim_generation) !== identity ||
              !reportEligible()) return false;
          const provenance = await this.hasFinalizeAuthority(entry, identity, registrationLower, step, outbox);
          if (provenance === false) return false;
          const eligible = () => reportEligible() && !this.isFinalizeRunLive(entry.run_id);
          if (!eligible()) return false;
          step("queued conditional deletion");
          // Issue #5162: a selection installed after a cached check is refused at the unlink; only a fresh
          // terminal ownership read settles it.
          const retired = await outbox.retireFinalizeIfEligible(
            entry.run_id, entry.claim_generation, eligible, authorityWait.signal, identity, false, undefined,
            { selectionSettled: () => provenance === "fresh" });
          if (retired === true && incarnation && eligible()) {
            step("completion notification");
            await this.runner.notifyPublicationCompletionRetired(entry.run_id, entry.claim_generation, incarnation);
          }
          return retired;
        };
        // Prefer the existing exact covering ACK clause before spending its deadline
        // on an archive-only proof. Ownership, identity and live fences still apply.
        if (typeof this.runner.recoveryFinalAcknowledged === "function" && reportEligible() &&
            (step("final-ACK check"), await this.runner.recoveryFinalAcknowledged(entry.run_id, entry.claim_generation)) === true &&
            await retireWithExistingAuthority()) return true;
        if (typeof this.runner.retireRecoveryReport === "function" && reportEligible()) {
          step("recovery-report retirement");
          const retired = await this.runner.retireRecoveryReport(entry.run_id, entry.claim_generation, {
            expectedIdentity: identity, signal: authorityWait.signal, deadline, eligible: reportEligible,
          }, "finalize", outbox);
          if (retired.retired) {
            if (retired.authority === "acknowledged_final_report_only") return true;
            if (incarnation && reportEligible() && !this.isFinalizeRunLive(entry.run_id)) {
              step("completion notification");
              await this.runner.notifyPublicationCompletionRetired(entry.run_id, entry.claim_generation, incarnation);
            }
            return true;
          }
        }
        return retireWithExistingAuthority();
      });
      finalizeAuthorities.set(key, authority);
      const settled = () => {
        if (finalizeAuthorities.get(key) === authority) finalizeAuthorities.delete(key);
      };
      void authority.then(settled, settled);
      const retired = await waitForFinalize(authority, authorityWait.signal);
      if (retired === true) {
        if (this.finalizeRetries.get(key) === state) {
          this.finalizeRetries.delete(key);
          this.finalizeAttempts.delete(key);
          this.logFinalizeRetry(entry, state, "retired");
        }
        return;
      }
    } catch (err) {
      this.log.warn("outbox: finalize retry retained a generation", {
        run_id: entry.run_id, claim_generation: entry.claim_generation, error: errMessage(err),
        ...authorityDeadline,
      });
    } finally {
      clearTimeout(timer);
      signal.removeEventListener("abort", abort);
    }
    // Only the bounded waiter records failure. The quarantined promise's late settlement
    // cannot count twice or restore state for an identity removed/replaced in the meantime.
    if (!shutdownSignal?.aborted && this.finalizeRetries.get(key) === state &&
        outbox.finalizeRecordIdentity(entry.run_id, entry.claim_generation) === identity) {
      state.failures++;
      // Cap the exponent before arithmetic, then the base before downward uniform jitter.
      const base = Math.min(15_000 * 2 ** Math.min(state.failures - 1, 6), 600_000);
      state.nextEligible = Date.now() + base * (0.8 + 0.2 * Math.random());
      this.logFinalizeRetry(entry, state, "failed");
    }
  }

  private running: Promise<void> | undefined;
  private stopping: Promise<void> | undefined;

  /** Synchronous authority revocation, followed by the monitor's bounded join. */
  shutdownMemory(): Promise<void> {
    return this.stopping ??= this.memory?.stop() ?? Promise.resolve();
  }

  run(signal: AbortSignal): Promise<void> {
    return this.running ??= this.runOnce(signal);
  }

  private async runOnce(signal: AbortSignal): Promise<void> {
    const controller = new AbortController();
    const abort = () => { void this.shutdownMemory(); controller.abort(); };
    signal.addEventListener("abort", abort, { once: true });
    let sampler: Promise<void> | undefined;
    try {
      if (signal.aborted || this.stopping) { abort(); return; }
      if (this.config.memoryGuard?.enabled && !this.memory) {
        throw new Error("enabled memory guard requires a worker runtime");
      }
      sampler = this.memory?.run();
      // Fatal sampler failure uses the worker-wide shutdown authority, unlike a
      // one-tree pressure intervention. Revoke memory authority before cancelling
      // executions, then stop the loops so their drains can join the unwinding runs.
      // The original sampler error is joined below.
      void sampler?.catch(() => {
        void this.shutdownMemory();
        this.runner.shutdown();
        this.isolatedRunner?.shutdown();
        controller.abort();
      });
      await this.runLifecycle(controller);
    } finally {
      abort();
      signal.removeEventListener("abort", abort);
      await this.shutdownMemory();
      await sampler;
    }
  }

  private async runLifecycle(controller: AbortController): Promise<void> {
    const signal = controller.signal;
    const tasks: Promise<void>[] = [];
    let recoveryDrain: Promise<void> | undefined;
    const stopRecoveries = () => {
      if (!recoveryDrain && typeof this.runner.shutdownRecoveries === "function") {
        tasks.push(recoveryDrain = this.runner.shutdownRecoveries());
      }
    };
    // Abort can arrive while Promise.all(tasks) is still joining a loop child.
    signal.addEventListener("abort", stopRecoveries, { once: true });
    try {
      // PRD #92 M3 — fail-loud boot toolchain preflight, BEFORE the register retry loop.
      // A worker whose `/nix` store is missing the baked go/python3/gcc/pip/openssl (a stale seed
      // after an image roll — see PRD #92 root cause) must FAIL REGISTRATION visibly, not
      // retry forever (the toolchain won't appear by retrying) or emit silent 127s to
      // subagents mid-run. THROW so it propagates to main.ts's fatal handler (exit 1) and
      // the pod surfaces the error to an operator — do NOT swallow it into registerWithRetry.
      const pf = this.preflight();
      if (!pf.ok) {
        this.log.error("toolchain preflight FAILED — refusing to register", {
          missing: pf.missing,
          likely_cause:
            "the baked worker toolchain is missing from the runner PATH — most likely a stale /nix seed after an image roll (PRD #92): the seed init container tars /nix into the PVC once, so a rolled image does not re-seed an existing worker",
        });
        throw new Error(
          `toolchain preflight failed: missing ${pf.missing.join(", ")} — baked worker toolchain not on the runner PATH (likely a stale /nix seed after an image roll; see PRD #92)`,
        );
      }
      // issue #2471 M1: with the memory guard enabled, guarded Claude commands run under the
      // immutable supervisor at the runner uid. A worker that cannot start it (or whose profile the
      // supervisor refuses) must fail registration visibly, like the toolchain refusal above: throw
      // to main.ts's fatal handler, no register, no retry. A guard-enabled worker that runs only Codex is
      // refused too: the probe cannot tell which harness a later claim will use.
      if (this.config.memoryGuard?.enabled) {
        const launcher = await this.launcherPreflight();
        if (!launcher.ok) {
          this.log.error("memory guard launcher preflight FAILED — refusing to register", { reason: launcher.reason });
          throw new Error(`memory guard launcher preflight failed: ${launcher.reason}`);
        }
      }
      // issue #1742 D4(a): snapshot the previous process's recovery records BEFORE register, so the
      // restart sweep below provably excludes any record a live flight of this process writes later.
      // A runner stub without the method (older test doubles) simply has nothing to snapshot.
      const bootRecoveries =
        typeof this.runner.snapshotBootRecoveries === "function" ? await this.runner.snapshotBootRecoveries() : [];
      let bootCodeSnapshots: Awaited<ReturnType<CrossCheckRunner["snapshotBootCodeSnapshots"]>> = [];
      try {
        bootCodeSnapshots = structuredClone(await this.crossCheckRunner?.snapshotBootCodeSnapshots?.(signal) ?? []);
      } catch {
        this.log.warn("code snapshot boot discovery failed; snapshots retained");
      }
      let heartbeat = Promise.resolve();
      let rejections = Promise.resolve();
      let registered = false;
      await this.registerWithRetry(signal, (workerId) => {
        if (registered) return;
        registered = true;
        // Start before finalize retirement or any other post-registration await.
        heartbeat = this.heartbeatLoop(signal);
        rejections = this.terminalRejections?.loop(workerId, signal) ?? Promise.resolve();
        tasks.push(heartbeat, rejections);
      });
      if (signal.aborted) {
        await Promise.all([heartbeat, rejections]);
        return;
      }
      // PRD #1296 M3 (D3/D5) — after registering (so the worker is authenticated), re-drive
      // any durable-recovery capture the previous life left journaled: re-upload the exact
      // journaled bundle bytes with NO forge PAT. Fire-and-forget and fully swallowed — a
      // resume failure must never block the claim loops, and the source stays protected by
      // the journal + the server custody hold regardless.
      void asWriterWhenOpen("recovery_resume", () => this.runner.resumePendingRecoveries(signal, bootRecoveries), signal).catch((err) => {
        this.log.warn("recovery: restart resume sweep failed", { error: errMessage(err) });
      });
      // PRD #1391 M2: admit any spill tail a crash may have lost, then drain the outbox
      // once in the background. On boot, for each run whose `spilled_unclean` flag was set
      // at init, log ONCE that an unflushed tail MAY have been lost — naming NO span and
      // NO count, because nothing durable can size it (the crash-before-range-flush
      // admitted-loss log). Then a boot drain replays any pending segments without waiting
      // for the first heartbeat. Fire-and-forget and fully swallowed — a drain must never
      // block the claim loops.
      if (this.outbox) {
        for (const runId of this.outbox.uncleanRuns()) {
          this.log.warn(
            "outbox: a run was spilling when the worker last stopped; an unflushed tail may have been lost",
            { run_id: runId },
          );
        }
        void this.drainOutbox(signal).catch((err) => {
          this.log.warn("outbox boot drain failed", { error: errMessage(err) });
        });
      }
      // PRD #1391 Run B M4 (D7/SC3) — the boot claim gate. START THE HEARTBEAT LOOP FIRST, before the
      // pending-terminal replay, so a pending run's terminal_pending lease keeps refreshing throughout
      // (a lease that lapsed mid-replay would let a sibling reclaim it). Then RESOLVE every pending
      // terminal journal (send, retire, or leave it listed) BEFORE the claim loops start — this is the
      // correctness gate with NO time bound: no run-lane run may claim while an unleased pending outcome
      // exists. The claim loops themselves additionally stay closed while the pending set exceeds the
      // cap (`pending_overflow`, checked each iteration in claimLoop), and message drain stays in the
      // background above. The heartbeat promise is created once and awaited alongside the claim loops.
      await asWriterWhenOpen("boot_terminals", () => this.resolveBootTerminals(signal), signal);
      try {
        await asWriterWhenOpen("boot_terminals",
          async () => { await this.crossCheckRunner?.cleanupBootCodeSnapshots?.(bootCodeSnapshots, signal); }, signal);
      } catch {
        this.log.warn("code snapshot boot cleanup failed; snapshots retained");
      }
      // issue #1582 M2: ONLY after the boot pending-terminal gate, start the ancestry-settlement loop
      // alongside the claim loops (it never gates them): an immediate sweep of every due
      // `pending_settle` record, then a re-sweep on a timer until abort. No forge credential needed.
      const settlement = this.settlementLoop(signal);
      // All three claim lanes join the already-running heartbeat until abort.
      // issue #1759 M3: the DinD prune loop, only when enabled (createDindPrune returned a
      // controller). Its loop never throws.
      const dindPrune = this.dindPrune ? this.dindPrune.loop(signal) : Promise.resolve();
      const dindMaintenance = this.dindMaintenance?.loop(signal) ?? Promise.resolve();
      const hibernationPrune = this.hibernationPrune?.loop(signal, async (report) => {
        // Shutdown best effort: one last heartbeat carrying the in-flight step as unknown.
        await this.client.heartbeat(undefined, undefined, undefined, undefined, undefined, undefined, report);
      }) ?? Promise.resolve();
      // PRD #1809 D7: the periodic disk reclaim, only when enabled. Its loop never throws.
      const diskReclaim = this.diskPressure ? this.diskPressure.loop(signal) : Promise.resolve();
      // The retained-source channel joins the same abort and shutdown lifecycle as claim loops.
      const retainedSource = this.retainedSource?.serve(signal).catch((err) => {
        this.log.warn("retained-source channel stopped", { error: errMessage(err) });
      }) ?? Promise.resolve();
      tasks.push(settlement, dindPrune, dindMaintenance, hibernationPrune, diskReclaim, retainedSource, this.claimLoop(signal), this.chatClaimLoop(signal), this.crossCheckClaimLoop(signal));
      await Promise.all(tasks);
    } finally {
      // Boot/registration failures also stop and join loops already started.
      void this.shutdownMemory();
      controller.abort();
      stopRecoveries();
      signal.removeEventListener("abort", stopRecoveries);
      await Promise.allSettled(tasks);
    }
  }

  /** issue #1582 M2: sweep the settlement journal now, then every `settlementSweepMs` until the
   *  signal aborts. The signal reaches the in-flight settle call and the sleep, so an abort stops the
   *  loop promptly. Never throws (a failed sweep is logged and retried at the next tick). */
  private async settlementLoop(signal: AbortSignal): Promise<void> {
    while (!signal.aborted) {
      try {
        await asWriter("settlement_sweep", () => this.runner.settlePendingPredecessors(signal));
      } catch (err) {
        this.log.warn("recovery settlement: sweep failed", { error: errMessage(err) });
      }
      await sleep(this.settlementSweepMs, signal);
    }
  }

  /**
   * PRD #1391 Run B M4 (D7): on boot, resolve every pending terminal journal BEFORE the claim loops
   * start. For each journal, {@link resolvePendingTerminal} sends the canonical outcome over a
   * state-only `client.reportState` send (so a stale_claim returns an ack, not a throw, mirroring the
   * judge/review lanes) and retires / stale-retires / gap-fills / marks-blocked / leaves-listed per
   * M3. The generation is stamped from the journal entry so the api's per-query fence engages (a
   * run-lane journal body carries no generation of its own — the reportState closure stamps it during
   * a live run; at boot there is no closure, so stamp it here). A journal that cannot resolve now
   * (its run's messages are still draining, a transient blip) is LEFT LISTED — leased via the
   * snapshot — and re-resolved at the next boot; that is an acceptable boot outcome (D7). No time
   * bound; a resolve never throws on an expected failure, so the belt is defensive.
   */
  private async resolveBootTerminals(signal: AbortSignal): Promise<void> {
    const outbox = this.outbox;
    if (!outbox) return;
    await this.observePendingPolicyOwnership(signal);
    let deps = makeTerminalOutboxDeps(outbox, this.client, {
      gapFillMax: this.config.gapFillMax,
      terminalMaxBytes: this.config.outboxTerminalMaxBytes,
      log: this.log,
    });
    if (!deps) return; // no usable outbox (failed closed) — nothing durable to resolve
    if (typeof this.runner.protectRecoveryTerminalDeps === "function") deps = this.runner.protectRecoveryTerminalDeps(deps);
    for (const entry of outbox.listPendingTerminals()) {
      if (signal.aborted) return;
      const gen = entry.claim_generation;
      const finalizes = this.captureFinalizes(entry.run_id, gen);
      try {
        await resolvePendingTerminal(deps, {
          runId: entry.run_id,
          claimGeneration: gen,
          // State-only send stamped with the journal's generation, so a superseded generation is
          // refused as stale_claim (local-retired, D11) rather than mis-applied under the new one.
          send: this.replaySend(entry.run_id, gen),
          signal,
        });
        // Issue #1742: a crash between installing G's terminal journal and retiring G's finalize
        // record leaves both files. Once the journal is settled (no longer pending), the finalize
        // records at generation <= G can retire only after each generation passes its own custody
        // check. A journal left listed (blocked, transient blip) keeps its finalize record.
        const stillPending = outbox
          .listPendingTerminals()
          .some((p) => p.run_id === entry.run_id && p.claim_generation === gen);
        if (!stillPending) await this.sweepPendingFinalizes(signal, finalizes);
      } catch (err) {
        this.log.warn("outbox: boot terminal resolve failed for a run; leaving it listed for a later resolve", {
          run_id: entry.run_id,
          error: errMessage(err),
        });
      }
    }
  }

  /**
   * The state-only send an outbox REPLAY uses (boot and post-drain): stamped with the journal's
   * generation, so a superseded generation is refused as stale_claim (local-retired, D11) rather than
   * mis-applied under the new one. issue #1582 M2: the ACK is handed to the run lane's settlement
   * lifecycle BEFORE it is returned, i.e. before the resolve retires the outbox entry — a crash after
   * the ACK but before a promotion replays the journal and promotes then. An observer failure never
   * disturbs the terminal resolution.
   */
  private replaySend(runId: string, gen: number): SendTerminalState {
    return async (body: StateRequest, sig?: AbortSignal): Promise<StateAck> => {
      const ack = await this.client.reportState(runId, { ...body, claim_generation: gen }, sig);
      try {
        await this.runner.observeSettlementTerminalAck(runId, gen, body, ack);
      } catch (err) {
        this.log.warn("recovery settlement: replayed terminal ACK not applied", { run_id: runId, error: errMessage(err) });
      }
      return ack;
    };
  }

  /**
   * PRD #1391 Run B: re-resolve ONE run's pending terminal journal after its spilled messages have
   * fully drained (called from the drainer at the retire point). This closes the gap the N3 guard
   * (`gapFillLoop`, terminal-resolve.ts) leaves open: a run that FINISHED during the outage journals
   * its terminal and loses its first send; on recovery the terminal-resolve can reach the api BEFORE
   * this run's own message drain completes, get `messages_pending`, and defer ("leaving the journal
   * for a later resolve after the drain completes") — but in a live worker nothing re-fired that
   * resolve (boot and re-claim were the only re-resolve sites, and a finish-during-outage recovery has
   * neither). The terminal then stranded until a restart, so a completed run could sit non-terminal or
   * be false-timeouted. Now the drain's own retire is that "later resolve": the segments are gone, so
   * the N3 guard passes and the fenced terminal lands. Mirrors resolveBootTerminals, scoped to runId;
   * a no-op when the run has no pending terminal. Never throws on an expected failure — a still-failing
   * send is left listed for the next heartbeat sweep / drain / boot, exactly as the boot resolve leaves it.
   */
  private async resolveRunTerminal(runId: string, signal?: AbortSignal): Promise<void> {
    const outbox = this.outbox;
    if (!outbox) return;
    await this.observePendingPolicyOwnership(signal, runId);
    let deps = makeTerminalOutboxDeps(outbox, this.client, {
      gapFillMax: this.config.gapFillMax,
      terminalMaxBytes: this.config.outboxTerminalMaxBytes,
      log: this.log,
    });
    if (!deps) return; // no usable outbox (failed closed) — nothing durable to resolve
    if (typeof this.runner.protectRecoveryTerminalDeps === "function") deps = this.runner.protectRecoveryTerminalDeps(deps);
    for (const entry of outbox.listPendingTerminals()) {
      if (entry.run_id !== runId) continue;
      if (signal?.aborted) return;
      await this.resolveLiveTerminal(outbox, deps, entry, "drain", signal);
    }
  }

  /**
   * Issue #1512: the live re-resolve the drain-retire hook could not give a run with NO message
   * records. A journaled terminal whose send failed (an api outage, a fatal 401, a non-terminal 409)
   * used to wait for the next boot or re-claim unless the run also had spilled messages to drain,
   * because the only live re-resolve was {@link resolveRunTerminal}, fired from the drainer, and the
   * drainer iterates `runsWithPending()` (message records only). This sweep is fired, fire-and-forget,
   * after each successful heartbeat and walks every pending terminal journal. Single-flight (a tick
   * during a sweep is a no-op), aborts with the signal, and never throws: a failing entry is logged
   * and the rest continue. A journal the api answers with a non-terminal 409 is re-sent on each
   * heartbeat (no backoff; the single-flight and the heartbeat cadence bound the rate, and the
   * "state report not applied server-side" log makes it visible).
   */
  private async sweepPendingTerminals(signal?: AbortSignal): Promise<void> {
    const outbox = this.outbox;
    if (!outbox) return;
    if (this.sweepingTerminals) return; // single-flight
    this.sweepingTerminals = true;
    try {
      await this.runner.retryPolicyHandoffs?.();
      await this.observePendingPolicyOwnership(signal);
      let deps = makeTerminalOutboxDeps(outbox, this.client, {
        gapFillMax: this.config.gapFillMax,
        terminalMaxBytes: this.config.outboxTerminalMaxBytes,
        log: this.log,
      });
      if (!deps) return; // no usable outbox (failed closed) — nothing durable to resolve
      if (typeof this.runner.protectRecoveryTerminalDeps === "function") deps = this.runner.protectRecoveryTerminalDeps(deps);
      for (const entry of outbox.listPendingTerminals()) {
        if (signal?.aborted) return;
        await this.resolveLiveTerminal(outbox, deps, entry, "sweep", signal);
      }
    } finally {
      this.sweepingTerminals = false;
    }
  }

  /**
   * The ONE per-journal step shared by the heartbeat sweep and the drain-retire resolve. The checks
   * run in this ORDER, and the order is load-bearing:
   *  1. a blocked journal is owner-resolved, never auto-retried;
   *  2. (sweep only) a run with undrained message segments belongs to the drainer, whose retire hook
   *     resolves the terminal once the segments are gone;
   *  3. the #1539 HOLD comes BEFORE liveness: the live run's permanent-failure hook holds the resolve
   *     while it aborts and reaps, and its `finally` release re-drives one resolve only if a skip was
   *     RECORDED here. A live-run check first would return without recording and strand the terminal;
   *  4. only then skip a run that is live in this process: its own lane sends through
   *     `flight.reportState` plus the recovery-terminal driver, which {@link replaySend} would bypass
   *     (receipt gate, credential switch, recovery-hold release);
   *  5. resolve (single-flight, "skip" when busy) and, once the journal is settled, retire the #1742
   *     finalize record the way the boot resolve does.
   * Never throws; a failing entry is logged and left listed for the next heartbeat / drain / boot.
   */
  private async resolveLiveTerminal(
    outbox: Outbox,
    deps: NonNullable<ReturnType<typeof makeTerminalOutboxDeps>>,
    entry: { run_id: string; claim_generation: number; blocked: boolean; outcome_kind?: string },
    via: "sweep" | "drain",
    signal?: AbortSignal,
  ): Promise<void> {
    const runId = entry.run_id;
    const gen = entry.claim_generation;
    if (entry.blocked) return;
    if (via === "sweep" && outbox.hasUndrainedMessages(runId)) return;
    if (outbox.isTerminalResolveHeld(runId, gen)) {
      outbox.noteHeldSkip(runId, gen);
      this.log.info("outbox: terminal resolve held by the live run's permanent-failure hook; skipping the resolve", {
        run_id: runId,
        claim_generation: gen,
        via,
      });
      return;
    }
    if (this.isRunLiveHere(runId)) return;
    const finalizes = this.captureFinalizes(runId, gen);
    try {
      await resolvePendingTerminal(deps, {
        runId,
        claimGeneration: gen,
        // State-only send stamped with the journal's generation (mirrors resolveBootTerminals): a
        // superseded generation is refused stale_claim and local-retired (D11), never mis-applied.
        send: this.replaySend(runId, gen),
        signal,
        ifBusy: "skip",
      });
      const stillPending = outbox
        .listPendingTerminals()
        .some((p) => p.run_id === runId && p.claim_generation === gen);
      if (!stillPending) await this.sweepPendingFinalizes(signal, finalizes);
    } catch (err) {
      this.log.warn("outbox: live terminal resolve failed for a run; leaving it listed for a later resolve", {
        run_id: runId,
        via,
        error: errMessage(err),
      });
    }
  }

  /** At most 16 ownership reads share one second per pass, including response bodies.
   * Rotate global passes so old slow entries cannot monopolize later observations.
   * Expiry leaves ownership conservative and allows unrelated terminal replay to proceed. */
  private async observePendingPolicyOwnership(signal?: AbortSignal, onlyRun?: string): Promise<void> {
    const candidates = new Map<string, { run_id: string; outcome_kind?: string }>();
    for (const entry of this.outbox?.listPendingOutcomeSources() ?? []) {
      if (signal?.aborted) return;
      if (entry.server_settled) continue;
      if (entry.outcome_kind !== "policy_hold" && entry.outcome_kind !== "unknown") continue;
      const run_id = entry.run_id.toLowerCase();
      if (onlyRun !== undefined && run_id !== onlyRun.toLowerCase()) continue;
      if (!candidates.has(run_id)) candidates.set(run_id, { run_id, outcome_kind: entry.outcome_kind });
    }
    const entries = [...candidates.values()];
    if (entries.length === 0) return;
    const deadline = Date.now() + 1000;
    const start = onlyRun === undefined ? this.policyOwnershipCursor % entries.length : 0;
    for (let offset = 0; offset < Math.min(16, entries.length); offset++) {
      if (signal?.aborted || Date.now() >= deadline) return;
      const index = (start + offset) % entries.length;
      if (onlyRun === undefined) this.policyOwnershipCursor = (index + 1) % entries.length;
      await this.observePolicyOwnership(entries[index]!, { signal, deadline });
    }
  }

  /** Lease evidence only: bind before HTTP so a late response cannot replace a newer claim. */
  private async observePolicyOwnership(entry: { run_id: string; outcome_kind?: string },
    budget: { signal?: AbortSignal; deadline: number }): Promise<void> {
    if (entry.outcome_kind !== "policy_hold" && entry.outcome_kind !== "unknown") return;
    const observe = this.activeRuns?.beginPolicyOwnershipObservation(entry.run_id);
    try {
      const generation = policyOwnershipGeneration(await this.client.getRunOwnership(entry.run_id, budget));
      if (budget.signal?.aborted || Date.now() >= budget.deadline) return;
      if (generation !== undefined) observe?.(generation);
    } catch { /* Unknown ownership keeps the conservative projection. */ }
  }

  /** Whether this process is executing `runId` (the registry when wired, else the runner's own
   *  execution tracking; the typeof guard covers test fakes that lack `isExecuting`). */
  private isRunLiveHere(runId: string): boolean {
    if (this.activeRuns) return this.activeRuns.has(runId);
    const runner = this.runner as { isExecuting?: (id: string) => boolean };
    return typeof runner.isExecuting === "function" ? runner.isExecuting(runId) : false;
  }

  private async registerWithRetry(signal: AbortSignal, onRegistered: (workerId: string | undefined) => void = () => {}): Promise<void> {
    // PRD #1391 Run B M4 (D7/SC3): if this worker holds any pending terminal journal, carry an
    // initial snapshot with an EMPTY pending subset + `pending_overflow: true` ON the register
    // request, so those outcomes are LEASED before the api's register-time orphan pass can re-claim
    // them. Cap-independent: the empty subset + overflow protects every pending run regardless of the
    // cap (even cap 0, where a non-empty subset would be rejected whole when cap < count). Issue
    // #1742: a worker with only finalize-pending records also sends a snapshot (`pending_overflow`
    // false, `finalize_resume` set). Built ONCE before the retry loop so a re-register re-sends the
    // same snapshot. Undefined for an ordinary worker with neither (or no registry) ⇒ the register
    // wire stays byte-identical.
    const pending = this.outbox?.listPendingTerminals().filter(p => p.outcome_kind !== "unknown") ?? [];
    // Issue #1742: the finalize-pending records offered on this register, captured ONCE with the
    // snapshot. Freeze each original identity before the request, including existing lower records.
    // Only exact offered identities gain lifetime handoff; captured lower originals gain batch-only authority.
    // Issue #1324 D6: a run holding a publication-intent record resumes publication only. It is attested
    // under publication_resume and NEVER also under finalize_resume (it must not consume the #1742
    // one-shot allowance), so any run with a publication record or file present is withheld from the finalize
    // list, whether the record is ACKed or not and whether it authenticates or not (a run directory that cannot be
    // listed at all is not detected and keeps its finalize entry; deferred). The api's finalize requeue has no
    // enrollment predicate, so withholding here is what keeps an enrolled run off the allowance when its ACK was
    // lost or its record failed authentication. The cost: a never-enrolled run with an uncertain local record takes
    // the ordinary orphan requeue instead of the #1742 finalize path.
    const outbox = this.outbox;
    const offeredPublications = outbox?.listPublicationRegisterEntries() ?? [];
    // A record that failed authentication, or is a mismatch, is not tracked in memory but still sits on
    // disk and still marks the run publication-only, so presence is judged on the directory.
    const offeredFinalizes: ReturnType<Outbox["listPendingFinalizes"]> = [];
    for (const entry of outbox?.listPendingFinalizes() ?? []) {
      const withheld = outbox!.hasPublicationRecords(entry.run_id) || (await outbox!.hasPublicationFile(entry.run_id));
      if (!withheld) offeredFinalizes.push(entry);
    }
    // Ownership GETs remain in bounded post-registration passes, after heartbeat starts.
    const initialSnapshot = this.buildRegisterSnapshot(offeredFinalizes, offeredPublications);
    const sentFinalizes = initialSnapshot?.finalize_resume ?? [];
    const frozenFinalizes = this.captureFinalizes().filter(({ entry }) =>
      sentFinalizes.some(offered => offered.run_id === entry.run_id &&
        entry.claim_generation <= offered.claim_generation));
    const offeredIdentities = frozenFinalizes.filter(({ entry }) =>
      sentFinalizes.some(offered => finalizeKey(offered) === finalizeKey(entry)));
    if (sentFinalizes.length > 0) {
      this.log.info("register finalize snapshot", {
        count: sentFinalizes.length,
        claim_generations_sample: sentFinalizes.slice(0, 8).map((entry) => entry.claim_generation),
        claim_generations_omitted: Math.max(0, sentFinalizes.length - 8),
      });
    }
    if (offeredPublications.length > 0) {
      this.log.info("register publication snapshot", { count: offeredPublications.length });
    }
    this.log.info("register terminal snapshot", {
      authenticated_pending: pending.length,
      claim_generations_sample: pending.slice(0, 8).map((entry) => entry.claim_generation),
      claim_generations_omitted: Math.max(0, pending.length - 8),
      snapshot_epoch: initialSnapshot?.snapshot_epoch ?? null,
      pending_overflow: initialSnapshot?.pending_overflow ?? false,
      snapshot_present: initialSnapshot !== undefined,
    });
    let attempt = 0;
    while (!signal.aborted) {
      try {
        // Self-report the `docker` capability ONLY when a daemon sidecar is reachable
        // (PRD #83 Q1) — the wiring was resolved once at startup (main.ts). An array so
        // #84 can grow the vocabulary; #83 only ever sends `["docker"]` or omits it. The
        // `?.` degrades safe to "no capability" if wiring is somehow unset: registration
        // is a load-bearing loop that must never throw on a config quirk.
        const capabilities = this.config.dockerWiring?.dockerHost ? ["docker"] : undefined;
        // Self-report the PROTOCOL capabilities this image implements (PRD #1226 M1, D2).
        // This image always implements the structural completion protocol, so it
        // unconditionally announces completion_interlock_v1. It also implements the PRD
        // #1296 durable-recovery archive protocol (D9), so it announces
        // recovery_archive_v1 — the flag M1's ClaimRun reads to open a custody hold for
        // this worker on a code-publishing run — AND the PRD #1349 generation-exact
        // extension recovery_archive_v2, advertised ALONGSIDE v1 during rollout (v2 is a
        // strict superset; the server's RecoveryCapable gate accepts any of v1, v2 and
        // recovery_inventory_v1, so advertising several is safe). Kept SEPARATE from
        // `capabilities` (the scheduler vocabulary) on the wire: the server stores it in
        // workers.protocol_capabilities and the ClaimRun hard clause reads it there,
        // OUTSIDE required_capabilities and the capability_aware kill-switch, so an old
        // image that omits it can never claim an interlocked run or open a custody hold.
        const protocolCapabilities = [
          TASK_CHECKPOINT_COORDINATES_CAPABILITY,
          "completion_interlock_v1",
          "recovery_archive_v1",
          "recovery_archive_v2",
          "recovery_inventory_v1",
          "recovery_completed_publication_v1",
          "forge_clone_success_v1",
          // Issue #1324 D9: this image echoes the claim's forge_api_origin_reservation on a successful
          // direct forge API call (reportForgeApiSuccess, called after the merge request is created).
          // Advertised UNCONDITIONALLY: the api offers the reservation, and accepts the api-surface
          // success report, only to a worker advertising it.
          "forge_api_success_v1",
          "recovery_held_publication_v1",
          "recovery_held_publication_v2",
          "recovery_bindingless_closed_v1",
          "recovery_prerequisite_closure_v1",
          // Issue #3431: this image reads the run-wide open-hold count (`run_open_holds`) on the recovery-holds
          // response and treats an absent or mismatched one as unknown. Advertised UNCONDITIONALLY; the api
          // attaches the count only for a worker that stored it (api/internal/capability.RecoveryRunOpenHoldsV1).
          "recovery_run_open_holds_v1",
          // PRD #1247 M5b (D3/protocol §9): this image implements the held-state credential-switch
          // protocol: it stamps claim_generation on state reports (already landed in W2a),
          // surfaces the credential_switch signal, and performs the two-phase release. Advertised
          // UNCONDITIONALLY (like completion_interlock_v1): the server then REQUIRES claim_generation
          // on state reports for this worker's fenced claims, which W2a already stamps, so it
          // is safe to land now. An image WITHOUT this flag keeps working on legacy claims, and the
          // held-state `set-token` verb 409s naming the worker.
          "credential_switch_v1",
          // Issue #4201: this image applies a pending Claude credential switch IN PLACE (proof before
          // apply, the write-ahead op ledger, the post-apply seq rebase, the epoch ordinal on every frame)
          // instead of releasing the claim. Advertised LAST of the m2 changes: once the api sees it, it
          // keeps draining /inputs while a switch is pending, which only a worker that handles the
          // switch in place can take.
          "credential_switch_in_place_v1",
          "codex_credential_switch_v1",
          "codex_switch_stopped_v1",
          // #2944: generation-stamped checkpoint/input/memory requests and fresh-transcript
          // checkpoint restoration. Distinct from the API feature milestone_reconciliation_v1.
          "milestone_reconciliation_claim_v1",
          // M2: this image reconciles unknown Codex refresh outcomes before recovery capture.
          "codex_refresh_recovery_v1",
          "codex_account_park_v1",
          // PRD #1497 M2 (D13): this image parks a run at its wall-clock limit instead of failing it
          // — BOTH harnesses (Claude and Codex) drop the turn in flight, capture the tree, and report
          // the wall_park transition. Advertised UNCONDITIONALLY: the sweep's RequestWallParks join
          // reads 'wall_park_v1' = ANY(workers.protocol_capabilities) to decide a run's out-of-time
          // row can be asked to park itself; an image WITHOUT it has its out-of-time run parked
          // server-side at once (never failed), so advertising it is negotiation, not a toggle.
          "wall_park_v1",
          // Issue #5207: this image honours a claim's `planning_wall_fresh` (a Claude wall resume without
          // a proven replacement session; claimExecutedBefore in runner.ts counts it as prior execution).
          // Advertised UNCONDITIONALLY: the api refuses a claim carrying that field to a worker that
          // does not advertise this capability.
          "planning_wall_fresh_v1",
          // Issue #5338: this image implements an issues-mode plan whose automatic revisions ran out when
          // the api's status response permits it (`proceed_on_exhausted`), and stops such a run before
          // any push when its final diff is not proven empty. Advertised UNCONDITIONALLY: the api never
          // sends the permission to a worker without it, and lets no such worker claim a run that
          // already proceeded, because it would push that run's branch.
          "issues_mode_proceed_v1",
          "park_run_v1",
          "input_receipts_v1",
          // Issue #1800: this image reports when an owner follow-up was really put into an
          // executor prompt (POST /inputs/included); the api refuses the route without it.
          "input_inclusion_v1",
          // PRD #1795 M3: this image binds plan-gate verdicts to the gate revision (it matches a
          // bound verdict by exact revision and mints/reuses presentation ids). Advertised
          // UNCONDITIONALLY: the new report fields themselves are sent only when the api's register
          // response advertises the gate_revision_v1 feature, so an older api never sees them.
          "gate_revision_v1",
          // Issue #4158: this image can re-present an unchanged retained gate and report `running`
          // only after a durable approval (retained-handoff.ts, the single-send client branch).
          // Advertised UNCONDITIONALLY: the api sends `resume_gate_retainable` and accepts the
          // require_no_switch_pending / require_claimed_source flags only for a worker advertising
          // this, and the worker acts only on a claim carrying an explicit true.
          "retained_gate_handoff_v1",
          // Issue #1423: this image stamps claim_generation and advice_run_id on its advice POSTs
          // (/review and /task-review). Advertised UNCONDITIONALLY: the api refuses an unstamped
          // advice post only from a worker advertising this, never on credential_switch_v1, which
          // shipped before advice posts were stamped, so older images keep posting mid-upgrade.
          "advice_claim_fence_v1",
          // PRD #1908 M4: this image runs the repo-less `job` run kind (job-runner.ts). Advertised
          // UNCONDITIONALLY: the api's ClaimRun job clause reads 'job_runner_v1' =
          // ANY(workers.protocol_capabilities), so an image without it never claims a job.
          "job_runner_v1",
          // PRD #1909 M1: the job file protocol (input files on the claim, output uploads, the
          // output_files field of submit_job_result). Advertised UNCONDITIONALLY, next to
          // job_runner_v1: the api stamps every new job with runs.job_protocol and its ClaimRun job
          // clause then lets only a worker advertising 'job_files_v1' claim it, so an api rolled
          // ahead of the fleet never hands a new-protocol job to an image without this.
          "job_files_v1",
          // This image isolates eval trial delivery and uploads artifacts to the API.
          "eval_trial_v1",
          // This image accepts an eval trial claim re-delivered at claim_generation 2 or higher.
          "eval_trial_reclaim_v1",
          // Issue #5142: this image moves a running eval trial's wall to the deadline the API delivers
          // (GET/POST /runs/{id}/eval-wall) and reports the exact deadline a wall stop used.
          "eval_wall_extend_v1",
          ...(this.executeEvalGrade ? ["eval_grade_v1", EVAL_GRADE_PAIRWISE_CAPABILITY, EVAL_GRADE_PROVIDER_CAPABILITY] : []),
          // PRD #2149 M1: claims requiring a plan cross-check park at the human gate
          // until the checker arrives in M2. The server only offers them to workers
          // that advertise this fail-closed gate.
          "cross_check_v1",
          "cross_check_rounds_v1",
          "cross_check_pins_v1",
          // Issue #3258: this image applies `agents[].effort` template pins on both harnesses
          // (Claude AgentDefinition.effort, Codex per-role effort). Advertised unconditionally.
          "template_effort_v1",
          // PRD #1570: this image applies the owner-configured task-review model and effort
          // (claim.task_review_model, claim.task_review_effort) on both harnesses. The api
          // sends them only to a worker advertising this. Advertised unconditionally.
          "task_review_settings_v1",
          // PRD #2460: this image runs a Codex lead's checked plan gate and a Claude plan
          // checker (claude-cross-check.ts). Advertised UNCONDITIONALLY: the Claude SDK is
          // always present, and the api requires it of a worker claiming a Claude child.
          "cross_check_codex_lead_v1",
          // PRD #3708 M2: this image runs the gated plan cross-check loop (the check runs before
          // the human plan gate). Advertised UNCONDITIONALLY: the api sends plan_cross_check_gated
          // only to a worker advertising it, so an older image keeps the ordinary gate.
          "cross_check_gated_v1",
          // PRD #1230 M4 (dormant): this image runs the semantic plan checker child and
          // publishes maintainer-pending (completion_pending) delivery non-closing. Advertised
          // UNCONDITIONALLY: the api makes each a hard claim clause of its semantic runs only,
          // so structural/legacy claims are unaffected.
          "cross_check_semantic_plan_v1",
          // Issue #3841: this image reads the frozen owner-steering sibling of a plan cross-check
          // claim. Advertised UNCONDITIONALLY; the api sends it only to a worker advertising it.
          "cross_check_owner_steering_v1",
          "completion_semantic_publication_v1",
          // Default-branch CI repair (issue #2865): this image enforces claim.config.ci_config_guard
          // at the early check and immediately before every final push. Advertised UNCONDITIONALLY:
          // the api offers a guarded repair run only to a worker advertising it.
          "ci_config_guard_v1",
          "repo_agent_source_v1",
          "agent_source_request_v1",
          // PRD #4173: this image renders a linked run's references by claim.issue_key and never
          // writes Closes #<iid>. Advertised UNCONDITIONALLY: the api offers a run on a linked
          // repo only to a worker advertising it.
          "issue_key_v1",
          // PRD #3252: this image resolves a Claude claim's plan_phase (planning model/effort) for the
          // plan turns and the implementation values for the implement turns. Advertised
          // UNCONDITIONALLY; the api sends plan_phase only to a worker advertising it.
          CLAUDE_PHASE_MODELS_CAPABILITY,
          // PRD #4320 / #4505: activated 2026-11-19 with the gateway-redirect risk accepted
          // (ADR-4320). Advertised UNCONDITIONALLY: the api offers a provider-bound run only to a
          // worker advertising it, and client.ts requireProviderCapability still refuses a provider
          // claim on a registration that did not advertise it.
          CLAUDE_PROVIDER_CAPABILITY,
          // run_env_v1: this image decodes run_env / run_env_redact, injects the variables into the
          // lead lane's env and registers the secret forms for redaction. Advertised only under the
          // uid split (uidSplitActive); a single-uid worker does not advertise it, so the api's
          // placement clause keeps runs that carry variables (or secret receipts) off it.
          // sdk-executor's phaseSetup refusal (assertRunEnvDeliverable) is the second check.
          // run_env_v2 (PRD #4416 M4): the same decoder also accepts user-scope variables at the
          // doubled bounds. Same uid-split condition as run_env_v1; the api sends user scope only
          // to a worker advertising it.
          ...(uidSplitActive() ? [RUN_ENV_CAPABILITY, RUN_ENV_V2_CAPABILITY] : []),
          // PRD #4322 M1a: this image runs a Claude provider-bound JUDGE (judge-runner.ts provider path).
          // Advertised UNCONDITIONALLY: the api places a provider judge only on a worker advertising it
          // (placement 00534), and client.ts requireProviderCapability refuses a provider judge claim on
          // a registration that did not advertise it.
          CLAUDE_PROVIDER_JUDGE_CAPABILITY,
          // PRD #4322 M1b: this image runs a Claude provider-bound JOB (job-runner.ts provider path:
          // exact-key result/output redaction, staged output capture, provider gateway-limit
          // settlement). Advertised UNCONDITIONALLY: the api places a provider job only on a worker
          // advertising it, and client.ts requireProviderCapability refuses a provider job claim on a
          // registration that did not advertise it.
          CLAUDE_PROVIDER_JOB_CAPABILITY,
          // Issue #5115: this image resolves a provider claim's per-model `effort` (the model map entry's
          // effort, applied per model call under the one precedence rule). Advertised UNCONDITIONALLY: the
          // api offers a provider-bound run whose pinned revision has any `effort` key only to a worker
          // advertising it, and client.ts requireProviderCapability refuses an effort-bearing binding on a
          // registration that did not advertise it.
          PROVIDER_MODEL_EFFORT_CAPABILITY,
          // Verified artifact files use Linux descriptor anchoring; other hosts remain logs-only.
          ...(process.platform === "linux" ? ["ci_artifacts_v1"] : []),
        ];
        // PRD #1906 M4: advertise isolated_fetch_v1 ONLY when this worker is configured for the
        // isolated lane (UZI_FETCHER_URL and UZI_FETCHER_CA_FILE both set, which the chart does
        // only on lane pods). An ordinary worker runs the same code but has no fetcher to reach,
        // so it must not look eligible for a lane run; the api's placement clause additionally
        // keys on a server-set lane marker, so this is the worker's half of that pair. Never
        // under the UZI_UID_SPLIT uid split: the isolated runner's preflight refuses every
        // claim there (the same uidSplitActive detector), so advertising would only attract
        // runs this worker fails.
        // PRD #4322 M3: the same guard also advertises claude_provider_isolated_v1: this image's
        // JobRunner lane mode runs a Claude provider-bound job (provider-mode preflight, the
        // fetch-request key screen). It is advertised only with the lane caps, never on an ordinary
        // or uid-split worker, so the api places a provider job that is also profile-bound only on a
        // worker that can run it, and client.ts requireProviderCapability refuses one elsewhere.
        if (this.config.fetcherUrl && this.config.fetcherCaFile && !uidSplitActive()) {
          protocolCapabilities.push(ISOLATED_FETCH_CAPABILITY, ISOLATED_JOB_CAPABILITY, CLAUDE_PROVIDER_ISOLATED_CAPABILITY);
        }
        // PRD #1332 D3 (M5A / C2), refined by PRD #1493 M3: advertise the Codex harness
        // PROTOCOL capability ONLY on an HONEST availability result. The old gate was the
        // receipt probe alone; it is now the combined decision main.ts resolved ONCE (like
        // dockerWiring) and stored on config.codexHarness — receipt intact AND the uid
        // split active AND (mode off OR Landlock available OR best-effort on a Landlock-less kernel).
        // A positive result APPENDS codex_harness_v1; a failed precondition leaves the
        // array unchanged so a stripped/corrupt/mismatched/old image, a split-less worker,
        // or a Landlock-less worker in `required` mode keeps serving Claude — its Codex
        // runs queue with the api's existing `no Codex-capable worker is online` reason
        // instead of being claimed and failed. The `?.` degrades safe to "not advertising"
        // if the field is somehow unset — registration must never throw on a config quirk.
        // The server ADMITS codex_harness_v1 into its protocol vocabulary (FilterProtocol
        // keeps it) and gates run placement/claim on it (the ClaimRun dedicated Codex
        // clause admits a Codex-indicating run only for a worker that self-reported it).
        if (this.config.codexHarness?.advertise) {
          protocolCapabilities.push(CODEX_HARNESS_CAPABILITY);
          protocolCapabilities.push(CODEX_RUNTIME_V2_CAPABILITY);
          protocolCapabilities.push(CODEX_RUNTIME_V3_CAPABILITY, CODEX_RUNTIME_V4_CAPABILITY);
          protocolCapabilities.push(CODEX_COMPLETION_INTERLOCK_CAPABILITY);
          // PRD #1551 (D6): this build's renderer can pass a validated custom worker-root
          // model through unchanged, so advertise the custom-model capability under the same
          // gate. The API holds a custom-root Codex run for a worker that lacks it.
          protocolCapabilities.push(CODEX_CUSTOM_MODEL_CAPABILITY);
          protocolCapabilities.push(CODEX_PHASE_MODELS_CAPABILITY);
          // PRD #4323: this build runs a provider-bound Codex claim on the frozen binding (the
          // gateway key only, the mapped gateway model passed through unchanged), so it advertises
          // codex_provider_v1 under the same gate and strictly with codex_custom_model_v1 above.
          protocolCapabilities.push(CODEX_PROVIDER_CAPABILITY);
          // Issue #4574: this build runs a Codex provider-bound JUDGE (judge-runner.ts
          // judgeCodexProvider), so it advertises codex_provider_judge_v1 under the same gate.
          protocolCapabilities.push(CODEX_PROVIDER_JUDGE_CAPABILITY);
          // PRD #5028 D4: this build carries the provider-key screening of issue #4947, so it advertises
          // codex_provider_operator_v1 under the same gate, which the api requires for an organization-funded
          // Codex claim on every lane. Deliberately NOT in the crossCheckSlots block below: a slot-less worker
          // still takes organization-funded runs and judges.
          protocolCapabilities.push(CODEX_PROVIDER_OPERATOR_CAPABILITY);
          if (this.supportsOperatorEval()) protocolCapabilities.push(CODEX_PROVIDER_OPERATOR_EVAL_CAPABILITY);
        }
        // issue #3639: the settlement capability rides only with the pressure capability (the same guard), so a worker
        // that cannot park for memory never offers to deliver a settlement receipt.
        if (this.config.memoryGuard?.enabled) protocolCapabilities.push("worker_memory_pressure_v1", "worker_memory_authority_claim_v1", "memory_park_settlement_v1");
        if (this.config.crossCheckSlots > 0) {
          protocolCapabilities.push("cross_check_lane_v1");
          // PRD #4322 M2: this build runs a Claude provider-bound cross-check (cross-check-runner.ts
          // provider branch with the final provider-key sinks), so it advertises
          // claude_provider_checker_v1 with a cross-check slot and runner, whatever the default
          // harness: deliberately NOT under the Codex harness gate below. The api places a Claude
          // provider checker only on a worker advertising it, and client.ts requireProviderCapability
          // refuses one on a registration that did not. The api stores protocol capabilities in its
          // own fixed order (capability.FilterProtocol), so the position of this push carries no
          // meaning.
          if (this.crossCheckRunner) protocolCapabilities.push(CLAUDE_PROVIDER_CHECKER_CAPABILITY);
          if (this.crossCheckRunner && this.config.codexHarness?.advertise) {
            protocolCapabilities.push("cross_check_code_v1");
            // Issue #4574 M2: this build runs a Codex provider-bound cross-check (cross-check-runner.ts
            // provider branch), so it advertises codex_provider_checker_v1 under the Codex harness gate
            // with a cross-check slot and runner.
            protocolCapabilities.push(CODEX_PROVIDER_CHECKER_CAPABILITY);
          }
        }
        protocolCapabilities.push("pending_outcome_scoped_claim_v1");
        // Issue #4628: fresh resume destination. Only a hosted slot (a UUID UZI_POD_UID) is a destination, and the api also
        // requires recovery_inventory_v1 (advertised unconditionally above), so the pair is what makes a worker eligible.
        protocolCapabilities.push(...freshResumeCapabilities());
        // The compact policy hold promises a durable local outcome journal and the active-run snapshot
        // registry. Advertise only while both are usable; these are the same preconditions
        // RunRunner.executeClaimInAttempt checks before it reserves a policy flight, so a claim the
        // API places on the strength of this capability can always be held rather than failed.
        if (this.outbox && !this.outbox.isDisabled() && this.activeRuns) {
          protocolCapabilities.push("provider_policy_hold_v1");
        }
        if (this.dindMaintenance) protocolCapabilities.push("dind_maintenance_v1");
        // PRD #4206: offered only when the prune is enabled and a docker host is wired (main.ts builds the controller then).
        if (this.hibernationPrune) protocolCapabilities.push("hibernation_cache_prune_v1");
        if (this.hibernation) protocolCapabilities.push("hibernation_inventory_v1");
        // Issue #1324: publication_resume_v1 promises a durable local publication-intent record, so it is
        // advertised only while the outbox that holds it is usable. Without it the api never enrolls this
        // worker's runs and an ordinary finalize runs exactly as before.
        if (typeof this.outbox?.savePublicationRecord === "function" && !this.outbox.isDisabled()) {
          protocolCapabilities.push("publication_resume_v1");
        }
        const res = await this.client.register(
          this.config.workerName,
          this.config.workerTemplate,
          this.config.maxConcurrentRuns,
          capabilities,
          protocolCapabilities,
          initialSnapshot,
          this.config.crossCheckSlots,
        );
        // Shutdown has already revoked the pending registration. Its late reply
        // must neither start loops nor turn normal cancellation into a capability error.
        if (signal.aborted) return;
        if (this.config.memoryGuard?.enabled &&
            (!this.client.hasFeature("worker_memory_pressure_v1") || !this.client.memoryIncarnation)) {
          throw new UnsupportedMemoryAPI("enabled memory guard requires worker_memory_pressure_v1 and a valid registration incarnation");
        }
        this.log.info("registered", {
          name: this.config.workerName,
          template: this.config.workerTemplate,
          capabilities: capabilities ?? [],
          protocol_capabilities: protocolCapabilities,
          worker_id: res.worker_id ?? null,
        });
        this.dindPrune?.setWorkerId(res.worker_id);
        this.dindMaintenance?.register(res.register_nonce, this.client.hasFeature("dind_maintenance_v1"));
        this.hibernationPrune?.register(res.register_nonce);
        if (!this.finalizeRegistrationAccepted) {
          this.finalizeRegistrationAccepted = true;
          for (const { entry, identity } of offeredIdentities.slice(0, 256)) {
            this.acceptedFinalizes.set(finalizeKey(entry), identity);
          }
        }
        onRegistered(res.worker_id);
        // Issue #1742: the api accepted this register, so retire the offered finalize records
        // (`sentFinalizes`, what the snapshot carried) and captured lower originals after their own
        // exact custody checks. Batch authority expires with this bounded pass. A failed register never reaches here. A
        // retire failure must not turn an accepted register into a retry loop.
        if (sentFinalizes.length > 0) {
          try {
            const lowerOriginals = new Set(frozenFinalizes.filter(({ entry }) =>
              sentFinalizes.some(offered => offered.run_id === entry.run_id &&
                entry.claim_generation < offered.claim_generation)).map(candidate => candidate.identity));
            await this.sweepPendingFinalizes(signal, frozenFinalizes, lowerOriginals);
          } catch (err) {
            this.log.warn("register finalize snapshot: retiring the offered records failed", {
              error: errMessage(err),
            });
          }
        }
        return;
      } catch (err) {
        if (err instanceof UnsupportedMemoryAPI) throw err;
        // A 401/403 is a PERMANENT auth rejection of the worker join token (rotated or
        // invalid): retrying can never clear it, so FAIL LOUD — throw so it propagates to
        // main.ts's fatal handler (exit 1) and the pod surfaces the error, exactly like the
        // toolchain preflight above. Every other error (network, timeout, 5xx, 408/429, any
        // other status) keeps retrying with the capped backoff below.
        if (err instanceof RequestError && (err.status === 401 || err.status === 403)) {
          this.log.error("register REJECTED — permanent auth failure, refusing to retry", {
            status: err.status,
            reason:
              "the worker join token was rejected as unauthorized/forbidden (rotated or invalid) — registration cannot succeed by retrying",
          });
          throw err;
        }
        attempt++;
        const backoff = Math.min(this.config.pollIntervalMs * attempt, 30_000);
        this.log.warn("register failed, retrying", { attempt, backoff_ms: backoff, error: errMessage(err) });
        await sleep(backoff, signal);
      }
    }
  }

  private async heartbeatLoop(signal: AbortSignal): Promise<void> {
    // One collector for the loop's lifetime so the CPU% delta carries across ticks
    // (PRD #49). Its first tick omits cpu_pct (no prior sample); a worker restart
    // just re-runs that omission.
    // Pass the data volume so the disk sample targets the worker's real data dir
    // (PRD #837 M1); /nix stays the fixed default inside the collector.
    const stats = this.newStatsCollector(this.config.dataDir);
    while (!signal.aborted) {
      let ok = false;
      let sample: WorkerStats | undefined;
      const sentAtMs = Date.now();
      let sampledAtMs: number | undefined;
      try {
        // PRD #1391 M5: report per-run outbox depth alongside the resource sample. The
        // client sends the array only when the server negotiated `heartbeat_outbox`,
        // so an older api sees a byte-identical heartbeat. Assembled BEFORE the send so
        // the first recovered heartbeat carries the depth ahead of that tick's drain.
        // PRD #1390 M2a: the active-run snapshot rides the same send (built here so its
        // epoch is drawn from the ONE monotonic counter the claim loop also draws from).
        sampledAtMs = sentAtMs;
        sample = this.collectStats(stats);
        // PRD #1809 D8: the latest finished per-run HOME sample (the call starts the next one in
        // the background when due; it never awaits a measure).
        const runDisk = this.runDisk?.current();
        if (sample && runDisk) sample.run_disk = runDisk;
        // PRD #4206: a maintenance ACK goes first; the cache prune report waits for the next heartbeat.
        const ack = this.dindMaintenance?.acknowledgement();
        const hibernationReport = ack ? undefined : this.hibernationPrune?.report();
        const hibernationExclusion = this.hibernation?.exclusionReport();
        const retaining = await this.client.heartbeat(
          sample,
          this.outboxEntries(),
          this.buildActiveSnapshot(),
          { sample: stats.latestDindSample, ack },
          // issue #2213: the quarantine latch (the client sends it only when negotiated).
          residueQuarantine(),
          this.outbox?.unusableRootReason?.(),
          hibernationReport,
          hibernationExclusion,
        );
        ok = true;
        if (hibernationExclusion && this.client.hibernationExclusionDelivered(hibernationExclusion)) {
          this.hibernation?.acknowledgeExclusion(hibernationExclusion);
        }
        if (hibernationReport) {
          const outcome = this.client.hibernationReportOutcome;
          this.hibernationPrune?.reported(hibernationReport, outcome === "none" ? "failed" : outcome);
        }
        // Heartbeat negotiation can grow or shrink support without a new incarnation.
        // Preserve maintenance identity/custody/fences; only its optional-use gate changes.
        this.dindMaintenance?.updateNegotiation(this.client.hasFeature("dind_maintenance_v1"));
        // issue #1759 M3: the api's custody flag, stamped here with this heartbeat's SEND
        // time (the flag reflects the api's view as of the request, so a heartbeat sent
        // before a claim and returning after that run ended must not look newer than the
        // run end). The controller ages the stamp out, so a run of failed heartbeats makes
        // the prune fail closed on a stale flag.
        this.dindPrune?.recordCustody(retaining, sentAtMs);
        this.dindMaintenance?.observe(this.client.latestDindMaintenance, retaining, sentAtMs);
        this.hibernationPrune?.observe(this.client.latestHibernationCachePrune, retaining, sentAtMs);
        // A successful heartbeat that no longer negotiates the feature is an explicit "none" (null,
        // not undefined), so an active hold releases instead of leaking; a failed one stays unknown.
        this.hibernation?.observe(this.client.hasFeature("hibernation_inventory_v1")
          ? this.client.latestHibernationInventory : null);
      } catch (err) {
        this.dindMaintenance?.observe(undefined, undefined, sentAtMs);
        this.hibernationPrune?.observe(undefined, undefined, sentAtMs);
        this.hibernation?.observe(undefined);
        this.log.warn("heartbeat failed", { error: errMessage(err) });
      }
      // PRD #1809 D5: the data volume's used fraction from THIS tick's sample, checked
      // against the soft threshold derived from the api's latest threshold (read after the
      // heartbeat so a new value applies at once). Fed whether or not the heartbeat landed:
      // the volume fills regardless of the api.
      // PRD #1809 D4: with the time the sample was taken (just before collectStats), so the hard
      // pressure stop can tell a sample from before a park it caused from one after it.
      this.diskPressure?.observe(dataVolumeUsedFraction(sample), sampledAtMs);
      // PRD #1391 M2: the re-arm trigger — on EACH successful heartbeat, drain the
      // outbox (single-flight). FIRE-AND-FORGET, like the boot drain: `drainOutbox`
      // replays the ENTIRE per-run backlog with no time budget, so awaiting it here
      // could push the next heartbeat past the api's 45s stale cutoff (message POSTs
      // do not refresh liveness) → the sweeper marks the worker offline and re-queues
      // its still-running runs (duplicate execution) during the very recovery this
      // feature exists to handle. The heartbeat must keep ticking on its interval; the
      // single-flight `draining` guard already makes a tick that fires mid-drain a
      // no-op. The depth was already assembled and SENT above (before this tick's
      // drain starts), so it is reported regardless. Guarded so a drain error never
      // escapes the loop (mirrors the heartbeat try/catch above).
      if (ok) {
        void this.drainOutbox(signal).catch((err) => {
          this.log.warn("outbox drain failed", { error: errMessage(err) });
        });
        // Issue #1512: also re-resolve journaled terminals that have no message records (the
        // drainer never visits those). Fire-and-forget for the same reason as the drain above.
        void asWriter("terminal_sweep", () => this.sweepPendingTerminals(signal)).catch((err) => {
          this.log.warn("outbox terminal sweep failed", { error: errMessage(err) });
        });
        void asWriter("finalize_sweep", () => this.sweepPendingFinalizes(signal)).catch((err) => {
          this.log.warn("outbox finalize sweep failed", { error: errMessage(err) });
        });
        // issue #3181: re-deliver a credential-switch hold-settled acknowledgement that failed at the
        // end of its flight. Fire-and-forget and single-flight inside the runner.
        if (typeof this.runner.retryPendingHoldSettled === "function") {
          void asWriter("hold_settled_retry", () => this.runner.retryPendingHoldSettled()).catch((err) => {
            this.log.warn("credential switch hold acknowledgement retry failed", { error: errMessage(err) });
          });
        }
        // Issue #1995: re-drive a journaled recovery bundle whose upload failed while this worker
        // stayed alive (it was retried only at the next boot before). Fire-and-forget like the
        // drain above: a pass uploads bundles and must never delay the next heartbeat. The
        // coordinator single-flights, spaces and bounds the passes; `sampledAtMs` is this
        // heartbeat's send time, so a credential rejection newer than it keeps the pass closed. A
        // runner double without the method has nothing to re-drive.
        if (sampledAtMs !== undefined && typeof this.runner.resumeLiveRecoveries === "function") {
          const redriveAt = sampledAtMs;
          void asWriter("recovery_redrive", () => this.runner.resumeLiveRecoveries(redriveAt, signal)).catch((err) => {
            this.log.warn("recovery: live re-drive failed", { error: errMessage(err) });
          });
        }
      }
      await sleep(this.config.heartbeatIntervalMs, signal);
    }
  }

  /** PRD #1391 M5: assemble the per-run outbox depth for the heartbeat, mapping every
   *  run with pending outbox depth to the wire {@link OutboxHeartbeatEntry} shape
   *  (`pending_terminal` counts the run's journaled terminals; a terminal-only run, with no message
   *  records, is listed too, issue #1512). Undefined when there is no outbox or
   *  nothing pending, so the heartbeat wire stays byte-identical. */
  private outboxEntries(): OutboxHeartbeatEntry[] | undefined {
    if (!this.outbox) return undefined;
    const entries: OutboxHeartbeatEntry[] = [];
    const runIds = new Set(this.outbox.runsWithPending());
    for (const t of this.outbox.listPendingTerminals()) runIds.add(t.run_id);
    for (const runId of this.outbox.unclassifiedPolicyRunIds()) runIds.add(runId);
    for (const runId of runIds) {
      const d = this.outbox.depthFor(runId);
      if (!d) continue;
      entries.push({
        run_id: d.runId,
        pending_messages: d.pendingMessages,
        pending_terminal: d.pendingTerminal,
        ...(d.policyPendingOutcomeId !== undefined && d.policyPendingSourceGeneration !== undefined ? {
          policy_pending_outcome_id: d.policyPendingOutcomeId,
          policy_pending_source_generation: d.policyPendingSourceGeneration,
        } : {}),
        stale_retired: d.staleRetired,
        since: d.since,
        ...(d.blockedReason ? { blocked_reason: d.blockedReason } : {}),
      });
    }
    return entries.length > 0 ? entries : undefined;
  }

  /**
   * PRD #1390 M2a: build the active-run snapshot the heartbeat and the run-lane claim
   * both carry, from the shared {@link ActiveRunRegistry}. Returns undefined — so no
   * snapshot is sent and no epoch is spent — unless the registry exists AND the server
   * negotiated `active_run_snapshot`. Both loops call this, so their `snapshot_epoch`
   * values come from the ONE monotonic counter the registry owns. The client stamps the
   * register nonce on send.
   */
  private buildActiveSnapshot(): ActiveSnapshot | undefined {
    if (!this.activeRuns) return undefined;
    if (!this.client.hasFeature("active_run_snapshot")) return undefined;
    return this.activeRuns.build(this.client.supportsScopedPendingClaim);
  }

  /**
   * PRD #1391 Run B M4 (D7) and issue #1742: build the BOOT register snapshot, or undefined for an
   * ordinary worker. Returned when the worker holds a pending terminal journal OR an offered
   * finalize-pending record. With pending terminals it is an EMPTY pending subset +
   * `pending_overflow: true`, which leases every pending run BEFORE the api's register-time orphan
   * pass, cap-independently. With only finalize records there is nothing to lease, so
   * `pending_overflow` is false and the snapshot carries just `finalize_resume`. Unlike the
   * heartbeat/claim snapshot this is NOT gated on the `active_run_snapshot` FEATURE (the feature is
   * only known AFTER register, and #1390's register handler accepts the field unconditionally): the
   * gate is purely "do we hold a pending outcome or finalize record to protect". Undefined when there
   * is no registry or nothing pending.
   */
  private buildRegisterSnapshot(finalizes: readonly PendingFinalize[], publications: readonly PublicationResumeEntry[] = []): ActiveSnapshot | undefined {
    if (!this.activeRuns) return undefined;
    if (!this.outbox) return undefined;
    // Issue #1742: a pending finalize record also warrants the register snapshot (it carries
    // Policy scopes and publication enrollment both require boot protection.
    if (this.outbox.listPendingOutcomeSources().length === 0 &&
        this.outbox.unclassifiedPolicyRunIds().length === 0 && finalizes.length === 0 && publications.length === 0) return undefined;
    const snapshot = this.activeRuns.buildRegisterSnapshot(finalizes);
    return publications.length > 0 ? { ...snapshot, publication_resume: publications.map((entry) => ({ ...entry })) } : snapshot;
  }

  /**
   * PRD #1391 M2: the per-worker, single-flight outbox drainer. For each run with
   * pending segments, replay them in seq order over the messages route (poison inside
   * a segment is tombstoned and the rest lands — {@link replaySegment}); on a fully
   * retired run, re-arm its live batcher (if any) so it returns to the network. One
   * run at a time, awaiting each and yielding between them, so two drains never run
   * concurrently. A non-2xx that {@link replaySegment} re-throws (transient/fatal)
   * stops that ONE run and leaves the rest pending for the next heartbeat.
   */
  private async drainOutbox(signal?: AbortSignal): Promise<void> {
    const outbox = this.outbox;
    if (!outbox) return;
    if (this.draining) return; // single-flight
    // PRD #4208: a latched worker skips the pass; the next heartbeat tick retries.
    const writer = hibernationWriters.enter("outbox_drain");
    if (!writer) return;
    this.draining = true;
    try {
      for (const runId of outbox.runsWithPending()) {
        if (signal?.aborted) break;
        try {
          const res = await outbox.drainRun(runId, (msgs, gen) =>
            replaySegment(this.client, runId, msgs, gen, this.log),
          );
          if (res.retired) {
            this.rearm?.get(runId)?.();
            // The run's spilled messages are now fully drained (segments retired), so the N3 guard
            // that deferred any pending terminal journal no longer holds — re-resolve it here so a
            // finish-during-outage outcome lands without waiting for a restart / re-claim (PRD #1391).
            await this.resolveRunTerminal(runId, signal);
          }
        } catch (err) {
          this.log.warn("outbox drain failed for a run; will retry next heartbeat", {
            run_id: runId,
            error: errMessage(err),
          });
        }
        // Yield between runs so a long backlog never starves the event loop.
        await Promise.resolve();
      }
    } finally {
      this.draining = false;
      writer();
    }
  }

  /** Sample container stats, never letting a collector failure reach the heartbeat
   *  (PRD #49 Decision 3 / M1). collect() is already internally guarded; this is the
   *  belt-and-suspenders outer guard so liveness never hinges on telemetry. */
  private collectStats(collector: StatsCollector): WorkerStats | undefined {
    try {
      return collector.collect();
    } catch (err) {
      this.log.warn("stats collection failed", { error: errMessage(err) });
      return undefined;
    }
  }

  /** Dedicated cross-check pool, disabled without positive capacity. */
  private async crossCheckClaimLoop(signal: AbortSignal): Promise<void> {
    if (!(this.config.crossCheckSlots > 0)) return;
    await this.claimLoop(signal, true);
  }

  /**
   * The RUN lane, bounded by a slot semaphore (PRD #42 Decision 1). Executes up to
   * WORKER_MAX_CONCURRENT_RUNS issue/ci_fix runs concurrently as tracked promises;
   * a slot is released only when its run settles (the promise resolves/rejects),
   * held the whole time a run is parked at the plan gate inside `runner.execute`
   * (Decision 2). Slot-before-claim: a fresh claim is taken only when a slot is
   * free, so the worker never manufactures a claimed-but-waiting run and
   * `SweepClaimedNeverStarted` semantics are untouched (Decision 8; no new claim
   * SQL). At the default cap of 1 this is the pre-#42 serial loop at the observable
   * level. Mirrors chatClaimLoop's tracked-promise pool. The RUN lane takes no
   * per-execution signal here, but shutdown is ABORT-THEN-DRAIN, not drain-only
   * (PRD #218): `Runner.shutdown()` (from main.ts's SIGTERM handler) aborts each
   * in-flight run's own cancel controller so it unwinds and fetches its committed work
   * back into the worker bare, and the `Promise.allSettled` drain below then awaits
   * those unwinding executes; see below.
   */
  // Both run-based lanes share admission, snapshot and cleanup mechanics. Each poll is
  // bounded by httpTimeoutMs; a failed cycle backs off one poll without blocking siblings.
  private supportsOperatorEval(): boolean {
    return this.config.codexHarness?.advertise === true && this.config.executor === "sdk" &&
      this.executeEvalGrade !== undefined;
  }

  private async claimLoop(signal: AbortSignal, crossCheckLane = false): Promise<void> {
    const cap = crossCheckLane ? this.config.crossCheckSlots : this.config.maxConcurrentRuns;
    const active = crossCheckLane ? this.crossCheckActive : this.runActive;
    const lane = crossCheckLane ? "cross-check" : "run";
    const gate = this.claimGate ?? this.dindMaintenance?.gate ?? this.dindPrune?.gate;
    let loggedAtCapacity = false;
    let loggedQuarantined = false;
    while (!signal.aborted) {
      if (this.outbox?.unusableRootReason?.() !== undefined) {
        await sleep(this.config.pollIntervalMs, signal);
        continue;
      }
      // PRD #1390 M4 (e2e ONLY): the env-gated drop-execution seam pauses claiming (via the
      // shared registry latch) so a silently-dropped run can be observed sitting `queued`
      // before any reclaim. isClaimPausedForE2E() is a constant `false` in production (nothing
      // latches it), so this is a no-op there; the e2e clears it by recreating the agent.
      if (this.activeRuns?.isClaimPausedForE2E()) {
        await sleep(this.config.pollIntervalMs, signal);
        continue;
      }
      // Legacy registration pauses this worker's run lane for conservative pending overflow.
      // Scoped claims count positively owned pending groups against capacity. The conservative
      // snapshot independently protects attributed runs when physical coverage is incomplete.
      // Feature loss restores the legacy unknown-source gate; source protection stays active.
      if (this.activeRuns?.claimsPausedByPendingOverflow(this.client.supportsScopedPendingClaim)) {
        await sleep(this.config.pollIntervalMs, signal);
        continue;
      }
      // issue #2213: a quarantined worker claims nothing (the latch's only release is a container
      // restart). Heartbeats, the outbox drain, terminal reports and journal sweeps run on their own
      // loops and keep going. Same sleep-and-continue shape as the gates above; logged once.
      if (residueQuarantine() !== undefined) {
        if (!loggedQuarantined) {
          this.log.warn(`worker residue quarantine latched; the ${lane} lane claims nothing until the worker restarts`);
          loggedQuarantined = true;
        }
        await sleep(this.config.pollIntervalMs, signal);
        continue;
      }
      if (active.size >= cap) {
        // At capacity: defer the claim (never claim without a free slot) and wake
        // when a slot frees or after a poll. Log once per saturation episode so a
        // saturated worker is observable without spamming while slots stay pinned
        // (Decision 1 — "poll: at capacity"). Suppressed at the
        // default cap of 1, where "busy with the one run" is the steady state, not
        // saturation — this keeps the default path's output identical to pre-#42.
        if (cap > 1 && !loggedAtCapacity) {
          this.log.info(`${lane} lane at capacity, deferring claim`, { active: active.size, cap });
          loggedAtCapacity = true;
        }
        await Promise.race([...active, sleep(this.config.pollIntervalMs, signal)]);
        continue;
      }
      loggedAtCapacity = false;
      // PRD #1809 D5: while the data volume is at or over the soft threshold, take no new
      // claim (the controller logs the transition and has already requested a reclaim). An
      // unknown sample never blocks, and the stop is bounded (DiskPressureController).
      // Same sleep-and-continue shape as the gates above.
      if (this.diskPressure?.claimsBlocked()) {
        await sleep(this.config.pollIntervalMs, signal);
        continue;
      }
      // issue #1759 M3: while the DinD prune holds the claim gate, take no claim (same
      // sleep-and-continue shape as the overflow gate above). Otherwise count this claim as
      // in flight until its run is in `active` (or it returned nothing / failed), so the
      // prune's idle check can never miss a run this claim is about to start.
      if (gate?.claimsClosed() || (gate && !gate.tryEnterClaim())) {
        await sleep(this.config.pollIntervalMs, signal);
        continue;
      }
      let claimed = false;
      let releaseAdmission: (() => void) | undefined;
      try {
        releaseAdmission = await this.terminalRejections?.acquireAdmission(signal);
        if (signal.aborted) continue;
        // issue #2213: a latch landing while the admission await was pending must still stop this claim;
        // nothing is awaited between this recheck and claimRun. The finally releases admission and the
        // next iteration's top-of-loop gate logs and sleeps.
        if (residueQuarantine() !== undefined ||
            this.activeRuns?.claimsPausedByPendingOverflow(this.client.supportsScopedPendingClaim)) continue;
        // PRD #1390 M2a: carry the active-run snapshot on the claim (built from the SAME
        // monotonic epoch counter the heartbeat draws from) so the api's pre-claim dedupe
        // sees this worker's live runs even before the first post-outage heartbeat lands.
        const claim = crossCheckLane
          ? await this.client.claimCrossCheck(this.buildActiveSnapshot(), signal, this.config.httpTimeoutMs)
          : await this.client.claimRun(this.buildActiveSnapshot(), signal, this.config.httpTimeoutMs);
        const guardRequested = claim?.organization_output_guard_required !== undefined;
        if (claim && guardRequested && (claim.organization_output_guard_required !== true || !this.supportsOperatorEval() ||
            crossCheckLane || (claim.kind !== "eval_trial" && claim.kind !== "eval_grade"))) {
          throw new EvalOutputGuardError("eval_output_guard_claim");
        }
        if (claim?.kind === "eval_holdout") {
          throw new Error("eval_holdout requires a dedicated claim lane");
        }
        if (claim && crossCheckLane && claim.kind !== "cross_check") {
          this.log.error("cross-check lane returned a non-cross-check claim; refusing to execute",
            { run_id: claim.run_id, kind: claim.kind });
        } else if (claim && this.activeRuns?.has(claim.run_id)) {
          // PRD #1390 M3 (blocker 7) — belt-and-braces duplicate-claim assertion. The
          // server-side pre-claim dedupe (M3 api) is the real guard; this is the loud last
          // line of defence. The claim loop tracks in-flight PROMISES, not run ids, so a
          // server that ever hands back a run this worker is ALREADY executing (the exact
          // #1390 root cause: a same-worker re-claim of its own live run) would have
          // `runner.execute` serialise a second attempt behind the first through
          // `executionTails`, parking a slot AND opening a gen+1 custody hold. Refuse it:
          // log LOUD (error, greppable, with run_id) and do NOT execute — no slot taken, no
          // hold, no double-execution. `claimed` stays false so the loop backs off one poll
          // rather than tight-looping on a persistently-buggy server. This is ADDITIVE — the
          // Set<Promise> semaphore and the shutdown drain below are untouched.
          if (guardRequested) throw new EvalOutputGuardError("eval_output_guard_claim");
          this.log.error(
            "claim returned a run this worker is already executing; refusing to double-execute",
            { run_id: claim.run_id },
          );
        } else if (claim) {
          // PRD #400 M4b: a DIFF-REVIEW claim is a `task`-kind claim carrying a non-null
          // review_target_run_id — routed to the slim ReviewRunner (clone + diff + reviewer
          // model, report-only) FIRST, before the kind switch, since it is a task by kind
          // but must NOT run the normal task executor. PRD #46: a judge claim rides the same
          // run lane (it counts toward worker capacity, Decision 8) but is executed by the
          // slim JudgeRunner — no clone/worktree/git, just fetch the trace, call the model,
          // post the review.
          // PRD #1906 M4: a profile-bound research claim (`isolated_fetch`) is routed FIRST,
          // before every other dispatch, so no kind or review target can send it to a runner
          // that clones, holds tools beyond the fixed set, or reaches the RunRunner at all.
          // PRD #1976: a profile-bound JOB (`isolated_fetch` on a `job` claim) runs on the JobRunner's
          // lane mode, which applies the same isolated confinement and fails closed without a valid
          // grant or the fetcher config; every other `isolated_fetch` claim stays on the IsolatedRunner.
          const admittedId = claim.run_id.toLowerCase();
          this.admittedRunIds.set(admittedId, (this.admittedRunIds.get(admittedId) ?? 0) + 1);
          const releaseAdmitted = () => {
            const count = this.admittedRunIds.get(admittedId)!;
            if (count === 1) this.admittedRunIds.delete(admittedId);
            else this.admittedRunIds.set(admittedId, count - 1);
          };
          const releaseProtection = this.terminalRejections?.protectExecution(claim.run_id);
          let exec: Promise<void>;
          try {
            exec = claim.kind === "eval_grade"
            ? this.executeEvalGrade?.(claim, signal) ?? Promise.reject(new Error("no eval grade runner wired"))
            : claim.kind === "eval_trial" || claim.eval_trial !== undefined || claim.secrets?.forge_fetch_pat !== undefined
            ? this.runner.execute(claim)
            : claim.kind === "cross_check"
            ? this.crossCheckRunner
              ? this.crossCheckRunner.execute(claim, signal)
              : this.client.reportState(claim.run_id, { status: "failed", claim_generation: claim.claim_generation,
                  failure_reason: "No cross-check runner wired" }).then(() => undefined)
            : claim.isolated_fetch
            ? claim.kind === "job"
              ? this.jobRunner.execute(claim)
              : this.executeIsolated(claim)
            : claim.review_target_run_id
            ? this.reviewRunner.execute(claim, signal)
            : claim.kind === "judge"
              ? this.judgeRunner.execute(claim, signal)
              : claim.kind === "job" ? this.jobRunner.execute(claim)
              : this.runner.execute(claim);
          } catch (err) {
            releaseAdmitted();
            releaseProtection?.();
            if (claim.organization_output_guard_required === true) throw new EvalOutputGuardError("eval_output_guard_refused");
            throw err;
          }
          const run = exec.catch((err) => {
            if (claim.organization_output_guard_required === true) this.log.warn("eval stopped");
            else this.log.warn("claim/execute cycle failed", { error: errMessage(err) });
          });
          claimed = true;
          active.add(run);
          // issue #1759: the ending is activity the DinD prune's custody check orders against.
          void run.finally(() => {
            active.delete(run);
            releaseAdmitted();
            releaseProtection?.();
            this.dindPrune?.noteActivityEnded();
            this.dindMaintenance?.noteActivityEnded();
            this.hibernationPrune?.noteActivityEnded();
          });
        }
      } catch (err) {
        if (err instanceof EvalOutputGuardError) this.log.warn("eval stopped");
        else this.log.warn("claim/execute cycle failed", { error: errMessage(err) });
      } finally {
        releaseAdmission?.();
        gate?.exitClaim();
      }
      // A claim yielded a run: immediately loop to fill the next free slot (up to
      // cap). Otherwise wait a poll before asking again.
      if (!claimed) await sleep(this.config.pollIntervalMs, signal);
    }
    // On shutdown, drain every in-flight run (mirrors chatClaimLoop's drain). Post-#218
    // shutdown is abort-then-drain: `Runner.shutdown()` (main.ts SIGTERM handler) has
    // already aborted each run's cancel controller, so each run unwinds — reaping its
    // agent tree, then fetching its committed work back into the worker bare — and is
    // left NON-terminal for the sweeper to requeue onto the recovered tree. This drain
    // awaits those unwinding fetch-backs, and process exit is gated on `worker.run`, so
    // they complete inside the container's termination grace. The SIGKILL grace is the
    // hard backstop: a stuck run can't wedge shutdown past the grace window.
    //
    // The Set is passed directly rather than spread (PRD #103 M3, oxlint
    // unicorn/no-useless-spread). Equivalent, not merely tidier: Promise.allSettled
    // drains its iterable SYNCHRONOUSLY before any settle callback runs, so the
    // `active.delete(run)` in the `.finally` above cannot mutate it mid-drain and
    // the array copy was buying nothing. The `[...active, sleep(...)]` spreads in
    // the Promise.race calls above STAY — those build a longer array and the spread
    // is load-bearing there.
    await Promise.allSettled(active);
  }

  /**
   * PRD #1906 M4: run an isolated claim on the IsolatedRunner, or fail it closed when none is
   * wired. Never delegates to the RunRunner.
   */
  private async executeIsolated(claim: ClaimResponse): Promise<void> {
    if (this.isolatedRunner) {
      await this.isolatedRunner.execute(claim);
      return;
    }
    this.log.error("isolated claim on a worker without an isolated runner; failing it", { run_id: claim.run_id });
    await this.client
      .reportState(claim.run_id, {
        status: "failed",
        failure_reason: "this worker cannot run a profile-bound research run",
        claim_generation: claim.claim_generation,
      })
      .catch((err) => this.log.warn("could not report the refused isolated claim", { error: errMessage(err) }));
  }

  /**
   * The CHAT lane (PRD #39 Decision 4), independent of and concurrent with the run
   * lane. Polls `?lane=chat` at WORKER_CHAT_POLL_MS and executes up to
   * WORKER_CHAT_SESSIONS chat sessions at once; a fresh claim is only taken when a
   * session slot is free, so a second chat queues server-side until one frees.
   *
   * Concurrency audit (Decision 4): the collaborators shared with the run lane are
   * safe under this concurrency because Node is single-threaded and their shared
   * state is only ever touched synchronously — `Logger.addSecret`/`scrub` mutate and
   * read the secret Set without an await between, so no interleave can corrupt it,
   * and `WorkerClient` holds no mutable per-call state (each request is an
   * independent fetch). Every ChatRunner builds its OWN batcher, redactor, steering,
   * and executor instance, so nothing run-scoped is shared between concurrent chats.
   */
  private async chatClaimLoop(signal: AbortSignal): Promise<void> {
    const active = this.chatActive;
    const gate = this.claimGate ?? this.dindMaintenance?.gate ?? this.dindPrune?.gate;
    let loggedQuarantined = false;
    while (!signal.aborted) {
      if (this.outbox?.unusableRootReason?.() !== undefined) {
        await sleep(this.config.chatPollMs, signal);
        continue;
      }
      // issue #2213: the same quarantine gate as the run lane (see claimLoop).
      if (residueQuarantine() !== undefined) {
        if (!loggedQuarantined) {
          this.log.warn("worker residue quarantine latched; the chat lane claims nothing until the worker restarts");
          loggedQuarantined = true;
        }
        await sleep(this.config.chatPollMs, signal);
        continue;
      }
      if (active.size >= this.config.chatSessions) {
        // All chat slots busy: wake when one frees or after a poll, then re-check.
        await Promise.race([...active, sleep(this.config.chatPollMs, signal)]);
        continue;
      }
      // issue #1759 M3: the same claim gate as the run lane (see claimLoop).
      if (gate?.claimsClosed() || (gate && !gate.tryEnterClaim())) {
        await sleep(this.config.chatPollMs, signal);
        continue;
      }
      let claimed = false;
      try {
        const claim = await this.client.claimChat();
        if (claim) {
          claimed = true;
          // Pass the shutdown signal so an in-flight chat aborts promptly on SIGTERM
          // (the drain below then resolves quickly instead of parking until idle).
          const run = this.chatRunner
            .execute(claim, signal)
            .catch((err) => this.log.warn("chat execute failed", { error: errMessage(err) }));
          active.add(run);
          // issue #1759: the ending is activity the DinD prune's custody check orders against.
          void run.finally(() => {
            active.delete(run);
            this.dindPrune?.noteActivityEnded();
            this.dindMaintenance?.noteActivityEnded();
            this.hibernationPrune?.noteActivityEnded();
          });
        }
      } catch (err) {
        this.log.warn("chat claim/execute cycle failed", { error: errMessage(err) });
      } finally {
        gate?.exitClaim();
      }
      if (!claimed) await sleep(this.config.chatPollMs, signal);
    }
    // On shutdown let in-flight chats drain (each sees the abort via its own cancel).
    // Set passed directly, same reasoning as the run lane's drain above.
    await Promise.allSettled(active);
  }
}
