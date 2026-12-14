// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { useLayoutEffect, type ReactElement } from "react";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AppShell, forgeIcon } from "./AppShell";
import { AdminShell } from "./AdminShell";
import { AgentSourceSettingsCard } from "../pages/adminSettings/AgentSourceSettingsCard";
import { GitIcon, GitLabIcon } from "./icons";
import { api } from "../lib/api";
import { useAuth } from "../auth/AuthContext";
import { incidentDoc, unknownDoc } from "../mocks/data/health";

// AppShell joins repos (board children) with forge connections web-side and gates
// the signed-in shell on useAuth; both are mocked so these stay page-level and
// offline.
vi.mock("../lib/api", () => ({
  MOCK_MODE: false,
  api: {
    listRepos: vi.fn(),
    listConnections: vi.fn(),
    listConnectionsBackground: vi.fn().mockResolvedValue({ connections: [] }),
    // The Judge nav badge (PRD #98) polls /me/judge/stats on mount; default to an empty
    // backlog so the badge is absent unless a test overrides it.
    // PRD #113 M6: AppShell now owns a workers-attention poll too. Zero by default so
    // these navigation tests assert the nav STRUCTURE without an alert badge in the way.
    workerUpgradeSummary: vi.fn().mockResolvedValue({ attention: 0, target_release: "0.6.0" }),
    getJudgeStats: vi
      .fn()
      .mockResolvedValue({ total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 }),
    // The Runs nav badge (PRD #239) polls /me/runs/in-progress-count on mount; default to
    // zero so these navigation tests assert the nav STRUCTURE without a badge in the way.
    runsInProgressCount: vi.fn().mockResolvedValue({ count: 0 }),
    evalsInProgressCount: vi.fn().mockResolvedValue({ count: 0 }),
    listSchedules: vi.fn().mockResolvedValue([]),
    // PRD #333 M7 / PRD #1183 M4: AppShell polls the Findings open-count badge on navigation from
    // getFindingsStats().todo (the canonical tally) now, not the deprecated listFindings open_count
    // meta. Zero so these navigation tests assert the nav STRUCTURE without a findings badge in the
    // way. listFindings stays stubbed for any residual caller.
    listFindings: vi.fn().mockResolvedValue({ bucket: "to_file", repo: "", run: "", open_count: 0, findings: [] }),
    getFindingsStats: vi.fn().mockResolvedValue({ total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 }),
    // The status favicon (PRD #70) polls listRuns on mount via useFavicon; stub it
    // so the poll resolves to an empty run set instead of throwing on an undefined
    // mock (the throw is synchronous, so the hook's own .catch never sees it).
    listRuns: vi.fn().mockResolvedValue({ runs: [] }),
    // The sidebar-footer rate-limit micro-meters (PRD #53) self-gate: default to
    // no_token so they render nothing in these nav/collapse assertions.
    getMyRateLimits: vi.fn().mockResolvedValue({ status: "no_token" }),
    // The Codex sidebar micro-meters (PRD #1209 M3) self-gate: default to no linked
    // account so they render nothing in these nav/collapse assertions.
    getMyCodexRateLimits: vi.fn().mockResolvedValue({ accounts: [] }),
    // SidebarUsageLimits fetches the chosen sidebar-account set on mount.
    getMySettings: vi.fn().mockResolvedValue({ settings: { harness_overflow_enabled: false, default_harness: null, default_model: null, default_effort: null, judge_model: null, summary_model: null, theme: null } }),
    // The sidebar-footer version badge fetches GET /api/version on mount; resolve it
    // so the shared module-level promise settles instead of throwing on an undefined
    // mock. Bare (no leading v) so the "renders" test below can assert the UI adds
    // the display "v" prefix.
    //
    // The un-stamped shape (PRD #175): `version` + `founded` only, which is what
    // every local build returns. Deliberately NOT the fully-stamped one — the two
    // fixtures are exercised against the popover component in
    // BuildInfoPopover.test.tsx, because the promise below is memoised at module
    // scope and vitest isolates per file, so a second shape could not be driven
    // through this one.
    version: vi.fn().mockResolvedValue({ version: "9.9.9-test", founded: "2026-07-03" }),
    // The shared HealthStatusProvider (PRD #1484 M5) fetches only for an admin; the health
    // pip tests below set a document, every other test runs as a non-admin and never calls it.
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

const repos = [
  {
    id: "repo-uzi",
    connection_id: "conn-1",
    forge_project_id: 1,
    path_with_namespace: "vtmocanu/uzi",
    web_url: "https://gitlab.example.com/vtmocanu/uzi",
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
  },
  {
    id: "repo-atlas",
    connection_id: "conn-2",
    forge_project_id: 2,
    path_with_namespace: "vtmocanu/atlas",
    web_url: "https://gitlab.example.com/vtmocanu/atlas",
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
  },
];

const gitlabConnection = {
  id: "conn-1",
  forge_type: "gitlab",
  base_url: "https://gitlab.example.com",
  bot_username: "bot",
  bot_forge_user_id: 1,
  human_username: null,
  created_at: "2026-01-01T00:00:00Z",
  last_verified_at: null,
  privilege_status: null,
  privilege_checked_at: null,
  privilege_report: null,
};

function renderShell(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <AppShell>
        <div>content</div>
      </AppShell>
    </MemoryRouter>,
  );
}

// This jsdom build does not expose window.localStorage, so the sidebar-collapse
// preference (prefs.ts) has nothing to read/write; back it with a Map-based stub
// so the collapse state can be seeded and persisted in these tests.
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

beforeEach(() => {
  Object.defineProperty(window, "localStorage", { configurable: true, value: makeStorage() });
  vi.mocked(useAuth).mockReturnValue({
    user,
    loading: false,
    uziLabel: "uzi",
    autopilotLabel: "autopilot",
    appearance: {
      mode: "dark",
      light_theme: "hall",
      dark_theme: "ember",
      typeface: "system",
      overrides: { mode: null, light_theme: null, dark_theme: null, typeface: null },
      defaults: { mode: "dark", light_theme: "hall", dark_theme: "ember", typeface: "system" },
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
  });
  mockApi.listRepos.mockResolvedValue({ repos });
  mockApi.listConnections.mockResolvedValue({ connections: [gitlabConnection] });
});

const emptyTriage = { total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 };

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
});

describe("AppShell navigation", () => {
  it("marks the shared content column for anchored Overview panels", () => {
    const view = renderShell("/dashboard");
    const column = view.container.querySelector("[data-page-content-column]");
    expect(column).not.toBeNull();
    expect(column?.contains(screen.getByText("content"))).toBe(true);
  });

  it("renders the grouped nav with board children that carry forge icons, and no standalone Forge entry", async () => {
    renderShell("/dashboard");

    // Board children arrive from listRepos; await one before asserting.
    const uziBoard = await screen.findByRole("link", { name: "vtmocanu/uzi" });

    for (const group of ["Work", "Factory"]) {
      expect(screen.getByText(group)).toBeTruthy();
    }
    // The old one-item groups are gone: Settings and Docs live in the unlabeled
    // bottom cluster, grouped by a rule rather than a header row each.
    for (const retired of ["Configure", "Help"]) {
      expect(screen.queryByText(retired)).toBeNull();
    }
    for (const item of ["Overview", "Repos", "Runs", "Agents", "Workers", "Settings", "Docs"]) {
      expect(screen.getByRole("link", { name: item })).toBeTruthy();
    }
    // Admin is a single tabbed destination and only for admins; this user is not one.
    expect(screen.queryByRole("link", { name: "Admin" })).toBeNull();

    // Every board child renders an inline forge glyph.
    expect(uziBoard.querySelector("svg")).not.toBeNull();
    expect(screen.getByRole("link", { name: "vtmocanu/atlas" }).querySelector("svg")).not.toBeNull();

    // Decision 3: Forge is reachable only under Settings, never as its own entry.
    expect(screen.queryByRole("link", { name: "Forge" })).toBeNull();

    // PRD #98: the Judge entry joins the Factory group.
    expect(screen.getByRole("link", { name: /Judge/ })).toBeTruthy();
  });

  it("badges the Judge nav item with the canonical /me/judge/stats.todo (PRD #98)", async () => {
    mockApi.getJudgeStats.mockResolvedValue({ ...emptyTriage, total: 12, todo: 7 });
    renderShell("/dashboard");

    // The Judge link's badge shows the to-triage count — the ONE canonical number, read as
    // .todo and never .total.
    //
    // It does NOT follow from this test that the badge agrees with the Judge page's
    // To-triage tab, and this comment used to say it did (PRD #98 review BLK-BADGE). Reading
    // the same number is only half of it: this shell is mounted ALONE, so nothing here can
    // observe the propagation gap that made the two disagree after a dispose. The agreement
    // is pinned in JudgeNavBadge.test.tsx, which mounts AppShell and Judge together —
    // the only configuration in which the bug existed.
    const judge = await screen.findByRole("link", { name: /Judge/ });
    await waitFor(() => expect(judge.textContent).toContain("7"));
    expect(judge.textContent).not.toContain("12");
  });

  it("badges the Findings nav item with the GET /api/findings/stats todo count (PRD #333 M7 / PRD #1183 M4)", async () => {
    mockApi.getFindingsStats.mockResolvedValue({ total: 9, todo: 4, filed: 3, done: 1, dismissed: 1, false_positives: 0 });
    renderShell("/dashboard");

    // The Findings link lives in the Work group and its badge is the canonical open (To triage)
    // count, read from GET /api/findings/stats with no repo filter (the global count).
    const findings = await screen.findByRole("link", { name: /Findings/ });
    await waitFor(() => expect(findings.textContent).toContain("4"));
    expect(findings.getAttribute("href")).toBe("/findings");
  });

  it("shows the server build version (GET /api/version) in the sidebar footer", async () => {
    renderShell("/dashboard");
    // Rendered verbatim from the endpoint; desktop shell is expanded by default.
    // (version() is memoised at module scope, so we assert the rendered text rather
    // than the call count, which is order-dependent across tests in this file.)
    // Mock returns bare "9.9.9-test"; the footer prefixes a display "v".
    //
    // PRD #175: the badge is now a BUTTON that opens a build-info popover. Asserted
    // by role here, so this test also pins that the version stayed reachable and
    // keyboard-focusable through that change.
    expect(await screen.findByRole("button", { name: "v9.9.9-test" })).toBeTruthy();
  });

  it("still renders board children (with the fallback icon) when the connections join fails", async () => {
    mockApi.listConnections.mockRejectedValue(new Error("offline"));
    renderShell("/dashboard");

    const uziBoard = await screen.findByRole("link", { name: "vtmocanu/uzi" });
    expect(uziBoard.querySelector("svg")).not.toBeNull();
  });

  it("keeps Settings lit across /settings/* and gives Workers its own /workers home", async () => {
    // /settings itself → Settings active.
    renderShell("/settings");
    await waitFor(() => expect(mockApi.listConnections).toHaveBeenCalled());
    expect(screen.getByRole("link", { name: "Settings" }).getAttribute("aria-current")).toBe("page");
    cleanup();

    // A forge tab lands under /settings/forge → Settings stays lit, Workers does not.
    // Workers is no longer a Settings tab, so no excludeSubpath carve-out exists any more.
    renderShell("/settings/forge");
    await waitFor(() => expect(mockApi.listConnections).toHaveBeenCalled());
    expect(screen.getByRole("link", { name: "Settings" }).getAttribute("aria-current")).toBe("page");
    expect(screen.getByRole("link", { name: "Workers" }).getAttribute("aria-current")).toBeNull();
    cleanup();

    // /workers belongs to the Factory "Workers" entry alone. (The old
    // /settings/workers URL redirects there in App.tsx, outside this shell.)
    renderShell("/workers");
    await waitFor(() => expect(mockApi.listConnections).toHaveBeenCalled());
    expect(screen.getByRole("link", { name: "Workers" }).getAttribute("aria-current")).toBe("page");
    expect(screen.getByRole("link", { name: "Settings" }).getAttribute("aria-current")).toBeNull();
  });
});

describe("AppShell sidebar collapse", () => {
  it("collapses to an icon rail via the footer toggle: board children and group labels drop, destinations stay reachable", async () => {
    renderShell("/dashboard");
    await screen.findByRole("link", { name: "vtmocanu/uzi" }); // expanded: board children present

    const toggle = screen.getByRole("button", { name: "Collapse sidebar" });
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    fireEvent.click(toggle);

    // Now collapsed: the toggle flips, board children and group labels are gone.
    const expand = screen.getByRole("button", { name: "Expand sidebar" });
    expect(expand.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByRole("link", { name: "vtmocanu/uzi" })).toBeNull();
    expect(screen.queryByRole("link", { name: "vtmocanu/atlas" })).toBeNull();
    expect(screen.queryByText("Work")).toBeNull();
    expect(screen.queryByText("Factory")).toBeNull();

    // Every primary destination is still reachable (label survives as a title).
    for (const item of ["Overview", "Repos", "Runs", "Agents", "Workers", "Settings", "Docs"]) {
      expect(screen.getByRole("link", { name: item })).toBeTruthy();
    }
  });

  it("initialises collapsed from a persisted preference (survives a reload)", async () => {
    window.localStorage.setItem("uzi.sidebar.collapsed", "true");
    renderShell("/dashboard");
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());

    // Collapsed on first paint — no click — so the state persisted across the mount.
    expect(screen.getByRole("button", { name: "Expand sidebar" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "vtmocanu/uzi" })).toBeNull();
    expect(screen.queryByText("Work")).toBeNull();
  });

  it("writes the collapsed state to localStorage each time it is toggled", async () => {
    renderShell("/dashboard");
    await screen.findByRole("link", { name: "vtmocanu/uzi" });

    fireEvent.click(screen.getByRole("button", { name: "Collapse sidebar" }));
    expect(window.localStorage.getItem("uzi.sidebar.collapsed")).toBe("true");

    fireEvent.click(screen.getByRole("button", { name: "Expand sidebar" }));
    expect(window.localStorage.getItem("uzi.sidebar.collapsed")).toBe("false");
  });
});

// PRD #1167 M4 (Hall): `frame` must sit on the chrome elements that CARRY `bg-surface`,
// not on the shared SidebarContent child. CSS custom properties inherit to DESCENDANTS,
// not ancestors, so Hall's dark-remap only reaches a panel's own background when `frame`
// is on the same element as `bg-surface`. When `frame` lived on the SidebarContent child
// the ancestor <aside>/drawer kept its light bg-surface → white sidebar under Hall. Pin
// both surfaces so `frame` cannot drift back onto a chrome-less element.
describe("Hall frame markers on the chrome surfaces (PRD #1167 M4)", () => {
  it("puts BOTH frame and bg-surface on the desktop <aside> and the mobile drawer", async () => {
    const { container } = renderShell("/dashboard");
    await screen.findByText("Workers");

    const aside = container.querySelector("aside");
    expect(aside, "desktop sidebar <aside> not found").toBeTruthy();
    expect(aside!.className).toContain("frame");
    expect(aside!.className).toContain("bg-surface");

    // Open the mobile drawer; its container is the direct parent of the Close button.
    fireEvent.click(screen.getByLabelText("Open navigation"));
    const drawer = screen.getByLabelText("Close navigation").parentElement;
    expect(drawer, "mobile drawer container not found").toBeTruthy();
    expect(drawer!.className).toContain("frame");
    expect(drawer!.className).toContain("bg-surface");
  });
});

describe("forgeIcon (Decision 2 mapping)", () => {
  it("maps gitlab to the tanuki and any other/unknown type to the generic git mark", () => {
    expect((forgeIcon("gitlab") as ReactElement).type).toBe(GitLabIcon);
    expect((forgeIcon("forgejo") as ReactElement).type).toBe(GitIcon);
    expect((forgeIcon(undefined) as ReactElement).type).toBe(GitIcon);
  });
});

// PRD #113 M6: the Workers nav alert badge.
describe("Workers nav alert badge (PRD #113 M6)", () => {
  it("badges the Workers nav item with the attention count, alert-toned", async () => {
    mockApi.workerUpgradeSummary.mockResolvedValue({ attention: 2, target_release: "0.6.0" });
    renderShell("/dashboard");
    // The aria-label says what the number MEANS. "2 pending" for a worker count would be
    // wrong in a way a screen-reader user could not recover from.
    const badge = await screen.findByLabelText("2 needing attention");
    expect(badge.textContent).toBe("2");
    // Alert tone, not the brand pill the Judge/Runs badges use (Decision 2): red reads
    // "go look", grey reads "there is a queue".
    expect(badge.className).toContain("bg-danger");
  });

  it("renders NO badge at zero, rather than a badge showing 0", async () => {
    mockApi.workerUpgradeSummary.mockResolvedValue({ attention: 0, target_release: "0.6.0" });
    renderShell("/dashboard");
    await screen.findByText("Workers");
    // A permanent "0" is an ornament that means nothing, and it trains the reader to stop
    // looking at the one place this feature has to be noticed.
    expect(screen.queryByLabelText(/needing attention/)).toBeNull();
  });

  it("keeps the last known count when the poll fails, rather than blanking to zero", async () => {
    mockApi.workerUpgradeSummary.mockResolvedValue({ attention: 3, target_release: "0.6.0" });
    renderShell("/dashboard");
    expect((await screen.findByLabelText("3 needing attention")).textContent).toBe("3");

    // A transient failure must not read as "resolved" — that is the one wrong answer for
    // an alert badge, because it looks exactly like the problem going away.
    mockApi.workerUpgradeSummary.mockRejectedValue(new Error("network"));
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.queryByLabelText("3 needing attention")).toBeTruthy();
  });

  it("does not use the Judge badge's tone, so the two are distinguishable", async () => {
    mockApi.workerUpgradeSummary.mockResolvedValue({ attention: 1, target_release: "0.6.0" });
    mockApi.getJudgeStats.mockResolvedValue({ ...emptyTriage, total: 4, todo: 4 });
    renderShell("/dashboard");
    const workers = await screen.findByLabelText("1 needing attention");
    // The Judge badge names its own noun (the page's To-triage tab), never the retired
    // inbox's "unread" (PRD #1650).
    const judge = await screen.findByLabelText("4 to triage");
    expect(screen.queryByLabelText("4 unread")).toBeNull();
    expect(workers.className).toContain("bg-danger");
    expect(judge.className).not.toContain("bg-danger");
  });
});

