import type {
  AdminBlockedRepos,
  AdminRepoActivity,
  AgentSource,
  AdminDockerAllowlistRepos,
  GuardrailOverrideRequest,
  OverrideRequestState,
  PrivilegeReport,
  ProjectSyncOwnerKind,
  ProjectSyncStatus,
  RunEnvDeleteResult,
  RunEnvList,
  RunEnvVar,
  RunEnvWriteInput,
  ToolAllowlistEntry,
  ToolAllowlistWriteInput,
} from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import { trimAllowlistToken, uuidIdentity } from "../../lib/dockerAllowlist";
import { CAPABILITY_VOCABULARY } from "../../lib/capabilityVocabulary";
import {
  minsAgo,
  mockAdmin,
  mockBlockedRepoMeta,
  mockConnection,
  mockForgeConfig,
  forgeTokenScenario,
  issueTrackerScenario,
  mockLinkableRepo,
  mockForgeBoard,
  mockLinkedBoard,
  mockLinkedRepo,
  mockRepoToolProfiles,
  seedsLinkedRepo,
  mockRepos,
  mockToolAllowlist,
} from "../data";
import { isListedRunKind } from "../../lib/runKind";
import { isTerminalRun } from "../../lib/runStatus";
import { state } from "../store";
import { delay, mockScenario, requireAdmin, requireSession } from "./shared";
// settings → workers → secrets has no runtime edge back to forge. Read settings
// only inside the method, after module initialization, to use the current value.
import { settingsApi } from "./settings";

// Classify guardrail block messages into coded findings + waivability, mirroring
// privcheck.AllBlocksWaivable: a "could not read"/"unreadable" message is
// protection_unreadable (never waivable); anything else is a waivable push/merge block.
// Shared by setRepoEnabled (the enable-422 body) and requestGuardrailOverride (which
// rejects a non-waivable request before mutating state, exactly as the server does).
function classifyGuardrailFindings(messages: string[]): {
  findings: { code: string; severity: string; message: string }[];
  waivable: boolean;
} {
  const unreadable = (m: string) => /could not read|unreadable/i.test(m);
  const findings = messages.map((m) => ({
    code: unreadable(m) ? "protection_unreadable" : "write_role_can_push",
    severity: "block",
    message: m,
  }));
  return { findings, waivable: messages.length > 0 && !messages.some(unreadable) };
}

// normalizeForgeBaseUrl mirrors config.NormalizeForgeBaseURL: https + lowercased
// host, any path/query/fragment dropped. The mock compares connection targets in
// this form so a trailing slash or a capital letter still collides, exactly as the
// server's create-only insert does. An unparseable value is returned trimmed, which
// is what the server's validation rejects with a 400 rather than a 409.
function normalizeForgeBaseUrl(raw: string): string {
  try {
    const u = new URL(raw.trim());
    return `https://${u.host.toLowerCase()}`;
  } catch {
    return raw.trim();
  }
}

let connections = [{ ...mockConnection }];
export let repos = mockRepos.map((r) => ({ ...r }));
// PRD #534: a GitHub connection plus two GitHub repos so the Repos "Project
// sync" cell renders and its linked/unlinked panel states are exercisable under
// VITE_UZI_MOCK=1. gitlab (conn-1) stays FIRST so it remains the demo's default
// selection and the existing gitlab-oriented flows are untouched — select the
// GitHub bot to reach these rows. The sync cell keys off the SELECTED
// connection's forge_type, so both repos read as GitHub once conn-gh is picked.
connections = [
  ...connections,
  {
    ...mockConnection,
    id: "conn-gh",
    forge_type: "github",
    base_url: "https://github.com",
    bot_username: "uzi-bot-gh",
  },
];
// #4817: a forge-token-* scenario seeds an expired / expiring / unverified token on the
// GitHub connection (conn-1 stays healthy) so the owner banner is reachable in the demo.
const tokenScenarioReport = forgeTokenScenario(mockScenario(), Date.now());
if (tokenScenarioReport) {
  connections = connections.map((c) =>
    c.id === "conn-gh"
      ? { ...c, privilege_report: tokenScenarioReport, privilege_status: tokenScenarioReport.status }
      : c,
  );
}
repos = [
  ...repos,
  {
    ...repos[0],
    id: "repo-gh-linked",
    connection_id: "conn-gh",
    path_with_namespace: "vtmocanu/gh-linked",
    web_url: "https://github.com/vtmocanu/gh-linked",
    pipeline: null,
    guardrail_override: null,
    guardrail_blocked: false,
  },
  {
    ...repos[0],
    id: "repo-gh-unlinked",
    connection_id: "conn-gh",
    path_with_namespace: "vtmocanu/gh-unlinked",
    web_url: "https://github.com/vtmocanu/gh-unlinked",
    pipeline: null,
    guardrail_override: null,
    guardrail_blocked: false,
  },
];
// PRD #4173 M6: one never-enabled repo on the default connection, so "Link to an issue
// tracker" shows on the Repos page (mockApi/issueTrackers.ts serves the link). The
// issue-tracker-linked, issue-tracker-unmapped and issue-tracker-state-machine scenarios (M8) add an enabled linked repo.
repos = [...repos, { ...mockLinkableRepo }];
if (seedsLinkedRepo(issueTrackerScenario(mockScenario()))) repos = [...repos, structuredClone(mockLinkedRepo)];
// The repos awaiting their first enable (the server's awaiting_first_enable): the board
// refuses them until then, as GET board's refuseNeverEnabled does, and the first enable
// opens a linked repo's board.
export const awaitingFirstEnable = new Set<string>([mockLinkableRepo.id]);
// Whether the issue tracker link control is offered to this user at all (the server's
// issueTrackerLinkOffered: a non-empty allowlist or at least one issue tracker connection).
// mockApi/issueTrackers.ts owns both facts and registers the predicate; until it does, the
// control is not offered (fail closed, as the server does).
let issueTrackerLinkOffered: () => boolean = () => false;
export function setIssueTrackerLinkOffered(fn: () => boolean) {
  issueTrackerLinkOffered = fn;
}
// A repo as listed: issue_tracker_linkable is derived on every read, with the server's rule
// (never enabled AND not linked AND the link control is offered), never read from a stored flag.
function listed(r: (typeof repos)[number]) {
  const linkable = awaitingFirstEnable.has(r.id) && !r.issue_tracker_link && issueTrackerLinkOffered();
  return { ...r, issue_tracker_linkable: linkable };
}
// Cross-user admin-only fixtures leave the existing owner-list demo intact.
// UUID IDs can round-trip through the settings validator.

