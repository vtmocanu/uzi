import { afterEach, describe, expect, it, vi } from "vitest";
vi.mock("./mockApi/shared", async original => ({ ...await original<typeof import("./mockApi/shared")>(), delay: <T>(value: T) => Promise.resolve(value) }));
import { mockApi } from "./mockApi";
import { state } from "./store";
import { mockRuns } from "./data";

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
