// Issue #5142: the extendable wall of one eval trial flight, and the poller that moves it.
//
// The API delivers a later deadline for a running trial (the owner extended the trial's time limit); the worker arms
// it and acknowledges it, or refuses it. Every deadline is kept as a (ms, text) pair: `ms` drives timers and
// comparisons, `text` is the RFC3339Nano string exactly as the API sent it and is the ONLY thing ever echoed back
// (an acknowledgement, a wall-stop report). Never rebuild the text from a Date: `Date.parse` drops sub-millisecond
// digits, so a round-trip would name a different instant than the server's row.
import { EvalTrialError } from "./eval-trial.js";
import type { ExtendableDeadline } from "./git.js";
import type { RaisableDeadline } from "./harness.js";

/** The API feature (and worker protocol capability) of the extendable eval wall. */
export const EVAL_WALL_EXTEND_FEATURE = "eval_wall_extend_v1";

/** How often a running trial asks the API for a moved deadline. */
export const EVAL_WALL_POLL_MS = 3_000;

/** The most a capture sync point waits for its one immediate poll and acknowledgement. */
export const EVAL_WALL_SYNC_MS = 5_000;

/** setTimeout's largest delay; a longer wait is armed in chunks. */
const TIMER_MAX_MS = 2_147_483_647;
/** A wall timer that wakes this much earlier than its deadline is a chunk boundary, not an expiry. */
const CHUNK_SLACK_MS = 1_000;

/** One armed deadline: `ms` for clocks, `text` verbatim from the API, `subMs` the nanoseconds below the millisecond. */
export interface WallDeadline {
  readonly ms: number;
  readonly text: string;
  readonly subMs: number;
}

/** The nanoseconds below the millisecond that `Date.parse` truncates, so two strings in one millisecond still order. */
function subMillisecondNanos(text: string): number {
  const fraction = /\.(\d+)/.exec(text)?.[1];
  return fraction === undefined ? 0 : Number(fraction.padEnd(9, "0").slice(3, 9));
}

/** Parses a delivered deadline; undefined for anything that is not a parseable instant. The text is kept as is. */
export function parseWallDeadline(text: string): WallDeadline | undefined {
  const ms = Date.parse(text);
  return Number.isFinite(ms) ? { ms, text, subMs: subMillisecondNanos(text) } : undefined;
}

function isLater(a: WallDeadline, b: WallDeadline): boolean {
  return a.ms > b.ms || (a.ms === b.ms && a.subMs > b.subMs);
}

export type EvalWallExtendOutcome = "applied" | "refused";

/**
 * One wall bound that fired during artifact capture: where, and at which armed deadline (the pair, so its text is
 * the API's own). An instance is also the typed error that bound raises, and the reason it aborts with, so a failure
 * that carries it by identity is known to be that bound's own failure (see {@link EvalWall.cutOf}).
 */
export class EvalWallCutError extends EvalTrialError {
  constructor(readonly site: string, readonly deadline: WallDeadline) { super("wall_exceeded"); }
}

/** The wall's clock seam: tests drive it without real time. */
export interface EvalWallTimers {
  set(callback: () => void, ms: number): unknown;
  clear(handle: unknown): void;
}

const realTimers: EvalWallTimers = {
  set: (callback, ms) => {
    const handle = setTimeout(callback, ms);
    handle.unref();
    return handle;
  },
  clear: handle => clearTimeout(handle as ReturnType<typeof setTimeout>),
};

export interface EvalWallOptions {
  /** True only for a claim the API marked `wall_extendable`; any other wall refuses every delivery. */
  extendable: boolean;
  timers?: EvalWallTimers;
  now?: () => number;
}

