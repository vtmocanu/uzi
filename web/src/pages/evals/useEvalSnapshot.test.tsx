// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import { ApiError } from "../../lib/apiError";
import { useEvalSnapshot } from "./useEvalSnapshot";

type View = { id: string; status: string; n: number };

const settled = (v: View) => v.status !== "running";

// A fetcher whose every call is a deferred promise the test settles by hand, so the order in
// which responses land is the test's choice, not the timers'.
function controlledFetcher() {
  const calls: { id: string; signal: AbortSignal; resolve: (v: View) => void; reject: (e: unknown) => void }[] = [];
  const fetcher = vi.fn((id: string, signal: AbortSignal) =>
    new Promise<View>((resolve, reject) => {
      calls.push({ id, signal, resolve, reject });
      signal.addEventListener("abort", () => reject(new DOMException("The operation was aborted.", "AbortError")));
    }),
  );
  return { fetcher, calls };
}

// An auto-answering fetcher: each call resolves with the next scripted outcome.
function scriptedFetcher(script: (call: number, id: string) => View | Error) {
  let n = 0;
  return vi.fn(async (id: string) => {
    n += 1;
    const out = script(n, id);
    if (out instanceof Error) throw out;
    return out;
  });
}

const flush = () => act(async () => {
  await Promise.resolve();
  await Promise.resolve();
});
const advance = (ms: number) => act(async () => {
  await vi.advanceTimersByTimeAsync(ms);
});

let visibility: DocumentVisibilityState = "visible";
function setVisibility(v: DocumentVisibilityState) {
  visibility = v;
  document.dispatchEvent(new Event("visibilitychange"));
}

