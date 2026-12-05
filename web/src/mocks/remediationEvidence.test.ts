// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";

// ?mock=remediation-evidence (issue #4976): two owned runs on the secret-remediation adoption
// hold, so the run page's "What was flagged" panel (issue #4918) and its fallback are reachable in
// the demo. The scenario is read when the store seeds, so each test re-imports a fresh graph.
// Literal ids and values on purpose: this test must fail on its assertions before the scenario
// exists, not on a missing module.
const RUN_A = "run-remediation-evidence";
const RUN_B = "run-remediation-no-evidence";

async function fresh(scenario: string | null) {
  vi.resetModules();
  localStorage.clear();
  if (scenario) localStorage.setItem("uzi_mock_scenario", scenario);
  const { mockApi } = await import("./mockApi");
  const store = await import("./store");
  return { api: mockApi, store };
}

afterEach(() => localStorage.clear());

const HOLD = {
  status: "recovery_wait",
  recovery_wait_cause: "retained_recovery_adoption_failed",
  recovery_wait_detail: "secret_remediation_active",
};

function expectEvidence(run: Record<string, unknown>) {
  expect(run).toMatchObject({ ...HOLD, recovery_wait_reason: "finding_on_source" });
  const finding = run.recovery_wait_finding as Record<string, unknown>;
  expect(finding).toMatchObject({ detector: "gitleaks_rule", attribution: "detector_commit" });
  expect(finding.commit).toMatch(/^[0-9a-f]{12}$/);
  expect(typeof finding.rule_id).toBe("string");
  expect(finding.rule_id).not.toBe("");
  expect(finding).not.toHaveProperty("more");
  expect(finding).not.toHaveProperty("variable");
}

function expectNoEvidence(run: Record<string, unknown>) {
  expect(run.recovery_wait_reason).toBeUndefined();
  expect(run.recovery_wait_finding).toBeUndefined();
}

describe("remediation-evidence mock scenario", () => {
  it("serves run A's evidence on its single-run read", async () => {
    const { api } = await fresh("remediation-evidence");
    expectEvidence((await api.getRun(RUN_A)).run as unknown as Record<string, unknown>);
  });

  it("keeps run A's evidence after navigation drops the scenario selector", async () => {
    const { api } = await fresh("remediation-evidence");
    localStorage.clear(); // RunsList links carry no ?mock=, and the URL has none here either.
    expectEvidence((await api.getRun(RUN_A)).run as unknown as Record<string, unknown>);
  });

  it("serves run B on the same hold with no evidence", async () => {
    const { api } = await fresh("remediation-evidence");
    const run = (await api.getRun(RUN_B)).run as unknown as Record<string, unknown>;
    expect(run).toMatchObject(HOLD);
    expectNoEvidence(run);
  });

  it("lists both runs for navigation without any evidence on a row", async () => {
    const { api } = await fresh("remediation-evidence");
    const summary = (await api.listRuns({ view: "summary" })).runs as unknown as Record<string, unknown>[];
    const legacy = (await api.listRuns()).runs as unknown as Record<string, unknown>[];
    for (const rows of [summary, legacy]) {
      for (const id of [RUN_A, RUN_B]) {
        const row = rows.find((r) => r.id === id);
        expect(row, id).toBeDefined();
        expectNoEvidence(row!);
      }
    }
  });

  it("drops run A's evidence once Cancel moves it off the hold", async () => {
    const { api, store } = await fresh("remediation-evidence");
    await api.submitRunInput(RUN_A, "cancel");
    // Cancel changes only the status here, so this isolates the status guard.
    expect(store.getRun(RUN_A)).toMatchObject({
      status: "failed",
      recovery_wait_cause: "retained_recovery_adoption_failed",
      recovery_wait_detail: "secret_remediation_active",
    });
    expectNoEvidence((await api.getRun(RUN_A)).run as unknown as Record<string, unknown>);
  });

  it("drops run A's evidence when the detail no longer pairs with its reason", async () => {
    const { api, store } = await fresh("remediation-evidence");
    store.patchRun(RUN_A, { recovery_wait_detail: "remediation_proof_unknown" });
    const run = (await api.getRun(RUN_A)).run as unknown as Record<string, unknown>;
    expect(run).toMatchObject({ status: "recovery_wait", recovery_wait_detail: "remediation_proof_unknown" });
    expectNoEvidence(run);
  });

  it("drops run A's evidence when the hold's cause changes", async () => {
    const { api, store } = await fresh("remediation-evidence");
    store.patchRun(RUN_A, { recovery_wait_cause: "worker_requeue_exhausted" });
    const run = (await api.getRun(RUN_A)).run as unknown as Record<string, unknown>;
    expect(run).toMatchObject({ status: "recovery_wait", recovery_wait_detail: "secret_remediation_active" });
    expectNoEvidence(run);
  });

  it("serves neither run without the scenario", async () => {
    const { api } = await fresh(null);
    const summary = (await api.listRuns({ view: "summary" })).runs;
    const legacy = (await api.listRuns()).runs;
    for (const id of [RUN_A, RUN_B]) {
      expect(summary.some((r) => r.id === id)).toBe(false);
      expect(legacy.some((r) => r.id === id)).toBe(false);
      await expect(api.getRun(id)).rejects.toMatchObject({ status: 404 });
    }
  });
});