/**
 * The armed deadline of one eval trial flight: one timer, one expiry signal, one set of rules.
 *
 * Latching. `expired(now)` (true) and `fire()` fix `stopDeadlineString`: the exact deadline the trial stopped at.
 * From then on `extend` refuses, so a deadline that arrives after the stop can never change which deadline a
 * `wall_exceeded` report names. `latch()` fixes it without an expiry, for a report that is about to be sent. The first
 * latch wins, except that a failure carrying a capture cut that is earlier than a plain stop replaces that stop (below).
 *
 * Capture cuts (D10.6). A bound that ends a capture step records the armed deadline that bounded it (`recordCut`,
 * `carry`, `raisable().cut`); a bound that fires with no step failing on it records one too. A recorded cut changes
 * nothing by itself: only a failure that CARRIES a cut, by identity (`cutOf`), is wall-induced, and `latchCut` then
 * fixes the stop deadline and the acknowledged armed deadline at that cut's own string, which can be earlier than the
 * current deadline. That holds even after a plain stop already latched: a step that ended at its own earlier bound may
 * be cleaned up past a later deadline whose timer fires first, and the failure that arrives afterwards still proves
 * where the step ended.
 *
 * Acknowledgement. `ackable` is what an acknowledgement may claim as armed. While a holder keeps deadlines back (a
 * capture in progress), it advances only at `sync` points, a plain stop included: a stop says when the clock ran
 * out, not that every bound of the capture honoured the deadline it stopped at. Only a carried cut (`latchCut`)
 * names it before then. When the capture ends without one, its release of the hold is what lets the stopped wall
 * acknowledge the deadline it stopped at (`hold`, `subscribeAckable`).
 */
export class EvalWall implements ExtendableDeadline {
  /** The one error every wall stop throws and aborts with. */
  readonly error = new EvalTrialError("wall_exceeded");
  readonly extendable: boolean;
  private armed: WallDeadline;
  private readonly armedHistory: WallDeadline[];
  private syncedMs: number;
  private holds = 0;
  /** The armed pair the trial stopped at (kept as a pair, so a carried cut can be compared with it). */
  private stop: WallDeadline | undefined;
  private stopSite: string | undefined;
  private sealed = false;
  private fired = false;
  /** A capture cut's own armed pair: what an acknowledgement may claim as armed once that cut has latched. */
  private cutAck: WallDeadline | undefined;
  /** True once any later deadline was delivered, whether it was applied or refused. */
  private touched = false;
  private firstCut: EvalWallCutError | undefined;
  private expiryCut: EvalWallCutError | undefined;
  private readonly cutErrors = new WeakSet<object>();
  private readonly carriers = new WeakMap<object, EvalWallCutError>();
  private handle: unknown;
  private readonly expiry = new AbortController();
  private readonly listeners = new Set<(deadline: WallDeadline) => void>();
  private readonly ackableListeners = new Set<() => void>();
  private readonly timers: EvalWallTimers;
  private readonly now: () => number;

  constructor(initial: WallDeadline, options: EvalWallOptions) {
    this.armed = initial;
    this.armedHistory = [initial];
    this.syncedMs = initial.ms;
    this.extendable = options.extendable;
    this.timers = options.timers ?? realTimers;
    this.now = options.now ?? Date.now;
    this.arm();
  }

  /** The armed deadline in epoch ms. */
  get deadline(): number { return this.armed.ms; }

  /** The armed deadline as a pair. */
  get armedDeadline(): WallDeadline { return this.armed; }

  /** The armed deadline's text, as the API delivered it. */
  get deadlineString(): string { return this.armed.text; }

  /**
   * The newest armed deadline every consumer has confirmed it honours: what an acknowledgement may claim as armed.
   * A latched cut names it. A stopped wall with no holder names the armed deadline the stop fixed; with a holder, a
   * plain stop does not lift the hold (see the class doc).
   */
  get ackable(): WallDeadline {
    if (this.cutAck !== undefined) return this.cutAck;
    if (this.stop !== undefined && this.holds === 0) return this.armed;
    let found = this.armedHistory[0]!;
    for (const entry of this.armedHistory) if (entry.ms <= this.syncedMs) found = entry;
    return found;
  }

  /** True once a later deadline was delivered in this flight (applied or refused). */
  get extensionSeen(): boolean { return this.touched; }

