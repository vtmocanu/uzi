import { setTimeout as delay } from "node:timers/promises";
import { TransientRecoveryError } from "./sdk-executor.js";
import { RequestError, RevisionSourceFenceUnavailableError } from "./client.js";
import { PlanRejectedError, PlanRevisionReplacedError, type PlanRevisionOwnerWaitObserver, type PlanRevisionRetryOutcome } from "./executor.js";
import type { CodexOperationSource, RunOwnershipResponse, StateAck, StateRequest } from "./protocol.js";
import type { PlanVerdict, SteeringChannel } from "./steering.js";

export const PLAN_REVISION_RETRY_FEATURE = "plan_revision_retry_v1";

/** A live-flight policy seam, never an operator setting or durable recovery record. */
export interface PlanRevisionRetryPolicy {
  redrives?: number;
  random?: () => number;
  sleep?: (ms: number, signal: AbortSignal) => Promise<void>;
}

export class PlanRevisionRecoveryStoppedError extends Error {
  constructor(message: string, readonly status?: string) {
    super(message);
    this.name = "PlanRevisionRecoveryStoppedError";
  }
}

export class OwnerRevisionAdmissionTimeout extends PlanRevisionRecoveryStoppedError {
  constructor() {
    super("plan revision dispatch admission timed out");
    this.name = "OwnerRevisionAdmissionTimeout";
  }
}

type Report = (request: StateRequest) => Promise<StateAck>;
interface Source { revision: number; request: StateRequest; report: Report }
interface Active {
  id: number; source: Source; used: number; redriveReady: boolean; cause?: unknown;
  replacement?: Extract<PlanVerdict, { kind: "revise" }>;
}

/** Internal unwind, caught only at the silent-recovery entry points below. */
class PlanRevisionWallSpentError extends Error {}

/** What the owner is told about a stop at `claimed`: `excluded` sent no acknowledgment (this flight may not
 * write it), `refused` is an answer from the api, `unconfirmed` is the absence of one (or of its proof).
 */
type ClaimStopNotice = "excluded" | "refused" | "unconfirmed";

/** A stop of the claimed-reclaim acknowledgment that owes the owner exactly one feed notice. Callers
 * still see a PlanRevisionRecoveryStoppedError; the subclass only carries which notice to post.
 */
class ClaimAcknowledgmentStop extends PlanRevisionRecoveryStoppedError {
  constructor(message: string, readonly notice: Exclude<ClaimStopNotice, "excluded">, status?: string) {
    super(message, status);
  }
}

/** Proof waits the acknowledgment may still spend. Passed explicitly, never instance state: dispatch
 * proofs for other flows can run concurrently on the same recovery object.
 */
interface ProofBudget { left: number }

interface Dependencies {
  generation: number;
  steering: Pick<SteeringChannel, "takeRevisionRecoveryControl" | "takeRevisionRecoveryEvent" | "awaitRevisionRecoveryEvent" | "retirePersistedRevision" | "setGateRevision"> &
    Partial<Pick<SteeringChannel, "isDeferredReceiptSignal">>;
  ownership: () => Promise<RunOwnershipResponse>;
  signal: () => AbortSignal;
  checkControl: () => void;
  checkRecoverySupport?: () => void;
  notice: (text: string) => Promise<void>;
  /** Whether this flight may send the one acknowledgment of a retained source gate while the run
   * is still `claimed`. Evaluated at call time; absent means never.
   */
  acknowledgeClaimed?: () => boolean;
  /** Recognises a typed stop or switch the runner's own report path threw. The acknowledgment
   * rethrows it unchanged, with no ownership probe and no resend.
   */
  isControlOutcome?: (error: unknown) => boolean;
  policy?: PlanRevisionRetryPolicy;
}

/** Statuses a source-fenced probe admits. */
const SOURCE_STATUSES: readonly string[] = ["running", "awaiting_approval"];
/** The api's Codex custody set: only the claimed-reclaim acknowledgment's own probes admit `claimed`. */
const CLAIMED_SOURCE_STATUSES: readonly string[] = ["claimed", "running", "awaiting_approval"];
/** The acknowledgment sends its frozen body at most this often, then stops unconfirmed. */
const CLAIM_ACK_MAX_SENDS = 3;
/** Proof waits (250 ms each) the acknowledgment spends after its first complete `claimed` observation. */
const CLAIM_ACK_PROOF_WAITS = 240;