// PRD #239: the Runs nav count badge. Brand "count" tone (Decision 2), not the Workers
// alert red — in-progress runs are healthy activity, a queue to get to.
describe("Runs nav count badge (PRD #239)", () => {
  // The accessible noun is "in progress" (badgeLabel, which every badge names
  // explicitly). That also makes "N in progress" a label unique to this badge;
  // assertions are still scoped to the Runs link with within() for robustness
  // (belt-and-braces against a future badge reusing the noun, and against a prior test's
  // leaked count since clearAllMocks keeps mock implementations).
  it("badges the Runs nav item with the in-progress count, brand-toned", async () => {
    mockApi.runsInProgressCount.mockResolvedValue({ count: 5 });
    renderShell("/dashboard");
    const runs = await screen.findByRole("link", { name: /Runs/ });
    const badge = await within(runs).findByLabelText("5 in progress");
    // Brand pill, NOT the Workers alert red (Decision 2): "there is a queue", not "go look".
    expect(badge.textContent).toBe("5");
    expect(badge.className).toContain("bg-brand");
    expect(badge.className).not.toContain("bg-danger");
  });

  it("renders NO badge at zero, rather than a badge showing 0", async () => {
    mockApi.runsInProgressCount.mockResolvedValue({ count: 0 });
    renderShell("/dashboard");
    const runs = await screen.findByRole("link", { name: /Runs/ });
    // A permanent "0" is an ornament that means nothing. At zero the Runs link carries its
    // label and no digit, and no count pill of its own.
    await new Promise((r) => setTimeout(r, 0));
    expect(runs.textContent).not.toMatch(/\d/);
    expect(within(runs).queryByLabelText(/in progress/)).toBeNull();
  });

  it("keeps the last known count when the poll fails, rather than blanking to zero", async () => {
    mockApi.runsInProgressCount.mockResolvedValue({ count: 4 });
    renderShell("/dashboard");
    const runs = await screen.findByRole("link", { name: /Runs/ });
    expect((await within(runs).findByLabelText("4 in progress")).textContent).toBe("4");

    // The poll re-fires only on a location.pathname change, so a bare mock swap would never
    // invoke the rejecting fetch — the empty catch would go untested (measured: this test
    // stayed green with the catch mutated to blank the count). Navigate to actually run the
    // failing poll, then assert the badge KEPT its last known 4 rather than dropping to zero
    // (which would read as "the factory went idle" when it did not).
    mockApi.runsInProgressCount.mockRejectedValue(new Error("network"));
    fireEvent.click(runs); // /dashboard → /runs: a real pathname change re-fires the poll.
    await waitFor(() => expect(mockApi.runsInProgressCount).toHaveBeenCalledTimes(2));
    expect(within(runs).getByLabelText("4 in progress").textContent).toBe("4");
  });

  it("keeps the count reachable by name in the collapsed rail (BLK-4)", async () => {
    mockApi.runsInProgressCount.mockResolvedValue({ count: 3 });
    renderShell("/dashboard");
    // Hold the Runs <a> node: collapse re-renders it in place (same tree position, so React
    // reuses the DOM node), and once collapsed its only text is the sr-only count — so its
    // accessible name is no longer "Runs" and it could not be re-found by that name.
    const runs = await screen.findByRole("link", { name: /Runs/ });
    await within(runs).findByLabelText("3 in progress");
    // Collapse the rail: the expanded pill is gated on !collapsed and the rail dot is
    // aria-hidden, so the sr-only count is the only carrier left. Brand tone → "N in progress".
    fireEvent.click(screen.getByRole("button", { name: /collapse sidebar/i }));
    expect(await within(runs).findByText("3 in progress")).toBeTruthy();
  });
});