  /** True once a capture cut has latched: every later delivery is refused and the acknowledgement names the cut's pair. */
  get cutLatched(): boolean { return this.cutAck !== undefined; }

  /** The first cut any bound recorded; diagnostic, it never decides a classification. */
  get firstRecordedCut(): EvalWallCutError | undefined { return this.firstCut; }

  /** The exact deadline text the trial stopped at; undefined until the wall is latched. */
  get stopDeadlineString(): string | undefined { return this.stop?.text; }

  /** Where the wall latched (diagnostic text). */
  get latchSite(): string | undefined { return this.stopSite; }

  /** Aborts, with the wall error, when the armed deadline passes. */
  expirySignal(): AbortSignal { return this.expiry.signal; }

  /** Calls `listener` with the new pair after each applied extension; returns the unsubscribe. */
  subscribe(listener: (deadline: WallDeadline) => void): () => void {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  }

  /**
   * Arms a later deadline. Refused (nothing changes) when the claim is not extendable, the wall is latched or
   * sealed, the deadline is not finite or strictly later than the armed one, or it is more than setTimeout's largest
   * delay (2,147,483,647 ms) ahead of now: an over-horizon extension is never armed in chunks. The wall's own clock
   * is read here too: once it has reached the armed deadline the wall has expired whether or not its timer has run
   * yet (event-loop lag), so the extension is refused and `expired` latches the stop at that deadline. Applying an
   * extension re-arms the timer and tells the subscribers; the new pair becomes `ackable` at once unless a holder
   * (see `hold`) is keeping it back.
   */
  extend(ms: number, text: string): EvalWallExtendOutcome {
    const next: WallDeadline = { ms, text, subMs: subMillisecondNanos(text) };
    if (Number.isFinite(ms) && isLater(next, this.armed)) this.touched = true;
    if (!this.extendable || this.sealed || this.stop !== undefined || this.fired ||
        !Number.isFinite(ms) || !isLater(next, this.armed)) return "refused";
    const now = this.now();
    if (this.expired(now) || ms - now > TIMER_MAX_MS) return "refused";
    this.armed = next;
    this.armedHistory.push(next);
    if (this.holds === 0) this.syncedMs = ms;
    this.arm();
    for (const listener of this.listeners) {
      // A listener only reacts to the move; it cannot veto it or break the other listeners.
      try { listener(next); } catch { /* ignored on purpose */ }
    }
    return "applied";
  }