const positive = (n: unknown): n is number => typeof n === "number" && Number.isSafeInteger(n) && n > 0;
const sameIDs = (a: readonly number[] | undefined, b: readonly number[]): boolean =>
  a !== undefined && a.length === b.length && a.every((id, i) => id === b[i]);

/** Owns only this flight's human round, failed-turn allowance and pending predecessors.
 * Reclaim neither restores nor infers any of these relationships.
 */
export class PlanRevisionRecovery {
  private source?: Source;
  private active?: Active;
  private predecessors: number[] = [];
  private readonly taken = new Set<number>();
  private readonly limit: number;
  private readonly sleep: NonNullable<PlanRevisionRetryPolicy["sleep"]>;

  constructor(private readonly deps: Dependencies) {
    const redrives = deps.policy?.redrives;
    this.limit = typeof redrives === "number" && Number.isFinite(redrives)
      ? Math.max(0, Math.min(3, Math.floor(redrives))) : 3;
    this.sleep = deps.policy?.sleep ?? (async (ms, signal) => { await delay(ms, undefined, { signal }); });
  }

  /** A same-gate Claude reclaim can retain omitted payload fields from the server's
   * immutable current presentation. This seeds identity only, never old retry state.
   */
  seed(request: StateRequest, revision: number, report: Report): void {
    if (positive(revision) && positive(this.deps.generation))
      this.source = { request: structuredClone(request), revision, report };
  }

  /** Before the next ownership probe, a cross-check clarification answer settles back to
   * awaiting approval and an ordinary answer returns to running. The worker exempts the
   * owner revision from its local wall budget in either case. */
  get hasActiveRevision(): boolean {
    return this.active !== undefined;
  }

  accept(verdict: PlanVerdict): void {
    if (verdict.kind === "revise" && !verdict.automatic && this.source &&
        positive(verdict.sourceGateRevision) && verdict.sourceGateRevision !== this.source.revision)
      throw new PlanRevisionRecoveryStoppedError("stale feedback cannot replace the active plan revision");
    if (verdict.kind !== "revise" || verdict.automatic || !this.source ||
        !positive(verdict.inputId) || verdict.sourceGateRevision !== this.source.revision) {
      this.active = undefined;
      return;
    }
    if (this.taken.has(verdict.inputId))
      throw new PlanRevisionRecoveryStoppedError("duplicate plan revision cannot restart its driver");
    this.taken.add(verdict.inputId);
    this.active = { id: verdict.inputId, source: this.source, used: 0, redriveReady: false };
  }

  fields(inputId: number | undefined): Partial<StateRequest> {
    const a = this.active;
    if (a && inputId !== a.id)
      throw new PlanRevisionRecoveryStoppedError("publication does not answer the active plan revision");
    return a ? {
      expected_gate_revision: a.source.revision,
      revision_input_id: a.id,
      superseded_revision_input_ids: [...this.predecessors],
    } : {};
  }

  /** Repeatable source proof; never consumes redrive readiness or settles a receipt. */
  dispatchSource(): CodexOperationSource | undefined {
    const a = this.active;
    const presentation = a?.source.request.presentation_id;
    return a && presentation ? { gate_revision: a.source.revision, presentation_id: presentation,
      revision_input_id: a.id } : undefined;
  }

  // Non-lead callers may fail locally and swallow their exception. They must
  // leave the verdict and active revision for the lead to consume.
  assertDispatchSource(expected: CodexOperationSource | undefined, lead = true): void {
    const a = this.active;
    if (a) {
      this.deps.checkControl();
      const verdict = this.deps.steering.takeRevisionRecoveryEvent(a.source.revision, a.id, lead);
      if (verdict?.kind === "cancel") throw new Error("run cancelled");
      if (verdict?.kind === "reject") throw new PlanRejectedError(verdict.reason, a.source.revision);
      if (verdict?.kind === "revise" && !verdict.automatic) {
        if (!lead) throw new PlanRevisionRecoveryStoppedError("plan revision dispatch source changed");
        this.predecessors.push(a.id);
        this.accept(verdict);
        throw new PlanRevisionReplacedError(verdict);
      }
    }
    const current = this.dispatchSource();
    if (JSON.stringify(current) !== JSON.stringify(expected))
      throw new PlanRevisionRecoveryStoppedError("plan revision dispatch source changed");
  }

