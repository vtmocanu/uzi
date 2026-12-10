// useEvalSnapshot: the eval detail page's polled snapshot (PRD #4814 M1).
//
// Bespoke rather than usePollWhileVisible (lib/usePollWhileVisible.ts): that hook has no abort
// signal, no backoff and no stop condition, and it renders whichever response lands last. An
// eval view needs all four:
//
//  - ONE readSeq counter per page instance, shared by every read (polling ticks, the refetch on
//    return to visibility, an explicit refresh()). A read takes its seq when it STARTS, and a
//    response renders only when its seq is above the last rendered seq and its eval id matches the
//    one asked for. An older read that lands late is dropped, never rendered (monotonic rendering).
//  - At most ONE polling read in flight. refresh() is separate: it always starts a new read at
//    once, concurrently with a polling read if one is in flight, and returns its seq.
//  - One AbortController per eval id, aborted on unmount or id change. An AbortError is neither a
//    failure nor a backoff trigger.
//  - Ticks are skipped while the document is hidden; becoming visible refetches immediately.
//  - A transient failure keeps the last good snapshot, sets `reconnecting` and backs off
//    exponentially (interval x2 per failure, capped). 404/400 mean the eval is unavailable (a foreign
//    id answers exactly like a missing one): polling stops and the caller renders one generic state.
//  - Polling stops once `isSettled(view)` says so (terminal or draft for the frozen view). A later
//    view that is no longer settled (a confirmed draft) starts it again.
//  - A transient failure of a read made while polling is stopped (a refresh() of a settled view)
//    restarts polling under the same backoff, so `reconnecting` never sticks: the first read that
//    succeeds renders the settled view and stops polling again.
//
// The terminal report serializes all reads, including explicit refreshes. A refresh during a read
// queues one trailing read, so an observation starting before a cleanup action cannot satisfy the
// refresh requested after the action. The light snapshot keeps its concurrent draft refreshes.

import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError } from "../../lib/apiError";

const DEFAULT_INTERVAL_MS = 5000;
const DEFAULT_MAX_BACKOFF_MS = 60_000;

interface Options<T> {
  fetcher: (id: string, signal: AbortSignal) => Promise<T>;
  /** The id a view belongs to; a response for another id is dropped. */
  idOf: (view: T) => string;
  /** True once the view needs no more polling. */
  isSettled: (view: T) => boolean;
  /** Delay mounting the report until the light view has handed off. */
  enabled?: boolean;
  /** End light-view reads (including in-flight refreshes) when the report takes over. */
  handoffWhen?: (view: T) => boolean;
  /** Serialize report reads and refresh them on foregrounding, even when settled. */
  report?: boolean;
  intervalMs?: number;
  maxBackoffMs?: number;
}

interface Snapshot<T> {
  view: T | null;
  /** The readSeq of the rendered view; 0 before the first one. */
  renderedSeq: number;
  /** The newest read failed transiently and polling is retrying; `view` is the last good one. */
  reconnecting: boolean;
  /** The server answered 404 or 400: the eval is missing or not the caller's. */
  unavailable: boolean;
  /** The last transient failure, cleared by the next rendered view. */
  error: unknown;
  /** Starts a new read now and returns its readSeq. */
  refresh: () => number;
  /** Renders a view the caller already holds (a mutation's response) under a fresh readSeq. */
  applyView: (view: T) => number;
}

interface State<T> {
  forId: string;
  view: T | null;
  renderedSeq: number;
  reconnecting: boolean;
  unavailable: boolean;
  error: unknown;
}

const initial = <T,>(forId: string): State<T> => ({
  forId,
  view: null,
  renderedSeq: 0,
  reconnecting: false,
  unavailable: false,
  error: null,
});

function isAbort(err: unknown): boolean {
  return typeof err === "object" && err !== null && (err as { name?: unknown }).name === "AbortError";
}

function isUnavailable(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 404 || err.status === 400);
}

function hidden(): boolean {
  return typeof document !== "undefined" && document.visibilityState === "hidden";
}

