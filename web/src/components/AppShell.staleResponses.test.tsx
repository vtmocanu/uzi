// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AppShell } from "./AppShell";
import { GitLabIcon } from "./icons";
import { api } from "../lib/api";
import { useAuth } from "../auth/AuthContext";

// Issue #4902: the sidebar's repo list and forge-type map must not let a slow,
// superseded response overwrite (or wipe) a newer one. Each case queues two
// deferred responses, settles the newer first, then the stale one.
vi.mock("../lib/api", () => ({
  MOCK_MODE: false,
  api: {
    listRepos: vi.fn(),
    listConnections: vi.fn(),
    listConnectionsBackground: vi.fn().mockResolvedValue({ connections: [] }),
    workerUpgradeSummary: vi.fn().mockResolvedValue({ attention: 0, target_release: "0.6.0" }),
    getJudgeStats: vi
      .fn()
      .mockResolvedValue({ total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 }),
    runsInProgressCount: vi.fn().mockResolvedValue({ count: 0 }),
    evalsInProgressCount: vi.fn().mockResolvedValue({ count: 0 }),
    listSchedules: vi.fn().mockResolvedValue([]),
    listFindings: vi.fn().mockResolvedValue({ bucket: "to_file", repo: "", run: "", open_count: 0, findings: [] }),
    getFindingsStats: vi.fn().mockResolvedValue({ total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 }),
    listRuns: vi.fn().mockResolvedValue({ runs: [] }),
    getMyRateLimits: vi.fn().mockResolvedValue({ status: "no_token" }),
    getMyCodexRateLimits: vi.fn().mockResolvedValue({ accounts: [] }),
    getMySettings: vi.fn().mockResolvedValue({ settings: { harness_overflow_enabled: false, default_harness: null, default_model: null, default_effort: null, judge_model: null, summary_model: null, theme: null } }),
    version: vi.fn().mockResolvedValue({ version: "9.9.9-test", founded: "2026-07-03" }),
    getAdminHealth: vi.fn(),
    getAgentSource: vi.fn(),
    updateSettings: vi.fn(),
    applyAgentSource: vi.fn(),
  },
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));

const mockApi = vi.mocked(api);

const user = {
  id: "u1",
  email: "admin@uzi.local",
  display_name: "Admin",
  is_admin: false,
  is_active: true,
  autopilot_enabled: false,
  judge_enabled: false,
  ci_autofix_enabled: false,
  attribution_enabled: true,
  ephemeral_workers_enabled: false,
  ephemeral_docker_enabled: false,
  wait_on_limit: false,
  notify_early_limit_reset: false,
  judge_anthropic_secret_id: null,
  judge_anthropic_secret_label: null,
  judge_anthropic_bind_mode: "default" as const,
  created_at: "2026-01-01T00:00:00Z",
  last_login: null,
};

function repo(id: string, connectionId: string, path: string) {
  return {
    id,
    connection_id: connectionId,
    forge_project_id: 1,
    path_with_namespace: path,
    web_url: `https://gitlab.example.com/${path}`,
    default_branch: "main",
    enabled: true,
    repo_skills_enabled: false,
    repo_claudemd_enabled: false,
    repo_devbox_opt_in: false,
    repo_fold_improve_uzi_backlog: false,
    env_var_count: 0,
    pipeline: null,
    guardrail_blocked: false,
    docker_allowlisted: false,
    docker_blocked: false,
  };
}

const uziRepo = repo("repo-uzi", "conn-1", "vtmocanu/uzi");
const atlasRepo = repo("repo-atlas", "conn-2", "vtmocanu/atlas");

function connection(forgeType: string) {
  return {
    id: "conn-1",
    forge_type: forgeType,
    base_url: "https://forge.example.com",
    bot_username: "bot",
    bot_forge_user_id: 1,
    human_username: null,
    created_at: "2026-01-01T00:00:00Z",
    last_verified_at: null,
    privilege_status: null,
    privilege_checked_at: null,
    privilege_report: null,
  };
}

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function shell() {
  return (
    <MemoryRouter initialEntries={["/dashboard"]}>
      <AppShell>
        <div>content</div>
      </AppShell>
    </MemoryRouter>
  );
}

function makeStorage(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => (m.has(k) ? m.get(k)! : null),
    setItem: (k: string, v: string) => void m.set(k, String(v)),
    removeItem: (k: string) => void m.delete(k),
    clear: () => m.clear(),
    key: (i: number) => [...m.keys()][i] ?? null,
    get length() {
      return m.size;
    },
  } as Storage;
}

function authValue(u: typeof user) {
  return {
    user: u,
    loading: false,
    uziLabel: "uzi",
    autopilotLabel: "autopilot",
    appearance: {
      mode: "dark" as const,
      light_theme: "hall",
      dark_theme: "ember",
      typeface: "system",
      overrides: { mode: null, light_theme: null, dark_theme: null, typeface: null },
      defaults: { mode: "dark" as const, light_theme: "hall", dark_theme: "ember", typeface: "system" },
    },
    vaultUnlocked: true,
    vaultExists: true,
    hasPassword: true,
    judgeEnforcedByAdmin: false,
    effectiveJudgeModel: "opus",
    register: vi.fn(),
    login: vi.fn(),
    logout: vi.fn(),
    refresh: vi.fn(),
    updateUser: vi.fn(),
    serverUnreachable: false,
    retry: vi.fn(),
  };
}