  async proveDispatchSource(expected: CodexOperationSource | undefined, check: () => void, lead = true): Promise<void> {
    this.assertDispatchSource(expected, lead);
    const a = this.active;
    if (a) await this.confirmSource(a, false, () => { check(); return Infinity; }, true);
    check();
    this.assertDispatchSource(expected, lead);
  }

  /** Called before human revision turns and at fresh epoch admission fences.
   * Repeated source probes spend an allowance only once, when redriveReady is set.
   * A successful clarification does not create a new allowance.
   * Its first probe may find a reclaimed run still `claimed`; the one write this method can make is
   * then the acknowledgment of the run's own retained source presentation, after which the turn
   * is admitted only on an ordinary `running`/`awaiting_approval` proof.
   */
  async beforeTurn(observer?: PlanRevisionOwnerWaitObserver, remainingWallMs?: () => number): Promise<PlanRevisionRetryOutcome> {
    const a = this.active;
    if (!a) return;
    try {
      await this.acknowledgeSource(a, remainingWallMs);
      if (a.redriveReady) {
        if (a.used >= this.limit) {
          return this.retry(a.cause, observer, remainingWallMs);
        }
        const reason = a.cause instanceof TransientRecoveryError && a.cause.idleStallKind === "zero_evidence"
          ? a.cause.providerOrigin ? "silence after a provider-reported rate limit or transport retry" : "No model output within the idle timeout" : "Provider transient exhaustion";
        await this.deps.notice(`${reason} during plan revision ${a.id}; re-driving the failed turn (${a.used + 1}/${this.limit}).`);
        await this.confirmSource(a, false, remainingWallMs);
        a.used++;
        a.redriveReady = false;
      }
    } catch (error) {
      if (error instanceof PlanRevisionWallSpentError) return "wall";
      throw error;
    }
  }

  /** The runner admits typed provider exhaustion and measured Codex revision silence only. */
  async retry(cause: unknown, observer?: PlanRevisionOwnerWaitObserver, remainingWallMs?: () => number): Promise<PlanRevisionRetryOutcome> {
    const a = this.active;
    if (!a) throw cause; // missing source/older API keeps existing compatibility behavior
    a.cause = cause;
    try { return await this.retryOwned(a, cause, observer, remainingWallMs); }
    catch (error) {
      if (!(error instanceof PlanRevisionWallSpentError)) throw error;
      // An extension still needs a charged retry, or the exhausted owner wait.
      a.redriveReady = true;
      return "wall";
    }
  }

