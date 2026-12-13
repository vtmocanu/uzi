// Demo-mode custom providers for Claude and Codex. Feature is OFF unless ?mock=providers,
// matching a real instance whose operator has not set UZI_PROVIDER_ALLOWED_BASE_URLS.
//
// Admin-shared definitions (PRD #4324) live in the same array with credential_mode
// "per_user_key"; their has_key/key_enabled/probe are the demo user's own key. As on the
// server, the owner routes (PATCH, /endpoint, /retire, DELETE) answer 404 for them, and the
// admin routes below see only them, with counts that add the demo user's own selection and
// key to the seeded other users.
//
// Organization-funded definitions (PRD #4540, credential_mode "operator_key") live in a SEPARATE
// store, never in `providers`: they are not the caller's providers, so the owner routes (PATCH,
// /endpoint, /retire, DELETE) answer 404 for them. The key is never kept, only whether one is set,
// enabled, and its last Test result.
//
// Recipients (PRD #4540 M2) are a second map keyed by definition id: the all-users switch and the
// named grants. The admin routes mirror the server: default-deny (no recipients), idempotent grant
// PUT and DELETE (a PUT of an existing grant is accepted even at the cap), a 404 user_not_found for
// a user not on the roster, a 409 provider_grant_cap_reached for a new grant at the cap, a 409
// provider_not_operator_key for a per-user definition. Both engines take grants alike (Codex: PRD
// #5028 M2).
//
// Recipient side (PRD #4540 R7, Codex in PRD #5028 M2): the demo user's list also carries every
// operator definition of either engine they are granted (all users, or a named grant), retired or
// keyless included, with has_key / key_enabled projecting the organization key and probe null. The
// four user key and Test routes answer 409 provider_key_managed_by_organization for a granted
// definition and the unknown-id 404 otherwise. Selecting one as the source of its own engine applies
// the usual usability check; an ungranted one, or one of the other engine, is a 404. A revocation
// keeps the stored selection, which then drops out of the list like a deleted one.
//
// Test's effort check (issue #5112) is returned, never stored, as on the server. A body level outside
// the five is the server's fixed 400; with no level the user route checks the demo user's own
// preference for the engine, and the admin route answers not_run level_required. Which levels pass is
// a property of the gateway, so it keys on the base URL (see GATEWAY_LIMITS).
//
// Model-map effort (issue #5115): an entry may carry effort (a level or "off"); validateEfforts mirrors
// the server's write rules, and the Test applies the probe model's entry: a pinned level replaces the
// built-in default (source provider_model) and off is not_run with reason model_effort_off.

import type {
  AdminSharedProvider,
  AdminSharedProviderCreateInput,
  CreateProviderInput,
  ProviderDTO,
  ProviderEffortCheck,
  ProviderModelMap,
  ProviderProbe,
} from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import {
  mockOperatorProviders,
  mockProviderAllowedBaseUrls,
  mockProviders,
  mockSharedProviderOtherUsers,
  type MockOperatorProvider,
} from "../data";
import { delay, mockScenario, requireAdmin, requireSession, users } from "./shared";
import { mockOrdinaryEffortPreference } from "./settings";

const SHARED_CAP = 50;
// The server's maxProviderGrants (api/internal/handler/providers_admin_grants.go).
const GRANT_CAP = 10000;
const GRANTS_PAGE_DEFAULT = 100;
const GRANTS_PAGE_MAX = 500;
const isShared = (p: ProviderDTO) => p.credential_mode === "per_user_key";
const otherUsers: Record<string, { selected: number; keys: number }> = Object.fromEntries(
  Object.entries(mockSharedProviderOtherUsers).map(([id, c]) => [id, { ...c }]),
);

const featureOn = mockScenario() === "providers";
let providers: ProviderDTO[] = featureOn ? mockProviders.map((p) => ({ ...p })) : [];
let operators: MockOperatorProvider[] = featureOn
  ? mockOperatorProviders.map((o) => ({ ...o, def: { ...o.def }, key: { ...o.key } }))
  : [];
// Recipients per operator definition. The seeded definition starts with one named grant so the
// demo shows a populated list; a new definition starts with none (default-deny).
const recipients = new Map<string, { allUsers: boolean; grants: Set<string> }>(
  operators.map((o) => [o.def.id, { allUsers: false, grants: new Set(o.def.id === "prov-operator-org" ? ["u-mira"] : []) }]),
);
function recipientsOf(id: string): { allUsers: boolean; grants: Set<string> } {
  let r = recipients.get(id);
  if (!r) {
    r = { allUsers: false, grants: new Set() };
    recipients.set(id, r);
  }
  return r;
}
let nextId = 1;
// The user's selected Claude source (UserSettings.claude_provider_id); null = Anthropic.
let claudeProviderId: string | null = null;
let codexProviderId: string | null = null;
export function mockCodexProviderId(): string | null { return codexProviderId; }

