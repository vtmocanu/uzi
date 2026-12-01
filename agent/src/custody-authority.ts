// Transport-shared, proof-scoped custody authority for the retained same-gate handoff (#4158).
//
// While a retained flight has handed its gate back and not yet re-entered recovery, the
// guarded generation-G hold is the only custody of that run's source. A lower-generation
// release/settle request that may still be queued behind a dispatch (or retried by the
// settler) could commit server-side and reset the run, so every maintenance request that
// names a run and a target generation is checked HERE, at dispatch, against the entries a
// runner protected. One authority instance is shared by the runner, the recovery coordinator
// and the settler through the single WorkerClient (WorkerClient.attachCustodyAuthority).
//
// Contract of the check: CustodyFenceRefusal is the only error the custody check raises. It is thrown
// before any I/O, so it means "no POST" for certain; a request that started, or whose
// dispatch is uncertain, never produces it and keeps its existing handling.
//
// Lifting is proof-scoped (never time- or stop-scoped; a flight stop keeps protection, a
// process restart drops it): an applied running ACK for the exact protected claim, an applied
// running ACK for a newer claim on this worker, or a verified terminal run (see
// liftOnTerminalObservation). Every lift re-validates the entry identity token so a stale
// callback can never act on a replaced entry.

import type { RecoveryExactHold } from "./protocol.js";
import { validExactClosedProof } from "./client.js";

/** The only error the dispatch check raises. Thrown before any I/O: the request was NOT sent. */
export class CustodyFenceRefusal extends Error {
  constructor(
    readonly runId: string,
    readonly targetGeneration: number | undefined,
    readonly protectedGeneration: number,
  ) {
    super(`custody fence: run ${runId} generation ${protectedGeneration} is protected; request for ` +
      `${targetGeneration === undefined ? "an unspecified generation" : `generation ${targetGeneration}`} not sent`);
    this.name = "CustodyFenceRefusal";
  }
}

/** The request identity the dispatch check reads. A request with no `runId` is never fenced. */
export interface CustodyDescriptor {
  runId?: string;
  /** The generation the request acts on (release `generation`, settle `predecessor_generation`). */
  targetGeneration?: number;
}

/** What a runner protects: the verified exact guarded hold of its claim at `generation`. */
export interface CustodyEntry {
  readonly runId: string;
  readonly generation: number;
  readonly registrationToken: symbol;
  readonly registerNonce: string;
  readonly holdId: string;
  readonly repoId: string;
}

/** Opaque identity of one installed entry. Replacing the entry mints a new token; every use
 *  after an await goes through {@link CustodyAuthority.isCurrent}. */
export interface CustodyEntryToken {
  readonly entry: CustodyEntry;
}

/** An applied `running` ACK, with the reporting flight's identity and the registry's current one. */
export interface RunningAckProof {
  runId: string;
  generation: number;
  registrationToken: symbol | undefined;
  registerNonce: string | undefined;
  /** The run's current snapshotRegistry token / the client's current register nonce, read by the caller. */
  currentRegistryToken: symbol | undefined;
  currentNonce: string | undefined;
}

const TERMINAL_RUN_STATUSES: ReadonlySet<string> = new Set(["completed", "failed", "cancelled"]);

export class CustodyAuthority {
  private readonly entries = new Map<string, CustodyEntryToken>();

  /** Protect `entry.runId` at `entry.generation`, replacing any prior entry of the same or a lower
   *  generation with a NEW token. A replacement with a LOWER generation than the installed one throws
   *  (a stale bootstrap must never downgrade protection) and leaves the installed entry untouched. */
  protect(entry: CustodyEntry): CustodyEntryToken {
    if (!entry.runId || !Number.isSafeInteger(entry.generation) || entry.generation <= 0 ||
        !entry.registerNonce || !entry.holdId || !entry.repoId) {
      throw new Error("custody entry requires a run, a positive generation, a nonce, a hold and a repo");
    }
    const installed = this.entries.get(entry.runId);
    if (installed && entry.generation < installed.entry.generation) {
      throw new Error(`custody entry for run ${entry.runId} generation ${entry.generation} would downgrade ` +
        `the installed generation ${installed.entry.generation}`);
    }
    const token: CustodyEntryToken = Object.freeze({ entry: Object.freeze({ ...entry }) });
    this.entries.set(entry.runId, token);
    return token;
  }

  isProtected(runId: string): boolean {
    return this.entries.has(runId);
  }

  entry(runId: string): CustodyEntryToken | undefined {
    return this.entries.get(runId);
  }

  /** Every currently protected entry (a snapshot; callers re-validate with {@link isCurrent}). */
  protectedEntries(): CustodyEntryToken[] {
    return [...this.entries.values()];
  }

