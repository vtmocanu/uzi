import "../index.css";
import { afterEach, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AdminSharedProviders } from "./AdminSharedProviders";
import { api, type AdminSharedProvider, type User } from "../lib/api";

// PRD #4324 M4: Admin → Shared providers at phone width. A long fixed endpoint, the counts and
// the delete confirmation must wrap inside the card, never push the page sideways, and the
// Cancel takes focus (never the destructive button) with a visible focus ring.
vi.mock("../lib/api", async original => {
  const actual = await original<typeof import("../lib/api")>();
  return { ...actual, api: { adminListSharedProviders: vi.fn(), listProviders: vi.fn(), adminDeleteSharedProvider: vi.fn(), adminPatchSharedProvider: vi.fn(), listUsers: vi.fn(), adminListProviderGrants: vi.fn(), adminTestOperatorKey: vi.fn() } };
});
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

it("keeps the card, fixed facts and delete confirmation inside a 390px viewport", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/a/very/long/path/that/must/wrap/inside/the/card/anthropic/v1";
  const row: AdminSharedProvider = {
    id: "s1", name: "platform-gateway-with-a-rather-long-name", engine: "claude", retired: false, current_revision: 2,
    protocol: "anthropic_messages", base_url: url, auth_style: "x_api_key",
    model_map: { haiku: { model: "platform-small", context_window: 65536 } },
    credential_mode: "per_user_key", selected_user_count: 2, attached_key_count: 5, operator_all_users: false, named_grant_count: 0,
  };
  mock.adminListSharedProviders.mockResolvedValue({ providers: [row] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [url], providers: [] });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  const list = await screen.findByRole("list", { name: "Shared providers" });
  const fixed = within(list).getByTestId("fixed-facts");
  expect(fixed.scrollWidth).toBeLessThanOrEqual(fixed.clientWidth + 1);
  await userEvent.click(within(list).getByRole("button", { name: `Delete ${row.name}` }));
  const group = within(list).getByRole("group", { name: `Confirm deleting ${row.name}` });
  expect(within(group).getByTestId("delete-keys-s1").textContent).toMatch(/5 personal keys/);
  expect(within(group).getByTestId("delete-selected-s1").textContent).toMatch(/2 users/);
  const confirm = within(group).getByRole("button", { name: "Delete definition and keys" }) as HTMLButtonElement;
  expect(confirm.disabled).toBe(true);
  // Focus lands on Cancel, the safe choice. Keyboard focus shows the global
  // :focus-visible ring (a programmatic focus after a mouse click deliberately does not).
  const cancel = within(group).getByRole("button", { name: "Cancel" });
  expect(document.activeElement).toBe(cancel);
  await userEvent.tab({ shift: true });
  await userEvent.tab();
  expect(document.activeElement).toBe(cancel);
  expect(cancel.matches(":focus-visible")).toBe(true);
  expect(getComputedStyle(cancel).boxShadow).not.toBe("none"); // the index.css ring-2 ring
  expect(group.scrollWidth).toBeLessThanOrEqual(group.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
  expect(mock.adminDeleteSharedProvider).not.toHaveBeenCalled();
});

