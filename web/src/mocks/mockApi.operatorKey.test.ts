// @vitest-environment jsdom
//
// PRD #4540 mock fidelity: organization-funded (operator_key) definitions live in a store of their
// own. The owner routes answer 404 for them and only the admin routes manage them, as on the server.
// Recipient side (M2, R7): the demo user's list carries only the definitions they are granted
// (all users or a named grant), projecting the organization key; the user key and Test routes
// answer 409 provider_key_managed_by_organization when granted and 404 otherwise; and a revoked
// selection stays stored but leaves the list. PRD #5028 M2: the same holds for a Codex
// organization-funded definition, selected only as the Codex source.

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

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
  return (await import("./mockApi")).mockApi;
}

const OP = "prov-operator-org";
const GW = "https://gateway.example.com/v1";
const MAP = { haiku: { model: "org-small" } };
const CODEX_ORG = {
  engine: "codex",
  name: "codex-org",
  base_url: GW,
  auth_style: "bearer",
  model_map: { default: { model: "org-code" } },
  credential_mode: "operator_key",
  acknowledge_recipient_trust: true,
} as const;

beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(() => {
  vi.useRealTimers();
  vi.doUnmock("./data");
  window.localStorage.clear();
});

describe("mock organization-funded definitions", () => {
  it("keeps ungranted operator rows out of the user list and answers 404 on every owner route", async () => {
    const api = await load();
    const mine = (await api.listProviders()).providers.map((p) => p.id);
    expect(mine).not.toContain(OP);
    await expect(api.patchProvider(OP, { name: "x" })).rejects.toMatchObject({ status: 404 });
    await expect(api.retireProvider(OP)).rejects.toMatchObject({ status: 404 });
    await expect(api.deleteProvider(OP)).rejects.toMatchObject({ status: 404 });
    await expect(api.putProviderKey(OP, "k")).rejects.toMatchObject({ status: 404 });
    await expect(api.testProvider(OP)).rejects.toMatchObject({ status: 404 });
    await expect(api.setClaudeProviderSource(OP)).rejects.toMatchObject({ status: 404 });
  });

  it("lists the seeded operator definition for the admin with its mode and key state, never a key", async () => {
    const api = await load();
    const row = (await api.adminListSharedProviders()).providers.find((p) => p.id === OP)!;
    expect(row.credential_mode).toBe("operator_key");
    expect(row.operator_key).toMatchObject({ present: true, enabled: true });
    expect(JSON.stringify(row)).not.toMatch(/"key"/);
    const perUser = (await api.adminListSharedProviders()).providers.find((p) => p.id === "prov-shared-platform")!;
    expect(perUser.credential_mode).toBe("per_user_key");
    expect(perUser.operator_key).toBeUndefined();
  });

  it("creates a Claude operator definition with the acknowledgment", async () => {
    const api = await load();
    const base = { name: "new-org", base_url: GW, auth_style: "bearer" as const, model_map: MAP };
    await expect(api.adminCreateSharedProvider({ ...base, engine: "claude", credential_mode: "operator_key" })).rejects.toMatchObject({ status: 400 });
    const { provider } = await api.adminCreateSharedProvider({ ...base, engine: "claude", credential_mode: "operator_key", acknowledge_recipient_trust: true });
    expect(provider.credential_mode).toBe("operator_key");
    expect(provider.operator_key).toMatchObject({ present: false, enabled: false });
    expect((await api.listProviders()).providers.map((p) => p.id)).not.toContain(provider.id);
    await expect(api.adminCreateSharedProvider({ ...base, engine: "claude" })).rejects.toMatchObject({ status: 409, body: { reason: "provider_name_taken" } });
  });

  it("creates and tests a Codex organization key with Responses, Bearer and acknowledgment, granted to nobody yet", async () => {
    const api = await load();
    for (const invalid of [
      { ...CODEX_ORG, acknowledge_recipient_trust: undefined },
      { ...CODEX_ORG, acknowledge_recipient_trust: false },
      { ...CODEX_ORG, auth_style: "x_api_key" as const },
    ]) {
      await expect(api.adminCreateSharedProvider(invalid)).rejects.toMatchObject({ status: 400, body: { reason: "invalid_provider" } });
    }
    const { provider } = await api.adminCreateSharedProvider(CODEX_ORG);
    expect(provider).toMatchObject({
      engine: "codex", protocol: "openai_responses", auth_style: "bearer", model_map: CODEX_ORG.model_map,
      credential_mode: "operator_key", operator_key: { present: false, enabled: false },
    });
    await api.adminPutOperatorKey(provider.id, "organization-key");
    await expect(api.adminTestOperatorKey(provider.id)).resolves.toMatchObject({
      probe: { auth_result: "ok", tool_result: "passed" },
    });
    expect((await api.listProviders()).providers.map((p) => p.id)).not.toContain(provider.id);
  });

  it("sets, disables, tests and deletes the key through the admin routes", async () => {
    const api = await load();
    expect((await api.adminSetOperatorKeyEnabled(OP, false)).provider.operator_key).toMatchObject({ present: true, enabled: false });
    await expect(api.adminTestOperatorKey(OP)).rejects.toMatchObject({ status: 409 });
    expect((await api.adminSetOperatorKeyEnabled(OP, true)).provider.operator_key?.enabled).toBe(true);
    const { probe } = await api.adminTestOperatorKey(OP);
    expect(probe.auth_result).toBe("ok");
    const put = (await api.adminPutOperatorKey(OP, "replacement")).provider;
    expect(put.operator_key).toMatchObject({ present: true, enabled: true });
    expect(put.operator_key?.probe).toBeUndefined();
    const del = (await api.adminDeleteOperatorKey(OP)).provider;
    expect(del.operator_key).toMatchObject({ present: false, enabled: false });
    await expect(api.adminTestOperatorKey(OP)).rejects.toMatchObject({ status: 409 });
  });

  it("refuses the key routes for a per-user definition with provider_not_operator_key", async () => {
    const api = await load();
    const id = "prov-shared-platform";
    for (const call of [
      () => api.adminPutOperatorKey(id, "k"),
      () => api.adminSetOperatorKeyEnabled(id, false),
      () => api.adminDeleteOperatorKey(id),
    ]) {
      await expect(call()).rejects.toMatchObject({ status: 409, body: { reason: "provider_not_operator_key" } });
    }
    // Test only reads operator-mode definitions, so a per-user one is not found.
    await expect(api.adminTestOperatorKey(id)).rejects.toMatchObject({ status: 404 });
    await expect(api.adminPutOperatorKey("nope", "k")).rejects.toMatchObject({ status: 404 });
  });

  it("deletes an operator definition from the admin list", async () => {
    const api = await load();
    await expect(api.adminDeleteSharedProvider(OP)).resolves.toEqual({ deleted: true, deleted_key_count: 0 });
    expect((await api.adminListSharedProviders()).providers.map((p) => p.id)).not.toContain(OP);
  });

  it("allows a key on a retired definition and keeps the enablement on replace", async () => {
    const api = await load();
    await api.adminSetOperatorKeyEnabled(OP, false);
    expect((await api.adminPutOperatorKey(OP, "next")).provider.operator_key).toMatchObject({ present: true, enabled: false });
    await api.adminRetireSharedProvider(OP);
    expect((await api.adminPutOperatorKey(OP, "again")).provider.operator_key).toMatchObject({ present: true, enabled: false });
    expect((await api.adminSetOperatorKeyEnabled(OP, true)).provider.operator_key?.enabled).toBe(true);
    await expect(api.adminTestOperatorKey(OP)).rejects.toMatchObject({ status: 409, body: { reason: "provider_retired" } });
  });

  it("answers a keyless enable, disable or delete with a bare 404 and a keyless Test with a bare 409", async () => {
    const api = await load();
    await api.adminDeleteOperatorKey(OP);
    for (const call of [() => api.adminSetOperatorKeyEnabled(OP, true), () => api.adminSetOperatorKeyEnabled(OP, false), () => api.adminDeleteOperatorKey(OP)]) {
      const err = await call().catch((e) => e);
      expect(err).toMatchObject({ status: 404, message: "the provider has no key" });
      expect(err.body.reason).toBeUndefined();
    }
    const t = await api.adminTestOperatorKey(OP).catch((e) => e);
    expect(t.status).toBe(409);
    expect(t.body.reason).toBeUndefined();
  });

  it("treats enabling or disabling to the current state as a no-op that keeps the Test result", async () => {
    const api = await load();
    await api.adminTestOperatorKey(OP);
    const same = (await api.adminSetOperatorKeyEnabled(OP, true)).provider.operator_key;
    expect(same?.probe).toBeDefined();
    const flipped = (await api.adminSetOperatorKeyEnabled(OP, false)).provider.operator_key;
    expect(flipped?.probe).toBeUndefined();
  });
});

