import "../index.css";
import { afterEach, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, within, waitFor } from "@testing-library/react";
import { Providers } from "./Providers";
import { api, type ProviderDTO } from "../lib/api";

vi.mock("../lib/api", async original => {
  const actual = await original<typeof import("../lib/api")>();
  return { ...actual, api: {
    listProviders: vi.fn(), getMySettings: vi.fn(), createProvider: vi.fn(),
    putProviderKey: vi.fn(), patchProvider: vi.fn(), testProvider: vi.fn(), setCodexProviderSource: vi.fn(), setClaudeProviderSource: vi.fn(),
  } };
});
afterEach(cleanup);

it("creates, keys, tests, selects and clears Codex while preserving Claude", async () => {
  await page.viewport(1100, 900);
  const mock = vi.mocked(api);
  const url = "https://gateway.example/v1";
  let providers: ProviderDTO[] = [];
  let codex: string | null = null;
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [url], providers }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: "claude-existing", codex_provider_id: codex } }) as never);
  mock.createProvider.mockImplementation(async input => {
    const provider: ProviderDTO = { ...input, engine: "codex", protocol: "openai_responses", id: "code", retired: false, current_revision: 1, credential_mode: null, has_key: false, key_enabled: false, probe: null };
    providers = [provider];
    return { provider };
  });
  mock.putProviderKey.mockImplementation(async () => {
    providers = [{ ...providers[0], has_key: true, key_enabled: true }];
    return { provider: providers[0] };
  });
  mock.testProvider.mockResolvedValue({ probe: { auth_result: "ok", tool_result: "passed", probed_at: "2026-11-21T00:00:00Z" }, effort_check: null });
  mock.setCodexProviderSource.mockImplementation(async id => { codex = id; return { codex_provider_id: id }; });
  const { container } = render(<Providers />);
  const form = within(await screen.findByRole("form", { name: "Add a provider" }));
  await userEvent.selectOptions(form.getByLabelText("Engine"), "codex");
  await userEvent.fill(form.getByLabelText("Provider name"), "Code gateway");
  await userEvent.selectOptions(form.getByLabelText("Base URL"), url);
  await userEvent.fill(form.getByLabelText("Default model (required)"), "gw-code");
  await userEvent.fill(form.getByLabelText("Default context window"), "32768");
  await userEvent.click(form.getByRole("button", { name: "Add provider" }));
  const row = within(await screen.findByTestId("provider-code"));
  await userEvent.click(row.getByRole("button", { name: "Set key" }));
  const key = row.getByLabelText("Provider key") as HTMLInputElement;
  expect(key.type).toBe("password");
  const secret = "k".repeat(24);
  await userEvent.fill(key, secret);
  await userEvent.click(row.getByRole("button", { name: "Save key" }));
  await waitFor(() => expect(row.queryByLabelText("Provider key")).toBeNull());
  expect(key.value).toBe("");
  expect(container.innerHTML).not.toContain(secret);
  await userEvent.click(row.getByRole("button", { name: "Test" }));
  await row.findByText("Authentication worked");
  await userEvent.click(row.getByRole("button", { name: "Use as Codex source" }));
  await waitFor(() => expect(screen.getByTestId("codex-source").textContent).toContain("Code gateway"));
  expect((row.getByRole("button", { name: "Delete" }) as HTMLButtonElement).disabled).toBe(true);
  await userEvent.click(row.getByRole("button", { name: "Stop using Codex source" }));
  await waitFor(() => expect(screen.getByTestId("codex-source").textContent).toContain("OpenAI"));
  expect(screen.getByTestId("claude-source-missing").textContent).toContain("Your selected provider is no longer available.");
  expect(codex).toBeNull();
  expect(mock.putProviderKey).toHaveBeenCalledWith("code", secret);
});