  /** Whether `token` is still the installed entry for its run. */
  isCurrent(token: CustodyEntryToken): boolean {
    return this.entries.get(token.entry.runId) === token;
  }

  /**
   * Throw {@link CustodyFenceRefusal} when `desc.runId` is protected and the target generation
   * is below the protected one, omitted or not a safe integer. A target at or ABOVE G passes: a
   * newer claim on this worker must be able to release its own exact hold before its first
   * running ACK lifts the entry. Synchronous; nothing is awaited here.
   */
  check(desc: CustodyDescriptor): void {
    if (desc.runId === undefined) return;
    const token = this.entries.get(desc.runId);
    if (!token) return;
    const target = desc.targetGeneration;
    if (target !== undefined && Number.isSafeInteger(target) && target >= token.entry.generation) return;
    throw new CustodyFenceRefusal(desc.runId, target, token.entry.generation);
  }

  /**
   * Lift on an APPLIED running ACK (the caller must only call this for `applied && status ===
   * "running"`). Two proofs: the exact protected claim (same generation, registration token and
   * nonce, all still current), or a newer claim on this worker (higher generation whose token and
   * nonce are the registry's current ones and belong to a different flight than the entry).
   * An older generation, an unrelated run, a mismatched token/nonce or an unset identity never lifts.
   */
  liftOnRunningAck(proof: RunningAckProof): boolean {
    const token = this.entries.get(proof.runId);
    if (!token) return false;
    const e = token.entry;
    if (!Number.isSafeInteger(proof.generation) || proof.generation < e.generation) return false;
    const { registrationToken, registerNonce, currentRegistryToken, currentNonce } = proof;
    if (registrationToken === undefined || registerNonce === undefined || registerNonce === "") return false;
    if (proof.generation === e.generation) {
      if (registrationToken !== e.registrationToken || registerNonce !== e.registerNonce ||
          currentRegistryToken !== e.registrationToken || currentNonce !== e.registerNonce) return false;
      return this.drop(token);
    }
    if (registrationToken === e.registrationToken || registrationToken !== currentRegistryToken ||
        registerNonce !== currentNonce) return false;
    return this.drop(token);
  }

  /**
   * Lift on a verified terminal run. `observation` must be the result of one
   * `getExactRecoveryHold(runId, G, {holdId, repoId})` read (that read validates the exact hold
   * identity, worker and, for a closed hold, the closed proof; an incomplete or failed read never
   * reaches here). Requires: the same run, hold, repo and generation; a terminal run_status
   * (completed/failed/cancelled, because an owner discard can close a hold of a still-live run);
   * current_claim_generation >= G; and state open, or released/discarded with a valid exact closed
   * proof. `token` must still be the installed entry.
   */
  liftOnTerminalObservation(token: CustodyEntryToken, observation: RecoveryExactHold | undefined): boolean {
    if (!this.isCurrent(token) || observation === undefined) return false;
    const e = token.entry;
    if (observation.run_id !== e.runId || observation.hold_id !== e.holdId || observation.repo_id !== e.repoId ||
        observation.generation !== e.generation) return false;
    if (typeof observation.run_status !== "string" || !TERMINAL_RUN_STATUSES.has(observation.run_status)) return false;
    if (!Number.isSafeInteger(observation.current_claim_generation) ||
        observation.current_claim_generation < e.generation) return false;
    if (observation.state === "released" || observation.state === "discarded") {
      if (!validExactClosedProof(observation as unknown as Record<string, unknown>)) return false;
    } else if (observation.state !== "open") return false;
    return this.drop(token);
  }

  /**
   * The settler's sweep helper: read each protected run's exact hold AT MOST ONCE and offer it to
   * {@link liftOnTerminalObservation}. A throw or undefined read keeps protection. Entries are
   * snapshotted first and re-validated after the await, so a replaced entry is never lifted by a
   * stale read. Returns the number of lifts. Never throws.
   */
  async sweepTerminalLifts(
    read: (runId: string, generation: number, expected: { holdId: string; repoId: string }) => Promise<RecoveryExactHold | undefined>,
    signal?: AbortSignal,
  ): Promise<number> {
    let lifted = 0;
    for (const token of this.protectedEntries()) {
      if (signal?.aborted) break;
      const e = token.entry;
      let observation: RecoveryExactHold | undefined;
      try { observation = await read(e.runId, e.generation, { holdId: e.holdId, repoId: e.repoId }); }
      catch { continue; }
      if (this.liftOnTerminalObservation(token, observation)) lifted += 1;
    }
    return lifted;
  }

  private drop(token: CustodyEntryToken): boolean {
    if (!this.isCurrent(token)) return false;
    this.entries.delete(token.entry.runId);
    return true;
  }
}