// PRD #4540 M2 mock fidelity, admin side: recipient grants mirror the server's admin grant API.
describe("mock recipient grants", () => {
  it("starts a new definition with no recipients and reports both counts in the definition DTO", async () => {
    const api = await load();
    const { provider } = await api.adminCreateSharedProvider({
      engine: "claude", name: "fresh-org", base_url: GW, auth_style: "bearer", model_map: MAP, credential_mode: "operator_key", acknowledge_recipient_trust: true,
    });
    expect(provider).toMatchObject({ operator_all_users: false, named_grant_count: 0 });
    await expect(api.adminListProviderGrants(provider.id)).resolves.toEqual({ operator_all_users: false, named_grant_count: 0, grants: [], next_cursor: null });
    const perUser = (await api.adminListSharedProviders()).providers.find((p) => p.id === "prov-shared-platform")!;
    expect(perUser).toMatchObject({ operator_all_users: false, named_grant_count: 0 });
  });

  // PRD #5028 M2: the M1 grant-writer block is gone, so a seeded Codex definition takes grants like a
  // Claude one, and its named recipient sees and selects it as their Codex source.
  it("grants a seeded Codex definition like a Claude one and lets its recipient select it as the Codex source", async () => {
    vi.doMock("./data", async (importOriginal) => {
      const actual = await importOriginal<typeof import("./data")>();
      const seed = actual.mockOperatorProviders.find((o) => o.def.id === OP)!;
      return {
        ...actual,
        mockOperatorProviders: [{ ...seed, def: { ...seed.def, engine: "codex", protocol: "openai_responses", model_map: CODEX_ORG.model_map } }],
      };
    });
    const api = await load();
    expect((await api.adminListProviderGrants(OP)).grants).toEqual([{ user_id: "u-mira" }]);
    await expect(api.adminPutProviderGrant(OP, "u-mira")).resolves.toBeNull();
    expect((await api.adminListProviderGrants(OP)).named_grant_count).toBe(1);

    const { state } = await import("./store");
    const { mockUsers } = await import("./data");
    const admin = state.session;
    state.session = { ...mockUsers.find((u) => u.id === "u-mira")! };
    expect((await api.listProviders()).providers.find((p) => p.id === OP)).toMatchObject({
      engine: "codex", credential_mode: "operator_key", has_key: true, key_enabled: true, probe: null,
    });
    await expect(api.setClaudeProviderSource(OP)).rejects.toMatchObject({ status: 404 });
    await expect(api.setCodexProviderSource(OP)).resolves.toEqual({ codex_provider_id: OP });

    state.session = admin;
    await expect(api.adminPutProviderGrant(OP, "u-admin")).resolves.toBeNull();
    await expect(api.adminSetProviderAllUsers(OP, true)).resolves.toBeNull();
    expect((await api.adminListSharedProviders()).providers.find((p) => p.id === OP)).toMatchObject({
      engine: "codex", operator_all_users: true, named_grant_count: 2,
    });
    await expect(api.adminRevokeProviderRecipients(OP)).resolves.toEqual({ named_grants_removed: 2 });
    await expect(api.adminListProviderGrants(OP)).resolves.toEqual({ operator_all_users: false, named_grant_count: 0, grants: [], next_cursor: null });
  });

  it("adds and removes grants idempotently and pages them by user id", async () => {
    const api = await load();
    const before = (await api.adminListProviderGrants(OP)).named_grant_count;
    await expect(api.adminPutProviderGrant(OP, "u-admin")).resolves.toBeNull();
    await expect(api.adminPutProviderGrant(OP, "u-admin")).resolves.toBeNull();
    const all = await api.adminListProviderGrants(OP);
    expect(all.named_grant_count).toBe(before + 1);
    const ids = all.grants.map((g) => g.user_id);
    expect(ids).toEqual([...ids].sort());
    const first = await api.adminListProviderGrants(OP, { limit: 1 });
    expect(first.grants).toHaveLength(1);
    expect(first.next_cursor).toBe(first.grants[0].user_id);
    const rest = await api.adminListProviderGrants(OP, { cursor: first.next_cursor!, limit: 500 });
    expect([...first.grants, ...rest.grants].map((g) => g.user_id)).toEqual(ids);
    expect(rest.next_cursor).toBeNull();
    await expect(api.adminListProviderGrants(OP, { limit: 501 })).rejects.toMatchObject({ status: 400 });
    await expect(api.adminDeleteProviderGrant(OP, "u-admin")).resolves.toBeNull();
    await expect(api.adminDeleteProviderGrant(OP, "u-admin")).resolves.toBeNull();
    expect((await api.adminListSharedProviders()).providers.find((p) => p.id === OP)!.named_grant_count).toBe(before);
  });

  it("refuses an unknown user with 404 user_not_found and a per-user definition with 409", async () => {
    const api = await load();
    await expect(api.adminPutProviderGrant(OP, "u-nobody")).rejects.toMatchObject({ status: 404, body: { reason: "user_not_found" } });
    const id = "prov-shared-platform";
    for (const call of [
      () => api.adminListProviderGrants(id),
      () => api.adminPutProviderGrant(id, "u-admin"),
      () => api.adminDeleteProviderGrant(id, "u-admin"),
      () => api.adminSetProviderAllUsers(id, true),
      () => api.adminRevokeProviderRecipients(id),
    ]) {
      await expect(call()).rejects.toMatchObject({ status: 409, body: { reason: "provider_not_operator_key" } });
    }
    await expect(api.adminPutProviderGrant("nope", "u-admin")).rejects.toMatchObject({ status: 404 });
  });

  it("switches all users, and revoke-all turns it off and removes every named grant, also after retire", async () => {
    const api = await load();
    await api.adminPutProviderGrant(OP, "u-admin");
    await expect(api.adminSetProviderAllUsers(OP, true)).resolves.toBeNull();
    await expect(api.adminSetProviderAllUsers(OP, true)).resolves.toBeNull();
    expect((await api.adminListSharedProviders()).providers.find((p) => p.id === OP)!.operator_all_users).toBe(true);
    await api.adminRetireSharedProvider(OP);
    const named = (await api.adminListProviderGrants(OP)).named_grant_count;
    expect(named).toBeGreaterThan(0);
    await expect(api.adminRevokeProviderRecipients(OP)).resolves.toEqual({ named_grants_removed: named });
    await expect(api.adminListProviderGrants(OP)).resolves.toEqual({ operator_all_users: false, named_grant_count: 0, grants: [], next_cursor: null });
    await expect(api.adminRevokeProviderRecipients(OP)).resolves.toEqual({ named_grants_removed: 0 });
  });
});