/** Read by the mock GET /me/settings so the settings projection and this module agree. */
export function mockClaudeProviderId(): string | null {
  return claudeProviderId;
}

/**
 * The lane state of one engine's selected provider source, for the cross-check consent
 * toggles: "none" (no selection), "usable" (live, key present and enabled) or "unusable"
 * (selected but retired, keyless or key-disabled; a selection survives these changes).
 * The server's allowlist and invalid-provider refusal reasons are unreachable here: the mock
 * enforces them at write time, so a stored selection never carries them.
 */
export function mockSelectedSourceState(engine: "claude" | "codex"): "none" | "usable" | "unusable" {
  const id = engine === "codex" ? codexProviderId : claudeProviderId;
  if (id === null) return "none";
  // A revoked operator selection stays stored and is unusable (not_granted on the server).
  const op = findOperator(id);
  if (op) return granted(op) && !op.def.retired && op.key.present && op.key.enabled ? "usable" : "unusable";
  const p = providers.find((x) => x.id === id);
  return p && !p.retired && p.has_key && p.key_enabled ? "usable" : "unusable";
}

function fail(status: number, reason: string, message: string): never {
  throw new ApiError(status, message, { error: message, reason });
}

// failPlain answers like a server error that carries no reason code.
function failPlain(status: number, message: string): never {
  throw new ApiError(status, message, { error: message });
}

function granted(o: MockOperatorProvider): boolean {
  const r = recipientsOf(o.def.id);
  return r.allUsers || r.grants.has(requireSession().id);
}

// recipientView is the /me/providers projection of a granted operator definition.
function recipientView(o: MockOperatorProvider): ProviderDTO {
  return { ...o.def, credential_mode: "operator_key", has_key: o.key.present, key_enabled: o.key.present && o.key.enabled, probe: null };
}

// refuseOperatorKeyRoute guards the four user key and Test routes: a granted operator definition is a
// 409 provider_key_managed_by_organization, an ungranted one the same 404 as an unknown id.
function refuseOperatorKeyRoute(id: string): void {
  const o = findOperator(id);
  if (!o) return;
  if (!granted(o)) notFound();
  fail(409, "provider_key_managed_by_organization", "the organization manages this provider's key");
}

// The demo user's selection counts once toward an operator definition's selected users.
const demoSelects = (id: string) => (claudeProviderId === id || codexProviderId === id ? 1 : 0);

function find(id: string): ProviderDTO {
  const p = providers.find((x) => x.id === id);
  if (!p) throw new ApiError(404, "provider not found", { error: "provider not found" });
  return p;
}

function notFound(): never {
  throw new ApiError(404, "provider not found", { error: "provider not found" });
}

// owned is find() for the owner routes: a shared definition is a 404 there, like the server.
function owned(id: string): ProviderDTO {
  const p = find(id);
  if (isShared(p)) notFound();
  return p;
}

function shared(id: string): ProviderDTO {
  const p = providers.find((x) => x.id === id);
  if (!p || !isShared(p)) notFound();
  return p;
}

function adminView(p: ProviderDTO): AdminSharedProvider {
  const others = otherUsers[p.id] ?? { selected: 0, keys: 0 };
  return {
    id: p.id,
    name: p.name,
    engine: p.engine,
    retired: p.retired,
    current_revision: p.current_revision,
    protocol: p.protocol,
    base_url: p.base_url,
    auth_style: p.auth_style,
    model_map: p.model_map,
    credential_mode: "per_user_key",
    // The demo user counts once whichever engine slot holds it (a definition has one engine).
    selected_user_count: others.selected + (claudeProviderId === p.id || codexProviderId === p.id ? 1 : 0),
    attached_key_count: others.keys + (p.has_key ? 1 : 0),
    operator_all_users: false,
    named_grant_count: 0,
  };
}

function sharedNameTaken(name: string, exceptId?: string): boolean {
  const n = name.trim().toLowerCase();
  return (
    providers.some((p) => isShared(p) && p.id !== exceptId && p.name.toLowerCase() === n) ||
    operators.some((o) => o.def.id !== exceptId && o.def.name.toLowerCase() === n)
  );
}

function findOperator(id: string): MockOperatorProvider | undefined {
  return operators.find((o) => o.def.id === id);
}

// operatorFor is the organization-key routes' lookup: an unknown id is a 404, and a per-user
// definition is a 409 provider_not_operator_key, like the server.
function operatorFor(id: string): MockOperatorProvider {
  const o = findOperator(id);
  if (o) return o;
  shared(id);
  return fail(409, "provider_not_operator_key", "the definition is not organization-funded: recipients attach their own key to it");
}