  /**
   * Keeps newly armed deadlines from becoming `ackable` until `sync` says they are honoured, and keeps a plain stop
   * from naming one (only a latched cut does, see `latchCut`). Holds nest: the release of the last one ends it. The
   * release of the last hold on a stopped wall that no cut named moves `ackable` to the armed deadline the stop fixed,
   * and tells the `subscribeAckable` listeners, so the poller can acknowledge it at once rather than on its next regular
   * pass, which a report of that stop could overtake.
   */
  hold(): () => void {
    this.holds++;
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.holds--;
      if (this.holds > 0 || this.stop === undefined || this.cutAck !== undefined) return;
      for (const listener of this.ackableListeners) {
        // A listener only reacts to the move; it cannot break the other listeners.
        try { listener(); } catch { /* ignored on purpose */ }
      }
    };
  }

  /** Calls `listener` when the release of the last hold on a stopped wall that no cut named lets `ackable` reach the
   *  armed deadline the stop fixed (see `hold`); returns the unsubscribe. */
  subscribeAckable(listener: () => void): () => void {
    this.ackableListeners.add(listener);
    return () => { this.ackableListeners.delete(listener); };
  }

  /** A consumer honours every armed deadline up to `ms`: `ackable` advances to the newest such pair. */
  sync(ms: number): void {
    if (Number.isFinite(ms) && ms > this.syncedMs) this.syncedMs = Math.min(ms, this.armed.ms);
  }

  /** True once `now` has reached the armed deadline; the first true latches the wall at that deadline. */
  expired(now: number): boolean {
    if (now < this.armed.ms) return false;
    this.latch("expired");
    return true;
  }

  /** Fixes the stop deadline at the armed one (first call wins) and returns its text. */
  latch(site: string): string {
    if (this.stop === undefined) {
      this.stop = this.armed;
      this.stopSite = site;
    }
    return this.stop.text;
  }

  /** Freezes the armed deadline for the rest of the flight without stopping it: later deliveries are refused. */
  seal(): void { this.sealed = true; }

  /**
   * The deadline passed: latch, then abort the expiry signal once. The first fire records its cut (the armed pair, or
   * `cut` when the caller already holds the bound that failed), which is what `error` carries from then on.
   */
  fire(site: string, cut?: EvalWallCutError): void {
    this.latch(site);
    if (this.fired) return;
    this.fired = true;
    this.expiryCut = cut ?? this.recordCut(site, this.armed.ms);
    this.disarm();
    this.expiry.abort(this.error);
  }

  /** The armed pair a bound of `ms` belongs to: the newest armed pair at exactly that instant, else the newest below it. */
  private pairFor(ms: number): WallDeadline {
    let found: WallDeadline | undefined;
    for (const entry of this.armedHistory) if (entry.ms <= ms) found = entry;
    return found ?? this.armedHistory[0]!;
  }

  /** Records that a bound of `ms` failed a step, and returns the cut a failure of that step carries. First record is kept as `firstRecordedCut`. */
  recordCut(site: string, ms: number): EvalWallCutError {
    const cut = new EvalWallCutError(site, this.pairFor(ms));
    this.cutErrors.add(cut);
    this.firstCut ??= cut;
    return cut;
  }

  /** `recordCut`, with a typed error of someone else's (a Git scope's abort reason) made to carry the cut. */
  carry(error: object, site: string, ms: number): EvalWallCutError {
    const cut = this.recordCut(site, ms);
    this.carriers.set(error, cut);
    return cut;
  }

  /** A Git scope ended on this wall's deadline: its typed error now carries that cut (see `ExtendableDeadline`). */
  noteExpiry(error: Error, site: string, deadline: number): void { this.carry(error, site, deadline); }

  /**
   * The cut `value` carries, by identity only: a cut this wall recorded, an error `carry` marked, or the wall's own
   * expiry error once the wall fired. Looks through `cause`, `actionError` and `wallCut` (a boundary or quiescence
   * failure names the cut that ended its step there); never compares a message.
   *
   * A failure can name more than one cut: a boundary failure is tagged (`wallCut`) with the cut of the boundary's own timer,
   * while a step's typed error inside it (in `actionError` or `cause`) can carry the cut of an earlier bound that stopped
   * the step. A bound can also record a cut that no failure carries (the boundary's own timer, `fire()` and a child's own
   * bound that the boundary absorbs as a soft timeout record theirs when they fire, whether or not a step failed on it);
   * such a cut is attributed to no failure, only to one that carries it. So the step ended at the earliest cut a failure
   * carries: that one is returned, compared by the sub-millisecond aware order of the deadlines, and a tie goes to the
   * first found (`wallCut`, then `actionError`, then `cause`).
   */
  cutOf(value: unknown, depth = 0): EvalWallCutError | undefined {
    if (typeof value !== "object" || value === null || depth > 4) return undefined;
    if (this.cutErrors.has(value)) return value as EvalWallCutError;
    const carried = this.carriers.get(value);
    if (carried !== undefined) return carried;
    if (value === this.error) return this.expiryCut;
    const named = value as { wallCut?: unknown; actionError?: unknown; cause?: unknown };
    let earliest: EvalWallCutError | undefined;
    for (const next of [named.wallCut, named.actionError, named.cause]) {
      const found = this.cutOf(next, depth + 1);
      if (found !== undefined && (earliest === undefined || isLater(earliest.deadline, found.deadline))) earliest = found;
    }
    return earliest;
  }

  /**
   * A failure carried `cut`: fix the stop deadline and the acknowledged armed deadline at the cut's own pair, then
   * fire, so every later delivery is refused. A later wall decision keeps what was fixed here: the first cut latched
   * wins.
   *
   * A plain stop (`latch`, `expired`, `fire`) may have latched first: the timer of a later deadline can fire while a
   * step that ended at its own earlier bound is still being cleaned up, before its failure reaches the caller. The
   * failure carries the cut by identity, so it proves the step ended at that bound; a cut earlier than the plain stop
   * therefore replaces it (`stopDeadlineString` and `latchSite` become the cut's), and a cut equal to it keeps the
   * stop as it is. Either way the cut names the acknowledged armed deadline, as it does with no stop latched yet.
   */
  latchCut(cut: EvalWallCutError): void {
    if (this.cutAck === undefined && (this.stop === undefined || !isLater(cut.deadline, this.stop))) {
      if (this.stop === undefined || isLater(this.stop, cut.deadline)) {
        this.stop = cut.deadline;
        this.stopSite = cut.site;
      }
      this.cutAck = cut.deadline;
    }
    this.fire(cut.site, cut);
  }

  /** The raisable-deadline view a boundary or a quiescence pass follows: the live deadline, its raises, and its cuts. */
  raisable(site: string): RaisableDeadline {
    return {
      current: () => this.armed.ms,
      subscribe: listener => this.subscribe(deadline => listener(deadline.ms)),
      cut: deadlineAt => this.recordCut(site, deadlineAt),
    };
  }

  /** Stops the timer. The expiry signal and the latch are left as they are. */
  dispose(): void { this.disarm(); }

  private disarm(): void {
    if (this.handle !== undefined) this.timers.clear(this.handle);
    this.handle = undefined;
  }

  private arm(): void {
    this.disarm();
    if (this.fired) return;
    const remaining = Math.max(0, this.armed.ms - this.now());
    // Only a deadline beyond the first claim (an extension is never armed this far out) takes more than one timer. A
    // timer that was cut to the horizon wakes at a chunk boundary however little is left, so the tail is armed again
    // and fires at the deadline itself instead of up to CHUNK_SLACK_MS early.
    const chunked = remaining > TIMER_MAX_MS;
    this.handle = this.timers.set(() => {
      this.handle = undefined;
      if (chunked || this.armed.ms - this.now() > CHUNK_SLACK_MS) this.arm();
      else this.fire("timer");
    }, Math.min(remaining, TIMER_MAX_MS));
  }
}

