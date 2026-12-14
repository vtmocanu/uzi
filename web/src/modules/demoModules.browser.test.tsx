/// <reference types="@vitest/browser-playwright" />
import "../index.css";
import "@fontsource/ibm-plex-sans/latin-400.css";
import "@fontsource/ibm-plex-sans/latin-500.css";
import "@fontsource/ibm-plex-sans/latin-600.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { act, cleanup, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AppShell } from "../components/AppShell";
import { api } from "../lib/api";
import { isApplePlatform } from "../lib/platform";
import { setDemoMode } from "../lib/demoMode";
import { setDemoShowModules } from "../lib/demoShowModules";
import { useAuth } from "../auth/AuthContext";
import type { ModuleEntry } from "./manifest";

// Issue #4883: in a real engine with real layout, demo mode removes module entries from the
// visible sidebar and the command menu, and the "Show modules" preference brings them back.
vi.mock("../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/api")>()),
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
    listAgentTemplates: vi.fn().mockResolvedValue({ templates: [] }),
    listWorkers: vi.fn().mockResolvedValue({ workers: [] }),
    listSkills: vi.fn().mockResolvedValue({ skills: [] }),
    getFindingsStats: vi
      .fn()
      .mockResolvedValue({ total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 }),
    listRuns: vi.fn().mockResolvedValue({ runs: [] }),
    getRecoveryHolds: vi.fn().mockResolvedValue({
      aggregate: { open_holds: 0, custody_hold_limit: 8, decision_needed: 0, blocked_runs: 0 },
      holds: [],
    }),
    getMyRateLimits: vi.fn().mockResolvedValue({ status: "no_token" }),
    getMyCodexRateLimits: vi.fn().mockResolvedValue({ accounts: [] }),
    getMySettings: vi.fn().mockResolvedValue({ settings: {} }),
    version: vi.fn().mockResolvedValue({ version: "9.9.9-test", founded: "2026-07-03" }),
    getAdminHealth: vi.fn().mockRejectedValue(new Error("no health")),
  },
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));

const LIST: ModuleEntry[] = [
  { id: "mmod", label: "Own Mod", navGroup: "modules", version: "1.0.0", page: "Page", icon: "package", adminOnly: false },
  {
    id: "tmod",
    label: "Tool Mod",
    navGroup: "modules",
    navSection: "Tools",
    version: "1.0.0",
    page: "Page",
    icon: "package",
    adminOnly: false,
  },
];
vi.mock("./registry", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./registry")>()),
  useModules: () => ({ status: "ready", modules: LIST }),
}));

const mockApi = vi.mocked(api);

beforeEach(() => {
  window.localStorage.clear();
  setDemoMode(false);
  setDemoShowModules(false);
  vi.mocked(useAuth).mockReturnValue({
    user: {
      id: "u1",
      email: "member@uzi.local",
      display_name: "Member",
      is_admin: false,
      is_active: true,
      created_at: "2026-01-01T00:00:00Z",
      last_login: null,
    },
    loading: false,
    logout: vi.fn(),
    refresh: vi.fn(),
  } as unknown as ReturnType<typeof useAuth>);
  mockApi.listRepos.mockResolvedValue({ repos: [] });
  mockApi.listConnections.mockResolvedValue({ connections: [] });
});

afterEach(() => {
  cleanup();
  setDemoMode(false);
  setDemoShowModules(false);
  window.localStorage.clear();
  vi.clearAllMocks();
});

async function pressShortcut() {
  await userEvent.keyboard(isApplePlatform() ? "{Meta>}k{/Meta}" : "{Control>}k{/Control}");
}

async function mountShell() {
  await page.viewport(1200, 800);
  render(
    <MemoryRouter initialEntries={["/runs"]}>
      <AppShell>{null}</AppShell>
    </MemoryRouter>,
  );
  await vi.waitFor(() => expect(screen.queryByRole("link", { name: "Workers" })).not.toBeNull());
}

// The desktop sidebar must really be laid out and showing, else "link absent" would prove nothing.
function expectDesktopSidebarVisible() {
  const aside = document.querySelector("nav")!.closest("aside") as HTMLElement;
  const rect = aside.getBoundingClientRect();
  expect(rect.width).toBeGreaterThan(0);
  expect(rect.height).toBeGreaterThan(0);
  expect(getComputedStyle(aside).display).not.toBe("none");
}

describe("module entries in demo mode, in a real browser", () => {
  it("sidebar: module link hidden in demo mode and shown with the preference", async () => {
    await mountShell();
    expectDesktopSidebarVisible();
    await vi.waitFor(() => expect(screen.queryByRole("link", { name: "Own Mod" })).not.toBeNull());
    const link = screen.getByRole("link", { name: "Own Mod" });
    const rect = link.getBoundingClientRect();
    expect(rect.width).toBeGreaterThan(0);
    expect(rect.height).toBeGreaterThan(0);

    act(() => setDemoMode(true));
    // Removed from the DOM, not merely hidden: a role query skips display:none nodes.
    await vi.waitFor(() => expect(document.querySelectorAll('a[href="/m/mmod"]')).toHaveLength(0));
    expect(document.querySelectorAll('a[href="/m/tmod"]')).toHaveLength(0);
    // The rest of the sidebar is still there.
    expect(screen.queryByRole("link", { name: "Workers" })).not.toBeNull();

    act(() => setDemoShowModules(true));
    await vi.waitFor(() => expect(screen.queryByRole("link", { name: "Own Mod" })).not.toBeNull());
    expect(screen.getByRole("link", { name: "Own Mod" }).getBoundingClientRect().height).toBeGreaterThan(0);
  });

  it("command menu: module option hidden in demo mode and shown with the preference", async () => {
    await mountShell();
    expectDesktopSidebarVisible();
    await vi.waitFor(() => expect(screen.queryByRole("link", { name: "Own Mod" })).not.toBeNull());
    expect(screen.getByRole("link", { name: "Own Mod" }).getBoundingClientRect().height).toBeGreaterThan(0);
    await pressShortcut();
    const dialog = await screen.findByRole("dialog", { name: "Command menu" });
    const hasOption = (label: string) =>
      within(dialog)
        .queryAllByRole("option")
        .some((o) => o.textContent?.includes(label));
    await vi.waitFor(() => expect(hasOption("Own Mod")).toBe(true));

    act(() => setDemoMode(true));
    await vi.waitFor(() => expect(hasOption("Own Mod")).toBe(false));
    expect(screen.getByRole("dialog", { name: "Command menu" })).toBe(dialog);

    act(() => setDemoShowModules(true));
    await vi.waitFor(() => expect(hasOption("Own Mod")).toBe(true));
    expect(screen.getByRole("dialog", { name: "Command menu" })).toBe(dialog);
  });
});