  private async retryOwned(a: Active, cause: unknown, observer?: PlanRevisionOwnerWaitObserver,
    remainingWallMs?: () => number): Promise<PlanRevisionRetryOutcome> {
    await this.confirmSource(a, false, remainingWallMs);
    // An id-less legacy presentation still has a source ownership fence, but
    // cannot use the exact-presentation expiry restore. Keep its existing recovery path.
    if (!a.source.request.presentation_id) throw cause;
    if (a.used < this.limit) {
      const random = this.deps.policy?.random?.() ?? Math.random();
      const jitter = Number.isFinite(random) ? Math.max(0, Math.min(1, random)) : 0;
      const backoff = Math.min(30_000, [5_000, 10_000, 20_000][a.used]! * (1 + jitter * 0.2));
      await this.wait(backoff, remainingWallMs);
      await this.confirmSource(a, false, remainingWallMs);
      a.redriveReady = true;
      return;
    }

    const restoreSourceGate = async (owned: RunOwnershipResponse): Promise<void> => {
    if (owned.status !== "awaiting_approval")
      await this.publish(this.sourceRestoreRequest(a), a.source.report, remainingWallMs);
    };
    await restoreSourceGate(await this.confirmSource(a, false, remainingWallMs));
    this.deps.steering.setGateRevision(a.source.revision);
    await this.deps.notice(
      `${a.cause instanceof TransientRecoveryError && a.cause.idleStallKind === "zero_evidence" ? a.cause.providerOrigin ? "silence after a provider-reported rate limit or transport retry. " : "No model output within the idle timeout. " : ""}Plan revision retry allowance exhausted (generation ${this.deps.generation}, source gate ${a.source.revision}, pending revision ${a.id}, ${this.limit} automatic re-drives in this flight). Feedback remains pending; no revised plan answering it has persisted. ` +
      "Use an ordinary revise bound to this source gate for a new revision (owner revisions do not use the run's time budget), if the server's PLAN_MAX_REVISIONS permits. If that cap is exhausted, no further revise/retry is available on this run. " +
      "Cancel and source-bound reject remain available. Approval and follow-up cannot resume this wait. For further changes after the cap, cancel/reject and dispatch a new run. This live gate remains busy and can defer a worker image roll until it ends or existing drain/shutdown policy acts.",
    );
    for (;;) {
      // Same-flight readoption or a delayed running report must not hide the
      // expired gate again. Retain only the captured source under the same fence.
      await restoreSourceGate(await this.confirmSource(a, false, remainingWallMs));
      // Source probes, restoration and notices are recovery work, not owner waiting.
      // Keep the exhausted readiness if an owner extension refuses the wall park:
      // beforeTurn must re-enter this wait, never admit an uncharged reconstruction.
      this.requireRemainingWall(remainingWallMs);
      let verdict: PlanVerdict | undefined = a.replacement;
      if (!verdict) {
        const abort = new AbortController();
        const signal = AbortSignal.any([this.deps.signal(), abort.signal]);
        try {
          try {
            observer?.(true);
            verdict = await Promise.race([
              this.deps.steering.awaitRevisionRecoveryEvent(a.source.revision, a.id, signal),
              this.sleep(30_000, signal).then(() => undefined),
            ]);
          } finally { observer?.(false); }
        } catch (err) {
          this.control(a);
          throw err;
        } finally {
          abort.abort(new Error("revision recovery wait tick ended"));
        }
      }
      if (!verdict) continue;
      if (verdict.kind === "cancel") { this.deps.checkControl(); throw new Error("run cancelled"); }
      if (verdict.kind === "reject") throw new PlanRejectedError(verdict.reason, a.source.revision);
      if (verdict.kind !== "revise" || verdict.automatic) continue;
      // A spent wall can unwind the source probe. Keep a taken replacement so an
      // extension resumes its proof, without taking feedback twice or losing it.
      a.replacement = verdict;
      await this.confirmSource(a, false, remainingWallMs, false, false, undefined, "takenReplacement");
      this.predecessors.push(a.id);
      this.accept(verdict);
      delete a.replacement;
      if (this.active && a.cause instanceof TransientRecoveryError && a.cause.idleStallKind === "zero_evidence") {
        // The replacement still needs a fresh epoch. Charge its first construction
        // at beforeTurn(), without retrying or restoring the exhausted predecessor.
        this.active.cause = a.cause;
        this.active.redriveReady = true;
      }
      throw new PlanRevisionReplacedError(verdict);
    }
  }

  /** Source-fenced sends retain one frozen body after unknown ACKs. A replay can
   * encounter the advanced revision it published, but cannot start provider work.
   */
  async publish(request: StateRequest, report: Report, remainingWallMs?: () => number): Promise<StateAck> {
    const a = this.active;
    if (!a || request.expected_gate_revision === undefined) return report(request);
    let attempted = false;
    for (;;) {
      await this.confirmSource(a, attempted, remainingWallMs);
      let ack: StateAck;
      try { attempted = true; ack = await report(request); }
      catch (err) {
        this.control(a);
        if (err instanceof PlanRevisionRecoveryStoppedError) throw err;
        // Issue #4806: a switch signal a receipt refusal created inside the revision's defer window is a
        // control outcome, not an unknown publication result: never swallow and replay it.
        if (this.deps.steering.isDeferredReceiptSignal?.(err) === true) throw err;
        if (err instanceof RevisionSourceFenceUnavailableError)
          throw new PlanRevisionRecoveryStoppedError("plan revision source-fence support is unavailable");
        if (err instanceof RequestError && err.status >= 400 && err.status < 500 && err.status !== 429)
          throw new PlanRevisionRecoveryStoppedError("source-fenced plan revision publication was refused");
        await this.waitForProof(remainingWallMs);
        continue;
      }
      if (ack.staleClaim || ack.staleRevisionSource)
        throw new PlanRevisionRecoveryStoppedError("plan revision publication lost its source gate or claim", ack.status);
      if (ack.applied === true && ack.status === "awaiting_approval" && positive(ack.gateRevision)) {
        if (request.revision_input_id !== undefined) {
          if (ack.revisionInputId !== request.revision_input_id ||
              !sameIDs(ack.supersededRevisionInputIds, request.superseded_revision_input_ids ?? [])) {
            await this.waitForProof(remainingWallMs); // receipt unknown: replay only, never infer success
            continue;
          }
        } else if (ack.gateRevision !== a.source.revision) {
          throw new PlanRevisionRecoveryStoppedError("source gate changed during revision restoration", ack.status);
        }
        return ack;
      }
      if (ack.status !== undefined && !["running", "awaiting_approval"].includes(ack.status))
        throw new PlanRevisionRecoveryStoppedError("plan revision publication stopped at " + ack.status, ack.status);
      await this.waitForProof(remainingWallMs);
    }
  }