/** What the poller needs from the API client; every call is one bounded request. */
export interface EvalWallTransport {
  /** Read on each tick and again by the client per request: without the feature nothing is polled or sent. */
  supported(): boolean;
  /** The API's current deadline for this trial; undefined when it has nothing to deliver (a stale claim, no support). */
  poll(signal: AbortSignal): Promise<{ deadlineAt: string; ackRequested: boolean } | undefined>;
  ack(request: { armedDeadlineAt: string; refusedDeadlineAt?: string }, signal: AbortSignal): Promise<"acked" | "stale">;
}

export interface EvalWallPollerOptions {
  intervalMs?: number;
  warn?: (message: string, fields: Record<string, unknown>) => void;
}

/** What the last delivery asked of the worker; kept so an acknowledgement it still owes can go out before the next read. */
interface LastDelivery {
  readonly delivered: WallDeadline;
  readonly ackRequested: boolean;
  /** It was later than the armed deadline when it arrived: a later delivery is answered whatever the API asked. */
  readonly later: boolean;
  /** The wall refused to arm it. */
  readonly refusedByWall: boolean;
}

/** One acknowledgement to send, and the armed|refused key the API's answer to it is remembered by. */
interface OwedAck {
  readonly key: string;
  readonly request: { armedDeadlineAt: string; refusedDeadlineAt?: string };
}

/** The pass in flight: its promise, and the abort of its own requests. */
interface PassInFlight {
  readonly done: Promise<void>;
  readonly abort: () => void;
}