// PRD #1650 D6: a parked schedule (status "error") has a home on the Schedules nav item.
// When any of the caller's schedules is parked the badge shows the PARKED count in the
// alert tone; otherwise it keeps the enabled count in the brand tone. Both come from the
// one listSchedules response the shell already polls.
describe("Schedules nav parked count (PRD #1650 D6)", () => {
  // Only the fields the badge derives from; the rest of Schedule is irrelevant here.
  const sched = (enabled: boolean, status: "active" | "fired" | "error") =>
    ({ enabled, status }) as unknown as Awaited<ReturnType<typeof api.listSchedules>>[number];

  // clearAllMocks keeps implementations, so restore the empty default after each case
  // rather than leaking a parked list into the suites below.
  afterEach(() => {
    mockApi.listSchedules.mockResolvedValue([]);
  });

  it("shows the parked count in the alert tone, not the enabled count", async () => {
    mockApi.listSchedules.mockResolvedValue([
      sched(true, "error"),
      sched(true, "error"),
      sched(true, "active"),
    ]);
    renderShell("/dashboard");
    const link = await screen.findByRole("link", { name: /Schedules/ });
    const badge = await within(link).findByLabelText("2 parked schedules");
    expect(badge.textContent).toBe("2");
    expect(badge.className).toContain("bg-danger");
    // Positive above, so this negative is not vacuous: the enabled count gave way.
    expect(within(link).queryByLabelText(/enabled/)).toBeNull();
  });

  it("names a single parked schedule in the singular", async () => {
    mockApi.listSchedules.mockResolvedValue([sched(false, "error"), sched(true, "active")]);
    renderShell("/dashboard");
    const link = await screen.findByRole("link", { name: /Schedules/ });
    const badge = await within(link).findByLabelText("1 parked schedule");
    expect(badge.className).toContain("bg-danger");
  });

  it("falls back to the enabled count in the brand tone when none is parked", async () => {
    mockApi.listSchedules.mockResolvedValue([
      sched(true, "active"),
      sched(true, "fired"),
      sched(false, "active"),
    ]);
    renderShell("/dashboard");
    const link = await screen.findByRole("link", { name: /Schedules/ });
    const badge = await within(link).findByLabelText("2 enabled");
    expect(badge.className).toContain("bg-brand");
    expect(badge.className).not.toContain("bg-danger");
    expect(within(link).queryByLabelText(/parked/)).toBeNull();
  });

  it("keeps the parked count and its alert dot in the collapsed rail", async () => {
    mockApi.listSchedules.mockResolvedValue([sched(true, "error"), sched(true, "error")]);
    renderShell("/dashboard");
    // Hold the node: collapsed, its accessible name is the sr-only count, not "Schedules".
    const link = await screen.findByRole("link", { name: /Schedules/ });
    await within(link).findByLabelText("2 parked schedules");
    fireEvent.click(screen.getByRole("button", { name: /collapse sidebar/i }));
    expect(await within(link).findByText("2 parked schedules")).toBeTruthy();
    // The rail dot carries the tone: red, not the brand dot an enabled count gets.
    const dot = link.querySelector('[aria-hidden="true"].rounded-full');
    expect(dot?.className).toContain("bg-danger");
  });

  it("shows the parked count on the mobile drawer's Schedules item as well", async () => {
    mockApi.listSchedules.mockResolvedValue([sched(true, "error")]);
    renderShell("/dashboard");
    await screen.findByLabelText("1 parked schedule");
    fireEvent.click(screen.getByLabelText("Open navigation"));
    const drawer = screen.getByLabelText("Close navigation").parentElement!;
    const mobileLink = within(drawer).getByRole("link", { name: /Schedules/ });
    const badge = await within(mobileLink).findByLabelText("1 parked schedule");
    expect(badge.className).toContain("bg-danger");
  });
});