const dockerDemoRepos = [
  { id: "a1111111-1111-4111-8111-111111111111", path_with_namespace: "vtmocanu/uzi", enabled: true, connection_id: "conn-dana" },
  { id: "b2222222-2222-4222-8222-222222222222", path_with_namespace: "team-beta/retired", enabled: false, connection_id: "conn-dana" },
];
// PRD #534: in-memory GitHub Projects v2 links, keyed by repo id. Seeded with
// repo-gh-linked so the "linked" readout is visible; repo-gh-unlinked is left
// absent so the provision/adopt state shows. Mirrors the server: getStatus 404s
// an unlinked repo, provision/adopt set the entry, disable deletes it.
const githubProjectLinks = new Map<string, ProjectSyncStatus>([
  [
    "repo-gh-linked",
    {
      project_number: 42,
      owned_by_uzi: true,
      last_synced_at: new Date(Date.now() - 5 * 60_000).toISOString(),
      last_error: null,
      item_count: 7,
    },
  ],
]);
// PRD #557: per-repo board visibility, keyed by repo id. A linked board defaults
// to private (false) — GitHub creates ProjectV2 boards private — and the toggle
// round-trips a mutable value here so the vitest toggle case is non-vacuous.
const githubProjectVisibility = new Map<string, boolean>();

// Tool allowlist + per-repo profiles (PRD #18 M4).
let toolAllowlist: ToolAllowlistEntry[] = mockToolAllowlist.map((e) => ({ ...e }));
const repoToolProfiles = new Map<string, string[]>(
  Object.entries(mockRepoToolProfiles).map(([k, v]) => [k, [...v]]),
);
let toolEntryCounter = 0;

// Per-repo run environment variables (PRD #4416 M1). Rows carry no value; plain
// values live beside them, as the real store keeps them sealed.
// The user-level set (PRD #4416 M4) shares the store under a key no repo id can take.
const USER_ENV = "@user";
const ENV_LIMIT = 50;
const envStore = new Map<string, RunEnvVar[]>();
const envValues = new Map<string, string>();
{
  const at = "2026-07-01T10:00:00Z";
  const seed = (name: string, secret: boolean, description: string): RunEnvVar => ({
    var_id: crypto.randomUUID(), name, secret, description, value: null, value_withheld: false, state: "enabled", rev: 1, disabled_at: null, created_at: at, updated_at: at,
  });
  envStore.set(USER_ENV, [seed("NPM_REGISTRY_URL", false, "Private registry mirror"), seed("PRIVATE_REGISTRY_TOKEN", true, "Registry token")]);
  envValues.set(`${USER_ENV}/NPM_REGISTRY_URL`, "https://registry.example.com");
}

function requireRepo(repoId: string) {
  if (repoId !== USER_ENV && !repos.some((r) => r.id === repoId)) throw new ApiError(404, "repo not found");
}
function envRuleError(field: string, rule: string) {
  return new ApiError(422, `${field}: ${rule}`, { error: `${field}: ${rule}`, field, rule });
}
function envView(repoId: string, v: RunEnvVar): RunEnvVar {
  return { ...v, value: v.secret ? null : (envValues.get(`${repoId}/${v.name}`) ?? ""), value_withheld: false };
}
function envListFor(repoId: string): RunEnvList {
  const rows = envStore.get(repoId) ?? [];
  return {
    variables: rows.map((v) => envView(repoId, v)),
    counts: { total: rows.length, disabled: rows.filter((v) => v.state === "disabled").length, pending_deletion: 0, limit: ENV_LIMIT },
    vault_locked: false,
  };
}
function syncEnvCount(repoId: string) {
  if (repoId === USER_ENV) return;
  const n = (envStore.get(repoId) ?? []).length;
  repos = repos.map((r) => (r.id === repoId ? { ...r, env_var_count: n } : r));
}
async function setEnvDisabled(repoId: string, name: string, disabled: boolean) {
  requireRepo(repoId);
  const rows = envStore.get(repoId) ?? [];
  const cur = rows.find((v) => v.name === name);
  if (!cur) throw new ApiError(404, "variable not found");
  const now = new Date().toISOString();
  const next: RunEnvVar = { ...cur, state: disabled ? "disabled" : "enabled", disabled_at: disabled ? now : null, updated_at: now };
  envStore.set(repoId, rows.map((v) => (v.name === name ? next : v)));
  return delay({ variable: envView(repoId, next) });
}