/** Resolves when `signal` aborts (at once when it already has). */
function whenAborted(signal: AbortSignal): Promise<void> {
  return new Promise<void>(resolve => {
    if (signal.aborted) resolve();
    else signal.addEventListener("abort", () => resolve(), { once: true });
  });
}

/**
 * Polls the API for a moved deadline on an interval, arms it through the wall, and acknowledges it.
 * One request is in flight at a time, the timer never keeps the process alive, and a failed request is retried by
 * the next tick (the API keeps asking for an acknowledgement until it has one).
 *
 * A pass first sends the acknowledgement the last delivery still owes (the wall may have moved what it can claim as
 * armed since that delivery was answered), and only then reads the API's deadline and applies it. A flush that fails
 * does not stop the read: arming a later deadline matters more than the acknowledgement that follows it.
 *
 * Every request of a pass is bounded by one abort signal of its own: it ends with `stop()`, and, for a sync point,
 * with the sync's budget; a regular pass is cancelled when a sync point starts.
 */
export class EvalWallPoller {
  private readonly intervalMs: number;
  private interval: ReturnType<typeof setInterval> | undefined;
  private inFlight: PassInFlight | undefined;
  private stopped = false;
  private readonly stopController = new AbortController();
  /** The acknowledgement the API has answered last (a 204, or a 409 saying the claim is stale), as armed|refused. */
  private lastAck: string | undefined;
  private lastFailure: string | undefined;
  private last: LastDelivery | undefined;
  private unsubscribeAckable: (() => void) | undefined;

  constructor(private readonly wall: EvalWall, private readonly transport: EvalWallTransport,
    private readonly options: EvalWallPollerOptions = {}) {
    this.intervalMs = options.intervalMs ?? EVAL_WALL_POLL_MS;
  }

  start(): void {
    if (this.stopped || this.interval !== undefined) return;
    this.interval = setInterval(() => { void this.tick(); }, this.intervalMs);
    this.interval.unref();
    // A stopped wall whose capture has just let go of it can now acknowledge the deadline it stopped at: say so at once.
    this.unsubscribeAckable = this.wall.subscribeAckable(() => { void this.syncNow(); });
  }

  /** Stops the interval and cancels a request in flight. Idempotent. */
  stop(): void {
    this.stopped = true;
    if (this.interval !== undefined) clearInterval(this.interval);
    this.interval = undefined;
    this.unsubscribeAckable?.();
    this.unsubscribeAckable = undefined;
    this.stopController.abort();
  }

  /**
   * A sync point: one immediate pass that first flushes the acknowledgement the last delivery still owes (at what
   * `ackable` is now, so a deadline the caller has just confirmed is claimed even if the API is slow to read), then
   * reads the API's deadline and applies it. One abort signal, ended by `timeoutMs` and by `stop()`, bounds every
   * request of the sync, and the budget's end aborts them instead of abandoning them. A regular pass in flight is
   * cancelled first and waited for (it may be the slow request, and it may have read `ackable` before the caller moved
   * it); it never uses up the sync's budget beyond the time it takes to settle. Best effort, never throws: the next
   * regular tick covers what the sync missed.
   */
  async syncNow(timeoutMs: number = EVAL_WALL_SYNC_MS): Promise<void> {
    if (this.stopped) return;
    const budget = new AbortController();
    const timer = setTimeout(() => budget.abort(), timeoutMs);
    timer.unref();
    const bound = AbortSignal.any([this.stopController.signal, budget.signal]);
    const ended = whenAborted(bound);
    try {
      // One request in flight at a time: a pass that is still settling after its abort is waited for, within the budget.
      for (let pass = this.inFlight; pass !== undefined && !bound.aborted; pass = this.inFlight) {
        pass.abort();
        await Promise.race([pass.done, ended]);
      }
      if (bound.aborted || this.inFlight !== undefined) return;
      await Promise.race([this.launch(bound, () => budget.abort()).done, ended]);
    } catch {
      // Best effort by contract.
    } finally {
      clearTimeout(timer);
      // Whatever of this sync's requests is still open ends with it.
      budget.abort();
    }
  }