// M7 — the leak that was previously only a READ of the code.
//
// Two halves have to work, and a cleanup that does only one of them looks correct: clearing
// the interval stops the timer, and `alive = false` stops an in-flight promise resolving into
// a setState on an unmounted tree. A clearInterval-only cleanup passes an eyeball review and
// still warns (or worse, keeps a reference alive) when a fetch was already in flight.
//
// web-ux cannot see either failure — a leak has no appearance — which is why this is a
// fake-timer test and not a browser check.
describe("the workers-attention poll's cleanup (PRD #113 M7)", () => {
  it("stops polling after unmount, and does not fire again on the next interval", async () => {
    vi.useFakeTimers();
    try {
      mockApi.workerUpgradeSummary.mockResolvedValue({ attention: 1, target_release: "0.6.0" });
      const { unmount } = renderShell("/dashboard");
      // Let the mount-time load run.
      await vi.advanceTimersByTimeAsync(0);
      const afterMount = mockApi.workerUpgradeSummary.mock.calls.length;
      expect(afterMount).toBeGreaterThan(0);

      // One interval tick while mounted: the poll is live, which is the control. Without
      // this the assertion below would pass against a poll that never ticks at all.
      await vi.advanceTimersByTimeAsync(60_000);
      const afterOneTick = mockApi.workerUpgradeSummary.mock.calls.length;
      expect(afterOneTick).toBeGreaterThan(afterMount);

      unmount();
      // Two more intervals. A surviving timer would add calls here.
      await vi.advanceTimersByTimeAsync(180_000);
      expect(mockApi.workerUpgradeSummary.mock.calls.length).toBe(afterOneTick);
    } finally {
      vi.useRealTimers();
    }
  });

  it("does not setState from a request still in flight at unmount", async () => {
    vi.useFakeTimers();
    const errors: unknown[] = [];
    const spy = vi.spyOn(console, "error").mockImplementation((...a) => errors.push(a));
    try {
      // A request that resolves only AFTER unmount — the case `alive = false` exists for and
      // the one clearInterval alone cannot cover.
      let release: (v: { attention: number; target_release: string }) => void = () => {};
      mockApi.workerUpgradeSummary.mockReturnValue(
        new Promise((res) => {
          release = res;
        }),
      );
      const { unmount } = renderShell("/dashboard");
      await vi.advanceTimersByTimeAsync(0);
      unmount();
      release({ attention: 5, target_release: "0.6.0" });
      await vi.advanceTimersByTimeAsync(0);

      const stateWarning = errors.filter((e) => JSON.stringify(e).includes("unmounted"));
      expect(stateWarning).toHaveLength(0);
    } finally {
      spy.mockRestore();
      vi.useRealTimers();
    }
  });
});

