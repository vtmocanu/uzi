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
 * `wall_exceeded` report names. `latch()` fixes it without an expiry, for a report that is about to be sent.
 *
 * Capture cuts (D10.6). A bound that failed a capture step records the armed deadline that bounded it (`recordCut`,
 * `carry`, `raisable().cut`). A recorded cut changes nothing by itself: only a failure that CARRIES a cut, by
 * identity (`cutOf`), is wall-induced, and `latchCut` then fixes the stop deadline and the acknowledged armed
 * deadline at that cut's own string, which can be earlier than the current deadline.
 */
export class EvalWall implements ExtendableDeadline {
  /** The one error every wall stop throws and aborts with. */
  readonly error = new EvalTrialError("wall_exceeded");
  readonly extendable: boolean;
  private armed: WallDeadline;
  private readonly armedHistory: WallDeadline[];
  private syncedMs: number;
  private holds = 0;
  private stopText: string | undefined;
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

  /** The newest armed deadline every consumer has confirmed it honours: what an acknowledgement may claim as armed. */
  get ackable(): WallDeadline {
    if (this.cutAck !== undefined) return this.cutAck;
    if (this.stopText !== undefined) return this.armed;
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
  get stopDeadlineString(): string | undefined { return this.stopText; }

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
    if (!this.extendable || this.sealed || this.stopText !== undefined || this.fired ||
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

  /** Keeps newly armed deadlines from becoming `ackable` until `sync` says they are honoured. Returns the release. */
  hold(): () => void {
    this.holds++;
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.holds--;
    };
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
    if (this.stopText === undefined) {
      this.stopText = this.armed.text;
      this.stopSite = site;
    }
    return this.stopText;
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
   */
  cutOf(value: unknown, depth = 0): EvalWallCutError | undefined {
    if (typeof value !== "object" || value === null || depth > 4) return undefined;
    if (this.cutErrors.has(value)) return value as EvalWallCutError;
    const carried = this.carriers.get(value);
    if (carried !== undefined) return carried;
    if (value === this.error) return this.expiryCut;
    const named = value as { wallCut?: unknown; actionError?: unknown; cause?: unknown };
    return this.cutOf(named.wallCut, depth + 1) ?? this.cutOf(named.actionError, depth + 1) ?? this.cutOf(named.cause, depth + 1);
  }

  /**
   * A failure carried `cut`: fix the stop deadline and the acknowledged armed deadline at the cut's own pair (first
   * latch wins), then fire, so every later delivery is refused. A later wall decision keeps what was fixed here.
   */
  latchCut(cut: EvalWallCutError): void {
    if (this.stopText === undefined) {
      this.stopText = cut.deadline.text;
      this.stopSite = cut.site;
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

/**
 * Polls the API for a moved deadline on an interval, arms it through the wall, and acknowledges it.
 * One request is in flight at a time, the timer never keeps the process alive, and a failed request is retried by
 * the next tick (the API keeps asking for an acknowledgement until it has one).
 */
export class EvalWallPoller {
  private readonly intervalMs: number;
  private interval: ReturnType<typeof setInterval> | undefined;
  private inFlight: Promise<void> | undefined;
  private stopped = false;
  private readonly stopController = new AbortController();
  private lastAck: string | undefined;
  private lastFailure: string | undefined;

  constructor(private readonly wall: EvalWall, private readonly transport: EvalWallTransport,
    private readonly options: EvalWallPollerOptions = {}) {
    this.intervalMs = options.intervalMs ?? EVAL_WALL_POLL_MS;
  }

  start(): void {
    if (this.stopped || this.interval !== undefined) return;
    this.interval = setInterval(() => { void this.tick(); }, this.intervalMs);
    this.interval.unref();
  }

  /** Stops the interval and cancels a request in flight. Idempotent. */
  stop(): void {
    this.stopped = true;
    if (this.interval !== undefined) clearInterval(this.interval);
    this.interval = undefined;
    this.stopController.abort();
  }

  /**
   * A sync point: waits for the pass in flight (it may have read the acknowledgeable deadline before the caller moved
   * it), then runs one fresh pass, which retries an acknowledgement the API never confirmed and applies a delivery
   * that has arrived. Bounded by `timeoutMs`, best effort, never throws: the next regular tick covers what it missed.
   */
  async syncNow(timeoutMs: number = EVAL_WALL_SYNC_MS): Promise<void> {
    if (this.stopped) return;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const timeout = new Promise<void>(resolve => { timer = setTimeout(resolve, timeoutMs); timer.unref(); });
    try {
      await Promise.race([(async () => { await this.inFlight; await this.tick(); })(), timeout]);
    } catch {
      // Best effort by contract.
    } finally {
      clearTimeout(timer);
    }
  }

  /** One poll-and-acknowledge pass, or the pass already in flight. Never rejects. */
  tick(): Promise<void> {
    if (this.stopped) return Promise.resolve();
    this.inFlight ??= this.pass().finally(() => { this.inFlight = undefined; });
    return this.inFlight;
  }

  private async pass(): Promise<void> {
    if (!this.transport.supported()) return;
    try {
      const delivery = await this.transport.poll(this.stopController.signal);
      if (delivery === undefined || this.stopped) return;
      await this.apply(delivery);
      this.lastFailure = undefined;
    } catch (error) {
      if (this.stopped) return;
      const message = error instanceof Error ? error.message : String(error);
      // One line per distinct failure, not one per tick.
      if (message !== this.lastFailure) this.options.warn?.("eval wall poll failed; retrying on the next tick", { error: message });
      this.lastFailure = message;
    }
  }

  private async apply(delivery: { deadlineAt: string; ackRequested: boolean }): Promise<void> {
    const delivered = parseWallDeadline(delivery.deadlineAt);
    if (delivered === undefined) {
      this.options.warn?.("eval wall delivery carried an unparseable deadline; ignored", {});
      return;
    }
    // A delivery that is not later than the armed deadline is nothing to arm or refuse (an acknowledgement retry).
    let refused: string | undefined;
    const later = isLater(delivered, this.wall.armedDeadline);
    if (later && this.wall.extend(delivered.ms, delivered.text) === "refused")
      refused = delivered.text;
    // A capture cut named an earlier deadline than the current one: the current one is refused, armed or not.
    else if (this.wall.cutLatched && isLater(delivered, this.wall.ackable)) refused = delivered.text;
    // A later delivery, applied or refused, is answered whatever `ack_requested` says; any other one only when asked.
    if (!delivery.ackRequested && !later && refused === undefined) return;
    const armed = this.wall.ackable.text;
    const key = `${armed}|${refused ?? ""}`;
    // The same acknowledgement already recorded by the API changes nothing: do not repeat it every tick.
    if (key === this.lastAck) return;
    const outcome = await this.transport.ack(
      { armedDeadlineAt: armed, ...(refused === undefined ? {} : { refusedDeadlineAt: refused }) }, this.stopController.signal);
    if (outcome === "acked") this.lastAck = key;
  }
}