  /** The run's own retained source presentation, restated at its own revision: no plan frame, fresh
   * presentation, epoch or receipt settlement. Restoration and the claimed acknowledgment send it.
   */
  private sourceRestoreRequest(a: Active): StateRequest {
    const restore = { ...a.source.request, status: "awaiting_approval" as const,
      expected_gate_revision: a.source.revision };
    delete restore.adopt_gate_revision;
    delete restore.revision_input_id;
    delete restore.superseded_revision_input_ids;
    return restore;
  }

  /** The first source probe of a human revision turn. A reclaimed run the api kept at `claimed`
   * cannot be worked in place: the api's claimed-never-started sweep resets such a row after a few
   * minutes. The run's own retained source presentation is accepted from `claimed` as a retain (the
   * row becomes awaiting_approval at the same gate revision; a retain never advances the gate), so
   * it is sent once, source-fenced, and the turn is admitted only on an ordinary proof afterwards.
   * Any other status takes the unchanged path. Same-generation server changes are the api's to
   * refuse; nothing here infers them.
   */
  private async acknowledgeSource(a: Active, remainingWallMs?: () => number): Promise<void> {
    // Unbudgeted, as every first probe is: incomplete or unknown evidence keeps waiting.
    const first = await this.confirmSource(a, false, remainingWallMs, false, true);
    if (first.status !== "claimed") return;
    // An id-less legacy gate cannot name the presentation to retain; an enrolled or checkpoint-
    // bearing flight needs state this write does not carry. Neither writes, both stay stopped.
    if (!a.source.request.presentation_id || this.deps.acknowledgeClaimed?.() !== true) {
      await this.claimStopNotice(a, "excluded");
      throw new PlanRevisionRecoveryStoppedError("plan revision recovery stopped at claimed", "claimed");
    }
    const budget: ProofBudget = { left: CLAIM_ACK_PROOF_WAITS };
    try {
      await this.sendClaimAcknowledgment(a, remainingWallMs, budget);
      this.deps.steering.setGateRevision(a.source.revision);
      // Ordinary set: a row still `claimed` fails closed, and no provider turn starts on it.
      await this.confirmSource(a, false, remainingWallMs, false, false, budget);
    } catch (error) {
      if (error instanceof ClaimAcknowledgmentStop) await this.claimStopNotice(a, error.notice);
      // Only the final, ordinary probe can still read `claimed`; a fence stop (changed generation,
      // release, gate or a 404) is not an unconfirmed acknowledgment and posts nothing new.
      else if (error instanceof PlanRevisionRecoveryStoppedError && error.message === "plan revision recovery stopped at claimed")
        await this.claimStopNotice(a, "unconfirmed");
      throw error;
    }
  }

