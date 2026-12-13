/// <reference types="@vitest/browser-playwright" />
import "../index.css";
import "@fontsource/ibm-plex-sans/latin-400.css";
import "@fontsource/ibm-plex-sans/latin-500.css";
import "@fontsource/ibm-plex-sans/latin-600.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { page } from "vitest/browser";
import { cleanup, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AppShell } from "./AppShell";
import { api } from "../lib/api";
import { useAuth } from "../auth/AuthContext";

// The Evals nav badge in a real engine: the pill must be laid out and visible inside the
// Evals link, which jsdom (no layout, no stylesheet) cannot show.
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
    evalsInProgressCount: vi.fn().mockResolvedValue({ count: 2 }),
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

const mockApi = vi.mocked(api);

beforeEach(() => {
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
  vi.clearAllMocks();
});

describe("Evals nav badge in a real browser", () => {
  it("shows a visible pill labelled '2 in progress' inside the Evals link", async () => {
    await page.viewport(1200, 800);
    render(
      <MemoryRouter initialEntries={["/runs"]}>
        <AppShell>
          <div>content</div>
        </AppShell>
      </MemoryRouter>,
    );
    const evals = await screen.findByRole("link", { name: /Evals/ });
    const pill = await within(evals).findByLabelText("2 in progress");
    expect(pill.textContent).toBe("2");
    await expect.element(evals).toBeVisible();
    await expect.element(pill).toBeVisible();
    const box = pill.getBoundingClientRect();
    expect(box.width).toBeGreaterThan(0);
    expect(box.height).toBeGreaterThan(0);
    expect(evals.contains(pill)).toBe(true);
  });
});