async function putEnv(repoId: string, name: string, input: RunEnvWriteInput) {
  requireRepo(repoId);
  if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(name)) {
    throw envRuleError("name", "must start with a letter or underscore and use only letters, digits and underscores");
  }
  const rows = envStore.get(repoId) ?? [];
  const cur = rows.find((v) => v.name === name);
  const secret = input.secret ?? cur?.secret ?? true;
  const now = new Date().toISOString();
  const needsValue = !cur || input.value !== undefined || (cur.secret && !secret);
  if (needsValue && input.value === undefined) {
    throw envRuleError("value", cur ? "changing a secret to a plain value needs a new value in the same save" : "a value is required to create a variable");
  }
  if (input.value !== undefined && secret && input.value.length < 8) {
    throw envRuleError("value", "a secret must be at least 8 characters");
  }
  if (!cur && rows.length >= ENV_LIMIT) {
    throw new ApiError(409, "this repo is at its variable limit", { error: "this repo is at its variable limit", code: "env_limit_reached" });
  }
  const next: RunEnvVar = cur
    ? { ...cur, secret, description: input.description ?? cur.description, updated_at: now }
    : { var_id: crypto.randomUUID(), name, secret, description: input.description ?? "", value: null, value_withheld: false, state: "enabled", rev: 1, disabled_at: null, created_at: now, updated_at: now };
  if (input.value !== undefined) {
    envValues.set(`${repoId}/${name}`, input.value);
    next.rev = cur ? cur.rev + 1 : 1;
  } else if (cur && secret !== cur.secret) {
    next.rev = cur.rev + 1;
  }
  envStore.set(repoId, cur ? rows.map((v) => (v.name === name ? next : v)) : [...rows, next].sort((a, b) => a.name.localeCompare(b.name)));
  syncEnvCount(repoId);
  return delay({ variable: envView(repoId, next) });
}
async function deleteEnv(repoId: string, name: string): Promise<RunEnvDeleteResult> {
  requireRepo(repoId);
  const rows = envStore.get(repoId) ?? [];
  if (!rows.some((v) => v.name === name)) throw new ApiError(404, "variable not found");
  envStore.set(repoId, rows.filter((v) => v.name !== name));
  envValues.delete(`${repoId}/${name}`);
  syncEnvCount(repoId);
  return delay({ state: "deleted" as const });
}

// issue #1432: the pending member override-request queue, mutated by the member
// requestGuardrailOverride and the admin approve/reject below, and surfaced by
// adminListBlockedRepos. Seeded with one pending request (dana's) so the admin queue
// renders under VITE_UZI_MOCK=1. It points at repo-billing — the disabled+blocked+
// WAIVABLE row — and its single push finding matches that repo's real enable-422
// findings, so the queued request is consistent with the block it describes (an admin
// CAN clear it). repo-ledger stays the non-waivable "no doomed request" demo and
// carries no seeded request.
let overrideRequests: GuardrailOverrideRequest[] = [
  {
    id: "gor-billing",
    repo_id: "repo-billing",
    repo_path: "team-beta/billing-service",
    owner_id: "u-dana",
    owner_email: "dana@example.com",
    forge_type: "gitlab",
    reason:
      "We tightened the Developer push rule on main; please allow this repo so I can enable its board.",
    findings: [
      {
        code: "write_role_can_push",
        severity: "block",
        message: "the default branch is protected but the write role (Developer) may push to it",
      },
    ],
    status: "pending",
    created_at: minsAgo(12),
  },
];
let overrideRequestCounter = 0;