function operatorView(o: MockOperatorProvider): AdminSharedProvider {
  const { key, def } = o;
  return {
    ...def,
    credential_mode: "operator_key",
    selected_user_count: o.selectedUsers + demoSelects(def.id),
    attached_key_count: 0,
    operator_all_users: recipientsOf(def.id).allUsers,
    named_grant_count: recipientsOf(def.id).grants.size,
    operator_key: {
      present: key.present,
      enabled: key.present && key.enabled,
      ...(key.set_at ? { set_at: key.set_at } : {}),
      // The server's admin read hides the stored Test result of a retired definition.
      ...(key.probe && !def.retired ? { probe: key.probe } : {}),
    },
  };
}

function updateOperator(id: string, fn: (o: MockOperatorProvider) => MockOperatorProvider): MockOperatorProvider {
  const next = fn(operatorFor(id));
  operators = operators.map((o) => (o.def.id === id ? next : o));
  return next;
}

function live(id: string): ProviderDTO {
  const p = find(id);
  if (p.retired) fail(409, "provider_retired", "provider is retired");
  return p;
}

function checkUrl(url: string): void {
  if (!mockProviderAllowedBaseUrls.includes(url)) {
    fail(400, "provider_base_url_not_allowed", "base URL is not in the operator allowlist");
  }
}

// ── Test's effort check (issue #5112) ─────────────────────────────────────────
const EFFORT_LEVELS = ["low", "medium", "high", "xhigh", "max"] as const;
type EffortLevel = (typeof EFFORT_LEVELS)[number];
const isEffortLevel = (v: unknown): v is EffortLevel => typeof v === "string" && (EFFORT_LEVELS as readonly string[]).includes(v);

// What a demo gateway supports, by base URL; a gateway not listed takes tools and all five levels.
// The internal gateway is the limited one the seeded team-gateway row describes: its stored result
// reads "Tool use not supported", and a Test keeps saying so. Its effort support is the gateway's in
// issue #5112: it accepts only low, high and xhigh, and answers any other level with the 400 body
// below, which the Test classifies as rejected. So a Test at the uzi default (medium) shows a
// rejection, and high shows a pass. The organization gateway takes every level, so the admin page
// shows a pass.
const GATEWAY_LIMITS: Record<string, { toolUse: boolean; effortLevels: readonly EffortLevel[] }> = {
  "https://llm-gateway.example.internal/anthropic": { toolUse: false, effortLevels: ["low", "high", "xhigh"] },
};

// The error body the limited gateway answers a refused level with: the shape observed from the real
// gateway, with the sent level quoted. It is the only place the mock holds gateway text; the Test
// reads a verdict from it and the response carries none of it.
const gatewayRefusalBody = (level: string) =>
  JSON.stringify({
    error: {
      message: `OpenAIException - unsupported reasoning_effort value: '${level}', expected one of ('xhigh','high','low','off')`,
      type: "invalid_request_error",
      param: null,
      code: "400",
    },
  });

// A narrow mirror of the server's F3 shape check: the whole lower-cased message is `unsupported
// reasoning_effort value: '<v>', expected one of (...)`, with an optional `<word>exception - `
// prefix, and the quoted value is the level that was sent. The real classifier, with its other
// shapes and vetoes, lives in api/internal/providers/effort_classify.go.
const GATEWAY_REFUSAL_SHAPE =
  /^(?:[a-z0-9_]+exception - )?unsupported reasoning_effort value: '([a-z0-9_-]+)', expected one of \('[a-z0-9_-]+'(?:,'[a-z0-9_-]+')*\)$/;
function refusesSentLevel(body: string, sent: string): boolean {
  try {
    const message = (JSON.parse(body) as { error?: { message?: unknown } }).error?.message;
    return typeof message === "string" && GATEWAY_REFUSAL_SHAPE.exec(message.toLowerCase())?.[1] === sent;
  } catch {
    return false;
  }
}

// The Test's verdict for one gateway answer to the effort request: a 2xx is accepted, a 400 whose
// body refuses the sent level is rejected, and any other answer says nothing about the level.
export function mockGatewayEffortOutcome(status: number, body: string, sent: EffortLevel): "accepted" | "rejected" | "inconclusive" {
  if (status >= 200 && status < 300) return "accepted";
  return status === 400 && refusesSentLevel(body, sent) ? "rejected" : "inconclusive";
}

// requestedEffort is the server's decodeProviderTestEffort: absent or "" is no level, anything else
// outside the five levels (including "runtime") is a 400 with the server's fixed text.
function requestedEffort(effort: string | undefined): EffortLevel | "" {
  if (effort === undefined || effort === "") return "";
  if (!isEffortLevel(effort)) failPlain(400, "effort must be one of low, medium, high, xhigh, max");
  return effort;
}