// Issue #4633: the create form defaults to Claude at phone width; Codex drops x-api-key and
// swaps in its own slots, and the longer Codex form still wraps inside the viewport.
it("defaults the create form to Claude at 390px, and a switch to Codex hides x-api-key without overflow", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/a/very/long/path/that/must/wrap/inside/the/form/openai/v1";
  mock.adminListSharedProviders.mockResolvedValue({ providers: [] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [url], providers: [] });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  await userEvent.click(await screen.findByRole("button", { name: "New shared provider" }));
  const formEl = screen.getByRole("form", { name: "New shared provider" });
  const form = within(formEl);
  const engine = form.getByLabelText("Engine") as HTMLSelectElement;
  expect(engine.value).toBe("claude");
  expect(form.getByLabelText("Haiku model (required)")).toBeTruthy();
  const auth = () => form.getByLabelText("Auth style") as HTMLSelectElement;
  expect([...auth().options].map(o => o.value)).toEqual(["bearer", "x_api_key"]);
  await userEvent.selectOptions(engine, "codex");
  expect([...auth().options].map(o => o.value)).toEqual(["bearer"]);
  expect(form.queryByLabelText("Haiku model (required)")).toBeNull();
  expect(form.getByLabelText("Default model (required)")).toBeTruthy();
  await userEvent.selectOptions(form.getByLabelText("Base URL"), url);
  expect(formEl.scrollWidth).toBeLessThanOrEqual(formEl.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

it("keeps the Codex edit form's focus order: name, then each Codex slot's model, window and effort, then Save", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const row: AdminSharedProvider = {
    id: "c1", name: "codex-gateway", engine: "codex", retired: false, current_revision: 1,
    protocol: "openai_responses", base_url: "https://gateway.example.com/v1", auth_style: "bearer",
    model_map: { default: { model: "gw-code" } }, credential_mode: "per_user_key", selected_user_count: 0, attached_key_count: 0, operator_all_users: false, named_grant_count: 0,
  };
  mock.adminListSharedProviders.mockResolvedValue({ providers: [row] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [row.base_url], providers: [] });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  await userEvent.click(await screen.findByRole("button", { name: "Edit codex-gateway" }));
  const formEl = screen.getByRole("form", { name: "Edit codex-gateway" });
  const form = within(formEl);
  expect(form.queryByLabelText("Haiku model (required)")).toBeNull();
  const expected = [
    form.getByLabelText("Provider name"),
    form.getByLabelText("Default model (required)"),
    form.getByLabelText("Default context window"),
    form.getByLabelText("Default effort"),
    form.getByLabelText("gpt-6-astra model"),
    form.getByLabelText("gpt-6-astra context window"),
    form.getByLabelText("gpt-6-astra effort"),
  ];
  expected[0].focus();
  for (const el of expected.slice(1)) {
    await userEvent.tab();
    expect(document.activeElement).toBe(el);
  }
  // The last slot's effort select is followed by Save, then Cancel.
  form.getByLabelText("gpt-6-luna effort").focus();
  await userEvent.tab();
  expect(document.activeElement).toBe(form.getByRole("button", { name: "Save changes" }));
  await userEvent.tab();
  expect(document.activeElement).toBe(form.getByRole("button", { name: "Cancel" }));
  expect(formEl.scrollWidth).toBeLessThanOrEqual(formEl.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

// Issue #4540: an operator_key card (key controls, recipients with a long granted name, the
// incident stop) and the organization-key create form (six disclosures, acknowledgment gate) at
// phone width. PRD #5028 M2: a Codex card carries the same recipient controls (picker, all-users
// switch) as a Claude one.
it.each(["claude", "codex"] as const)("keeps a %s organization-key card and its recipients inside 390px", async (engine) => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/a/very/long/path/that/must/wrap/inside/the/card/anthropic/v1";
  const codex = engine === "codex";
  const userId = "a41e5331-dfb4-4948-afad-d283945fc229";
  const row: AdminSharedProvider = {
    id: "o1", name: "organization-gateway-with-a-rather-long-name", engine, retired: false, current_revision: 1,
    protocol: codex ? "openai_responses" : "anthropic_messages", base_url: url, auth_style: "bearer",
    model_map: codex ? { default: { model: "org-code" } } : { haiku: { model: "org-small" } },
    credential_mode: "operator_key", selected_user_count: 0, attached_key_count: 0, operator_all_users: false, named_grant_count: 1,
    operator_key: { present: true, enabled: true, set_at: "2026-11-20T10:00:00Z" },
  };
  mock.adminListSharedProviders.mockResolvedValue({ providers: [row] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [url], providers: [] });
  const displayName = "A rather long display name for one user";
  mock.listUsers.mockResolvedValue({ users: [{ id: userId, email: "a-very-long-address-that-must-wrap@example.com", display_name: displayName, is_admin: false, is_active: true } as User] });
  mock.adminListProviderGrants.mockResolvedValue({ operator_all_users: false, named_grant_count: 1, grants: [{ user_id: userId }], next_cursor: null });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  const panel = await screen.findByTestId("operator-key-o1");
  const recipients = screen.getByTestId("recipients-o1");
  const access = within(recipients).getByTestId("access-notice-o1").textContent;
  expect(access).toMatch(/No user can see or use this definition until you grant access/);
  await within(recipients).findByRole("button", { name: `Remove ${displayName} from ${row.name}` });
  expect(within(recipients).getByLabelText("Grant access to a user")).toBeTruthy();
  if (codex) {
    expect(mock.listUsers).toHaveBeenCalledTimes(1);
    expect((within(recipients).getByRole("switch", { name: `All users can use ${row.name}` }) as HTMLButtonElement).disabled).toBe(false);
    expect(within(panel).getByTestId("test-effect-o1").textContent).toMatch(/Admin Test refuses redirects\.$/);
  }
  expect(within(recipients).getByRole("button", { name: `Revoke all recipients of ${row.name}` })).toBeTruthy();
  expect(recipients.scrollWidth).toBeLessThanOrEqual(recipients.clientWidth + 1);
  for (const name of [
    `Replace organization key for ${row.name}`,
    `Disable organization key for ${row.name}`,
    `Test organization key for ${row.name}`,
    `Delete organization key for ${row.name}`,
  ]) {
    expect(within(panel).getByRole("button", { name })).toBeTruthy();
  }
  expect(panel.scrollWidth).toBeLessThanOrEqual(panel.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

// PRD #4322 D38: an organization key Test whose answer carries the cross-check key-shape advisory,
// at phone width. The advisory shows in the key panel as a status, survives the page reload the
// Test triggers, and its long copy wraps inside the panel.
it.each(["claude", "codex"] as const)("shows the %s organization-key shape advisory after Test at 390px", async (engine) => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const probe = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
  const row: AdminSharedProvider = {
    id: "o2", name: "organization-gateway-with-a-rather-long-name", engine, retired: false, current_revision: 1,
    protocol: engine === "codex" ? "openai_responses" : "anthropic_messages",
    base_url: "https://gateway.example.com/v1", auth_style: "bearer",
    model_map: engine === "codex" ? { default: { model: "org-code" } } : { haiku: { model: "org-small" } },
    credential_mode: "operator_key", selected_user_count: 0, attached_key_count: 0, operator_all_users: false, named_grant_count: 0,
    operator_key: { present: true, enabled: true, set_at: "2026-11-20T10:00:00Z" },
  };
  mock.adminListSharedProviders.mockResolvedValue({ providers: [row] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [row.base_url], providers: [] });
  mock.listUsers.mockResolvedValue({ users: [] });
  mock.adminListProviderGrants.mockResolvedValue({ operator_all_users: false, named_grant_count: 0, grants: [], next_cursor: null });
  mock.adminTestOperatorKey.mockResolvedValue({ probe, key_shape_warning: "structural_character", effort_check: null });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  const panel = await screen.findByTestId("operator-key-o2");
  const loads = mock.adminListSharedProviders.mock.calls.length;
  await userEvent.click(within(panel).getByRole("button", { name: `Test organization key for ${row.name}` }));
  const status = within(await within(panel).findByTestId("key-shape-warning-o2")).getByRole("status");
  await expect.poll(() => mock.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads);
  await expect.poll(() => (within(panel).getByRole("button", { name: `Test organization key for ${row.name}` }) as HTMLButtonElement).disabled).toBe(false);
  expect(within(panel).getByTestId("key-shape-warning-o2").contains(status)).toBe(true);
  expect(status.textContent).toBe(
    engine === "codex"
      ? `Up-to-date workers refuse cross-checks on ${row.name} with this organization key: it contains a quote, backslash, comma, colon, bracket or brace. Codex runs and the judge still use it. To use it for cross-check, replace the organization key on this page.`
      : `Up-to-date workers refuse cross-checks on ${row.name} with this organization key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.`,
  );
  expect(status.getBoundingClientRect().height).toBeGreaterThan(0);
  expect(getComputedStyle(status).visibility).toBe("visible");
  expect(status.scrollWidth).toBeLessThanOrEqual(status.clientWidth + 1);
  expect(panel.scrollWidth).toBeLessThanOrEqual(panel.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

it.each(["claude", "codex"] as const)("shows the six %s disclosures at 390px and gates Create on acknowledgment", async (engine) => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/a/very/long/path/that/must/wrap/inside/the/form/anthropic/v1";
  mock.adminListSharedProviders.mockResolvedValue({ providers: [] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [url], providers: [] });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  await userEvent.click(await screen.findByRole("button", { name: "New shared provider" }));
  const formEl = screen.getByRole("form", { name: "New shared provider" });
  const form = within(formEl);
  await userEvent.selectOptions(form.getByLabelText("Engine"), engine);
  await userEvent.selectOptions(form.getByLabelText("Credential source"), "operator_key");
  const group = form.getByRole("group", { name: "Organization key disclosures" });
  expect(group.querySelectorAll("li").length).toBe(6);
  if (engine === "codex") {
    expect(within(group).getByTestId("disclosure-redirect").textContent).toMatch(/^Granted users' Codex runs hold the key.*beyond the allowlisted gateway.*Admin Test refuses redirects/);
    expect(within(group).getByTestId("disclosure-product-token").textContent).toBe("Delegated Codex jobs cannot use this key.");
    expect(within(group).getByTestId("access-notice-new").textContent).toMatch(/^No user can see or use this definition until you grant access/);
    expect(form.getByTestId("auth-advice").textContent).toMatch(/^Granted users' Codex runs send the organization key as a Bearer token\./);
  }
  expect(group.scrollWidth).toBeLessThanOrEqual(group.clientWidth + 1);
  const create = form.getByRole("button", { name: "Create shared provider" }) as HTMLButtonElement;
  expect(create.disabled).toBe(true);
  await userEvent.click(form.getByRole("checkbox", { name: /acknowledge/i }));
  expect(create.disabled).toBe(false);
  expect(formEl.scrollWidth).toBeLessThanOrEqual(formEl.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

// Issue #5112: the organization key's effort picker and result at phone width. The admin picks a
// level by keyboard, Test sends it, and the card (its own lines, outcome, level, model, caveat) is still there
// after the reload that follows the Test, wrapped inside the panel.
it("picks a level by keyboard and keeps the Your last Test card through the post-Test reload at 390px", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const probe = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
  const row: AdminSharedProvider = {
    id: "o3", name: "org-gateway", engine: "claude", retired: false, current_revision: 1,
    protocol: "anthropic_messages", base_url: "https://gateway.example.com/v1", auth_style: "bearer",
    model_map: { haiku: { model: "org-small" } },
    credential_mode: "operator_key", selected_user_count: 0, attached_key_count: 0, operator_all_users: false, named_grant_count: 0,
    operator_key: { present: true, enabled: true, set_at: "2026-11-20T10:00:00Z" },
  };
  mock.adminListSharedProviders.mockResolvedValue({ providers: [row] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [row.base_url], providers: [] });
  mock.listUsers.mockResolvedValue({ users: [] });
  mock.adminListProviderGrants.mockResolvedValue({ operator_all_users: false, named_grant_count: 0, grants: [], next_cursor: null });
  mock.adminTestOperatorKey.mockResolvedValue({ probe, effort_check: { outcome: "accepted", level: "xhigh", model: "org-small", source: "requested" } });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  const panel = await screen.findByTestId("operator-key-o3");
  const p = within(panel);
  const select = p.getByLabelText("Effort to check") as HTMLSelectElement;
  expect(select.value).toBe("");
  expect(select.selectedOptions[0].textContent).toBe("No effort check");
  select.focus();
  await userEvent.keyboard("{ArrowDown}{ArrowDown}{ArrowDown}{ArrowDown}");
  expect(select.value).toBe("xhigh");
  const loads = mock.adminListSharedProviders.mock.calls.length;
  mock.adminListSharedProviders.mockResolvedValue({ providers: [{ ...row, operator_key: { ...row.operator_key!, probe } }] });
  await userEvent.tab();
  const test = p.getByRole("button", { name: "Test organization key for org-gateway" });
  expect(document.activeElement).toBe(test);
  await userEvent.keyboard("{Enter}");
  await expect.poll(() => mock.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads);
  await expect.poll(() => (test as HTMLButtonElement).disabled).toBe(false);
  expect(mock.adminTestOperatorKey).toHaveBeenCalledWith("o3", "xhigh");
  const result = p.getByTestId("effort-check-o3");
  const lines = Array.from(result.querySelectorAll("p"));
  expect(lines.map((l) => l.textContent)).toEqual([
    `Your last Test (${new Date(probe.probed_at).toLocaleString()})`,
    "Authentication worked",
    "Tool use passed",
    "Effort xhigh: accepted by the gateway (model org-small)",
    "A pass means only that the gateway accepted this one request; it may ignore effort, or behave differently for another model, a run override or a subagent.",
  ]);
  for (const line of lines) expect(line.scrollWidth).toBeLessThanOrEqual(line.clientWidth + 1);
  const controls = p.getByTestId("test-controls-o3");
  expect(controls.scrollWidth).toBeLessThanOrEqual(controls.clientWidth + 1);
  expect(panel.scrollWidth).toBeLessThanOrEqual(panel.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

// Issue #5115: the shared form carries the same per-model effort select. Keyboard-only: the select
// is reached by Tab after the window input, takes a level by typing, and the page does not overflow
// at phone width.
it("reaches the effort select by keyboard after the window input at 390px, and saves the level", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/v1";
  const row: AdminSharedProvider = {
    id: "s1", name: "platform-gateway", engine: "claude", retired: false, current_revision: 1,
    protocol: "anthropic_messages", base_url: url, auth_style: "bearer",
    model_map: { haiku: { model: "platform-small", context_window: 65536 } },
    credential_mode: "per_user_key", selected_user_count: 0, attached_key_count: 0, operator_all_users: false, named_grant_count: 0,
  };
  mock.adminListSharedProviders.mockResolvedValue({ providers: [row] });
  mock.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [url], providers: [] });
  mock.adminPatchSharedProvider.mockResolvedValue({ provider: row });
  render(<MemoryRouter><div className="px-4"><AdminSharedProviders /></div></MemoryRouter>);
  await screen.findByRole("list", { name: "Shared providers" });
  await userEvent.click(screen.getByRole("button", { name: `Edit ${row.name}` }));
  const form = within(screen.getByRole("form", { name: `Edit ${row.name}` }));
  const ctx = form.getByLabelText("Haiku context window");
  ctx.focus();
  await userEvent.tab();
  const effort = form.getByLabelText("Haiku effort") as HTMLSelectElement;
  expect(document.activeElement).toBe(effort);
  await userEvent.selectOptions(effort, "xhigh");
  expect(effort.value).toBe("xhigh");
  const box = effort.getBoundingClientRect();
  expect(box.right).toBeLessThanOrEqual(390);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
  await userEvent.click(form.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(mock.adminPatchSharedProvider).toHaveBeenCalledWith("s1", {
    model_map: { haiku: { model: "platform-small", context_window: 65536, effort: "xhigh" } },
  }));
});