describe("agent source card and shared navigation Health pipeline", () => {
  it.each(["tag", "branch"])("clears both navigation pips after actual card %s action and next poll", async (mode) => {
    window.localStorage.setItem("uzi_mock_scenario", "agent-source-update");
    vi.resetModules();
    const real = (await import("../mocks/mockApi")).mockApi;
    await real.login("vlad@uzi.local", "x");
    if (mode === "branch") await real.updateSettings({ agent_source_ref: "main" });
    const auth = vi.mocked(useAuth)();
    vi.mocked(useAuth).mockReturnValue({ ...auth, user: { ...user, is_admin: true } });
    mockApi.getAdminHealth.mockImplementation(real.getAdminHealth);
    mockApi.getAgentSource.mockImplementation(real.getAgentSource);
    mockApi.updateSettings.mockImplementation(real.updateSettings);
    mockApi.applyAgentSource.mockImplementation(real.applyAgentSource);
    vi.useFakeTimers();
    render(
      <MemoryRouter initialEntries={["/admin/settings"]}>
        <AppShell>
          <AdminShell description={null}><AgentSourceSettingsCard /></AdminShell>
        </AppShell>
      </MemoryRouter>,
    );
    await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    expect(mockApi.getAdminHealth).toHaveBeenCalledTimes(1);
    expect(mockApi.getAgentSource).toHaveBeenCalledTimes(1); // the card alone
    expect(screen.getByRole("img", { name: "Agent source update available" })).toBeTruthy();
    const generic = "1 health check needs attention: 1 warning";
    expect(screen.getAllByLabelText(generic)).toHaveLength(2); // sidebar + Health tab
    const badge = mode === "tag" ? "Update available: v1.10.0" : "Source moved";
    expect(screen.getByText(badge)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /collapse sidebar/i }));
    const collapsedAdmin = screen.getByRole("link", { name: generic });
    expect(collapsedAdmin.getAttribute("title")).toBe("Admin");
    expect(within(collapsedAdmin).getByText(generic).className).toContain("sr-only");
    expect(screen.getByRole("img", { name: "Agent source update available" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: /expand sidebar/i }));
    expect(screen.getAllByLabelText(generic)).toHaveLength(2);
    mockApi.getAdminHealth.mockRejectedValueOnce(new Error("offline"));
    await act(async () => { await vi.advanceTimersByTimeAsync(10000); });
    expect(mockApi.getAdminHealth).toHaveBeenCalledTimes(2);
    expect(screen.getByRole("img", { name: "Agent source update available" })).toBeTruthy();
    expect(screen.getAllByLabelText(generic)).toHaveLength(2);
    expect(mockApi.getAgentSource).toHaveBeenCalledTimes(1);
    expect(mockApi.updateSettings).not.toHaveBeenCalled();
    expect(mockApi.applyAgentSource).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: mode === "tag" ? /Bump pin/ : "Approve & apply" }));
    await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    if (mode === "tag") {
      expect(mockApi.updateSettings).toHaveBeenCalledExactlyOnceWith({ agent_source_ref: "v1.10.0" });
    } else {
      expect(mockApi.applyAgentSource).toHaveBeenCalledExactlyOnceWith("9f2c17a4e0b3d6c8a1f5");
    }
    expect(screen.queryByText(badge)).toBeNull();
    // Health is still its last document until its normal 10-second poll.
    expect(screen.getByRole("img", { name: "Agent source update available" })).toBeTruthy();
    await act(async () => { await vi.advanceTimersByTimeAsync(10000); });
    expect(mockApi.getAdminHealth).toHaveBeenCalledTimes(3);
    expect(mockApi.getAgentSource).toHaveBeenCalledTimes(2); // action refresh only
    expect(screen.queryByRole("img", { name: "Agent source update available" })).toBeNull();
    expect(screen.queryByLabelText(generic)).toBeNull();
    const read = real.getAgentSource();
    await act(async () => { await vi.advanceTimersByTimeAsync(300); });
    const persisted = await read;
    expect(persisted.agent_source.status.update_available).toBe(false);
    if (mode === "tag") expect(persisted.agent_source.config.ref).toBe("v1.10.0");
    else expect(persisted.agent_source.status.last_applied_sha).toBe("9f2c17a4e0b3d6c8a1f5");
  });
});