// The probe model the effort request names: the Claude haiku slot, or the Codex default.
function probeEntry(engine: ProviderDTO["engine"], map: ProviderModelMap) {
  return engine === "codex" ? map.default : map.haiku;
}
function probeModel(engine: ProviderDTO["engine"], map: ProviderModelMap): string | undefined {
  return probeEntry(engine, map)?.model;
}

// effortCheck builds the check for a level resolved by the caller; with no level it is not_run with
// the route's reason. Mock auth always succeeds, so auth_not_ok never appears here.
function effortCheck(
  def: Pick<ProviderDTO, "engine" | "base_url" | "model_map">,
  level: EffortLevel | "",
  source: NonNullable<ProviderEffortCheck["source"]> | undefined,
  noLevelReason: NonNullable<ProviderEffortCheck["reason"]>,
): ProviderEffortCheck {
  const model = probeModel(def.engine, def.model_map);
  // An entry whose effort is off sends none whatever was picked (issue #5115): no level, no source.
  if (probeEntry(def.engine, def.model_map)?.effort === "off") {
    return { outcome: "not_run", ...(model ? { model } : {}), reason: "model_effort_off" };
  }
  const base = { ...(model ? { model } : {}), ...(source ? { source } : {}) };
  if (level === "") return { outcome: "not_run", ...base, reason: noLevelReason };
  const accepted = GATEWAY_LIMITS[def.base_url]?.effortLevels ?? EFFORT_LEVELS;
  const outcome = accepted.includes(level)
    ? mockGatewayEffortOutcome(200, "{}", level)
    : mockGatewayEffortOutcome(400, gatewayRefusalBody(level), level);
  return { outcome, level, ...base };
}

// The user route with no level: the demo user's own preference for the engine, resolved as
// agenttmpl.ResolveHarnessEffort does (unset → uzi's medium, builtin; runtime → no level).
function userEffortCheck(p: ProviderDTO, requested: EffortLevel | ""): ProviderEffortCheck {
  if (requested !== "") return effortCheck(p, requested, "requested", "level_required");
  const stored = mockOrdinaryEffortPreference(p.engine)?.trim() ?? "";
  if (stored === "runtime") return effortCheck(p, "", "user_default", "runtime_default");
  if (isEffortLevel(stored)) return effortCheck(p, stored, "user_default", "runtime_default");
  // The built-in default yields to a level the probe model's entry pins, as it does for a run.
  const pinned = probeEntry(p.engine, p.model_map)?.effort;
  if (isEffortLevel(pinned)) return effortCheck(p, pinned, "provider_model", "runtime_default");
  return effortCheck(p, "medium", "builtin", "runtime_default");
}

function noKey(): never {
  throw new ApiError(404, "the provider has no key", { error: "the provider has no key" });
}

// Personal names are unique among the caller's own providers only; shared ones have their own namespace.
function nameTaken(name: string, exceptId?: string): boolean {
  const n = name.trim().toLowerCase();
  return providers.some((p) => !isShared(p) && p.id !== exceptId && p.name.toLowerCase() === n);
}

// bump mirrors a new revision: the stored Test result belongs to the old one.
function bump(id: string, patch: Partial<ProviderDTO>): ProviderDTO {
  return update(id, { ...patch, current_revision: find(id).current_revision + 1, probe: null });
}

function update(id: string, patch: Partial<ProviderDTO>): ProviderDTO {
  const next = { ...find(id), ...patch };
  providers = providers.map((p) => (p.id === id ? next : p));
  return { ...next };
}

// The Codex built-in model slugs for which the runtime injects its own default effort, so a model-map
// entry naming one cannot set effort off (issue #5115). A verbatim copy of `slugs` in
// fixtures/provider-effort-wire/codex-builtin-slugs.json (the agent keeps a copy the same way);
// mockApi.providerEffort.test.ts fails when they drift.
export const MOCK_CODEX_BUILTIN_EFFORT_SLUGS = [
  "codex-auto-review",
  "gpt-5.5",
  "gpt-5.6-luna",
  "gpt-5.6-sol",
  "gpt-5.6-terra",
  "gpt-6-astra",
  "gpt-6-luna",
  "gpt-6-sol",
  "gpt-6.1-sol",
  "gpt-6.1-terra",
  "gpt-6.2-astra",
  "gpt-6.2-sol",
  "gpt-6.3-astra",
  "gpt-daybreak-blue-latest",
  "gpt-daybreak-red-latest",
] as const;

// Mirror of the server's CodexBuiltinEffortSlug: case-insensitive, the whole name or any "/"-separated
// segment starts with a pinned slug.
function codexBuiltinSlug(model: string): string | undefined {
  for (const seg of model.toLowerCase().split("/")) {
    const hit = MOCK_CODEX_BUILTIN_EFFORT_SLUGS.find((slug) => seg.startsWith(slug));
    if (hit) return hit;
  }
  return undefined;
}