// PRD #4324: an admin-shared x-api-key definition at phone width. The custody disclosure must
// stack its two columns and never overflow the row; at desktop width they sit side by side.
// Attach, then select through the disclosure, with no owner action anywhere on the row.
it("lays out the shared-provider disclosure at 390px and 1100px, then attaches and selects", async () => {
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/a/very/long/path/that/must/wrap/inside/the/disclosure/v1";
  let row: ProviderDTO = {
    id: "s1", name: "platform-gateway", engine: "claude", retired: false, current_revision: 2,
    protocol: "anthropic_messages", base_url: url, auth_style: "x_api_key",
    model_map: { haiku: { model: "platform-small", context_window: 65536 } },
    credential_mode: "per_user_key", has_key: false, key_enabled: false, probe: null,
  };
  let claude: string | null = null;
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [url], providers: [row] }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: claude, codex_provider_id: null } }) as never);
  mock.putProviderKey.mockImplementation(async () => { row = { ...row, has_key: true, key_enabled: true }; return { provider: row }; });
  mock.setClaudeProviderSource.mockImplementation(async id => { claude = id; return { claude_provider_id: id }; });

  await page.viewport(390, 844);
  render(<div className="px-4"><Providers /></div>);
  const r = within(await screen.findByTestId("provider-s1"));
  expect(r.getByText("Managed by your admin")).toBeTruthy();
  for (const name of ["Edit name and models", "Edit endpoint", "Retire", "Delete"]) expect(r.queryByRole("button", { name })).toBeNull();
  await userEvent.click(r.getByRole("button", { name: "Set key" }));
  const box = r.getByRole("region", { name: "Before you attach your key" });
  const [admin, mine] = Array.from(box.querySelectorAll("h4")).map(h => h.parentElement!.getBoundingClientRect());
  expect(mine.top).toBeGreaterThanOrEqual(admin.bottom - 1); // stacked on a phone
  expect(box.scrollWidth).toBeLessThanOrEqual(box.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
  expect(r.getByTestId("shared-disclosure-xapikey-s1")).toBeTruthy();

  await page.viewport(1100, 900);
  await waitFor(() => {
    const [a, m] = Array.from(box.querySelectorAll("h4")).map(h => h.parentElement!.getBoundingClientRect());
    expect(Math.abs(a.top - m.top)).toBeLessThan(2); // side by side on a desktop
    expect(m.left).toBeGreaterThan(a.right - 1);
  });

  await userEvent.fill(r.getByLabelText("Provider key"), "k".repeat(24));
  await userEvent.click(r.getByRole("button", { name: "Save key" }));
  await waitFor(() => expect(r.queryByLabelText("Provider key")).toBeNull());
  await userEvent.click(r.getByRole("button", { name: "Use as Claude source" }));
  expect(mock.setClaudeProviderSource).not.toHaveBeenCalled();
  await r.findByRole("region", { name: "Before you use this provider" });
  await userEvent.click(r.getByRole("button", { name: "Confirm and use as Claude source" }));
  await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toContain("platform-gateway (managed by your admin)"));
  expect(claude).toBe("s1");
});

// Issue #4633: a shared Codex definition in the Codex picker. Opening the select panel moves
// focus onto the disclosure (Codex redirect wording, no x-api-key line); one Tab reaches
// Confirm, and Enter selects it as the Codex source only.
it("focuses the shared Codex disclosure and selects it as the Codex source on Confirm", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const row: ProviderDTO = {
    id: "sc", name: "shared-codex", engine: "codex", retired: false, current_revision: 1,
    protocol: "openai_responses", base_url: "https://gateway.example.com/v1", auth_style: "bearer",
    model_map: { default: { model: "gw-code" } },
    credential_mode: "per_user_key", has_key: true, key_enabled: true, probe: null,
  };
  let codex: string | null = null;
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [row.base_url], providers: [row] }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: null, codex_provider_id: codex } }) as never);
  mock.setCodexProviderSource.mockImplementation(async id => { codex = id; return { codex_provider_id: id }; });
  // Earlier cases in this file select sources too; count only this case's calls.
  mock.setClaudeProviderSource.mockClear();
  mock.setCodexProviderSource.mockClear();
  render(<div className="px-4"><Providers /></div>);
  const r = within(await screen.findByTestId("provider-sc"));
  await userEvent.click(r.getByRole("button", { name: "Use as Codex source" }));
  const box = await r.findByRole("region", { name: "Before you use this provider" });
  expect(document.activeElement).toBe(box);
  expect(r.getByTestId("shared-disclosure-redirect-sc").textContent).toMatch(/Codex runtime redirects may forward request bodies/);
  expect(r.queryByTestId("shared-disclosure-xapikey-sc")).toBeNull();
  expect(box.scrollWidth).toBeLessThanOrEqual(box.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
  await userEvent.tab();
  const confirm = r.getByRole("button", { name: "Confirm and use as Codex source" });
  expect(document.activeElement).toBe(confirm);
  expect(mock.setCodexProviderSource).not.toHaveBeenCalled();
  await userEvent.keyboard("{Enter}");
  await waitFor(() => expect(screen.getByTestId("codex-source").textContent).toContain("shared-codex (managed by your admin)"));
  expect(codex).toBe("sc");
  expect(mock.setClaudeProviderSource).not.toHaveBeenCalled();
});

