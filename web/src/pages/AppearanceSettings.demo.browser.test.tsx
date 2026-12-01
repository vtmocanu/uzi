/// <reference types="@vitest/browser-playwright" />
import "../index.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { userEvent } from "vitest/browser";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AppearanceSettings } from "./AppearanceSettings";
import { api, type User } from "../lib/api";
import { useAuth } from "../auth/AuthContext";
import { setDemoMode } from "../lib/demoMode";
import { setDemoShowModules } from "../lib/demoShowModules";

// Issue #4883: the "Show modules in demo mode" switch in a real engine, where a disabled
// button genuinely refuses pointer input.
vi.mock("../lib/api", async (importActual) => {
  const actual = await importActual<typeof import("../lib/api")>();
  return { ...actual, api: { putMySettings: vi.fn() } };
});
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));

const mockApi = vi.mocked(api);

const user: User = {
  id: "u1",
  email: "vlad@uzi.local",
  display_name: "Robin Diaz",
  is_admin: true,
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
  judge_anthropic_bind_mode: "default",
  created_at: "2026-01-01T00:00:00Z",
  last_login: null,
};

const appearance = {
  mode: "dark",
  light_theme: "hall",
  dark_theme: "ember",
  typeface: "system",
  sidebar_motion: true,
  overrides: { mode: null, light_theme: null, dark_theme: null, typeface: null, sidebar_motion: null },
  defaults: { mode: "dark", light_theme: "hall", dark_theme: "ember", typeface: "system", sidebar_motion: true },
} as import("../lib/api").AppearanceState;

beforeEach(() => {
  window.localStorage.clear();
  setDemoMode(false);
  setDemoShowModules(false);
  mockApi.putMySettings.mockResolvedValue({ settings: {} } as never);
  vi.mocked(useAuth).mockReturnValue({
    user,
    loading: false,
    uziLabel: "uzi",
    autopilotLabel: "autopilot",
    appearance,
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
});

afterEach(() => {
  cleanup();
  setDemoMode(false);
  setDemoShowModules(false);
  window.localStorage.clear();
  vi.clearAllMocks();
});

describe("AppearanceSettings demo mode card in a real browser", () => {
  it("Show modules switch is enabled only while demo mode is on and flips the flag", async () => {
    render(
      <MemoryRouter>
        <AppearanceSettings />
      </MemoryRouter>,
    );
    const showModules = () => screen.getByRole("switch", { name: "Show modules in demo mode" });
    const demo = () => screen.getByRole("switch", { name: "Demo mode" });

    expect((showModules() as HTMLButtonElement).disabled).toBe(true);
    expect(showModules().getAttribute("aria-checked")).toBe("false");

    await userEvent.click(demo());
    await vi.waitFor(() => expect((showModules() as HTMLButtonElement).disabled).toBe(false));

    await userEvent.click(showModules());
    await vi.waitFor(() => expect(showModules().getAttribute("aria-checked")).toBe("true"));
    expect(window.localStorage.getItem("uzi_demo_show_modules")).toBe("1");
  });
});