// A mirror of the server's model-map effort rules (issue #5115): a present effort key must be a string
// equal to a level or "off" ("", null and other values are refused), a key spelled "Effort" is an invalid
// effort, and entries naming the same gateway model (case-insensitively) must agree on off.
function validateEfforts(engine: ProviderDTO["engine"], map: ProviderDTO["model_map"]) {
  const refuse = (message: string): never => fail(400, "invalid_provider", message);
  for (const [role, entry] of Object.entries(map)) {
    const raw = entry as unknown as Record<string, unknown>;
    const misspelled = Object.keys(raw).some((k) => k !== "effort" && k.toLowerCase() === "effort");
    const present = "effort" in raw;
    const value = raw.effort;
    const valid = typeof value === "string" && (value === "off" || (EFFORT_LEVELS as readonly string[]).includes(value));
    if (misspelled || (present && !valid)) {
      refuse(`effort for ${role} must be one of ${EFFORT_LEVELS.join(", ")} or off`);
    }
    if (engine === "codex" && value === "off") {
      const slug = codexBuiltinSlug(entry.model);
      if (slug) {
        refuse(`effort off is not supported for gateway model "${entry.model}": the Codex runtime applies its own default effort to built-in model "${slug}"`);
      }
    }
  }
  const seen = new Map<string, string>();
  for (const [role, entry] of Object.entries(map)) {
    const name = entry.model.toLowerCase();
    const first = seen.get(name);
    if (first === undefined) {
      seen.set(name, role);
    } else if ((map[first as keyof typeof map]?.effort === "off") !== (entry.effort === "off")) {
      refuse(`model map entries ${first} and ${role} use the same gateway model, so both or neither must set effort off`);
    }
  }
}

