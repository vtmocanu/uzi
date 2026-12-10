// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { StrictMode, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { RECORDED_EFFECTIVE_SCENARIOS } from "../mocks/data/effectiveSettings";
import type { ScheduleSettingsPreview, ScheduleSettingsPreviewRequest } from "./apiTypes";

const previewScheduleSettings = vi.fn();
vi.mock("./api", () => ({
  api: {
    previewScheduleSettings: (...args: unknown[]) => previewScheduleSettings(...args),
  },
}));

import { api } from "./api";
import { useSchedulePreview } from "./useSchedulePreview";

const responses = RECORDED_EFFECTIVE_SCENARIOS[0].schedule_previews;
const respA = responses[0].response;
const respB = responses[1].response;

const reqA: ScheduleSettingsPreviewRequest = { target: "sweep", model: null, override_subagent_model: false };
const reqB: ScheduleSettingsPreviewRequest = { ...reqA, harness: "codex" };

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flush(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

beforeEach(() => {
  vi.useFakeTimers();
  previewScheduleSettings.mockReset();
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

type Props = { req: ScheduleSettingsPreviewRequest | null; refreshKey?: string; otherRepoIds?: string[] };

function setup(initial: Props, debounceMs = 0, strict = false) {
  const wrapper = strict ? ({ children }: { children: ReactNode }) => <StrictMode>{children}</StrictMode> : undefined;
  return renderHook(({ req, refreshKey, otherRepoIds }: Props) => useSchedulePreview(req, { debounceMs, refreshKey, otherRepoIds }), {
    initialProps: initial,
    wrapper,
  });
}

describe("useSchedulePreview", () => {
  it("null request is idle and fetches nothing", async () => {
    const { result } = setup({ req: null });
    await flush(50);
    expect(result.current.status).toBe("idle");
    expect(previewScheduleSettings).not.toHaveBeenCalled();
  });

  it("loading then ready with a view", async () => {
    previewScheduleSettings.mockResolvedValue(respA);
    const { result } = setup({ req: reqA });
    expect(result.current.status).toBe("loading");
    await flush();
    expect(result.current.status).toBe("ready");
    expect(result.current.preview).toBe(respA);
    expect(result.current.view?.harness?.chosenAtCreate).toBe(true);
    expect(previewScheduleSettings).toHaveBeenCalledTimes(1);
    expect(previewScheduleSettings).toHaveBeenCalledWith(reqA, expect.any(AbortSignal));
  });

  it("hides stale rosters when repo selection changes and intersects the current results", async () => {
    const shared = { id: "shared", name: "Shared Gateway", engine: "codex" };
    const local = { id: "local", name: "Local Gateway", engine: "claude" };
    const first = { ...respA, provider_candidates: [shared, local] };
    const req = { ...reqA, repo_id: "repo-a" };
    previewScheduleSettings.mockResolvedValueOnce(first);
    const { result, rerender } = setup({ req });
    await flush();
    expect(result.current.providerCandidates).toEqual([shared, local]);

    const obsolete = deferred<ScheduleSettingsPreview>();
    previewScheduleSettings.mockResolvedValueOnce(first).mockReturnValueOnce(obsolete.promise);
    rerender({ req, otherRepoIds: ["repo-b"] });
    expect(result.current.providerCandidates).toBeUndefined();
    await flush();

    previewScheduleSettings.mockResolvedValueOnce(first).mockResolvedValueOnce({ ...respA, provider_candidates: [shared] });
    rerender({ req, otherRepoIds: ["repo-c"] });
    await flush();
    expect(previewScheduleSettings).toHaveBeenLastCalledWith({ ...req, repo_id: "repo-c" }, expect.any(AbortSignal));
    expect(result.current.preview).toBe(first);
    expect(result.current.providerCandidates).toEqual([shared]);
    obsolete.resolve({ ...respA, provider_candidates: [local] });
    await act(async () => {});
    expect(result.current.providerCandidates).toEqual([shared]);
  });

  it("checks all repos in batches of at most three and waits for the last roster", async () => {
    const shared = { id: "shared", name: "Shared Gateway", engine: "codex" };
    const missingFromLast = { id: "local", name: "Local Gateway", engine: "claude" };
    const repoIds = ["repo-a", "repo-b", "repo-c", "repo-d", "repo-e", "repo-f", "repo-g"];
    const replies = new Map(repoIds.map((id) => [id, deferred<ScheduleSettingsPreview>()]));
    previewScheduleSettings.mockImplementation((req: ScheduleSettingsPreviewRequest) => replies.get(req.repo_id!)!.promise);
    const requestedRepos = () => previewScheduleSettings.mock.calls.map(([req]) => req.repo_id);
    const { result } = setup({ req: { ...reqA, repo_id: "repo-a" }, otherRepoIds: repoIds.slice(1) });
    await flush();
    expect(requestedRepos()).toEqual(["repo-a", "repo-b", "repo-c"]);

    const roster = { ...respA, provider_candidates: [shared, missingFromLast] };
    for (const id of ["repo-a", "repo-b"]) replies.get(id)!.resolve(roster);
    await flush();
    expect(requestedRepos()).toEqual(["repo-a", "repo-b", "repo-c"]);
    replies.get("repo-c")!.resolve(roster);
    await flush();
    expect(requestedRepos()).toEqual(repoIds.slice(0, 6));
    for (const id of ["repo-d", "repo-e", "repo-f"]) replies.get(id)!.resolve(roster);
    await flush();
    expect(requestedRepos()).toEqual(repoIds);
    expect(result.current.status).toBe("loading");
    expect(result.current.providerCandidates).toBeUndefined();

    replies.get("repo-g")!.resolve({ ...respA, provider_candidates: [shared] });
    await flush();
    expect(result.current.status).toBe("ready");
    expect(result.current.preview).toBe(roster);
    expect(result.current.providerCandidates).toEqual([shared]);
  });

  it("stops scheduling preview batches when no candidate could match every repo", async () => {
    const shared = { id: "shared", name: "Shared Gateway", engine: "codex" };
    previewScheduleSettings.mockImplementation(async ({ repo_id }) => ({
      ...respA, provider_candidates: repo_id === "repo-b" ? [] : [shared],
    }));
    const { result } = setup({
      req: { ...reqA, repo_id: "repo-a" },
      otherRepoIds: ["repo-b", "repo-c", "repo-d", "repo-e"],
    });
    await flush();
    expect(result.current.status).toBe("ready");
    expect(result.current.providerCandidates).toEqual([]);
    expect(previewScheduleSettings.mock.calls.map(([req]) => req.repo_id)).toEqual(["repo-a", "repo-b", "repo-c"]);
  });

  it("aborts a superseded batch and stops dispatching its queued repos", async () => {
    const previous = deferred<ScheduleSettingsPreview>();
    const latest = deferred<ScheduleSettingsPreview>();
    previewScheduleSettings.mockImplementation((req: ScheduleSettingsPreviewRequest) =>
      req.repo_id === "repo-new" ? latest.promise : previous.promise,
    );
    const { result, rerender, unmount } = setup({
      req: { ...reqA, repo_id: "repo-a" },
      otherRepoIds: ["repo-b", "repo-c", "repo-d"],
    });
    await flush();
    const signals = previewScheduleSettings.mock.calls.slice(0, 3).map(([, signal]) => signal);
    expect(signals).toHaveLength(3);
    for (const signal of signals) {
      expect(signal).toBeInstanceOf(AbortSignal);
      expect(signal.aborted).toBe(false);
    }
    rerender({ req: { ...reqA, repo_id: "repo-new" } });
    for (const signal of signals) expect(signal.aborted).toBe(true);
    previous.resolve(respA);
    await flush();
    expect(previewScheduleSettings.mock.calls.map(([req]) => req.repo_id)).toEqual([
      "repo-a", "repo-b", "repo-c", "repo-new",
    ]);
    expect(result.current.status).toBe("loading");

    const latestSignal = previewScheduleSettings.mock.lastCall?.[1];
    expect(latestSignal.aborted).toBe(false);
    unmount();
    expect(latestSignal.aborted).toBe(true);
  });

  it("rejection is error", async () => {
    previewScheduleSettings.mockRejectedValue(new Error("boom"));
    const { result } = setup({ req: reqA });
    await flush();
    expect(result.current.status).toBe("error");
    expect(result.current.view).toBeNull();
  });

  it("a missing api method is error", async () => {
    const saved = (api as unknown as Record<string, unknown>).previewScheduleSettings;
    (api as unknown as Record<string, unknown>).previewScheduleSettings = undefined;
    try {
      const { result } = setup({ req: reqA });
      await flush();
      expect(result.current.status).toBe("error");
    } finally {
      (api as unknown as Record<string, unknown>).previewScheduleSettings = saved;
    }
  });

  it("debounce coalesces to the last request", async () => {
    previewScheduleSettings.mockResolvedValue(respB);
    const { result, rerender } = setup({ req: reqA }, 100);
    await flush(50);
    rerender({ req: reqB });
    await flush(50);
    expect(previewScheduleSettings).not.toHaveBeenCalled();
    await flush(60);
    expect(previewScheduleSettings).toHaveBeenCalledTimes(1);
    expect(previewScheduleSettings).toHaveBeenCalledWith(reqB, expect.any(AbortSignal));
    expect(result.current.status).toBe("ready");
  });

  it("a superseded in-flight response for the same key does not publish after A to B to A", async () => {
    const a1 = deferred<ScheduleSettingsPreview>();
    const a2 = deferred<ScheduleSettingsPreview>();
    previewScheduleSettings.mockReturnValueOnce(a1.promise).mockReturnValueOnce(new Promise(() => {})).mockReturnValueOnce(a2.promise);
    const { result, rerender } = setup({ req: reqA });
    await flush();
    rerender({ req: reqB });
    await flush();
    rerender({ req: reqA });
    await flush();
    expect(previewScheduleSettings).toHaveBeenCalledTimes(3);
    await act(async () => {
      a1.resolve(respB);
      await Promise.resolve();
    });
    await flush();
    expect(result.current.status).toBe("loading");
    await act(async () => {
      a2.resolve(respA);
      await Promise.resolve();
    });
    await flush();
    expect(result.current.status).toBe("ready");
    expect(result.current.preview).toBe(respA);
  });

  it("A to B to A within the debounce window never shows a stale ready", async () => {
    previewScheduleSettings.mockResolvedValue(respA);
    const { result, rerender } = setup({ req: reqA }, 100);
    await flush(100);
    expect(result.current.status).toBe("ready");
    rerender({ req: reqB });
    expect(result.current.status).toBe("loading");
    rerender({ req: reqA });
    await flush(10);
    expect(result.current.status).toBe("loading");
    await flush(100);
    expect(result.current.status).toBe("ready");
    expect(previewScheduleSettings).toHaveBeenCalledTimes(2);
  });

  it("out of order: the older response never replaces the latest", async () => {
    const slowA = deferred<ScheduleSettingsPreview>();
    previewScheduleSettings.mockImplementation((r: ScheduleSettingsPreviewRequest) =>
      r.harness === "codex" ? Promise.resolve(respB) : slowA.promise,
    );
    const { result, rerender } = setup({ req: reqA });
    await flush();
    rerender({ req: reqB });
    await flush();
    expect(result.current.preview).toBe(respB);
    await act(async () => {
      slowA.resolve(respA);
      await Promise.resolve();
    });
    await flush();
    expect(result.current.status).toBe("ready");
    expect(result.current.preview).toBe(respB);
  });

  it("works under StrictMode double effects", async () => {
    previewScheduleSettings.mockResolvedValue(respA);
    const { result } = setup({ req: reqA }, 0, true);
    await flush();
    expect(result.current.status).toBe("ready");
  });

  it("unmount drops the in-flight response without warnings", async () => {
    const err = vi.spyOn(console, "error").mockImplementation(() => {});
    const d = deferred<ScheduleSettingsPreview>();
    previewScheduleSettings.mockReturnValue(d.promise);
    const { unmount } = setup({ req: reqA });
    await flush();
    unmount();
    await act(async () => {
      d.resolve(respA);
      await Promise.resolve();
    });
    expect(err).not.toHaveBeenCalled();
  });

  it("unmount before the debounce fires sends nothing", async () => {
    const { unmount } = setup({ req: reqA }, 100);
    unmount();
    await flush(200);
    expect(previewScheduleSettings).not.toHaveBeenCalled();
  });

  it("a refreshKey change refetches", async () => {
    previewScheduleSettings.mockResolvedValue(respA);
    const { result, rerender } = setup({ req: reqA, refreshKey: "1" });
    await flush();
    expect(result.current.status).toBe("ready");
    rerender({ req: reqA, refreshKey: "2" });
    expect(result.current.status).toBe("loading");
    await flush();
    expect(result.current.status).toBe("ready");
    expect(previewScheduleSettings).toHaveBeenCalledTimes(2);
  });

  it("going back to null returns to idle", async () => {
    previewScheduleSettings.mockResolvedValue(respA);
    const { result, rerender } = setup({ req: reqA });
    await flush();
    rerender({ req: null });
    expect(result.current.status).toBe("idle");
  });
});
