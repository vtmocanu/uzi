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
// The fetcher and the stop predicate are parameters: M3 will poll GET /api/evals/{id}/report after
// the view turns terminal, until the report shows no pending evidence. That report polling is
// deferred to M3; M1 polls only the frozen view.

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
      if (stoppedRef.current) clearTimer();
      setState({ forId, view, renderedSeq: seq, reconnecting: false, unavailable: false, error: null });
    },
    [],
  );

  const read = useCallback(
    (kind: "poll" | "refresh"): number => {
      const seq = ++seqRef.current;
      const forId = idRef.current;
      const ctrl = ctrlRef.current;
      if (!ctrl) return seq;
      if (kind === "poll") pollingRef.current = true;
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
              clearTimer();
              setState((s) => ({ ...(s.forId === forId ? s : initial<T>(forId)), unavailable: true, reconnecting: false }));
              return;
            }
            // A failure older than the rendered view says nothing about the eval now, nor about the
            // connection: a read that started after it already succeeded. It leaves the backoff alone.
            if (seq <= renderedRef.current) return;
            if (kind === "poll") failuresRef.current += 1;
            if (stoppedRef.current) {
              // Nothing is polling to clear `reconnecting`: retry under the backoff until a read
              // succeeds, which renders the settled view and stops polling again.
              stoppedRef.current = false;
              failuresRef.current += 1;
            }
            setState((s) => ({ ...(s.forId === forId ? s : initial<T>(forId)), reconnecting: true, error: err }));
          },
        )
        .finally(() => {
          if (stale()) return;
          if (kind === "poll") {
            pollingRef.current = false;
            schedule(nextDelay());
          } else {
            resumeIfNeeded(nextDelay());
          }
        });
      return seq;
    },
    [nextDelay, render, resumeIfNeeded, schedule],
  );

  useEffect(() => {
    idRef.current = id;
    const ctrl = new AbortController();
    ctrlRef.current = ctrl;
    stoppedRef.current = false;
    pollingRef.current = false;
    failuresRef.current = 0;
    pollRef.current = () => {
      if (!pollingRef.current && !stoppedRef.current) read("poll");
    };
    pollRef.current();
    const onVisibility = () => {
      if (hidden() || stoppedRef.current || pollingRef.current) return;
      clearTimer();
      pollRef.current();
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      ctrl.abort();
      clearTimer();
      pollingRef.current = false;
    };
  }, [id, read]);

  const refresh = useCallback(() => read("refresh"), [read]);

  const applyView = useCallback(
    (view: T) => {
      const seq = ++seqRef.current;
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