export function useEvalSnapshot<T>(id: string, options: Options<T>): Snapshot<T> {
  const enabled = options.enabled ?? true;
  const report = options.report ?? false;
  const intervalMs = options.intervalMs ?? DEFAULT_INTERVAL_MS;
  const maxBackoffMs = options.maxBackoffMs ?? DEFAULT_MAX_BACKOFF_MS;
  const optsRef = useRef(options);
  optsRef.current = options;

  const [state, setState] = useState<State<T>>(() => initial(id));

  // Mutable polling machinery, shared by every read of this page instance.
  const seqRef = useRef(0);
  const renderedRef = useRef(0);
  const idRef = useRef(id);
  const ctrlRef = useRef<AbortController | null>(null);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const pollingRef = useRef(false);
  const stoppedRef = useRef(false);
  const unavailableRef = useRef(false);
  const queuedRef = useRef<number | null>(null);
  const failuresRef = useRef(0);
  // Set by the effect so the read and schedule helpers can call each other without a cycle in
  // the hook's dependency lists.
  const pollRef = useRef<() => void>(() => {});

  const clearTimer = () => {
    if (timerRef.current !== null) clearTimeout(timerRef.current);
    timerRef.current = null;
  };

  const schedule = useCallback(
    (delay: number) => {
      clearTimer();
      if (stoppedRef.current) return;
      timerRef.current = setTimeout(() => {
        timerRef.current = null;
        if (stoppedRef.current) return;
        // A hidden tab skips the tick; the visibility listener refetches on return.
        if (hidden()) {
          schedule(intervalMs);
          return;
        }
        pollRef.current();
      }, delay);
    },
    [intervalMs],
  );

  // The wait before the next polling read: the interval, doubled per consecutive failure, capped.
  const nextDelay = useCallback(() => {
    const failures = failuresRef.current;
    return failures === 0 ? intervalMs : Math.min(intervalMs * 2 ** failures, maxBackoffMs);
  }, [intervalMs, maxBackoffMs]);

  // Polling resumes after a view that still needs it, unless a polling read or a tick is pending.
  const resumeIfNeeded = useCallback((delay: number) => {
    if (!stoppedRef.current && !pollingRef.current && timerRef.current === null) schedule(delay);
  }, [schedule]);

  const render = useCallback(
    (view: T, seq: number, forId: string) => {
      renderedRef.current = seq;
      stoppedRef.current = optsRef.current.isSettled(view);
      unavailableRef.current = false;
      if (stoppedRef.current) clearTimer();
      if (optsRef.current.handoffWhen?.(view)) ctrlRef.current?.abort();
      setState({ forId, view, renderedSeq: seq, reconnecting: false, unavailable: false, error: null });
    },
    [],
  );

  const read = useCallback(
    function readSnapshot(kind: "poll" | "refresh", seq = ++seqRef.current): number {
      const forId = idRef.current;
      const ctrl = ctrlRef.current;
      if (!ctrl || ctrl.signal.aborted) return seq;
      const isPollingRead = kind === "poll" || report;
      if (report && pollingRef.current) {
        queuedRef.current = seq;
        return seq;
      }
      if (isPollingRead) pollingRef.current = true;
      if (report) clearTimer();
      const stale = () => ctrl.signal.aborted || forId !== idRef.current;
      optsRef.current
        .fetcher(forId, ctrl.signal)
        .then(
          (view) => {
            // Backoff follows the reads that render: a late or foreign answer resets nothing.
            if (stale() || seq <= renderedRef.current || optsRef.current.idOf(view) !== forId) return;
            failuresRef.current = 0;
            render(view, seq, forId);
          },
          (err: unknown) => {
            if (stale() || isAbort(err)) return;
            if (isUnavailable(err)) {
              if (seq <= renderedRef.current) return;
              renderedRef.current = seq;
              stoppedRef.current = true;
              unavailableRef.current = true;
              clearTimer();
              setState((s) => ({ ...(s.forId === forId ? s : initial<T>(forId)), unavailable: true, reconnecting: false }));
              return;
            }
            // A failure older than the rendered view says nothing about the eval now, nor about the
            // connection: a read that started after it already succeeded. It leaves the backoff alone.
            if (seq <= renderedRef.current) return;
            if (isPollingRead) failuresRef.current += 1;
            if (stoppedRef.current) {
              // Nothing is polling to clear `reconnecting`: retry under the backoff until a read
              // succeeds, which renders the settled view and stops polling again.
              stoppedRef.current = false;
              if (!isPollingRead) failuresRef.current += 1;
            }
            setState((s) => ({ ...(s.forId === forId ? s : initial<T>(forId)), reconnecting: true, error: err }));
          },
        )
        .finally(() => {
          if (stale()) return;
          if (isPollingRead) {
            pollingRef.current = false;
            const queued = queuedRef.current;
            queuedRef.current = null;
            if (queued !== null && !unavailableRef.current) {
              readSnapshot("refresh", queued);
            } else {
              schedule(nextDelay());
            }
          } else {
            resumeIfNeeded(nextDelay());
          }
        });
      return seq;
    },
    [nextDelay, render, report, resumeIfNeeded, schedule],
  );

  useEffect(() => {
    if (!enabled) return;
    idRef.current = id;
    const ctrl = new AbortController();
    ctrlRef.current = ctrl;
    stoppedRef.current = false;
    unavailableRef.current = false;
    queuedRef.current = null;
    pollingRef.current = false;
    failuresRef.current = 0;
    pollRef.current = () => {
      if (!pollingRef.current && !stoppedRef.current) read("poll");
    };
    if (report && hidden()) schedule(intervalMs);
    else pollRef.current();
    const onVisibility = () => {
      if (hidden() || unavailableRef.current) return;
      if (report) {
        read("refresh");
      } else if (!stoppedRef.current && !pollingRef.current) {
        clearTimer();
        pollRef.current();
      }
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      ctrl.abort();
      ctrlRef.current = null;
      clearTimer();
      pollingRef.current = false;
    };
  }, [enabled, id, intervalMs, read, report, schedule]);

  const refresh = useCallback(() => read("refresh"), [read]);

  const applyView = useCallback(
    (view: T) => {
      const seq = ++seqRef.current;
      if (!ctrlRef.current || ctrlRef.current.signal.aborted) return seq;
      render(view, seq, idRef.current);
      resumeIfNeeded(intervalMs);
      return seq;
    },
    [intervalMs, render, resumeIfNeeded],
  );

  const current = state.forId === id ? state : initial<T>(id);
  return {
    view: current.view,
    renderedSeq: current.renderedSeq,
    reconnecting: current.reconnecting,
    unavailable: current.unavailable,
    error: current.error,
    refresh,
    applyView,
  };
}