// PRD #4540 R7: a granted organization-funded definition and a missing Codex selection at phone
// width. Nothing overflows; the row has no key action or Test; the missing selection's Stop using is
// reachable by keyboard and clears only the Codex source.
it("lays out an organization-funded row and a missing selection at 390px, and clears it by keyboard", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const row: ProviderDTO = {
    id: "org", name: "org-gateway", engine: "claude", retired: false, current_revision: 1,
    protocol: "anthropic_messages", base_url: "https://gateway.example.com/a/long/path/for/the/organization/gateway/v1", auth_style: "bearer",
    model_map: { haiku: { model: "org-small", context_window: 65536 } },
    credential_mode: "operator_key", has_key: true, key_enabled: false, probe: null,
  };
  let codex: string | null = "gone";
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [row.base_url], providers: [row] }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: null, codex_provider_id: codex } }) as never);
  mock.setCodexProviderSource.mockImplementation(async id => { codex = id; return { codex_provider_id: id }; });
  mock.setClaudeProviderSource.mockClear();
  render(<div className="px-4"><Providers /></div>);
  const r = within(await screen.findByTestId("provider-org"));
  expect(r.getByText("Organization key")).toBeTruthy();
  expect(r.getByTestId("operator-note-org").textContent).toBe("Managed by your admin; your organization provides the key.");
  for (const name of ["Set key", "Rotate key", "Enable key", "Delete key", "Test"]) expect(r.queryByRole("button", { name })).toBeNull();
  expect((r.getByRole("button", { name: "Use as Claude source" }) as HTMLButtonElement).disabled).toBe(true);
  const missing = await screen.findByTestId("codex-source-missing");
  expect(missing.scrollWidth).toBeLessThanOrEqual(missing.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
  const stop = within(missing).getByRole("button", { name: "Stop using Codex source" });
  stop.focus();
  expect(document.activeElement).toBe(stop);
  await userEvent.keyboard("{Enter}");
  await waitFor(() => expect(screen.queryByTestId("codex-source-missing")).toBeNull());
  expect(screen.getByTestId("codex-source").textContent).toContain("OpenAI");
  expect(codex).toBeNull();
  expect(mock.setClaudeProviderSource).not.toHaveBeenCalled();
});

