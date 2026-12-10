import "../index.css";
import { afterEach, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { ScheduleModal } from "./ScheduleModal";
import { api } from "../lib/api";

vi.mock("../auth/AuthContext", () => ({ useAuth: () => ({ uziLabel: "uzi" }) }));
vi.mock("../lib/api", async (importOriginal) => ({
  ...await importOriginal<typeof import("../lib/api")>(),
  api: {
    listScheduleCatalog: vi.fn().mockResolvedValue({ entries: [] }),
    listRepos: vi.fn().mockResolvedValue({ repos: [{ id: "repo-test", path_with_namespace: "owner/repo" }] }),
    previewSchedule: vi.fn().mockResolvedValue({ fires: [] }),
    previewScheduleSettings: vi.fn(),
    createSchedule: vi.fn(),
    listSecrets: vi.fn().mockResolvedValue({
      secrets: [
        { id: "a", kind: "anthropic_token", label: "claude", is_default: true, enabled: true },
        { id: "c", kind: "openai_api_key", label: "codex", is_default: true, enabled: true },
      ],
    }),
    getMySettings: vi.fn().mockResolvedValue({
      settings: { default_harness: "claude", harness_overflow_enabled: true },
    }),
  },
}));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("keeps the Where it runs group reachable and every control named at 390px", async () => {
  await page.viewport(390, 844);
  render(<MemoryRouter><ScheduleModal onClose={vi.fn()} onSaved={vi.fn()} /></MemoryRouter>);
  const group = await screen.findByRole("group", { name: "Where it runs: harness, model & token" });
  // The longest Default option (overflow wording) only exists once settings have loaded.
  await within(group).findByRole("option", { name: /may overflow to Codex/ });
  group.scrollIntoView();
  const rect = group.getBoundingClientRect();
  expect(rect.height).toBeGreaterThan(0);
  expect(rect.left).toBeGreaterThanOrEqual(0);
  expect(rect.right).toBeLessThanOrEqual(390);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);

  const controls = Array.from(group.querySelectorAll<HTMLElement>("select, [role=switch]"));
  expect(controls.length).toBeGreaterThanOrEqual(4);
  for (const el of controls) {
    const labels = (el as HTMLSelectElement).labels;
    const name = el.getAttribute("aria-label") || labels?.[0]?.textContent || "";
    expect(name.trim(), el.outerHTML.slice(0, 80)).not.toBe("");
    const r = el.getBoundingClientRect();
    expect(r.right).toBeLessThanOrEqual(390);
    expect(r.height).toBeGreaterThan(0);
  }
});

it("selects a contextual named provider and saves its UUID from the issue dialog", async () => {
  await page.viewport(390, 844);
  const gateway = {
    id: "cb527013-a6ea-48b3-a5fa-7edfad8c26e2",
    name: "Team\u202e Gateway",
    engine: "codex",
  };
  vi.mocked(api.previewScheduleSettings).mockImplementation(async (request) => ({
    version: 1,
    provider_candidates: request.issue_iid === 142 ? [gateway] : [],
    provider: request.provider === gateway.id ? gateway : undefined,
    harness: null, refusal: null, refusal_detail: null, worker_model: null, worker_effort: null,
    credential: null, subagents: null, notes: [],
  }));
  const onSaved = vi.fn();
  render(<MemoryRouter><ScheduleModal
    pinned={{ repoId: "repo-test", repoPath: "owner/repo", issueIid: 142 }}
    onClose={vi.fn()} onSaved={onSaved}
  /></MemoryRouter>);

  const picker = screen.getByRole("combobox", { name: "Provider" });
  await within(picker).findByRole("option", { name: "Team Gateway · Codex" });
  expect(api.previewScheduleSettings).toHaveBeenCalledExactlyOnceWith({
    target: "issue", repo_id: "repo-test", issue_iid: 142, model: null, override_subagent_model: false,
  }, expect.any(AbortSignal));
  await userEvent.selectOptions(picker, gateway.id);
  const model = screen.getByLabelText("Model (optional)");
  expect(within(model).getAllByRole("option").some((option) => option.textContent?.includes("gpt-"))).toBe(true);
  await screen.findByText("Team Gateway", { selector: "dd" });

  await page.getByRole("button", { name: "Create schedule" }).click();
  await waitFor(() => expect(onSaved).toHaveBeenCalledOnce());
  expect(api.createSchedule).toHaveBeenCalledExactlyOnceWith("repo-test", expect.objectContaining({
    target: "issue", issue_iid: 142, provider: gateway.id,
  }));
  const body = JSON.parse(JSON.stringify(vi.mocked(api.createSchedule).mock.calls[0][1]));
  expect(body).not.toHaveProperty("harness");
  expect(body).not.toHaveProperty("credential_override");
});
