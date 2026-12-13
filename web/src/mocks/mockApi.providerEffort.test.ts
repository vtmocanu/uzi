// @vitest-environment jsdom
//
// Issue #5115: the demo's provider routes mirror the server's model-map effort rules (a present effort
// key must be a level or "off"; entries naming the same gateway model agree on off; no Codex built-in
// slug takes off), and its Test applies an entry's effort the way the server does: a pinned level
// replaces the built-in default, and off sends none whatever was picked.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import slugsFixture from "../../../fixtures/provider-effort-wire/codex-builtin-slugs.json";
import type { ProviderModelMap } from "../lib/apiTypes";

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
  const { MOCK_CODEX_BUILTIN_EFFORT_SLUGS } = await import("./mockApi/providers");
  const { allowed_base_urls: urls } = await mockApi.listProviders();
  return { api: mockApi, url: urls[0], slugs: MOCK_CODEX_BUILTIN_EFFORT_SLUGS };
}

beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(() => {
  vi.useRealTimers();
  window.localStorage.clear();
});

const claude = (url: string, map: unknown) => ({ name: "n", base_url: url, auth_style: "bearer" as const, model_map: map as ProviderModelMap });
const codex = (url: string, map: unknown) => ({ ...claude(url, map), engine: "codex" as const, protocol: "openai_responses" as const });
const refusal = async (p: Promise<unknown>) => {
  const err = await p.then(() => null, (e: unknown) => e as { status: number; message: string });
  expect(err, "the call was accepted").not.toBeNull();
  expect(err!.status).toBe(400);
  return err!.message;
};

describe("mock provider model-map effort validation", () => {
  it("accepts every level and off, and an entry with no effort", async () => {
    const { api, url } = await load();
    const map = {
      haiku: { model: "a", effort: "low" },
      sonnet: { model: "b", effort: "max" },
      opus: { model: "c", effort: "off" },
      fable: { model: "d" },
    };
    const { provider } = await api.createProvider(claude(url, map));
    expect(provider.model_map).toEqual(map);
    expect(Object.keys(provider.model_map.fable!)).toEqual(["model"]);
  });

  it.each([
    ["an empty string", ""],
    ["null", null],
    ["an unknown level", "turbo"],
    ["a non-string", 3],
    ["runtime", "runtime"],
    ["a differently-cased level", "High"],
  ])("refuses effort %s with the server's wording", async (_n, effort) => {
    const { api, url } = await load();
    const msg = await refusal(api.createProvider(claude(url, { haiku: { model: "a", effort } })));
    expect(msg).toBe("effort for haiku must be one of low, medium, high, xhigh, max or off");
  });

  it("refuses a key spelled differently from effort", async () => {
    const { api, url } = await load();
    const msg = await refusal(api.createProvider(claude(url, { haiku: { model: "a", Effort: "high" } })));
    expect(msg).toContain("effort for haiku must be one of");
  });

  it("refuses off on one entry and not on another naming the same model, either case, on create and patch", async () => {
    const { api, url } = await load();
    const msg = await refusal(api.createProvider(claude(url, { haiku: { model: "Shared", effort: "off" }, sonnet: { model: "shared" } })));
    expect(msg).toBe("model map entries haiku and sonnet use the same gateway model, so both or neither must set effort off");
    // Both off, and neither off, are fine; so is a level on one and none on the other.
    await api.createProvider(claude(url, { haiku: { model: "x", effort: "off" }, sonnet: { model: "X", effort: "off" } }));
    const { provider } = await api.createProvider({ ...claude(url, { haiku: { model: "y", effort: "high" }, sonnet: { model: "y" } }), name: "other" });
    expect(provider.id).toBeTruthy();
    await refusal(api.patchProvider(provider.id, { model_map: { haiku: { model: "y", effort: "off" }, sonnet: { model: "y", effort: "low" } } }));
  });

  it("refuses off on a Codex built-in slug and names it, but accepts it on Claude and on an ordinary Codex name", async () => {
    const { api, url } = await load();
    const msg = await refusal(api.createProvider(codex(url, { default: { model: "Corp/gpt-6-astra", effort: "off" } })));
    expect(msg).toBe(
      'effort off is not supported for gateway model "Corp/gpt-6-astra": the Codex runtime applies its own default effort to built-in model "gpt-6-astra"',
    );
    await api.createProvider(codex(url, { default: { model: "gw-code", effort: "off" } }));
    await api.createProvider({ ...claude(url, { haiku: { model: "gpt-6-astra", effort: "off" } }), name: "claude-side" });
    // A level on a built-in slug is not refused.
    await api.createProvider({ ...codex(url, { default: { model: "gpt-6-astra", effort: "high" } }), name: "lvl" });
  });

  it("holds the slug list identical to the shared fixture, and refuses every name the runtime injects effort for", async () => {
    const { api, url, slugs } = await load();
    expect([...slugs]).toEqual(slugsFixture.slugs);
    const injected = slugsFixture.observed.filter((o) => o.effort_injected && /^[A-Za-z0-9._:/@-]{1,256}$/.test(o.name));
    expect(injected.length).toBeGreaterThan(0);
    for (const o of injected) {
      const msg = await refusal(api.createProvider(codex(url, { default: { model: o.name, effort: "off" } })));
      expect(msg, o.name).toContain("effort off is not supported for gateway model");
    }
  });
});

describe("mock Test applies the probe model's effort", () => {
  it("replaces the built-in default with the entry's level (source provider_model)", async () => {
    const { api } = await load();
    const before = (await api.testProvider("prov-gateway")).effort_check;
    expect(before).toMatchObject({ level: "medium", source: "builtin" });
    await api.patchProvider("prov-gateway", { model_map: { haiku: { model: "gateway-small", effort: "xhigh" } } });
    const check = (await api.testProvider("prov-gateway")).effort_check;
    expect(check).toEqual({ outcome: "accepted", level: "xhigh", model: "gateway-small", source: "provider_model" });
  });

  it("keeps a requested level over the entry's, with source requested", async () => {
    const { api } = await load();
    await api.patchProvider("prov-gateway", { model_map: { haiku: { model: "gateway-small", effort: "xhigh" } } });
    expect((await api.testProvider("prov-gateway", "low")).effort_check).toMatchObject({ level: "low", source: "requested" });
  });

  it("is not_run model_effort_off with no level and no source, whatever was picked", async () => {
    const { api } = await load();
    await api.patchProvider("prov-gateway", { model_map: { haiku: { model: "gateway-small", effort: "off" } } });
    for (const picked of [undefined, "high"]) {
      const check = (await api.testProvider("prov-gateway", picked)).effort_check;
      expect(check, String(picked)).toEqual({ outcome: "not_run", model: "gateway-small", reason: "model_effort_off" });
    }
  });

  it("answers the organization key's Test the same way, with or without a level", async () => {
    const { api } = await load();
    const op = (await api.adminListSharedProviders()).providers.find((p) => p.id === "prov-operator-org")!;
    // Without an off entry the admin route still needs a level.
    expect((await api.adminTestOperatorKey(op.id)).effort_check).toMatchObject({ outcome: "not_run", reason: "level_required" });
    await api.adminPatchSharedProvider(op.id, { model_map: { haiku: { model: "org-small", effort: "off" } } });
    for (const picked of [undefined, "high"]) {
      const check = (await api.adminTestOperatorKey(op.id, picked)).effort_check;
      expect(check, String(picked)).toEqual({ outcome: "not_run", model: "org-small", reason: "model_effort_off" });
    }
  });
});