// PRD #4322 D38: a key save whose answer carries the cross-check key-shape advisory, at phone
// width. The save closes the key form, the advisory stays on the row as a status, and its long
// copy wraps inside the row without pushing the page sideways.
it("shows the cross-check key-shape advisory on the row after a key save at 390px", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const row: ProviderDTO = {
    id: "ks", name: "keyshape-gateway", engine: "claude", retired: false, current_revision: 1,
    protocol: "anthropic_messages", base_url: "https://gateway.example.com/v1", auth_style: "bearer",
    model_map: { haiku: { model: "gw-small", context_window: 65536 } },
    credential_mode: null, has_key: true, key_enabled: true, probe: null,
  };
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [row.base_url], providers: [row] }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: null, codex_provider_id: null } }) as never);
  mock.putProviderKey.mockResolvedValue({ provider: row, key_shape_warning: "structural_character" });
  render(<div className="px-4"><Providers /></div>);
  const rowEl = await screen.findByTestId("provider-ks");
  const r = within(rowEl);
  await userEvent.click(r.getByRole("button", { name: "Rotate key" }));
  await userEvent.fill(r.getByLabelText("Provider key"), "k".repeat(24));
  await userEvent.click(r.getByRole("button", { name: "Save key" }));
  const status = within(await r.findByTestId("key-shape-warning-ks")).getByRole("status");
  expect(r.queryByLabelText("Provider key")).toBeNull();
  expect(status.textContent).toBe(
    "Up-to-date workers refuse cross-checks on keyshape-gateway with this key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one without those characters.",
  );
  const box = status.getBoundingClientRect();
  expect(box.height).toBeGreaterThan(0);
  expect(getComputedStyle(status).visibility).toBe("visible");
  expect(box.right).toBeLessThanOrEqual(rowEl.getBoundingClientRect().right + 1);
  expect(status.scrollWidth).toBeLessThanOrEqual(status.clientWidth + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

// Issue #5112: the effort picker beside Test, and the effort result with its caveat, at phone width.
// The picker is reached and set by keyboard, the level reaches the API, the picker and Test wrap as
// one unit, and the long caveat wraps inside the row without pushing the page sideways.
it("picks an effort level by keyboard, tests, and wraps the effort result at 390px", async () => {
  await page.viewport(390, 844);
  const mock = vi.mocked(api);
  const row: ProviderDTO = {
    id: "ef", name: "team-gateway", engine: "claude", retired: false, current_revision: 1,
    protocol: "anthropic_messages", base_url: "https://llm-gateway.example.internal/anthropic", auth_style: "bearer",
    model_map: { haiku: { model: "gateway-small-with-a-long-deployment-name", context_window: 32768 } },
    credential_mode: null, has_key: true, key_enabled: true, probe: null,
  };
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [row.base_url], providers: [row] }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: null, codex_provider_id: null } }) as never);
  mock.testProvider.mockClear();
  mock.testProvider.mockResolvedValue({
    probe: { auth_result: "ok", tool_result: "not_supported", probed_at: "2026-11-21T00:00:00Z" },
    effort_check: { outcome: "rejected", level: "medium", model: row.model_map.haiku!.model, source: "requested" },
  });
  render(<div className="px-4"><Providers /></div>);
  const rowEl = await screen.findByTestId("provider-ef");
  const r = within(rowEl);
  const select = r.getByLabelText("Effort to check") as HTMLSelectElement;
  await userEvent.selectOptions(select, "medium");
  expect(select.value).toBe("medium");
  const controls = r.getByTestId("test-controls-ef");
  expect(controls.scrollWidth).toBeLessThanOrEqual(controls.clientWidth + 1);
  expect(controls.getBoundingClientRect().right).toBeLessThanOrEqual(rowEl.getBoundingClientRect().right + 1);
  // The compact picker stays the height of the small buttons beside it.
  const test = r.getByRole("button", { name: "Test" });
  expect(Math.abs(select.getBoundingClientRect().height - test.getBoundingClientRect().height)).toBeLessThanOrEqual(2);
  select.focus();
  await userEvent.tab();
  expect(document.activeElement).toBe(test);
  await userEvent.keyboard("{Enter}");
  const result = await r.findByTestId("effort-check-ef");
  expect(mock.testProvider).toHaveBeenCalledWith("ef", "medium");
  const lines = Array.from(result.querySelectorAll("p"));
  // The card is one Test's result: a heading, that Test's own lines, then the effort lines.
  expect(lines[0].textContent).toBe(`Your last Test (${new Date("2026-11-21T00:00:00Z").toLocaleString()})`);
  expect(lines[1].textContent).toBe("Authentication worked");
  expect(lines[2].textContent).toBe("Tool use not supported by the gateway");
  expect(lines[3].textContent).toBe("Effort medium: rejected by the gateway (model gateway-small-with-a-long-deployment-name)");
  expect(lines[5].textContent).toMatch(/^A pass means only that the gateway accepted this one request/);
  for (const line of lines) {
    expect(line.getBoundingClientRect().height).toBeGreaterThan(0);
    expect(line.scrollWidth).toBeLessThanOrEqual(line.clientWidth + 1);
  }
  expect(result.getBoundingClientRect().right).toBeLessThanOrEqual(rowEl.getBoundingClientRect().right + 1);
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);
});