// PRD #4540 M2 R7 mock fidelity, recipient side. The demo session is the admin (u-admin); the seeded
// definition is granted to u-mira only, so the demo user starts as a non-recipient.
describe("mock recipient view", () => {
  const ME = "u-admin";
  const KEY_ROUTES = (api: Awaited<ReturnType<typeof load>>) => [
    () => api.putProviderKey(OP, "k".repeat(24)),
    () => api.deleteProviderKey(OP),
    () => api.setProviderKeyEnabled(OP, false),
    () => api.testProvider(OP),
  ];
  const mine = async (api: Awaited<ReturnType<typeof load>>) => (await api.listProviders()).providers.find((p) => p.id === OP);

  it("answers the unknown-id 404 on the key, Test and select routes while ungranted", async () => {
    const api = await load();
    expect(await mine(api)).toBeUndefined();
    for (const call of KEY_ROUTES(api)) {
      const err = await call().catch((e) => e);
      expect(err).toMatchObject({ status: 404 });
      expect(err.body.reason).toBeUndefined();
    }
    await expect(api.setClaudeProviderSource(OP)).rejects.toMatchObject({ status: 404 });
  });

  it.each([
    ["a named grant", (api: Awaited<ReturnType<typeof load>>) => api.adminPutProviderGrant(OP, ME)],
    ["all users", (api: Awaited<ReturnType<typeof load>>) => api.adminSetProviderAllUsers(OP, true)],
  ])("lists the definition for %s, projecting the organization key, and refuses the key and Test routes with 409", async (_n, grant) => {
    const api = await load();
    await grant(api);
    const row = await mine(api);
    expect(row).toMatchObject({ credential_mode: "operator_key", engine: "claude", has_key: true, key_enabled: true, probe: null });
    expect(JSON.stringify(row)).not.toMatch(/"key"|key_rev|operator_key":\{/);
    for (const call of KEY_ROUTES(api)) {
      await expect(call()).rejects.toMatchObject({ status: 409, body: { reason: "provider_key_managed_by_organization" } });
    }
    // Still not the caller's own provider: the owner routes stay 404.
    await expect(api.patchProvider(OP, { name: "x" })).rejects.toMatchObject({ status: 404 });
    await expect(api.deleteProvider(OP)).rejects.toMatchObject({ status: 404 });
    // A Claude definition cannot be selected as the Codex source.
    await expect(api.setCodexProviderSource(OP)).rejects.toMatchObject({ status: 404 });
    await expect(api.setClaudeProviderSource(OP)).resolves.toEqual({ claude_provider_id: OP });
    expect((await api.adminListSharedProviders()).providers.find((p) => p.id === OP)!.selected_user_count).toBe(1);
  });

  it("keeps a keyless, disabled or retired definition visible but refuses to select it", async () => {
    const api = await load();
    await api.adminPutProviderGrant(OP, ME);
    await api.adminSetOperatorKeyEnabled(OP, false);
    expect(await mine(api)).toMatchObject({ has_key: true, key_enabled: false });
    await expect(api.setClaudeProviderSource(OP)).rejects.toMatchObject({ status: 409, body: { reason: "provider_source_unusable" } });
    await api.adminDeleteOperatorKey(OP);
    expect(await mine(api)).toMatchObject({ has_key: false, key_enabled: false });
    await expect(api.setClaudeProviderSource(OP)).rejects.toMatchObject({ status: 409, body: { reason: "provider_source_unusable" } });
    await api.adminPutOperatorKey(OP, "k".repeat(24));
    await api.adminRetireSharedProvider(OP);
    expect(await mine(api)).toMatchObject({ retired: true, has_key: true, key_enabled: true });
    await expect(api.setClaudeProviderSource(OP)).rejects.toMatchObject({ status: 409, body: { reason: "provider_source_unusable" } });
  });

  it("keeps a revoked selection stored but drops it from the list, then clears it", async () => {
    const api = await load();
    await api.adminPutProviderGrant(OP, ME);
    await api.setClaudeProviderSource(OP);
    await api.adminDeleteProviderGrant(OP, ME);
    expect(await mine(api)).toBeUndefined();
    expect((await api.getMySettings()).settings.claude_provider_id).toBe(OP);
    for (const call of KEY_ROUTES(api)) await expect(call()).rejects.toMatchObject({ status: 404 });
    // The stored selection still blocks the admin delete, revoked users included.
    await expect(api.adminDeleteSharedProvider(OP)).rejects.toMatchObject({ status: 409, body: { reason: "provider_in_use_as_source" } });
    await expect(api.setClaudeProviderSource(null)).resolves.toEqual({ claude_provider_id: null });
    await expect(api.adminDeleteSharedProvider(OP)).resolves.toEqual({ deleted: true, deleted_key_count: 0 });
  });
});

// PRD #5028 M2 mock fidelity, recipient side, for a Codex organization-funded definition: the
// mirror of the Claude checks above. The demo session (u-admin) is the recipient under test.
describe("mock recipient view, Codex", () => {
  const ME = "u-admin";
  type Api = Awaited<ReturnType<typeof load>>;
  // A fresh Codex organization-funded definition with its key set: default-deny, no recipients.
  async function codexOrg(api: Api): Promise<string> {
    const { provider } = await api.adminCreateSharedProvider(CODEX_ORG);
    await api.adminPutOperatorKey(provider.id, "k".repeat(24));
    return provider.id;
  }
  const keyRoutes = (api: Api, id: string) => [
    () => api.putProviderKey(id, "k".repeat(24)),
    () => api.deleteProviderKey(id),
    () => api.setProviderKeyEnabled(id, false),
    () => api.testProvider(id),
  ];
  const mine = async (api: Api, id: string) => (await api.listProviders()).providers.find((p) => p.id === id);

  // All users off and a named grant to someone else only: the ungranted caller gets exactly the
  // unknown-id answer on every route, so the definition's existence does not leak.
  it("answers the unknown-id 404 on the key, Test and select routes while only another user is named", async () => {
    const api = await load();
    const id = await codexOrg(api);
    await api.adminPutProviderGrant(id, "u-mira");
    expect((await api.adminListProviderGrants(id))).toMatchObject({ operator_all_users: false, named_grant_count: 1 });
    expect(await mine(api, id)).toBeUndefined();
    for (const call of [
      ...keyRoutes(api, id),
      () => api.setCodexProviderSource(id),
      () => api.setClaudeProviderSource(id),
    ]) {
      const err = await call().catch((e) => e);
      expect(err).toMatchObject({ status: 404 });
      expect(err.body.reason).toBeUndefined();
    }
    const unknown = await api.setCodexProviderSource("unknown-provider").catch((e) => e);
    await expect(api.setCodexProviderSource(id)).rejects.toMatchObject({ status: unknown.status, body: unknown.body });
  });

  it.each([
    ["a named grant", (api: Api, id: string) => api.adminPutProviderGrant(id, ME)],
    ["all users", (api: Api, id: string) => api.adminSetProviderAllUsers(id, true)],
  ])("lists a Codex definition for %s, refuses the key and Test routes with 409, and selects it only as the Codex source", async (_n, grant) => {
    const api = await load();
    const id = await codexOrg(api);
    await grant(api, id);
    const row = await mine(api, id);
    expect(row).toMatchObject({ credential_mode: "operator_key", engine: "codex", protocol: "openai_responses", has_key: true, key_enabled: true, probe: null });
    expect(JSON.stringify(row)).not.toMatch(/"key"|key_rev|operator_key":\{/);
    for (const call of keyRoutes(api, id)) {
      await expect(call()).rejects.toMatchObject({ status: 409, body: { reason: "provider_key_managed_by_organization" } });
    }
    await expect(api.patchProvider(id, { name: "x" })).rejects.toMatchObject({ status: 404 });
    await expect(api.deleteProvider(id)).rejects.toMatchObject({ status: 404 });
    // A Codex definition cannot be selected as the Claude source.
    await expect(api.setClaudeProviderSource(id)).rejects.toMatchObject({ status: 404 });
    await expect(api.setCodexProviderSource(id)).resolves.toEqual({ codex_provider_id: id });
    expect((await api.getMySettings()).settings.codex_provider_id).toBe(id);
    expect((await api.adminListSharedProviders()).providers.find((p) => p.id === id)!.selected_user_count).toBe(1);
  });

  it("keeps a keyless, disabled or retired Codex definition visible but refuses to select it", async () => {
    const api = await load();
    const id = await codexOrg(api);
    await api.adminPutProviderGrant(id, ME);
    await api.adminSetOperatorKeyEnabled(id, false);
    expect(await mine(api, id)).toMatchObject({ has_key: true, key_enabled: false });
    await expect(api.setCodexProviderSource(id)).rejects.toMatchObject({ status: 409, body: { reason: "provider_source_unusable" } });
    await api.adminDeleteOperatorKey(id);
    expect(await mine(api, id)).toMatchObject({ has_key: false, key_enabled: false });
    await expect(api.setCodexProviderSource(id)).rejects.toMatchObject({ status: 409, body: { reason: "provider_source_unusable" } });
    await api.adminPutOperatorKey(id, "k".repeat(24));
    await api.adminRetireSharedProvider(id);
    expect(await mine(api, id)).toMatchObject({ retired: true, has_key: true, key_enabled: true });
    await expect(api.setCodexProviderSource(id)).rejects.toMatchObject({ status: 409, body: { reason: "provider_source_unusable" } });
  });

  it("keeps a revoked Codex selection stored but drops it from the list", async () => {
    const api = await load();
    const id = await codexOrg(api);
    await api.adminSetProviderAllUsers(id, true);
    await api.setCodexProviderSource(id);
    await api.adminRevokeProviderRecipients(id);
    expect(await mine(api, id)).toBeUndefined();
    expect((await api.getMySettings()).settings.codex_provider_id).toBe(id);
    for (const call of keyRoutes(api, id)) await expect(call()).rejects.toMatchObject({ status: 404 });
    await expect(api.setCodexProviderSource(id)).rejects.toMatchObject({ status: 404 });
    await expect(api.adminDeleteSharedProvider(id)).rejects.toMatchObject({ status: 409, body: { reason: "provider_in_use_as_source" } });
    await expect(api.setCodexProviderSource(null)).resolves.toEqual({ codex_provider_id: null });
    await expect(api.adminDeleteSharedProvider(id)).resolves.toEqual({ deleted: true, deleted_key_count: 0 });
  });
});

// Issue #5112: the admin route's effort check. An organization key is checked only at a level the
// admin picks (the admin's own preference is never used); the demo's organization gateway takes
// every level, and a definition on the limited internal gateway rejects medium and max.
describe("mock organization key Test effort check (admin route)", () => {
  const BAD = "effort must be one of low, medium, high, xhigh, max";

  it("answers not_run level_required without a level, and checks a level when one is sent", async () => {
    const api = await load();
    await api.putMySettings({ default_effort: "high" });
    expect((await api.adminTestOperatorKey(OP)).effort_check).toEqual({ outcome: "not_run", model: "org-small", reason: "level_required" });
    expect((await api.adminTestOperatorKey(OP, "medium")).effort_check).toEqual({ outcome: "accepted", level: "medium", model: "org-small", source: "requested" });
  });

  it("rejects the levels the limited gateway refuses, and names a Codex definition's default model", async () => {
    const api = await load();
    const limited = { ...CODEX_ORG, engine: "claude", name: "limited-org", base_url: "https://llm-gateway.example.internal/anthropic", model_map: MAP } as const;
    const { provider } = await api.adminCreateSharedProvider(limited);
    await api.adminPutOperatorKey(provider.id, "organization-key");
    for (const [level, outcome] of [["low", "accepted"], ["medium", "rejected"], ["high", "accepted"], ["xhigh", "accepted"], ["max", "rejected"]] as const) {
      expect((await api.adminTestOperatorKey(provider.id, level)).effort_check).toEqual({ outcome, level, model: "org-small", source: "requested" });
    }
    const { provider: codex } = await api.adminCreateSharedProvider(CODEX_ORG);
    await api.adminPutOperatorKey(codex.id, "organization-key");
    expect((await api.adminTestOperatorKey(codex.id, "xhigh")).effort_check).toMatchObject({ outcome: "accepted", model: "org-code" });
  });

  it("refuses a level outside the five with the server's fixed 400, before the key checks", async () => {
    const api = await load();
    await api.adminDeleteOperatorKey(OP);
    for (const effort of ["runtime", "Max", "off"]) {
      const err = await api.adminTestOperatorKey(OP, effort).catch((e) => e);
      expect(err).toMatchObject({ status: 400, message: BAD, body: { error: BAD } });
      expect(err.body.reason).toBeUndefined();
    }
  });
});