  /** The acknowledgment's own fenced send loop, modelled on publish() for one retained body. Unlike
   * publish it never replays past a moved gate (every probe is exact), propagates the runner's own
   * control outcomes untouched, sends at most CLAIM_ACK_MAX_SENDS times and spends a bounded proof
   * budget. Only the ACK of the send itself confirms it; a probe never infers success.
   */
  private async sendClaimAcknowledgment(a: Active, remainingWallMs: (() => number) | undefined, budget: ProofBudget): Promise<void> {
    const request = this.sourceRestoreRequest(a);
    const unconfirmed = (status?: string) => new ClaimAcknowledgmentStop("plan revision claim acknowledgment unconfirmed", "unconfirmed", status);
    for (let sends = 0;;) {
      await this.confirmSource(a, false, remainingWallMs, false, true, budget);
      let ack: StateAck;
      try { sends++; ack = await a.source.report(request); }
      catch (err) {
        this.control(a); // a cancel keeps precedence over every other outcome
        if (this.deps.isControlOutcome?.(err) === true) throw err;
        if (err instanceof PlanRevisionRecoveryStoppedError) throw err;
        if (this.deps.steering.isDeferredReceiptSignal?.(err) === true) throw err;
        if (err instanceof RevisionSourceFenceUnavailableError)
          throw new PlanRevisionRecoveryStoppedError("plan revision source-fence support is unavailable");
        if (err instanceof RequestError && err.status >= 400 && err.status < 500 && err.status !== 429)
          throw new ClaimAcknowledgmentStop("source-fenced plan revision publication was refused", "refused");
        if (sends >= CLAIM_ACK_MAX_SENDS) throw unconfirmed();
        await this.waitForProof(remainingWallMs, false, budget);
        continue;
      }
      // A returned ACK can carry the run's cancellation: the runner's report path marks the run cancelled
      // before returning a `cancelled` ACK. A cancel keeps precedence and posts no notice, as in the catch above.
      this.control(a);
      // A stale claim is not this flight's to explain: the runner's own report path already stops.
      if (ack.staleClaim)
        throw new PlanRevisionRecoveryStoppedError("plan revision publication lost its source gate or claim", ack.status);
      if (ack.staleRevisionSource)
        throw new ClaimAcknowledgmentStop("plan revision publication lost its source gate or claim", "refused", ack.status);
      if (ack.applied === true && ack.status === "awaiting_approval" && positive(ack.gateRevision)) {
        if (ack.gateRevision !== a.source.revision)
          throw new ClaimAcknowledgmentStop("source gate changed during revision restoration", "refused", ack.status);
        return;
      }
      if (ack.status !== undefined && !SOURCE_STATUSES.includes(ack.status))
        throw new ClaimAcknowledgmentStop("plan revision publication stopped at " + ack.status, "refused", ack.status);
      if (sends >= CLAIM_ACK_MAX_SENDS) throw unconfirmed(ack.status);
      await this.waitForProof(remainingWallMs, false, budget);
    }
  }

  /** One owner-visible status for a flight that stops after its first probe read `claimed`; a failing
   * notice never masks the stop. `claimed` is only that first observation: the later api answers (another
   * status, a stale source) and an unknown outcome are named by `kind`, never as a current status. Only the
   * three integers are interpolated; no server-provided string reaches the feed.
   */
  private async claimStopNotice(a: Active, kind: ClaimStopNotice): Promise<void> {
    const subject = `Plan revision ${a.id} (generation ${this.deps.generation}, source gate ${a.source.revision}) found its run claimed after a declined running report`;
    const text = kind === "excluded"
      ? `${subject}; this flight cannot acknowledge that plan gate (legacy gate, frozen milestones or worker memory enrollment). This flight stops without starting the revision; the server will reschedule or park the run; cancel and redispatch if this repeats.`
      : kind === "refused"
        ? `${subject}; the api refused the retained plan gate acknowledgment. This flight stops without starting the revision; check the run's current state; cancel and redispatch if this repeats.`
        : `${subject}; the outcome of the plan gate acknowledgment is unknown and the plan gate may already be shown. This flight stops without starting the revision; cancel and redispatch if this repeats.`;
    try { await this.deps.notice(text); } catch { /* the stop below is the outcome; a notice is best effort */ }
  }

  published(request: StateRequest, ack: StateAck, report: Report): void {
    if (!ack.applied || ack.status !== "awaiting_approval" || !positive(ack.gateRevision)) return;
    if (request.revision_input_id !== undefined) {
      if (ack.revisionInputId !== request.revision_input_id ||
          !sameIDs(ack.supersededRevisionInputIds, request.superseded_revision_input_ids ?? []))
        throw new PlanRevisionRecoveryStoppedError("revision persistence receipt is unconfirmed");
      this.deps.steering.retirePersistedRevision(ack.revisionInputId, ack.supersededRevisionInputIds!);
      if (ack.supersededRevisionInputIds!.length)
        void this.deps.notice(`Revision ${ack.revisionInputId}'s revised plan persisted; ${ack.supersededRevisionInputIds!.length} earlier pending revision(s) (${ack.supersededRevisionInputIds!.slice(0, 20).join(", ")}${ack.supersededRevisionInputIds!.length > 20 ? ", …" : ""}) were superseded, not successfully answered.`).catch(() => undefined);
      this.predecessors = [];
      this.active = undefined;
    }
    const retained = structuredClone(request);
    delete retained.expected_gate_revision;
    delete retained.revision_input_id;
    delete retained.superseded_revision_input_ids;
    delete retained.adopt_gate_revision;
    this.seed(retained, ack.gateRevision, report);
  }