beforeEach(() => {
  vi.useFakeTimers();
  visibility = "visible";
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

const running = (n: number, id = "e1"): View => ({ id, status: "running", n });

describe("useEvalSnapshot", () => {
  it("polls every 5 s while running, with one polling read in flight at a time", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    expect(fetcher).toHaveBeenCalledTimes(1);
    // While the first read is still in flight, ticks start no second polling read.
    await advance(20_000);
    expect(fetcher).toHaveBeenCalledTimes(1);
    await act(async () => calls[0].resolve(running(1)));
    expect(result.current.view?.n).toBe(1);
    await advance(4_999);
    expect(fetcher).toHaveBeenCalledTimes(1);
    await advance(1);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await act(async () => calls[1].resolve(running(2)));
    await advance(5_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(result.current.view?.n).toBe(2);
  });

  it("renders a terminal snapshot and stops polling", async () => {
    const fetcher = scriptedFetcher((n) => (n < 3 ? running(n) : { id: "e1", status: "completed", n }));
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    await advance(5_000);
    await advance(5_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(result.current.view?.status).toBe("completed");
    await advance(60_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
  });

  it("stops polling on a draft", async () => {
    const fetcher = scriptedFetcher((n) => ({ id: "e1", status: "draft", n }));
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    expect(result.current.view?.status).toBe("draft");
    await advance(60_000);
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("keeps the last snapshot through a transient failure, backs off, then recovers", async () => {
    const fail = new ApiError(503, "unavailable", { error: "unavailable" });
    const fetcher = scriptedFetcher((n) => (n === 2 || n === 3 ? fail : running(n)));
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    expect(result.current.view?.n).toBe(1);
    await advance(5_000); // read 2 fails
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(result.current.reconnecting).toBe(true);
    expect(result.current.error).toBe(fail);
    expect(result.current.view?.n).toBe(1);
    // First retry waits 10 s, not 5.
    await advance(9_999);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await advance(1); // read 3 fails again
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(result.current.view?.n).toBe(1);
    // Second retry waits 20 s.
    await advance(19_999);
    expect(fetcher).toHaveBeenCalledTimes(3);
    await advance(1); // read 4 succeeds
    expect(fetcher).toHaveBeenCalledTimes(4);
    expect(result.current.reconnecting).toBe(false);
    expect(result.current.error).toBeNull();
    expect(result.current.view?.n).toBe(4);
    // Back to the 5 s interval.
    await advance(5_000);
    expect(fetcher).toHaveBeenCalledTimes(5);
  });

  it("caps the backoff at 60 s", async () => {
    const fetcher = scriptedFetcher(() => new ApiError(502, "bad gateway", null));
    renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush(); // 1 failure -> next in 10 s
    for (const wait of [10_000, 20_000, 40_000, 60_000, 60_000]) {
      const before = fetcher.mock.calls.length;
      await advance(wait - 1);
      expect(fetcher.mock.calls.length).toBe(before);
      await advance(1);
      expect(fetcher.mock.calls.length).toBe(before + 1);
    }
  });

  it("marks a 404 or a 400 unavailable and stops polling", async () => {
    for (const status of [404, 400]) {
      const fetcher = scriptedFetcher(() => new ApiError(status, "eval resource not found", { reason: "eval_resource_not_found" }));
      const { result, unmount } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
      await flush();
      expect(result.current.unavailable).toBe(true);
      expect(result.current.reconnecting).toBe(false);
      await advance(120_000);
      expect(fetcher).toHaveBeenCalledTimes(1);
      unmount();
    }
  });

  it("skips ticks while hidden and refetches at once when visible again", async () => {
    const fetcher = scriptedFetcher((n) => running(n));
    renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    expect(fetcher).toHaveBeenCalledTimes(1);
    act(() => setVisibility("hidden"));
    await advance(30_000);
    expect(fetcher).toHaveBeenCalledTimes(1);
    act(() => setVisibility("visible"));
    await flush();
    expect(fetcher).toHaveBeenCalledTimes(2);
    // The interval restarts from that read.
    await advance(5_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
  });

  it("aborts the in-flight read on unmount and treats the AbortError as neither failure nor backoff", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result, unmount } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    const signal = calls[0].signal;
    expect(result.current.view).toBeNull();
    unmount();
    expect(signal.aborted).toBe(true);
    await flush();
    // No retry and no backoff tick: the AbortError scheduled nothing.
    await advance(120_000);
    expect(fetcher).toHaveBeenCalledTimes(1);
  });

  it("does not count an AbortError as a failure while mounted", async () => {
    const abortErr = new DOMException("aborted", "AbortError");
    const fetcher = scriptedFetcher((n) => (n === 2 ? (abortErr as unknown as Error) : running(n)));
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    await advance(5_000); // read 2 rejects with AbortError
    expect(result.current.reconnecting).toBe(false);
    expect(result.current.error).toBeNull();
    // No backoff: the next tick is the plain 5 s interval.
    await advance(5_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
  });

  it("refresh() starts a new read at once, even while a polling read is in flight", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    expect(fetcher).toHaveBeenCalledTimes(1);
    let seq = 0;
    act(() => {
      seq = result.current.refresh();
    });
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(seq).toBe(2);
    // The refresh lands first and renders; the older polling read lands later and is discarded.
    await act(async () => calls[1].resolve(running(20)));
    expect(result.current.view?.n).toBe(20);
    expect(result.current.renderedSeq).toBe(2);
    await act(async () => calls[0].resolve(running(10)));
    expect(result.current.view?.n).toBe(20);
    expect(result.current.renderedSeq).toBe(2);
  });

  it("renders monotonically: an older read resolving after a newer one is never rendered", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await act(async () => calls[0].resolve(running(1)));
    // Read A (poll, seq 2) starts first; read B (refresh, seq 3) starts second.
    await advance(5_000);
    act(() => {
      result.current.refresh();
    });
    expect(calls).toHaveLength(3);
    const rendered: number[] = [];
    await act(async () => calls[2].resolve(running(300)));
    rendered.push(result.current.view!.n);
    await act(async () => calls[1].resolve(running(200)));
    rendered.push(result.current.view!.n);
    expect(rendered).toEqual([300, 300]);
    expect(result.current.renderedSeq).toBe(3);
  });

  it("ignores a transient failure from a read older than the rendered view", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    act(() => {
      result.current.refresh();
    });
    await act(async () => calls[1].resolve(running(2)));
    await act(async () => calls[0].reject(new ApiError(503, "unavailable", null)));
    expect(result.current.reconnecting).toBe(false);
    expect(result.current.view?.n).toBe(2);
  });

  it("keeps the 5 s interval when a polling read fails after a newer refresh already rendered", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    // Poll (seq 1) is in flight; a refresh (seq 2) starts and renders first.
    act(() => {
      result.current.refresh();
    });
    await act(async () => calls[1].resolve(running(2)));
    expect(result.current.renderedSeq).toBe(2);
    // The stale poll then fails: no backoff, no reconnecting.
    await act(async () => calls[0].reject(new ApiError(503, "unavailable", null)));
    expect(result.current.reconnecting).toBe(false);
    await advance(4_999);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await advance(1);
    expect(fetcher).toHaveBeenCalledTimes(3);
  });

  it("does not reset the backoff on a success that is not rendered (another eval's view)", async () => {
    const { fetcher, calls } = controlledFetcher();
    renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await act(async () => calls[0].resolve(running(1)));
    // Poll 2 fails: the next poll waits 10 s.
    await advance(5_000);
    await act(async () => calls[1].reject(new ApiError(503, "unavailable", null)));
    await advance(10_000);
    expect(calls).toHaveLength(3);
    // Poll 3 answers with another eval's view: dropped, and the backoff still stands.
    await act(async () => calls[2].resolve(running(3, "someone-else")));
    await advance(9_999);
    expect(fetcher).toHaveBeenCalledTimes(3);
    await advance(1);
    expect(fetcher).toHaveBeenCalledTimes(4);
  });

  it("drops a response whose eval id does not match the one asked for", async () => {
    const fetcher = scriptedFetcher((n) => (n === 1 ? running(1, "someone-else") : running(n)));
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    expect(result.current.view).toBeNull();
    expect(result.current.renderedSeq).toBe(0);
    await advance(5_000);
    expect(result.current.view?.n).toBe(2);
  });

  it("drops a late response for a previous id after the id changes", async () => {
    // This fetcher ignores the abort signal, and the late view carries the OLD id it was asked
    // for, so neither the AbortError path nor the idOf check can drop it: only the hook's
    // stale-id guard does.
    const calls: { id: string; signal: AbortSignal; resolve: (v: View) => void }[] = [];
    const fetcher = vi.fn(
      (id: string, signal: AbortSignal) => new Promise<View>((resolve) => calls.push({ id, signal, resolve })),
    );
    const { result, rerender } = renderHook(
      ({ id }) => useEvalSnapshot(id, { fetcher, idOf: (v) => v.id, isSettled: settled }),
      { initialProps: { id: "e1" } },
    );
    rerender({ id: "e2" });
    expect(calls[0].signal.aborted).toBe(true);
    expect(calls[1].id).toBe("e2");
    // e1's read lands late, while e2's first polling read is still in flight.
    await act(async () => calls[0].resolve(running(1, "e1")));
    expect(result.current.view).toBeNull();
    expect(result.current.renderedSeq).toBe(0);
    // The late e1 read is dropped whole: it neither renders nor counts as the end of the polling
    // read, so no tick starts a second read while e2's is still in flight.
    await advance(20_000);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await act(async () => calls[1].resolve(running(2, "e2")));
    expect(result.current.view).toEqual(running(2, "e2"));
    expect(result.current.renderedSeq).toBe(2);
    await advance(5_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(calls[2].id).toBe("e2");
  });

  it("retries a refresh that failed while polling was stopped, then stops again once a read succeeds", async () => {
    const fail = new ApiError(503, "unavailable", { error: "unavailable" });
    const fetcher = scriptedFetcher((n) => (n === 2 || n === 3 ? fail : { id: "e1", status: "draft", n }));
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await flush();
    expect(result.current.view?.status).toBe("draft");
    await advance(60_000);
    expect(fetcher).toHaveBeenCalledTimes(1);
    // A settled (draft) view: refresh() fails while nothing is polling.
    act(() => {
      result.current.refresh();
    });
    await flush();
    expect(fetcher).toHaveBeenCalledTimes(2);
    expect(result.current.reconnecting).toBe(true);
    expect(result.current.error).toBe(fail);
    // It retries under the same backoff as polling: 10 s after one failure, 20 s after two.
    await advance(9_999);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await advance(1); // read 3 fails again
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(result.current.reconnecting).toBe(true);
    await advance(19_999);
    expect(fetcher).toHaveBeenCalledTimes(3);
    await advance(1); // read 4 succeeds
    expect(fetcher).toHaveBeenCalledTimes(4);
    expect(result.current.reconnecting).toBe(false);
    expect(result.current.error).toBeNull();
    expect(result.current.view?.n).toBe(4);
    // The view is still settled, so polling stops again.
    await advance(120_000);
    expect(fetcher).toHaveBeenCalledTimes(4);
  });

  it("applyView renders a mutation's view under a fresh seq and stops polling when it is terminal", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result } = renderHook(() => useEvalSnapshot("e1", { fetcher, idOf: (v) => v.id, isSettled: settled }));
    await act(async () => calls[0].resolve(running(1)));
    let seq = 0;
    act(() => {
      seq = result.current.applyView({ id: "e1", status: "cancelled", n: 9 });
    });
    expect(seq).toBe(2);
    expect(result.current.view?.status).toBe("cancelled");
    await advance(60_000);
    expect(fetcher).toHaveBeenCalledTimes(1);
  });
});

describe("report-mode snapshots", () => {
  it("serializes explicit and foreground reads, rechecks settled reports, and aborts on id change", async () => {
    const { fetcher, calls } = controlledFetcher();
    const { result, rerender } = renderHook(({ id, enabled }) => useEvalSnapshot(id, {
      fetcher, idOf: (v) => v.id, isSettled: settled, enabled, report: true,
    }), { initialProps: { id: "e1", enabled: false } });
    expect(calls).toHaveLength(0);
    rerender({ id: "e1", enabled: true });
    expect(calls).toHaveLength(1);
    act(() => {
      result.current.refresh();
      setVisibility("hidden");
      setVisibility("visible");
      result.current.refresh();
    });
    expect(calls).toHaveLength(1);

    const finished = { ...running(1), status: "completed" };
    await act(async () => calls[0].resolve(finished));
    expect(calls).toHaveLength(2);
    await act(async () => calls[1].resolve(finished));
    await advance(60_000);
    expect(calls).toHaveLength(2);

    act(() => {
      setVisibility("hidden");
      setVisibility("visible");
    });
    expect(calls).toHaveLength(3);
    act(() => { result.current.refresh(); });
    rerender({ id: "e2", enabled: true });
    expect(calls[2].signal.aborted).toBe(true);
    await flush();
    expect(calls.map((call) => call.id)).toEqual(["e1", "e1", "e1", "e2"]);
    expect(result.current.view).toBeNull();
  });

  it("preserves settled report evidence when a foreground refresh fails and retries with backoff", async () => {
    const finished = { ...running(1), status: "completed" };
    const fetcher = scriptedFetcher((call) => call === 2 ? new ApiError(503, "temporary") : finished);
    const { result } = renderHook(() => useEvalSnapshot("e1", {
      fetcher, idOf: (v) => v.id, isSettled: settled, report: true,
    }));
    await flush();
    await act(async () => { result.current.refresh(); });
    expect(result.current.view).toBe(finished);
    expect(result.current.reconnecting).toBe(true);
    await advance(9_999);
    expect(fetcher).toHaveBeenCalledTimes(2);
    await advance(1);
    expect(fetcher).toHaveBeenCalledTimes(3);
    expect(result.current.reconnecting).toBe(false);
    await advance(60_000);
    expect(fetcher).toHaveBeenCalledTimes(3);
  });
});