export const forgeApi = {
  // ── Forge ───────────────────────────────────────────────────────────────────
  forgeConfig: async () => delay({ ...mockForgeConfig, allowed_base_urls: [...mockForgeConfig.allowed_base_urls] }),
  listConnections: async () => delay({ connections: connections.map((c) => ({ ...c })) }),
  listConnectionsBackground: async () => delay({ connections: connections.map((c) => ({ ...c })) }),
  // Mirrors the real create path: a create that targets an already-connected
  // (forge type, base URL) is refused with 409 forge_connection_exists unless the
  // caller passes replace=true, which rotates that connection's credential in
  // place. The target is compared NORMALIZED (https + lowercased host, path
  // dropped), because that is the form the server stores and looks up — a mock
  // comparing the raw string would let a trailing slash or a capital letter
  // through and hide the very duplicate the guard exists to catch.
  //
  // The `authMode` argument is accepted and ignored here: the App connection route
  // differs on the server, but this mock keeps one connection list for both.
  createConnection: async (baseUrl: string, _token: string, forgeType = "gitlab", replace = false, _authMode?: "github_app") => {
    const target = normalizeForgeBaseUrl(baseUrl);
    const existing = connections.find(
      (c) => c.forge_type === forgeType && normalizeForgeBaseUrl(c.base_url) === target,
    );
    if (existing && !replace) {
      throw new ApiError(
        409,
        "a connection to this forge already exists; enable a repository on it, or resend with replace=true to rotate its credential",
        { code: "forge_connection_exists", connection_id: existing.id },
      );
    }
    const conn = {
      ...mockConnection,
      id: existing?.id ?? `conn-${Date.now()}`,
      base_url: target,
      forge_type: forgeType,
      created_at: existing?.created_at ?? new Date().toISOString(),
      last_verified_at: new Date().toISOString(),
      // A freshly connected bot is unchecked until the first privilege check.
      privilege_status: null,
      privilege_checked_at: null,
      privilege_report: null,
    };
    connections = existing
      ? connections.map((c) => (c.id === existing.id ? conn : c))
      : [...connections, conn];
    return delay({ connection: { ...conn } }, 600);
  },
  verifyConnection: async (id: string) => {
    const c = connections.find((x) => x.id === id);
    if (!c) throw new ApiError(404, "connection not found");
    c.last_verified_at = new Date().toISOString();
    return delay({ connection: { ...c } }, 500);
  },
  // Mirrors the real save path (PRD #19 M3): a collision on the same host is a hard
  // 409, an unknown username still saves but returns a warning (verified-or-warned),
  // and "" clears the mapping.
  updateConnection: async (id: string, humanUsername: string) => {
    const c = connections.find((x) => x.id === id);
    if (!c) throw new ApiError(404, "connection not found");
    const username = humanUsername.trim();
    if (username) {
      const clash = connections.some(
        (x) => x.id !== id && x.base_url === c.base_url && x.human_username === username,
      );
      if (clash) {
        throw new ApiError(409, "that forge username is already mapped by another user on this host");
      }
    }
    c.human_username = username || null;
    // Demo the warning branch for an obviously-fake username without a live forge.
    const warning =
      username && username.toLowerCase() === "ghost"
        ? "Saved, but no forge account with this username was found — double-check it matches your own forge username."
        : undefined;
    return delay({ connection: { ...c }, ...(warning ? { warning } : {}) }, 400);
  },
  privilegeCheck: async (id: string) => {
    const c = connections.find((x) => x.id === id);
    if (!c) throw new ApiError(404, "connection not found");
    const now = new Date().toISOString();
    const report: PrivilegeReport = {
      checked_at: now,
      status: "ok",
      token: { scopes: ["api"], active: true, violations: [], warnings: [] },
      repos: repos
        .filter((r) => r.enabled)
        .map((r) => ({
          repo_id: r.id,
          path: r.path_with_namespace,
          role: "write",
          member: true,
          findings: [],
        })),
    };
    c.privilege_status = "ok";
    c.privilege_checked_at = now;
    c.privilege_report = report;
    return delay({ report }, 500);
  },
  deleteConnection: async (id: string) => {
    connections = connections.filter((x) => x.id !== id);
    return delay(null);
  },
  listProjects: async (_connectionId: string) => delay({ repos: repos.map(listed) }, 350),

  listRepos: async () => delay({ repos: repos.filter((r) => r.enabled).map(listed) }),
  adminListDockerAllowlistRepos: async (): Promise<AdminDockerAllowlistRepos> => {
    requireAdmin();
    const { settings } = await settingsApi.getSettings();
    const trusted = new Set(settings.docker_repo_allowlist.split(",").map((id) => {
      const token = trimAllowlistToken(id);
      return uuidIdentity(token) ?? token;
    }));
    return delay({
      repos: [...repos, ...dockerDemoRepos]
        .filter((r) => r.enabled || trusted.has(uuidIdentity(r.id) ?? r.id))
        .map((r) => {
          const meta = mockBlockedRepoMeta[r.id];
          const connection = connections.find((c) => c.id === r.connection_id);
          const crossUser = dockerDemoRepos.includes(r);
          return {
            id: r.id,
            path_with_namespace: r.path_with_namespace,
            enabled: r.enabled,
            owner_email: crossUser ? "dana@example.com" : meta?.owner_email ?? mockAdmin.email,
            connection_id: r.connection_id,
            forge_type: crossUser ? "forgejo" : connection?.forge_type ?? mockConnection.forge_type,
            base_url: crossUser ? "https://forge.dana.example.com" : connection?.base_url ?? mockConnection.base_url,
          };
        }),
    });
  },
  setRepoEnabled: async (id: string, enabled: boolean) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    // PRD #345 M2: mirror the server, which runs the enable guardrail (privcheck)
    // ONLY on the enable path (forge.go SetRepoEnabled). A refused enable returns
    // 422 { error, violations[] }; a disable is never gated. This makes the
    // refused-enable UX (Repos.tsx) reproducible under VITE_UZI_MOCK=1.
    if (enabled && r.guardrail_blocked) {
      const violations = mockBlockedRepoMeta[id]?.block_messages ?? [
        "this repository cannot be enabled until its guardrail violations are resolved",
      ];
      // issue #1432: the 422 now also carries coded findings and whether an admin could
      // clear this refusal. classifyGuardrailFindings mirrors privcheck.AllBlocksWaivable —
      // a "could not read protection" message is protection_unreadable (never waivable);
      // anything else is a waivable push/merge block, so an admin CAN allow it.
      const { findings, waivable } = classifyGuardrailFindings(violations);
      throw new ApiError(422, "repository cannot be enabled — guardrail violations", {
        violations,
        findings,
        waivable,
      });
    }
    r.enabled = enabled;
    // The first enable ends the window in which a repo can be linked (PRD #4173 D13) and
    // opens the board: a linked repo's board gets its three columns, an unlinked one a
    // plain forge board.
    if (enabled) {
      awaitingFirstEnable.delete(r.id);
      if (!state.boards.has(r.id)) state.boards.set(r.id, r.issue_tracker_link ? mockLinkedBoard(r) : mockForgeBoard(r));
    }
    return delay({ repo: listed(r) });
  },
  // Explicit per-repo remove (PRD #357). Mirrors deleteConnection: drops the repo
  // from the in-memory list so demo/browser mode reflects the deletion. Enforces
  // the server's disabled-only guard (409 on an enabled repo) so the flow behaves
  // like the real endpoint without any /api/ call escaping the mock.
  deleteRepo: async (id: string) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    if (r.enabled) throw new ApiError(409, "disable this repo before removing it");
    repos = repos.filter((x) => x.id !== id);
    return delay(null);
  },
  setRepoSkillsEnabled: async (id: string, enabled: boolean) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.repo_skills_enabled = enabled;
    return delay({ repo: listed(r) });
  },
  setRepoClaudemdEnabled: async (id: string, enabled: boolean) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.repo_claudemd_enabled = enabled;
    return delay({ repo: listed(r) });
  },
  // Trusted-repo master control (PRD #246): sets whichever of the two trust flags
  // are present in one call, mirroring the server's atomic both-flags path.
  setRepoTrustFlags: async (
    id: string,
    flags: { repo_skills_enabled?: boolean; repo_claudemd_enabled?: boolean },
  ) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    if (flags.repo_skills_enabled !== undefined) r.repo_skills_enabled = flags.repo_skills_enabled;
    if (flags.repo_claudemd_enabled !== undefined) r.repo_claudemd_enabled = flags.repo_claudemd_enabled;
    return delay({ repo: listed(r) });
  },
  // PRD #2170 M3: the code cross-check owner inputs, its own exclusive PATCH group.
  // Mirrors PatchRepo: a key from another group is a 400, an empty request is a 400,
  // guidance over 8192 UTF-8 bytes is a 400, and a null guidance clears it.
  setRepoCodeCrossCheckInputs: async (
    id: string,
    inputs: { code_cross_check_guidance?: string | null; cross_check_repo_instructions_enabled?: boolean },
  ) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    const own = new Set(["code_cross_check_guidance", "cross_check_repo_instructions_enabled"]);
    const keys = Object.keys(inputs).filter((k) => (inputs as Record<string, unknown>)[k] !== undefined);
    if (keys.some((k) => !own.has(k))) {
      throw new ApiError(
        400,
        "code cross-check inputs, repo_devbox_opt_in, required_capabilities, repo_fold_improve_uzi_backlog, agent_source_default, and the trust flags cannot be combined in one request",
      );
    }
    if (keys.length === 0) {
      throw new ApiError(
        400,
        "provide code cross-check inputs, repo_devbox_opt_in, required_capabilities, repo_fold_improve_uzi_backlog, agent_source_default, or at least one trust flag",
      );
    }
    const g = inputs.code_cross_check_guidance;
    if (g !== undefined && g !== null && (typeof g !== "string" || new TextEncoder().encode(g).length > 8192)) {
      throw new ApiError(400, "invalid code cross-check guidance");
    }
    if (g !== undefined) r.code_cross_check_guidance = g;
    if (inputs.cross_check_repo_instructions_enabled !== undefined) {
      r.cross_check_repo_instructions_enabled = inputs.cross_check_repo_instructions_enabled;
    }
    return delay({ repo: listed(r) });
  },
  setRepoDevboxOptIn: async (id: string, enabled: boolean) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.repo_devbox_opt_in = enabled;
    return delay({ repo: listed(r) });
  },
  // PRD #686: per-repo self-improve dogfooding capability. Owner-or-admin on the
  // server; the mock just flips the flag and echoes the repo.
  setRepoFoldImproveUziBacklog: async (id: string, enabled: boolean) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.repo_fold_improve_uzi_backlog = enabled;
    return delay({ repo: listed(r) });
  },
  setRepoAgentSourceDefault: async (id: string, value: AgentSource | null) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.agent_source_default = value;
    return delay({ repo: listed(r) });
  },
  // PRD #84 M2: static per-repo capability hint. Mirrors the server's
  // capability.Filter to the {docker, jvm} vocabulary so only valid names persist.
  setRepoIgnoredInferredCapabilities: async (id: string, caps: string[]) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.ignored_inferred_capabilities = CAPABILITY_VOCABULARY.filter((cap) => caps.includes(cap));
    return delay({ repo: listed(r) });
  },
  setRepoRequiredCapabilities: async (id: string, caps: string[]) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    const vocab = new Set<string>(CAPABILITY_VOCABULARY);
    r.required_capabilities = caps.filter((c) => vocab.has(c));
    return delay({ repo: listed(r) });
  },
  // PRD #66 M9 (D8): admin per-repo guardrail override. Requires a non-empty reason
  // (mirrors the server 400). Setting it clears guardrail_blocked in the demo (the
  // override downgrades the waivable findings); revoking re-arms it as blocked.
  setRepoGuardrailOverride: async (id: string, reason: string) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    if (reason.trim() === "") throw new ApiError(400, "a non-empty reason is required to override the guardrail");
    r.guardrail_override = { reason: reason.trim(), by: "you@example.com", at: new Date().toISOString() };
    r.guardrail_blocked = false;
    return delay({ repo: listed(r) });
  },
  clearRepoGuardrailOverride: async (id: string) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    r.guardrail_override = null;
    // Re-arm the guardrail: absent the override, the repo is blocked again iff its
    // underlying findings are still waivable blocks (mock stand-in: seeded block
    // messages). This is what makes Revoke round-trip back to "runs blocked".
    r.guardrail_blocked = (mockBlockedRepoMeta[id]?.block_messages.length ?? 0) > 0;
    return delay({ repo: listed(r) });
  },

  // ── GitHub Projects v2 sync (PRD #534) ───────────────────────────────────────
  // Read the repo's link status. Mirrors the server: a linked repo returns its
  // status object; an unlinked one 404s ("project sync not enabled for this repo"),
  // the same 404 the server uses to hide existence from a non-owner.
  getProjectSyncStatus: async (id: string) => {
    const link = githubProjectLinks.get(id);
    if (!link) throw new ApiError(404, "project sync not enabled for this repo");
    return delay({ ...link });
  },
  // Owner type for the Adopt-first Provision nudge (PRD #576 M1). The mock treats
  // every repo as org-owned so Provision stays available in the demo/offline mode.
  getProjectSyncOwnerType: async (id: string) => {
    void id;
    return delay<{ owner_type: "User" | "Organization" }>({ owner_type: "Organization" });
  },
  // Provision a fresh project: record a uzi-owned link and return the created status.
  provisionProjectSync: async (
    id: string,
    body: { owner_kind: ProjectSyncOwnerKind; title?: string },
  ) => {
    void body;
    githubProjectLinks.set(id, {
      project_number: 1000 + githubProjectLinks.size,
      owned_by_uzi: true,
      last_synced_at: null,
      last_error: null,
      item_count: 0,
    });
    return delay({ status: "provisioned" });
  },
  // Adopt an existing project by number: record an adopted (not uzi-owned) link.
  adoptProjectSync: async (
    id: string,
    body: { project_number: number; owner_kind: ProjectSyncOwnerKind },
  ) => {
    githubProjectLinks.set(id, {
      project_number: body.project_number,
      owned_by_uzi: false,
      last_synced_at: null,
      last_error: null,
      item_count: 0,
    });
    return delay({ status: "linked" });
  },
  // Re-seed an already-linked board (PRD #576 M3). A 404 when not linked, mirroring
  // the server's not-linked sentinel; otherwise a no-op idempotent re-seed.
  resyncProjectSync: async (id: string) => {
    if (!githubProjectLinks.has(id))
      throw new ApiError(404, "this repo has no linked project to resync");
    return delay({ status: "resynced" });
  },
  // Safe column auto-create (PRD #576 M6): create a fresh uzi-owned field with all the
  // repo's columns and switch the link to it. In the mock, clear the unmatched set so the
  // panel reflects "all columns now sync".
  autocreateProjectSyncColumns: async (id: string) => {
    const link = githubProjectLinks.get(id);
    if (!link)
      throw new ApiError(404, "this repo has no linked project to auto-create columns for");
    githubProjectLinks.set(id, { ...link, unmatched_columns: [] });
    return delay({ status: "columns_created" });
  },
  // Unlink the repo from its project (empty 204 body).
  disableProjectSync: async (id: string) => {
    githubProjectLinks.delete(id);
    githubProjectVisibility.delete(id);
    return delay(null);
  },

  // ── Board access: visibility + write-only sharing (PRD #557) ────────────────
  // Read the linked board's public flag. Mirrors the server: an unlinked repo
  // 404s (same existence-hiding 404 as the status route); a linked one defaults
  // to private until the toggle flips it.
  getProjectSyncVisibility: async (id: string) => {
    if (!githubProjectLinks.has(id))
      throw new ApiError(404, "project sync not enabled for this repo");
    return delay({ public: githubProjectVisibility.get(id) ?? false });
  },
  // Flip the board's public flag. The value is stored so the toggle round-trips.
  setProjectSyncVisibility: async (id: string, isPublic: boolean) => {
    githubProjectVisibility.set(id, isPublic);
    return delay({ public: isPublic });
  },
  // Grant a GitHub user Reader access (empty 204 body). The designated login
  // "nouser" 422s (ErrProjectSyncUserNotFound) so the bad-username inline-error
  // vitest case exercises a real failure, not a resolved success.
  shareProjectSync: async (id: string, username: string) => {
    void id;
    if (username.trim() === "nouser")
      throw new ApiError(422, "no github user with that username");
    return delay(null);
  },
  // Revoke a GitHub user's access (empty 204 body).
  unshareProjectSync: async (id: string, username: string) => {
    void id;
    void username;
    return delay(null);
  },

  // ── Tool allowlist + repo tool profiles (PRD #18 M4) ─────────────────────────
  listToolAllowlist: async () => delay({ allowlist: toolAllowlist.map((e) => ({ ...e })) }),
  createToolAllowlistEntry: async (input: ToolAllowlistWriteInput) => {
    const name = (input.name ?? "").trim();
    if (name === "") throw new ApiError(400, "name is required");
    if (toolAllowlist.some((e) => e.name === name)) throw new ApiError(409, "that package is already on the allowlist");
    const now = new Date().toISOString();
    const entry: ToolAllowlistEntry = {
      id: `tal-${++toolEntryCounter}`,
      name,
      pinned_version: input.pinned_version?.trim() || null,
      note: input.note?.trim() || null,
      updated_by: requireSession().id,
      created_at: now,
      updated_at: now,
    };
    toolAllowlist = [...toolAllowlist, entry].sort((a, b) => a.name.localeCompare(b.name));
    return delay({ entry: { ...entry } });
  },
  updateToolAllowlistEntry: async (id: string, input: ToolAllowlistWriteInput) => {
    const entry = toolAllowlist.find((e) => e.id === id);
    if (!entry) throw new ApiError(404, "allowlist entry not found");
    entry.pinned_version = input.pinned_version?.trim() || null;
    entry.note = input.note?.trim() || null;
    entry.updated_at = new Date().toISOString();
    return delay({ entry: { ...entry } });
  },
  deleteToolAllowlistEntry: async (id: string) => {
    toolAllowlist = toolAllowlist.filter((e) => e.id !== id);
    return delay(null);
  },
  getRepoToolProfile: async (repoId: string) => {
    if (!repos.some((r) => r.id === repoId)) throw new ApiError(404, "repo not found");
    return delay({ packages: [...(repoToolProfiles.get(repoId) ?? [])] });
  },
  setRepoToolProfile: async (repoId: string, packages: string[]) => {
    if (!repos.some((r) => r.id === repoId)) throw new ApiError(404, "repo not found");
    // Mirror the server's allowlist validation so the demo rejects the same way.
    const allowed = new Set<string>();
    for (const e of toolAllowlist) allowed.add(e.pinned_version ? `${e.name}@${e.pinned_version}` : e.name);
    const rejected = packages.filter((p) => !allowed.has(p));
    if (rejected.length > 0) throw new ApiError(400, "these packages are not on the allowlist: " + rejected.join(", "));
    const cleaned = [...new Set(packages)].sort();
    repoToolProfiles.set(repoId, cleaned);
    return delay({ packages: cleaned });
  },
  // Per-repo run environment variables (PRD #4416 M1). Same contract as the real API
  // (a secret's value is never returned; 422 names the field and rule; 409 at the
  // limit) except that a delete always drops the row: the mock has no run receipts,
  // so the 202 pending-deletion path never occurs.
  listRepoEnv: async (repoId: string): Promise<RunEnvList> => {
    requireRepo(repoId);
    return delay(envListFor(repoId));
  },
  putRepoEnv: async (repoId: string, name: string, input: RunEnvWriteInput) => putEnv(repoId, name, input),
  disableRepoEnv: async (repoId: string, name: string) => setEnvDisabled(repoId, name, true),
  enableRepoEnv: async (repoId: string, name: string) => setEnvDisabled(repoId, name, false),
  deleteRepoEnv: async (repoId: string, name: string) => deleteEnv(repoId, name),
  listMyEnv: async (): Promise<RunEnvList> => delay(envListFor(USER_ENV)),
  putMyEnv: async (name: string, input: RunEnvWriteInput) => putEnv(USER_ENV, name, input),
  disableMyEnv: async (name: string) => setEnvDisabled(USER_ENV, name, true),
  enableMyEnv: async (name: string) => setEnvDisabled(USER_ENV, name, false),
  deleteMyEnv: async (name: string) => deleteEnv(USER_ENV, name),
  // Issue #4334: the admin repo-activity read, DERIVED from the shared repos state and the
  // mock runs like the real endpoint: every enabled repo plus every disabled repo with a
  // listed non-terminal run, each with the newest
  // created_at of ANY run kind, null when it never ran. Always an array, never null.
  adminRepoActivity: async (): Promise<AdminRepoActivity> => {
    requireAdmin();
    const all = [...state.runs.values()];
    const listedActive = new Set(
      all
        .filter((r) => isListedRunKind(r.kind) && !isTerminalRun(r.status))
        .map((r) => r.repo_id),
    );
    const lastRun = new Map<string, string>();
    for (const r of all) {
      if (r.repo_id == null) continue;
      const prev = lastRun.get(r.repo_id);
      if (prev === undefined || r.created_at > prev) lastRun.set(r.repo_id, r.created_at);
    }
    return delay({
      repos: repos
        .filter((r) => r.enabled || listedActive.has(r.id))
        .map((r) => ({
          id: r.id,
          path_with_namespace: r.path_with_namespace,
          enabled: r.enabled,
          last_run_at: lastRun.get(r.id) ?? null,
        })),
    });
  },
  // PRD #66 M9 (D8): the admin cross-user blocked-repos list. DERIVED from the shared,
  // mutable repos state (not a static deep-copy) joined with mockBlockedRepoMeta for the
  // owner/reasons the wire Repo doesn't carry — so an Allow or Revoke on that shared
  // state (setRepoGuardrailOverride / clearRepoGuardrailOverride) round-trips into this
  // list, and the repo an admin allows here actually exists in the mutation's target.
  // block_messages is never null (always []), matching the server contract. Typed as
  // the AdminBlockedRepos envelope — the mock is a second implementation of that wire
  // contract, so the annotation keeps the two shapes in lockstep.
  adminListBlockedRepos: async (): Promise<AdminBlockedRepos> =>
    delay({
      checks_unknown: false,
      repos: repos
        .filter((r) => r.guardrail_blocked || r.guardrail_override)
        .map((r) => {
          const meta = mockBlockedRepoMeta[r.id];
          return {
            id: r.id,
            path: r.path_with_namespace,
            owner_id: meta?.owner_id ?? mockAdmin.id,
            owner_email: meta?.owner_email ?? mockAdmin.email,
            forge_type: meta?.forge_type ?? mockConnection.forge_type,
            blocked: r.guardrail_blocked,
            // Emit the underlying reasons only while the repo is actually blocked; an
            // overridden-clean repo lists [] (the override downgraded them). Never null.
            block_messages: r.guardrail_blocked ? [...(meta?.block_messages ?? [])] : [],
            guardrail_override: r.guardrail_override ? { ...r.guardrail_override } : null,
            privilege_status: meta?.privilege_status ?? mockConnection.privilege_status,
            privilege_checked_at: meta?.privilege_checked_at ?? mockConnection.privilege_checked_at,
          };
        }),
      // issue #1432: the PENDING override-request queue, deep-copied so a caller can't
      // mutate the store. Always an array (never null), matching the server contract.
      requests: overrideRequests
        .filter((q) => q.status === "pending")
        .map((q) => ({ ...q, findings: q.findings.map((f) => ({ ...f })) })),
    }),

  // issue #1432: a member asks an admin to allow a guardrail-refused repo. Mirrors the
  // server's cheap rejections (404 unknown repo, 400 empty reason, 409 not blocked);
  // the demo trusts guardrail_blocked as the "is blocked" signal rather than re-running
  // privcheck. On success it records a pending state on the repo AND enqueues the row
  // the admin blocked-repos queue surfaces, so the request round-trips end to end.
  requestGuardrailOverride: async (id: string, reason: string) => {
    const r = repos.find((x) => x.id === id);
    if (!r) throw new ApiError(404, "repo not found");
    if (!reason.trim()) throw new ApiError(400, "a reason is required");
    if (!r.guardrail_blocked) throw new ApiError(409, "this repo is not blocked");
    const meta = mockBlockedRepoMeta[id];
    const messages = meta?.block_messages ?? [];
    // Mirror the server's 422: a non-waivable refusal (a protection_unreadable finding)
    // cannot be cleared by an admin override, so refuse it BEFORE mutating the repo or the
    // queue. repo-ledger's seed carries a "could not read" finding, so a request against it
    // fails here while a waivable repo (repo-billing) proceeds.
    const { findings, waivable } = classifyGuardrailFindings(messages);
    if (!waivable) {
      throw new ApiError(422, "this refusal cannot be waived by an admin override", {
        violations: messages,
        findings,
        waivable: false,
      });
    }
    const override_request: OverrideRequestState = {
      status: "pending",
      reason,
      created_at: new Date().toISOString(),
      decided_at: null,
      decision_note: null,
    };
    r.override_request = override_request;
    // Newest first; drop any prior pending row for the same repo (single active request).
    overrideRequests = [
      {
        id: `gor-${++overrideRequestCounter}`,
        repo_id: r.id,
        repo_path: r.path_with_namespace,
        owner_id: meta?.owner_id ?? mockAdmin.id,
        owner_email: meta?.owner_email ?? mockAdmin.email,
        forge_type: meta?.forge_type ?? mockConnection.forge_type,
        reason,
        // Real coded findings from the classifier (not a hardcoded push map), so the
        // queued row's findings match the enable-422's findings for the same repo.
        findings: findings.map((f) => ({ ...f })),
        status: "pending",
        created_at: override_request.created_at,
      },
      ...overrideRequests.filter((q) => q.repo_id !== r.id),
    ];
    return delay({ override_request });
  },

  // issue #1432: an admin approves a pending request. Records the override so the OWNER
  // can retry Enable (and, in the demo, downgrades the block so the retry succeeds) —
  // it does NOT enable the repo here. 404 unknown, 409 already-decided, mirroring the
  // server's single-shot settle.
  approveGuardrailOverrideRequest: async (id: string, decisionNote?: string) => {
    const req = overrideRequests.find((q) => q.id === id);
    if (!req) throw new ApiError(404, "request not found");
    if (req.status !== "pending") throw new ApiError(409, "this request was already decided");
    const now = new Date().toISOString();
    const state: OverrideRequestState = {
      status: "approved",
      reason: req.reason,
      created_at: req.created_at,
      decided_at: now,
      decision_note: decisionNote ?? null,
    };
    const r = repos.find((x) => x.id === req.repo_id);
    if (r) {
      r.override_request = state;
      r.guardrail_override = { reason: req.reason, by: mockAdmin.email, at: now };
      r.guardrail_blocked = false;
    }
    overrideRequests = overrideRequests.filter((q) => q.id !== id);
    return delay({ request: state });
  },

  // issue #1432: an admin rejects a pending request with an OPTIONAL note. The member
  // keeps their block. 404 unknown, 409 already-decided.
  rejectGuardrailOverrideRequest: async (id: string, decisionNote?: string) => {
    const req = overrideRequests.find((q) => q.id === id);
    if (!req) throw new ApiError(404, "request not found");
    if (req.status !== "pending") throw new ApiError(409, "this request was already decided");
    const now = new Date().toISOString();
    const state: OverrideRequestState = {
      status: "rejected",
      reason: req.reason,
      created_at: req.created_at,
      decided_at: now,
      decision_note: decisionNote ?? null,
    };
    const r = repos.find((x) => x.id === req.repo_id);
    if (r) r.override_request = state;
    overrideRequests = overrideRequests.filter((q) => q.id !== id);
    return delay({ request: state });
  },
};