  private control(a: Active, dispatchProof = false): void {
    this.deps.checkControl(); // sticky cancel wins even over support loss or a queued reject
    if (!dispatchProof) this.deps.checkRecoverySupport?.();
    // Dispatch proofs only observe control; the lead assertion owns consumption.
    const control = this.deps.steering.takeRevisionRecoveryControl(a.source.revision, !dispatchProof);
    if (control?.kind === "cancel") throw new Error("run cancelled");
    if (control?.kind === "reject") throw new PlanRejectedError(control.reason, a.source.revision);
  }

  private async wait(ms: number, remainingWallMs?: () => number, dispatchProof = false): Promise<void> {
    while (ms > 0) {
      if (this.active) this.control(this.active, dispatchProof);
      const slice = Math.min(250, ms, remainingWallMs?.() ?? Infinity);
      if (slice <= 0) break;
      try { await this.sleep(slice, this.deps.signal()); }
      catch (err) { if (this.active) this.control(this.active, dispatchProof); throw err; }
      ms -= slice;
    }
    if (this.active) this.control(this.active, dispatchProof);
  }

  private requireRemainingWall(remainingWallMs?: () => number): void {
    if (remainingWallMs !== undefined && remainingWallMs() <= 0) throw new PlanRevisionWallSpentError();
  }

  /** A `budget` (only the claimed acknowledgment passes one) turns the wait after the last allowed
   * proof into an unconfirmed stop; a spent wall and a control keep precedence over it.
   */
  private async waitForProof(remainingWallMs?: () => number, dispatchProof = false, budget?: ProofBudget): Promise<void> {
    if (this.active) this.control(this.active, dispatchProof);
    this.requireRemainingWall(remainingWallMs);
    if (budget !== undefined && --budget.left < 0)
      throw new ClaimAcknowledgmentStop("plan revision claim acknowledgment unconfirmed", "unconfirmed");
    await this.wait(250, remainingWallMs, dispatchProof);
    this.requireRemainingWall(remainingWallMs);
  }

  /** `admitClaimed` widens the admitted statuses to the api's Codex custody set. Only the claimed
   * acknowledgment's own probes ask for it; every other caller still stops at `claimed`.
   */
  private async confirmSource(a: Active, replay = false, remainingWallMs?: () => number, dispatchProof = false,
    admitClaimed = false, budget?: ProofBudget, proof: "ordinary" | "takenReplacement" = "ordinary"): Promise<RunOwnershipResponse> {
    const admitted = admitClaimed ? CLAIMED_SOURCE_STATUSES : SOURCE_STATUSES;
    for (;;) {
      this.control(a, dispatchProof);
      let owned: RunOwnershipResponse;
      try { owned = await this.deps.ownership(); }
      catch (err) {
        this.control(a, dispatchProof);
        if (err instanceof RequestError && err.status === 404)
          throw new PlanRevisionRecoveryStoppedError("plan revision claim is no longer owned");
        await this.waitForProof(remainingWallMs, dispatchProof, budget);
        continue;
      }
      this.control(a, dispatchProof);
      if ((positive(owned.claim_generation) && owned.claim_generation !== this.deps.generation) || owned.claim_released === true)
        throw new PlanRevisionRecoveryStoppedError("plan revision claim changed or was released", owned.status);
      if (typeof owned.status === "string" && !admitted.includes(owned.status))
        throw new PlanRevisionRecoveryStoppedError("plan revision recovery stopped at " + owned.status, owned.status);
      if (positive(owned.gate_revision) && owned.gate_revision !== a.source.revision && !replay)
        throw new PlanRevisionRecoveryStoppedError("plan revision source gate changed", owned.status);
      const proven = positive(owned.claim_generation) && positive(owned.gate_revision) &&
        owned.claim_released === false && admitted.includes(owned.status);
      // A replacement already taken from the owner gets its own meter once proven.
      // An inconclusive reply still uses the predecessor's remaining proof budget.
      if (proof !== "takenReplacement" || !proven) this.requireRemainingWall(remainingWallMs);
      if (proven) return owned;
      await this.waitForProof(remainingWallMs, dispatchProof, budget); // uncertainty grants neither a provider start nor a write
    }
  }
}