beforeEach(() => {
  Object.defineProperty(window, "localStorage", { configurable: true, value: makeStorage() });
  vi.mocked(useAuth).mockReturnValue(authValue(user));
  mockApi.listRepos.mockResolvedValue({ repos: [uziRepo, atlasRepo] });
  mockApi.listConnections.mockResolvedValue({ connections: [connection("github")] });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
});

type ReposResp = Awaited<ReturnType<typeof api.listRepos>>;
type ConnsResp = Awaited<ReturnType<typeof api.listConnections>>;

// Mount, then navigate so the repo effect (deps: user, pathname) fires a second
// time; the first request (A) is still in flight when the second (B) is issued.
async function mountAndRefetchRepos(a: ReturnType<typeof deferred<ReposResp>>, b: ReturnType<typeof deferred<ReposResp>>) {
  mockApi.listRepos.mockReturnValueOnce(a.promise).mockReturnValueOnce(b.promise);
  render(shell());
  await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalledTimes(1));
  fireEvent.click(screen.getByRole("link", { name: "Runs" }));
  await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalledTimes(2));
}

describe("AppShell sidebar stale responses (#4902)", () => {
  it("a stale repos response resolving after a newer one does not overwrite it", async () => {
    const a = deferred<ReposResp>();
    const b = deferred<ReposResp>();
    await mountAndRefetchRepos(a, b);

    await act(async () => {
      b.resolve({ repos: [uziRepo] });
    });
    expect(screen.queryByRole("link", { name: "vtmocanu/uzi" })).not.toBeNull();

    await act(async () => {
      a.resolve({ repos: [atlasRepo] });
    });
    expect(screen.queryByRole("link", { name: "vtmocanu/uzi" })).not.toBeNull();
    expect(screen.queryByRole("link", { name: "vtmocanu/atlas" })).toBeNull();
  });

  it("a stale repos rejection after a newer success does not wipe the list", async () => {
    const a = deferred<ReposResp>();
    const b = deferred<ReposResp>();
    await mountAndRefetchRepos(a, b);

    await act(async () => {
      b.resolve({ repos: [uziRepo] });
    });
    expect(screen.queryByRole("link", { name: "vtmocanu/uzi" })).not.toBeNull();

    await act(async () => {
      a.reject(new Error("stale failure"));
    });
    expect(screen.queryByRole("link", { name: "vtmocanu/uzi" })).not.toBeNull();
  });

  // The GitLab glyph is the proof the forge-type map survived: an empty or
  // overwritten map falls back to the generic git icon.
  const gitlabMarkup = () => {
    const holder = document.createElement("div");
    document.body.appendChild(holder);
    const r = render(<GitLabIcon />, { container: holder });
    const markup = holder.querySelector("svg")!.outerHTML;
    r.unmount();
    holder.remove();
    return markup;
  };

  async function mountAndRefetchConnections(a: ReturnType<typeof deferred<ConnsResp>>, b: ReturnType<typeof deferred<ConnsResp>>) {
    mockApi.listRepos.mockResolvedValue({ repos: [uziRepo] });
    mockApi.listConnections.mockReturnValueOnce(a.promise).mockReturnValueOnce(b.promise);
    const view = render(shell());
    await waitFor(() => expect(mockApi.listConnections).toHaveBeenCalledTimes(1));
    vi.mocked(useAuth).mockReturnValue(authValue({ ...user, id: "u2" }));
    view.rerender(shell());
    await waitFor(() => expect(mockApi.listConnections).toHaveBeenCalledTimes(2));
  }

  const uziIconMarkup = () => screen.queryByRole("link", { name: "vtmocanu/uzi" })?.querySelector("svg")?.outerHTML;

  it("a stale connections response resolving after a newer one does not overwrite the forge icons", async () => {
    const a = deferred<ConnsResp>();
    const b = deferred<ConnsResp>();
    await mountAndRefetchConnections(a, b);
    const expected = gitlabMarkup();

    await act(async () => {
      b.resolve({ connections: [connection("gitlab")] });
    });
    expect(uziIconMarkup()).toBe(expected);

    await act(async () => {
      a.resolve({ connections: [connection("github")] });
    });
    expect(uziIconMarkup()).toBe(expected);
  });

  it("a stale connections rejection after a newer success does not clear the forge icons", async () => {
    const a = deferred<ConnsResp>();
    const b = deferred<ConnsResp>();
    await mountAndRefetchConnections(a, b);
    const expected = gitlabMarkup();

    await act(async () => {
      b.resolve({ connections: [connection("gitlab")] });
    });
    expect(uziIconMarkup()).toBe(expected);

    await act(async () => {
      a.reject(new Error("stale failure"));
    });
    expect(uziIconMarkup()).toBe(expected);
  });
});
