// @vitest-environment jsdom
//
// Issue #5112 plan M4: the demo's limited gateway refuses a level with the error body observed from
// the real gateway, and the Test derives "rejected" from that body the way the server does, with a
// narrow mirror of its F3 shape. The outward check carries no gateway text.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// The observed refusal, written out here independently of the mock's own builder.
const observedBody = (quoted: string) =>
  `{"error":{"message":"OpenAIException - unsupported reasoning_effort value: '${quoted}', expected one of ('xhigh','high','low','off')","type":"invalid_request_error","param":null,"code":"400"}}`;

function installStorage(): void {
  const m = new Map<string, string>();
  Object.defineProperty(window, "localStorage", {
    configurable: true,
    value: {
      getItem: (k: string) => (m.has(k) ? m.get(k)! : null),
      setItem: (k: string, v: string) => void m.set(k, String(v)),
      removeItem: (k: string) => void m.delete(k),
      clear: () => m.clear(),
      key: (i: number) => [...m.keys()][i] ?? null,
      get length() {
        return m.size;
      },
    } as Storage,
  });
}

async function load() {
  vi.resetModules();
  installStorage();
  window.localStorage.setItem("uzi_mock_scenario", "providers");
  const { mockApi } = await import("./mockApi");
  const { mockGatewayEffortOutcome } = await import("./mockApi/providers");
  return { api: mockApi, outcome: mockGatewayEffortOutcome };
}

beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(() => {
  vi.useRealTimers();
  window.localStorage.clear();
});

describe("mock gateway effort refusal", () => {
  it("rejects medium through the observed 400 body, on the limited gateway", async () => {
    const { api, outcome } = await load();
    expect(outcome(400, observedBody("medium"), "medium")).toBe("rejected");
    // The seeded team-gateway is the limited one: a Test at medium goes through the same path.
    expect((await api.testProvider("prov-gateway", "medium")).effort_check).toMatchObject({ outcome: "rejected", level: "medium" });
  });

  it("reads a body quoting a different level than the one sent as inconclusive", async () => {
    const { outcome } = await load();
    expect(outcome(400, observedBody("max"), "medium")).toBe("inconclusive");
  });

  it("reads a body outside the observed shape, or a non-400 error, as inconclusive", async () => {
    const { outcome } = await load();
    expect(outcome(400, "not json", "medium")).toBe("inconclusive");
    expect(outcome(400, `{"error":{"message":"unsupported max_tokens value: 'medium', expected one of ('low')"}}`, "medium")).toBe("inconclusive");
    expect(outcome(400, `{"error":{"message":"medium is bad: unsupported reasoning_effort value: 'medium', expected one of ('low')"}}`, "medium")).toBe("inconclusive");
    expect(outcome(500, observedBody("medium"), "medium")).toBe("inconclusive");
  });

  it("takes the exception prefix as optional", async () => {
    const { outcome } = await load();
    expect(outcome(400, `{"error":{"message":"unsupported reasoning_effort value: 'medium', expected one of ('low')"}}`, "medium")).toBe("rejected");
  });

  it("accepts a 2xx answer", async () => {
    const { outcome } = await load();
    expect(outcome(200, "{}", "high")).toBe("accepted");
  });

  it("returns an effort check with no part of the gateway message", async () => {
    const { api } = await load();
    const check = (await api.testProvider("prov-gateway", "medium")).effort_check;
    expect(Object.keys(check ?? {}).sort()).toEqual(["level", "model", "outcome", "source"]);
    const wire = JSON.stringify(check);
    for (const part of ["unsupported", "expected one of", "OpenAIException", "reasoning_effort", "xhigh','high", "invalid_request_error"]) {
      expect(wire).not.toContain(part);
    }
  });
});
