import { afterEach, describe, expect, it, vi } from "vitest";
vi.mock("./mockApi/shared", async original => ({ ...await original<typeof import("./mockApi/shared")>(), delay: <T>(value: T) => Promise.resolve(value) }));
import { mockApi } from "./mockApi";
import { state } from "./store";
import { mockRuns } from "./data";
import { evalMockControls } from "./mockApi/evals";

const evalTrialId = "run-kind-eval-trial";
const evalHoldoutId = "run-kind-eval-holdout";
const seeded = ["run-kind-judge", "run-kind-cross-check", "run-kind-issue", evalTrialId, evalHoldoutId];

afterEach(() => {
  for (const id of seeded) state.runs.delete(id);
});

describe("mock adminListRuns run kinds", () => {
  it("omits unlisted kinds while still listing an ordinary active run", async () => {
    state.runs.set("run-kind-judge", { ...mockRuns[0], id: "run-kind-judge", kind: "judge", status: "running" });
    state.runs.set("run-kind-cross-check", { ...mockRuns[0], id: "run-kind-cross-check", kind: "cross_check", status: "running" });
    state.runs.set("run-kind-issue", { ...mockRuns[0], id: "run-kind-issue", kind: "issue", status: "running" });

    const { count } = await mockApi.runsInProgressCount();
    state.runs.set(evalTrialId, { ...mockRuns[0], id: evalTrialId, kind: "eval_trial", status: "running", issue_iid: null });

    state.runs.set(evalHoldoutId, { ...mockRuns[0], id: evalHoldoutId, kind: "eval_holdout", status: "running", issue_iid: null });

    for (const rows of [
      (await mockApi.adminListRuns()).runs,
      (await mockApi.adminListRuns({ view: "summary" })).runs,
      (await mockApi.listRuns()).runs,
      (await mockApi.listRuns({ view: "summary" })).runs,
    ]) {
      const ids = rows.map(r => r.id);
      expect(ids).toContain("run-kind-issue");
      expect(ids).not.toContain("run-kind-judge");
      expect(ids).not.toContain("run-kind-cross-check");
      expect(ids).not.toContain(evalTrialId);
      expect(ids).not.toContain(evalHoldoutId);
      // The non-terminal judge fixture is excluded too.
      expect(ids).not.toContain("run-judge-meta");
    }
    expect((await mockApi.runsInProgressCount()).count).toBe(count);
    await expect(mockApi.setRunCredential(evalHoldoutId, { mode: "auto" })).rejects.toMatchObject({ status: 409 });
  });
});

describe("an owned eval on a carded issue", () => {
  it("does not block starting an ordinary run on that issue", async () => {
    const terminal = ["completed", "failed", "cancelled"];
    let found: { repo: string; iid: number } | undefined;
    for (const [repo, board] of state.boards) {
      const card = board.cards.find(
        (c) => ![...state.runs.values()].some((r) => r.repo_id === repo && r.issue_iid === c.iid && !terminal.includes(r.status)),
      );
      if (card) {
        found = { repo, iid: card.iid };
        break;
      }
    }
    expect(found).toBeDefined();
    const { repo, iid } = found!;
    const before = new Set(state.runs.keys());
    // createRun schedules the demo engine's steps on window timers; fake ones that are dropped with the test.
    vi.stubGlobal("window", globalThis);
    vi.useFakeTimers({ toFake: ["setTimeout"] });
    try {
      const view = await mockApi.createEval({
        repo_id: repo,
        issue_iid: iid,
        idempotency_key: "kinds-eval-key",
        candidates: [
          { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 1 },
          { label: "b", harness: "codex", model: "gpt-5.5", trials: 1 },
        ],
        lead_reviewer: { harness: "claude", model: "claude-opus-4-7" },
      });
      await mockApi.confirmEval(view.id, {
        revision: view.revision,
        confirm_grading: true,
        confirm_cross_grading: true,
        confirm_pairwise_grading: true,
      });
      const trialRun = [...state.runs.values()].find((r) => r.kind === "eval_trial" && r.status === "running" && r.repo_id === repo);
      expect(trialRun).toBeDefined();
      const { run } = await mockApi.createRun(repo, iid, { harness: "claude" }, true);
      expect(run.issue_iid).toBe(iid);
    } finally {
      vi.useRealTimers();
      vi.unstubAllGlobals();
      evalMockControls.reset();
      for (const id of state.runs.keys()) if (!before.has(id)) state.runs.delete(id);
    }
  });
});