function validate(engine: ProviderDTO["engine"], auth: ProviderDTO["auth_style"], map: ProviderDTO["model_map"]) {
  const roles = engine === "codex" ? ["default", "gpt-6-astra", "gpt-5.6-sol", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra", "gpt-6-luna"] : ["haiku", "sonnet", "opus", "fable"];
  if (engine === "codex" && auth !== "bearer") fail(400, "invalid_provider", "Codex requires Bearer auth");
  if (!map[engine === "codex" ? "default" : "haiku"]) fail(400, "invalid_provider", "required model missing");
  for (const [role, entry] of Object.entries(map)) {
    if (!roles.includes(role) || !/^[A-Za-z0-9._:/@-]{1,256}$/.test(entry.model) || (entry.context_window !== undefined && (!Number.isInteger(entry.context_window) || entry.context_window < 8192 || entry.context_window > 10000000))) fail(400, "invalid_provider", "invalid model map");
  }
  validateEfforts(engine, map);
}

export function mockIssueProviderCandidates(harness?: string | null, model?: string | null, tokenOverride = false) {
  if (tokenOverride) return [];
  return providers.filter((p) => !p.retired && p.has_key && p.key_enabled &&
    (!harness || harness === p.engine) &&
    (!model || Object.prototype.hasOwnProperty.call(p.model_map, model) || (p.engine === "codex" && Boolean(p.model_map.default))));
}

export const providersApi = {
  listProviders: async () => {
    requireSession();
    return delay({
      enabled: featureOn,
      allowed_base_urls: featureOn ? [...mockProviderAllowedBaseUrls] : [],
      providers: [...providers.map((p) => ({ ...p })), ...operators.filter(granted).map(recipientView)],
    });
  },
  createProvider: async (input: CreateProviderInput) => {
    requireSession();
    checkUrl(input.base_url);
    const engine = input.engine ?? "claude";
    if (input.protocol !== undefined && input.protocol !== (engine === "codex" ? "openai_responses" : "anthropic_messages")) fail(400, "invalid_provider", "protocol does not match engine");
    validate(engine, input.auth_style, input.model_map);
    if (nameTaken(input.name)) {
      fail(409, "provider_name_taken", "a provider with that name already exists");
    }
    const created: ProviderDTO = {
      id: `prov-mock-${nextId++}`,
      name: input.name,
      engine: input.engine ?? "claude",
      retired: false,
      current_revision: 1,
      protocol: input.protocol ?? (input.engine === "codex" ? "openai_responses" : "anthropic_messages"),
      base_url: input.base_url,
      auth_style: input.auth_style,
      model_map: input.model_map,
      credential_mode: null,
      has_key: false,
      key_enabled: false,
      probe: null,
    };
    providers = [...providers, created];
    return delay({ provider: { ...created } });
  },
  patchProvider: async (id: string, body: { name?: string; model_map?: ProviderDTO["model_map"] }) => {
    requireSession();
    owned(id);
    const p = live(id);
    if (body.model_map) validate(p.engine, p.auth_style, body.model_map);
    if (body.name !== undefined && nameTaken(body.name, id)) {
      fail(409, "provider_name_taken", "a provider with that name already exists");
    }
    const { model_map, ...rename } = body;
    if (rename.name !== undefined) update(id, { name: rename.name.trim() });
    return delay({ provider: model_map ? bump(id, { model_map }) : find(id) });
  },
  patchProviderEndpoint: async (
    id: string,
    body: { base_url?: string; auth_style?: ProviderDTO["auth_style"] },
  ) => {
    requireSession();
    owned(id);
    const p = live(id);
    validate(p.engine, body.auth_style ?? p.auth_style, p.model_map);
    if (body.base_url !== undefined) checkUrl(body.base_url);
    return delay({ provider: bump(id, body) });
  },
  putProviderKey: async (id: string, _key: string) => {
    requireSession();
    refuseOperatorKeyRoute(id);
    find(id);
    // Test evidence belongs to the exact key: a new key makes the last result unknown.
    return delay({ provider: update(id, { has_key: true, key_enabled: true, probe: null }) });
  },
  deleteProviderKey: async (id: string) => {
    requireSession();
    refuseOperatorKeyRoute(id);
    if (!find(id).has_key) noKey();
    update(id, { has_key: false, key_enabled: false, probe: null });
    return delay(null);
  },
  setProviderKeyEnabled: async (id: string, enabled: boolean) => {
    requireSession();
    refuseOperatorKeyRoute(id);
    if (!find(id).has_key) noKey();
    return delay({ provider: update(id, { key_enabled: enabled }) });
  },
  retireProvider: async (id: string) => {
    requireSession();
    owned(id);
    return delay({ provider: update(id, { retired: true }) });
  },
  deleteProvider: async (id: string) => {
    requireSession();
    owned(id);
    // Mirrors the server: either engine selection protects its provider from deletion.
    if (claudeProviderId === id || codexProviderId === id) {
      fail(409, "provider_in_use_as_source", "the provider is in use as a model source");
    }
    providers = providers.filter((p) => p.id !== id);
    return delay(null);
  },
  // Mirrors handler.SetMyClaudeProviderSource: null clears; an unknown id is a 404; a retired,
  // keyless or key-disabled provider is a 409 provider_source_unusable.
  setClaudeProviderSource: async (providerId: string | null) => {
    requireSession();
    if (providerId === null) {
      claudeProviderId = null;
      return delay({ claude_provider_id: null });
    }
    const op = findOperator(providerId);
    // An organization-funded definition is selectable only by a recipient (else the unknown-id 404).
    const p = op ? (granted(op) ? recipientView(op) : notFound()) : find(providerId);
    if (p.engine !== "claude") fail(404, "provider_not_found", "provider not found");
    const why = p.retired
      ? "the provider is retired"
      : !p.has_key
        ? "it has no key"
        : !p.key_enabled
          ? "its key is disabled"
          : null;
    if (why) fail(409, "provider_source_unusable", `the provider cannot be the Claude source: ${why}`);
    claudeProviderId = providerId;
    return delay({ claude_provider_id: providerId });
  },
  setCodexProviderSource: async (providerId: string | null) => {
    requireSession();
    if (providerId === null) {
      codexProviderId = null;
      return delay({ codex_provider_id: null });
    }
    const op = findOperator(providerId);
    // An organization-funded definition is selectable only by a recipient (else the unknown-id 404).
    const p = op ? (granted(op) ? recipientView(op) : notFound()) : find(providerId);
    if (p.engine !== "codex") fail(404, "provider_not_found", "provider not found");
    const why = p.retired
      ? "the provider is retired"
      : !p.has_key
        ? "it has no key"
        : !p.key_enabled
          ? "its key is disabled"
          : null;
    if (why) fail(409, "provider_source_unusable", `the provider cannot be the Codex source: ${why}`);
    codexProviderId = providerId;
    return delay({ codex_provider_id: providerId });
  },
  testProvider: async (id: string, effort?: string) => {
    requireSession();
    const level = requestedEffort(effort);
    refuseOperatorKeyRoute(id);
    const p = live(id);
    if (!p.has_key || !p.key_enabled) noKey();
    const probe: ProviderProbe = {
      auth_result: "ok",
      tool_result: GATEWAY_LIMITS[p.base_url]?.toolUse === false ? "not_supported" : "passed",
      probed_at: new Date().toISOString(),
    };
    update(id, { probe });
    return delay({ probe, effort_check: userEffortCheck(p, level) });
  },

  // ── Admin-shared definitions (PRD #4324) ───────────────────────────────────
  adminListSharedProviders: async () => {
    requireAdmin();
    return delay({ providers: [...providers.filter(isShared).map(adminView), ...operators.map(operatorView)] });
  },
  adminCreateSharedProvider: async (input: AdminSharedProviderCreateInput) => {
    requireAdmin();
    checkUrl(input.base_url);
    const engine = input.engine ?? "claude";
    validate(engine, input.auth_style, input.model_map);
    if (sharedNameTaken(input.name)) fail(409, "provider_name_taken", "a shared provider with that name already exists");
    if (providers.filter(isShared).length + operators.length >= SHARED_CAP) {
      fail(409, "provider_limit_reached", "shared provider limit reached (50 definitions, retired ones included)");
    }
    const protocol = engine === "codex" ? "openai_responses" : "anthropic_messages";
    if (input.credential_mode === "operator_key") {
      if (input.acknowledge_recipient_trust !== true) {
        fail(400, "invalid_provider", "acknowledge_recipient_trust must be true for an organization-key definition");
      }
      const op: MockOperatorProvider = {
        def: {
          id: `prov-operator-mock-${nextId++}`,
          name: input.name.trim(),
          engine,
          retired: false,
          current_revision: 1,
          protocol,
          base_url: input.base_url,
          auth_style: input.auth_style,
          model_map: input.model_map,
        },
        key: { present: false, enabled: false },
        selectedUsers: 0,
      };
      operators = [...operators, op];
      return delay({ provider: operatorView(op) });
    }
    const created: ProviderDTO = {
      id: `prov-shared-mock-${nextId++}`,
      name: input.name.trim(),
      engine,
      retired: false,
      current_revision: 1,
      protocol,
      base_url: input.base_url,
      auth_style: input.auth_style,
      model_map: input.model_map,
      credential_mode: "per_user_key",
      has_key: false,
      key_enabled: false,
      probe: null,
    };
    providers = [...providers, created];
    return delay({ provider: adminView(created) });
  },
  adminPatchSharedProvider: async (id: string, body: { name?: string; model_map?: ProviderDTO["model_map"] }) => {
    requireAdmin();
    const op = findOperator(id);
    if (op) {
      if (op.def.retired) fail(409, "provider_retired", "provider is retired");
      if (body.model_map) validate(op.def.engine, op.def.auth_style, body.model_map);
      if (body.name !== undefined && sharedNameTaken(body.name, id)) {
        fail(409, "provider_name_taken", "a shared provider with that name already exists");
      }
      return delay({
        provider: operatorView(updateOperator(id, (o) => ({
          ...o,
          def: {
            ...o.def,
            ...(body.name !== undefined ? { name: body.name.trim() } : {}),
            ...(body.model_map ? { model_map: body.model_map, current_revision: o.def.current_revision + 1 } : {}),
          },
          // A new revision makes the stored Test evidence unknown.
          key: body.model_map ? { ...o.key, probe: undefined } : o.key,
        }))),
      });
    }
    const p = shared(id);
    if (p.retired) fail(409, "provider_retired", "provider is retired");
    if (body.model_map) validate(p.engine, p.auth_style, body.model_map);
    if (body.name !== undefined && sharedNameTaken(body.name, id)) {
      fail(409, "provider_name_taken", "a shared provider with that name already exists");
    }
    if (body.name !== undefined) update(id, { name: body.name.trim() });
    // A model-map edit is a new revision: every user's Test evidence for the old one goes unknown.
    if (body.model_map) bump(id, { model_map: body.model_map });
    return delay({ provider: adminView(find(id)) });
  },
  adminRetireSharedProvider: async (id: string) => {
    requireAdmin();
    if (findOperator(id)) {
      return delay({ provider: operatorView(updateOperator(id, (o) => ({ ...o, def: { ...o.def, retired: true } }))) });
    }
    shared(id);
    return delay({ provider: adminView(update(id, { retired: true })) });
  },
  adminDeleteSharedProvider: async (id: string) => {
    requireAdmin();
    const op = findOperator(id);
    if (op) {
      if (op.selectedUsers + demoSelects(id) > 0) {
        fail(409, "provider_in_use_as_source",
          "the provider is selected as a source by at least one user; they must choose another source before it can be deleted");
      }
      operators = operators.filter((o) => o.def.id !== id);
      recipients.delete(id);
      return delay({ deleted: true, deleted_key_count: 0 });
    }
    const view = adminView(shared(id));
    if (view.selected_user_count > 0) {
      fail(409, "provider_in_use_as_source",
        "the provider is selected as a source by at least one user; they must choose another source before it can be deleted");
    }
    providers = providers.filter((p) => p.id !== id);
    delete otherUsers[id];
    return delay({ deleted: true, deleted_key_count: view.attached_key_count });
  },

  // ── Organization key (PRD #4540) ────────────────────────────────────────────
  // A new key makes the last Test result unknown (the key itself is dropped, never stored) and keeps
  // the enablement; a retired definition still takes a key, like the server.
  adminPutOperatorKey: async (id: string, key: string) => {
    requireAdmin();
    operatorFor(id);
    if (key.trim() === "") fail(400, "invalid_provider", "key is required");
    const next = updateOperator(id, (cur) => ({
      ...cur,
      key: { present: true, enabled: cur.key.present ? cur.key.enabled : true, set_at: new Date().toISOString() },
    }));
    return delay({ provider: operatorView(next) });
  },
  // A keyless enable/disable/delete is a bare 404; repeating the current state changes nothing, so it
  // keeps the Test result.
  adminSetOperatorKeyEnabled: async (id: string, enabled: boolean) => {
    requireAdmin();
    const o = operatorFor(id);
    if (!o.key.present) failPlain(404, "the provider has no key");
    if (o.key.enabled === enabled) return delay({ provider: operatorView(o) });
    const next = updateOperator(id, (cur) => ({ ...cur, key: { ...cur.key, enabled, probe: undefined } }));
    return delay({ provider: operatorView(next) });
  },
  adminDeleteOperatorKey: async (id: string) => {
    requireAdmin();
    if (!operatorFor(id).key.present) failPlain(404, "the provider has no key");
    const next = updateOperator(id, (cur) => ({ ...cur, key: { present: false, enabled: false } }));
    return delay({ provider: operatorView(next) });
  },
  // Test only looks at operator-mode definitions: a per-user one is a plain 404, as on the server.
  adminTestOperatorKey: async (id: string, effort?: string) => {
    requireAdmin();
    const level = requestedEffort(effort);
    const o = findOperator(id);
    if (!o) return failPlain(404, "provider not found");
    if (o.def.retired) fail(409, "provider_retired", "the provider is retired");
    if (!o.key.present) failPlain(409, "the provider has no organization key; set one before testing");
    if (!o.key.enabled) failPlain(409, "the organization key is disabled; enable it before testing");
    const probe: ProviderProbe = { auth_result: "ok", tool_result: "passed", probed_at: new Date().toISOString() };
    updateOperator(id, (cur) => ({ ...cur, key: { ...cur.key, probe } }));
    // An organization key is checked only at an explicit level: the admin's own preference is never used.
    return delay({ probe, effort_check: effortCheck(o.def, level, level ? "requested" : undefined, "level_required") });
  },

  // ── Recipient grants (PRD #4540 M2) ─────────────────────────────────────────
  // A keyset page on user_id: grants sorted by id, the cursor is the last id of the previous page.
  adminListProviderGrants: async (id: string, opts: { cursor?: string; limit?: number } = {}) => {
    requireAdmin();
    operatorFor(id);
    const limit = opts.limit ?? GRANTS_PAGE_DEFAULT;
    if (!Number.isInteger(limit) || limit < 1 || limit > GRANTS_PAGE_MAX) {
      failPlain(400, `limit must be between 1 and ${GRANTS_PAGE_MAX}`);
    }
    const r = recipientsOf(id);
    const sorted = [...r.grants].sort();
    const after = opts.cursor ? sorted.filter((u) => u > opts.cursor!) : sorted;
    const page = after.slice(0, limit);
    return delay({
      operator_all_users: r.allUsers,
      named_grant_count: r.grants.size,
      grants: page.map((user_id) => ({ user_id })),
      next_cursor: after.length > limit ? page[page.length - 1] : null,
    });
  },
  adminPutProviderGrant: async (id: string, userId: string) => {
    requireAdmin();
    operatorFor(id);
    if (!users.some((u) => u.id === userId)) fail(404, "user_not_found", "user not found");
    const r = recipientsOf(id);
    if (!r.grants.has(userId)) {
      if (r.grants.size >= GRANT_CAP) {
        fail(409, "provider_grant_cap_reached",
          `the definition already has ${GRANT_CAP} named recipients; remove one first or use all users`);
      }
      r.grants.add(userId);
    }
    return delay(null);
  },
  adminDeleteProviderGrant: async (id: string, userId: string) => {
    requireAdmin();
    operatorFor(id);
    recipientsOf(id).grants.delete(userId);
    return delay(null);
  },
  adminSetProviderAllUsers: async (id: string, enabled: boolean) => {
    requireAdmin();
    operatorFor(id);
    recipientsOf(id).allUsers = enabled;
    return delay(null);
  },
  // All-users off and every named grant removed, in one step.
  adminRevokeProviderRecipients: async (id: string) => {
    requireAdmin();
    operatorFor(id);
    const r = recipientsOf(id);
    const removed = r.grants.size;
    r.allUsers = false;
    r.grants.clear();
    return delay({ named_grants_removed: removed });
  },
};