  /** One poll-and-acknowledge pass, or the pass already in flight. Never rejects. */
  tick(): Promise<void> {
    if (this.stopped) return Promise.resolve();
    return (this.inFlight ?? this.launchRegular()).done;
  }

  private launchRegular(): PassInFlight {
    const own = new AbortController();
    return this.launch(AbortSignal.any([this.stopController.signal, own.signal]), () => own.abort());
  }

  private launch(signal: AbortSignal, abort: () => void): PassInFlight {
    const entry: PassInFlight = {
      abort,
      done: this.pass(signal).finally(() => { if (this.inFlight === entry) this.inFlight = undefined; }),
    };
    this.inFlight = entry;
    return entry;
  }

  /**
   * Flush, then read and apply. An abort of `signal` (the poller stopped, or a sync point took over) is not a failure.
   * The one failure of a pass that is logged is its first; a failure that repeats pass after pass is logged once.
   */
  private async pass(signal: AbortSignal): Promise<void> {
    if (!this.transport.supported()) return;
    let failure: unknown;
    const owed = this.owed();
    if (owed !== undefined) {
      try {
        await this.send(owed, signal);
      } catch (error) {
        failure = error;
      }
      if (signal.aborted) return;
    }
    let applied = false;
    try {
      const delivery = await this.transport.poll(signal);
      if (delivery !== undefined && !signal.aborted) {
        await this.apply(delivery, signal);
        applied = true;
      }
    } catch (error) {
      failure ??= error;
    }
    if (signal.aborted) return;
    if (failure !== undefined) {
      const message = failure instanceof Error ? failure.message : String(failure);
      // One line per distinct failure, not one per tick.
      if (message !== this.lastFailure) this.options.warn?.("eval wall poll failed; retrying on the next tick", { error: message });
      this.lastFailure = message;
    } else if (applied) {
      this.lastFailure = undefined;
    }
  }

  private async apply(delivery: { deadlineAt: string; ackRequested: boolean }, signal: AbortSignal): Promise<void> {
    const delivered = parseWallDeadline(delivery.deadlineAt);
    if (delivered === undefined) {
      this.options.warn?.("eval wall delivery carried an unparseable deadline; ignored", {});
      return;
    }
    // A delivery that is not later than the armed deadline is nothing to arm or refuse (an acknowledgement retry).
    const later = isLater(delivered, this.wall.armedDeadline);
    const refusedByWall = later && this.wall.extend(delivered.ms, delivered.text) === "refused";
    this.last = { delivered, ackRequested: delivery.ackRequested, later, refusedByWall };
    const owed = this.owed();
    if (owed !== undefined) await this.send(owed, signal);
  }

  /**
   * The acknowledgement the last delivery owes, judged against the wall as it is now; undefined when it owes none, or
   * the API has already answered this very body. A capture cut named an earlier deadline than the delivered one: the
   * delivered one is refused, armed or not. A later delivery, applied or refused, is answered whatever `ack_requested`
   * says; any other one only when asked.
   */
  private owed(): OwedAck | undefined {
    const last = this.last;
    if (last === undefined) return undefined;
    const refused = last.refusedByWall || (this.wall.cutLatched && isLater(last.delivered, this.wall.ackable));
    if (!last.ackRequested && !last.later && !refused) return undefined;
    const armed = this.wall.ackable.text;
    const key = `${armed}|${refused ? last.delivered.text : ""}`;
    // The same acknowledgement the API already answered changes nothing: do not repeat it every pass.
    if (key === this.lastAck) return undefined;
    return { key, request: { armedDeadlineAt: armed, ...(refused ? { refusedDeadlineAt: last.delivered.text } : {}) } };
  }

  private async send(owed: OwedAck, signal: AbortSignal): Promise<void> {
    await this.transport.ack(owed.request, signal);
    // Answered: a 204, or a 409 that says the claim is stale (there is nothing left to acknowledge, and the same body
    // would be answered the same way). A failure throws before this line, so it is retried.
    this.lastAck = owed.key;
  }
}