// BLK-4 — the count must survive collapse.
//
// The expanded pill is gated on `!collapsed` and the rail's dot is `aria-hidden`, so before
// this an assistive-tech user in the collapsed rail got no count and no tone at all — only
// `title="Workers"`. That is the information not being there rather than a visual
// degradation, and it happens in the layout where the operator has least context.
//
// Note what this test does NOT claim: it asserts an accessible NAME exists and carries the
// count and the tone. Whether a screen reader announces it usefully in this nav structure is
// the thing jsdom cannot see — correctness is not reachability.
describe("the collapsed rail keeps the badge's meaning (BLK-4)", () => {
  it("exposes the count and tone when collapsed, not just a decorative dot", async () => {
    mockApi.workerUpgradeSummary.mockResolvedValue({ attention: 2, target_release: "0.6.0" });
    renderShell("/dashboard");
    await screen.findByText("Workers");

    // Collapse the rail. getByRole, NOT queryByRole with an early return — an early return
    // here is exactly the vacuous escape hatch this suite keeps finding elsewhere: the test
    // would pass by never reaching its assertion if the toggle were ever renamed.
    fireEvent.click(screen.getByRole("button", { name: /collapse sidebar/i }));

    // The tone-bearing string must still be reachable by name.
    expect(await screen.findByText("2 needing attention")).toBeTruthy();
  });
});