// Issue #5115: the per-model effort select beside each model and window input. At 1100px the three
// controls of a role share one line; at 390px they stack, and nothing overflows the card or the page.
// Choosing off in the real browser saves a map whose entry carries effort "off" while the sibling entry
// keeps its own effort ("high"); the saved row then says so.
it("lays out the model effort select at 1100px and 390px, and saves off for one role only", async () => {
  const mock = vi.mocked(api);
  const url = "https://gateway.example.com/v1";
  let row: ProviderDTO = {
    id: "ef", name: "effort-gateway", engine: "claude", retired: false, current_revision: 1,
    protocol: "anthropic_messages", base_url: url, auth_style: "bearer",
    model_map: { haiku: { model: "gw-small", context_window: 65536 }, sonnet: { model: "gw-large", context_window: 65536, effort: "high" } },
    credential_mode: null, has_key: true, key_enabled: true, probe: null,
  };
  mock.listProviders.mockImplementation(async () => ({ enabled: true, allowed_base_urls: [url], providers: [row] }));
  mock.getMySettings.mockImplementation(async () => ({ settings: { claude_provider_id: null, codex_provider_id: null } }) as never);
  mock.patchProvider.mockImplementation(async (_id, body) => { row = { ...row, model_map: body.model_map! }; return { provider: row }; });

  await page.viewport(1100, 900);
  render(<div className="px-4"><Providers /></div>);
  const r = within(await screen.findByTestId("provider-ef"));
  await userEvent.click(r.getByRole("button", { name: "Edit name and models" }));
  const haikuModel = r.getByLabelText("Haiku model (required)");
  const haikuCtx = r.getByLabelText("Haiku context window");
  const haikuEffort = r.getByLabelText("Haiku effort") as HTMLSelectElement;
  const sonnetEffort = r.getByLabelText("Sonnet effort") as HTMLSelectElement;
  expect(haikuEffort.value).toBe("");
  expect(sonnetEffort.value).toBe("high");
  // Desktop: model, window and effort sit on one line, in that order.
  const wide = [haikuModel, haikuCtx, haikuEffort].map(el => el.getBoundingClientRect());
  expect(Math.abs(wide[0].top - wide[2].top)).toBeLessThan(2);
  expect(wide[1].left).toBeGreaterThanOrEqual(wide[0].right - 1);
  expect(wide[2].left).toBeGreaterThanOrEqual(wide[1].right - 1);

  await page.viewport(390, 844);
  await waitFor(() => {
    const [m, c, e] = [haikuModel, haikuCtx, haikuEffort].map(el => el.getBoundingClientRect());
    expect(c.top).toBeGreaterThanOrEqual(m.bottom - 1); // stacked on a phone
    expect(e.top).toBeGreaterThanOrEqual(c.bottom - 1);
  });
  for (const el of [haikuEffort, sonnetEffort]) {
    const box = el.getBoundingClientRect();
    expect(box.left).toBeGreaterThanOrEqual(0);
    expect(box.right).toBeLessThanOrEqual(390);
    expect(box.width).toBeGreaterThan(40);
  }
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(390);

  await userEvent.selectOptions(haikuEffort, "off");
  await userEvent.click(r.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(mock.patchProvider).toHaveBeenCalledTimes(1));
  const sent = mock.patchProvider.mock.calls[0][1].model_map!;
  expect(sent.haiku).toEqual({ model: "gw-small", context_window: 65536, effort: "off" });
  expect(sent.sonnet).toEqual({ model: "gw-large", context_window: 65536, effort: "high" });
  const saved = await screen.findByTestId("provider-ef");
  await waitFor(() => expect(within(saved).queryByRole("button", { name: "Save changes" })).toBeNull());
  expect(within(saved).getByText(/Haiku:/).closest("li")!.textContent).toContain("effort off (no effort level is sent)");
  expect(within(saved).getByText(/Sonnet:/).closest("li")!.textContent).toContain("effort high");
});