// PRD #1648 D9: the sidebar Admin item's health pip. Expanded it is a count pill whose
// accessible name lists every non-zero severity; on the collapsed rail the count and the
// same wording survive as sr-only text next to the decorative severity dot.
describe("the Admin item's health pip (PRD #1648 D9)", () => {
  function asAdmin() {
    const auth = vi.mocked(useAuth)();
    vi.mocked(useAuth).mockReturnValue({ ...auth, user: { ...user, is_admin: true } });
  }

  it("expanded: a count pill named by severity (danger and warning)", async () => {
    asAdmin();
    mockApi.getAdminHealth.mockResolvedValue(incidentDoc()); // 3 danger + 1 warn
    renderShell("/dashboard");
    const pip = await screen.findByLabelText("4 health checks need attention: 3 danger, 1 warning");
    expect(within(pip).getByText("4")).toBeTruthy();
    expect(screen.getByRole("link", { name: /Admin/ }).contains(pip)).toBe(true);
  });

  it("collapsed rail: the worded count survives as sr-only text, unknown named as unknown", async () => {
    asAdmin();
    mockApi.getAdminHealth.mockResolvedValue(unknownDoc()); // 4 unknown
    renderShell("/dashboard");
    await screen.findByLabelText("4 health checks need attention: 4 unknown");
    fireEvent.click(screen.getByRole("button", { name: /collapse sidebar/i }));
    const text = await screen.findByText("4 health checks need attention: 4 unknown");
    // The rail carries no visible pill: the text is the sr-only span inside the Admin link.
    expect(text.className).toContain("sr-only");
    expect(screen.queryByLabelText(/health checks? needs? attention/)).toBeNull();
  });
});

// Characterization of the desktop sidebar's full destination sequence (PRD #3875 M1
// prefactor): label, href and section, in DOM order, for each viewer and rail state. The
// nav definition is shared with the command menu, so this pins that extracting it kept
// the sidebar byte-for-byte equivalent in structure. `section` is the index of the nav's
// child block (Overview, Work, Factory, bottom cluster) because the collapsed rail drops
// the group labels from the DOM.
describe("AppShell sidebar destination sequence (characterization)", () => {
  function sequence() {
    const nav = document.querySelector("aside nav") as HTMLElement;
    const sections = Array.from(nav.children);
    return Array.from(nav.querySelectorAll("a")).map((a) => {
      const label = a.getAttribute("title") ?? a.querySelector("span.truncate")?.textContent ?? "";
      const section = sections.findIndex((s) => s.contains(a));
      const heading = sections[section]?.querySelector("p")?.textContent ?? "";
      return { label, href: a.getAttribute("href"), section, heading };
    });
  }

  function asAdmin() {
    const auth = vi.mocked(useAuth)();
    vi.mocked(useAuth).mockReturnValue({ ...auth, user: { ...user, is_admin: true } });
    mockApi.getAdminHealth.mockRejectedValue(new Error("no health"));
  }

  const memberExpanded = [
    { label: "Overview", href: "/dashboard", section: 0, heading: "" },
    { label: "Repos", href: "/repos", section: 1, heading: "Work" },
    { label: "vtmocanu/uzi", href: "/repos/repo-uzi/board", section: 1, heading: "Work" },
    { label: "vtmocanu/atlas", href: "/repos/repo-atlas/board", section: 1, heading: "Work" },
    { label: "Runs", href: "/runs", section: 1, heading: "Work" },
    { label: "Findings", href: "/findings", section: 1, heading: "Work" },
    { label: "Schedules", href: "/schedules", section: 1, heading: "Work" },
    { label: "Chat", href: "/chat", section: 1, heading: "Work" },
    { label: "Evals", href: "/evals", section: 1, heading: "Work" },
    { label: "Agents", href: "/agents", section: 2, heading: "Factory" },
    { label: "Skills", href: "/skills", section: 2, heading: "Factory" },
    { label: "Workers", href: "/workers", section: 2, heading: "Factory" },
    { label: "Judge", href: "/judge", section: 2, heading: "Factory" },
    { label: "Settings", href: "/settings", section: 3, heading: "" },
    { label: "Docs", href: "/docs", section: 3, heading: "" },
  ];
  const adminExpanded = [
    ...memberExpanded.slice(0, 14),
    { label: "Admin", href: "/admin", section: 3, heading: "" },
    memberExpanded[14],
  ];
  const collapsedOf = (rows: typeof memberExpanded) =>
    rows.filter((r) => !r.href?.endsWith("/board")).map((r) => ({ ...r, heading: "" }));

  it("non-admin, expanded", async () => {
    renderShell("/runs");
    await screen.findByRole("link", { name: "vtmocanu/atlas" });
    expect(sequence()).toEqual(memberExpanded);
  });

  it("admin, expanded", async () => {
    asAdmin();
    renderShell("/runs");
    await screen.findByRole("link", { name: "vtmocanu/atlas" });
    expect(sequence()).toEqual(adminExpanded);
  });

  it("non-admin, collapsed", async () => {
    window.localStorage.setItem("uzi.sidebar.collapsed", "true");
    renderShell("/runs");
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    expect(sequence()).toEqual(collapsedOf(memberExpanded));
  });

  it("admin, collapsed", async () => {
    asAdmin();
    window.localStorage.setItem("uzi.sidebar.collapsed", "true");
    renderShell("/runs");
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    expect(sequence()).toEqual(collapsedOf(adminExpanded));
  });
});

// The Evals nav count badge: the caller's running + grading evals, owner-scoped, so a user
// switch must never show (or later adopt) another owner's count.
describe("Evals nav count badge", () => {
  type Count = { count: number };
  const settled = <T,>() => {
    let resolve!: (v: T) => void;
    let reject!: (e: unknown) => void;
    const promise = new Promise<T>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    return { promise, resolve, reject };
  };
  const signedIn = () => vi.mocked(useAuth)();
  const as = (u: typeof user | null) => vi.mocked(useAuth).mockReturnValue({ ...signedIn(), user: u });
  const userB = { ...user, id: "u2" };
  const shell = () => (
    <MemoryRouter initialEntries={["/dashboard"]}>
      <AppShell>
        <div>content</div>
      </AppShell>
    </MemoryRouter>
  );
  // The badge text of every Evals nav link currently in the DOM (desktop rail, plus the
  // mobile drawer once opened); null where the link carries no "in progress" pill.
  const evalsBadges = () =>
    [...document.querySelectorAll<HTMLElement>('a[href="/evals"]')].map(
      (a) => a.querySelector('[aria-label$="in progress"]')?.textContent ?? null,
    );
  const flush = () => act(async () => { await Promise.resolve(); });

  it("badges the Evals item at both mounts and hides it at zero", async () => {
    mockApi.evalsInProgressCount.mockResolvedValue({ count: 3 });
    renderShell("/dashboard");
    const desktop = await screen.findByRole("link", { name: /Evals/ });
    expect((await within(desktop).findByLabelText("3 in progress")).textContent).toBe("3");
    fireEvent.click(screen.getByRole("button", { name: "Open navigation" }));
    await waitFor(() => expect(evalsBadges()).toEqual(["3", "3"]));
  });

  it("renders no badge at zero", async () => {
    mockApi.evalsInProgressCount.mockResolvedValue({ count: 0 });
    renderShell("/dashboard");
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(1));
    await flush();
    expect(evalsBadges()).toEqual([null]);
  });

  it("keeps the same owner's last count when a later poll fails", async () => {
    mockApi.evalsInProgressCount.mockResolvedValueOnce({ count: 4 }).mockRejectedValue(new Error("network"));
    renderShell("/dashboard");
    await waitFor(() => expect(evalsBadges()).toEqual(["4"]));
    fireEvent.click(screen.getByRole("link", { name: /Runs/ })); // pathname change re-fires the poll
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(2));
    await flush();
    expect(evalsBadges()).toEqual(["4"]);
  });

  it("hides the previous owner's count in the render that commits the new owner", async () => {
    const pendingB = settled<Count>();
    mockApi.evalsInProgressCount.mockResolvedValueOnce({ count: 4 }).mockReturnValueOnce(pendingB.promise);
    const samples: { userId: string | null; badge: string | null }[] = [];
    function Probe() {
      const { user: current } = useAuth();
      // No deps: samples every commit, after the DOM for that commit exists.
      useLayoutEffect(() => {
        samples.push({ userId: current?.id ?? null, badge: evalsBadges()[0] ?? null });
      });
      return null;
    }
    const tree = () => (
      <MemoryRouter initialEntries={["/dashboard"]}>
        <AppShell>
          <div>content</div>
        </AppShell>
        <Probe />
      </MemoryRouter>
    );
    const view = render(tree());
    await waitFor(() => expect(evalsBadges()).toEqual(["4"]));
    as(userB);
    view.rerender(tree());
    await flush();
    const firstB = samples.findIndex((x) => x.userId === "u2");
    expect(firstB).toBeGreaterThan(-1);
    expect(samples.slice(firstB).map((x) => x.badge)).toEqual(samples.slice(firstB).map(() => null));
    expect(evalsBadges()).toEqual([null]);
  });

  it("ignores the previous owner's response after a switch whose own fetch failed", async () => {
    const pendingA = settled<Count>();
    mockApi.evalsInProgressCount.mockReturnValueOnce(pendingA.promise).mockRejectedValueOnce(new Error("boom"));
    const view = render(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(1));
    as(userB);
    view.rerender(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(2));
    await flush();
    await act(async () => pendingA.resolve({ count: 7 }));
    expect(evalsBadges()).toEqual([null]);
  });

  it("does not let a stale owner response overwrite the current owner's count", async () => {
    const pendingA = settled<Count>();
    const pendingB = settled<Count>();
    mockApi.evalsInProgressCount.mockReturnValueOnce(pendingA.promise).mockReturnValueOnce(pendingB.promise);
    const view = render(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(1));
    as(userB);
    view.rerender(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(2));
    await act(async () => pendingB.resolve({ count: 2 }));
    await waitFor(() => expect(evalsBadges()).toEqual(["2"]));
    await act(async () => pendingA.resolve({ count: 7 }));
    expect(evalsBadges()).toEqual(["2"]);
  });

  it("does not resurrect the first owner's count on A -> B(fails) -> A", async () => {
    const pendingA2 = settled<Count>();
    mockApi.evalsInProgressCount
      .mockResolvedValueOnce({ count: 4 })
      .mockRejectedValueOnce(new Error("boom"))
      .mockReturnValueOnce(pendingA2.promise);
    const view = render(shell());
    await waitFor(() => expect(evalsBadges()).toEqual(["4"]));
    as(userB);
    view.rerender(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(2));
    await flush();
    as(user);
    view.rerender(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(3));
    await flush();
    expect(evalsBadges()).toEqual([null]);
  });

  it("does not resurrect a count across sign-out and sign-in as the same user", async () => {
    const pendingA2 = settled<Count>();
    mockApi.evalsInProgressCount.mockResolvedValueOnce({ count: 4 }).mockReturnValueOnce(pendingA2.promise);
    const view = render(shell());
    await waitFor(() => expect(evalsBadges()).toEqual(["4"]));
    as(null);
    view.rerender(shell());
    await flush();
    as(user);
    view.rerender(shell());
    await waitFor(() => expect(mockApi.evalsInProgressCount).toHaveBeenCalledTimes(2));
    await flush();
    expect(evalsBadges()).toEqual([null]);
  });
});
