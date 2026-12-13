// @vitest-environment jsdom
// PRD #4320 M3: the Settings "Custom providers" card. Pins the feature-off state,
// list rendering, create validation (haiku required, context-window warning), the
// write-only key form, the two-line Test result with its caveat, and the error copy
// for the 409 / 429 reasons.

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Providers } from "./Providers";
import { api, type ProviderDTO, type ProviderEffortCheck, type ProviderProbe, type ProvidersList } from "../lib/api";
import { ApiError } from "../lib/apiError";

vi.mock("../lib/api", async (importActual) => {
  const actual = await importActual<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      listProviders: vi.fn(),
      createProvider: vi.fn(),
      patchProvider: vi.fn(),
      patchProviderEndpoint: vi.fn(),
      putProviderKey: vi.fn(),
      deleteProviderKey: vi.fn(),
      setProviderKeyEnabled: vi.fn(),
      retireProvider: vi.fn(),
      deleteProvider: vi.fn(),
      testProvider: vi.fn(),
      getMySettings: vi.fn(),
      setClaudeProviderSource: vi.fn(),
      setCodexProviderSource: vi.fn(),
    },
  };
});

const mockApi = vi.mocked(api);
const URL_A = "https://gw.example.com/anthropic";
const URL_B = "https://other.example.com/v1";

function provider(over: Partial<ProviderDTO> = {}): ProviderDTO {
  return {
    id: "p1",
    name: "team-gateway",
    engine: "claude",
    retired: false,
    current_revision: 1,
    protocol: "anthropic_messages",
    base_url: URL_A,
    auth_style: "bearer",
    model_map: { haiku: { model: "gw-small", context_window: 32768 }, sonnet: { model: "gw-large" } },
    credential_mode: null,
    has_key: true,
    key_enabled: true,
    probe: null,
    ...over,
  };
}

function list(over: Partial<ProvidersList> = {}): ProvidersList {
  return { enabled: true, allowed_base_urls: [URL_A, URL_B], providers: [provider()], ...over };
}

function apiError(status: number, reason: string): ApiError {
  return new ApiError(status, "server text", { error: "server text", reason });
}

async function renderCard(data: ProvidersList = list()) {
  mockApi.listProviders.mockResolvedValue(data);
  const view = render(<Providers />);
  await screen.findByText("Custom providers");
  await waitFor(() => expect(mockApi.listProviders).toHaveBeenCalled());
  return view;
}

beforeEach(() => {
  mockApi.listProviders.mockReset();
  mockApi.getMySettings.mockReset().mockResolvedValue({ settings: { claude_provider_id: null } } as never);
  mockApi.setClaudeProviderSource.mockReset();
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("Providers — feature off", () => {
  it("explains the operator has not enabled custom providers and offers no form", async () => {
    await renderCard(list({ enabled: false, allowed_base_urls: [], providers: [] }));
    expect(await screen.findByText(/UZI_PROVIDER_ALLOWED_BASE_URLS/)).toBeTruthy();
    expect(screen.getByText(/Your operator has not enabled them/)).toBeTruthy();
    expect(screen.queryByRole("form", { name: "Add a provider" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add provider" })).toBeNull();
  });
});

describe("Providers — list", () => {
  it("labels a blank slot 200k assumed only when no mapped model has a window", async () => {
    await renderCard(list({ providers: [provider({ id: "p3", model_map: { haiku: { model: "gw-small" }, sonnet: { model: "gw-large" } } })] }));
    const row = await screen.findByTestId("provider-p3");
    expect(within(row).getAllByText(/\(no context window: 200k assumed\)/)).toHaveLength(2);
  });

  it("never claims a 200k assumption for a Codex provider without context windows", async () => {
    await renderCard(list({ providers: [provider({ id: "cx", engine: "codex", protocol: "openai_responses", model_map: { default: { model: "gw-code" } } })] }));
    const row = await screen.findByTestId("provider-cx");
    expect(within(row).getByText("gw-code")).toBeTruthy();
    expect(within(row).queryByText(/200k/)).toBeNull();
    expect(within(row).getAllByText(/\(no context window: Codex runtime fallback\)/)).toHaveLength(1);
  });

  it("renders name, URL, auth style, models, key state and retired badge as text", async () => {
    await renderCard(
      list({
        providers: [
          provider({ name: "<b>bold</b>", base_url: URL_A }),
          provider({ id: "p2", name: "old-gw", retired: true, auth_style: "x_api_key", has_key: false, key_enabled: false }),
        ],
      }),
    );
    const first = await screen.findByTestId("provider-p1");
    expect(within(first).getByText("<b>bold</b>")).toBeTruthy();
    expect(first.querySelector("b")).toBeNull();
    expect(within(first).getByText(URL_A)).toBeTruthy();
    expect(within(first).getByText("Authorization: Bearer")).toBeTruthy();
    expect(within(first).getByText("gw-small")).toBeTruthy();
    // p1 maps haiku with a 32768 window and sonnet with none: the smallest configured window applies.
    expect(within(first).getByText(/\(no context window: uzi requests the smallest configured one, 32,768 tokens\)/)).toBeTruthy();
    expect(within(first).queryByText(/200k assumed/)).toBeNull();
    expect(within(first).getByText("Key enabled")).toBeTruthy();

    const second = screen.getByTestId("provider-p2");
    expect(within(second).getByText("Retired")).toBeTruthy();
    expect(within(second).getByText("x-api-key")).toBeTruthy();
    expect(within(second).getByText("No key")).toBeTruthy();
    // A retired provider offers only Test (disabled) and Delete.
    expect(within(second).queryByRole("button", { name: "Retire" })).toBeNull();
    expect(within(second).queryByRole("button", { name: /Edit/ })).toBeNull();
    expect((within(second).getByRole("button", { name: "Test" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("disables Test without an enabled key", async () => {
    await renderCard(list({ providers: [provider({ key_enabled: false })] }));
    const row = await screen.findByTestId("provider-p1");
    expect((within(row).getByRole("button", { name: "Test" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("Providers — Test", () => {
  it("shows the two stored result lines and the compatibility caveat", async () => {
    mockApi.testProvider.mockResolvedValue({
      probe: { auth_result: "ok", tool_result: "not_supported", probed_at: "2026-01-01T00:00:00Z" },
      effort_check: null,
    });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Test" }));
    const results = await within(row).findByTestId("probe-results");
    const lines = Array.from(results.querySelectorAll("p")).map((p) => p.textContent);
    expect(lines[0]).toBe("Authentication worked");
    expect(lines[1]).toBe("Tool use not supported by the gateway");
    expect(lines[2]).toMatch(/^No result certifies full compatibility\. Last tested /);
    // A null effort check is no effort result.
    expect(within(row).queryByTestId("effort-check-p1")).toBeNull();
  });

  it("shows the rate-limit message on 429", async () => {
    mockApi.testProvider.mockRejectedValue(apiError(429, "provider_probe_rate_limited"));
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Test" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/rate limited/);
  });
});

// Issue #5112: the effort check. The picker sends no level by default (the server then checks the
// caller's own preference). The result is returned only, so the row holds it as a "Your last Test"
// block with that Test's own authentication and tool lines, until the next Test or a change to the
// key or definition. The stored "Latest test" lines above it always show the list's stored probe.
describe("Providers — Test effort check (issue #5112)", () => {
  const OK_PROBE = { auth_result: "ok", tool_result: "passed", probed_at: "2026-01-01T00:00:00Z" } as const;
  const CAVEAT =
    "A pass means only that the gateway accepted this one request; it may ignore effort, or behave differently for another model, a run override or a subagent.";
  const picker = (row: HTMLElement) => within(row).getByLabelText("Effort to check") as HTMLSelectElement;
  const block = (row: HTMLElement) => within(row).queryByTestId("effort-check-p1");
  // Every line of the block: the heading, then the Test's own authentication and tool lines, then
  // the effort lines.
  const lines = (row: HTMLElement) => Array.from(block(row)?.querySelectorAll("p") ?? []).map((p) => p.textContent);
  const effortLines = (row: HTMLElement) => lines(row).slice(3);
  const HEADING = `Your last Test (${new Date(OK_PROBE.probed_at).toLocaleString()})`;
  const stored = (row: HTMLElement) => within(row).getByTestId("probe-results").textContent ?? "";
  // A Test reply built fresh on each call, so no probe object is shared with a later list read.
  const testReturns = (check: ProviderEffortCheck | null, probe: ProviderProbe | null = OK_PROBE) =>
    mockApi.testProvider.mockImplementation(async () => ({ probe: probe && { ...probe }, effort_check: check && { ...check } }));

  async function runTest(row: HTMLElement) {
    const calls = mockApi.testProvider.mock.calls.length;
    fireEvent.click(within(row).getByRole("button", { name: "Test" }));
    await waitFor(() => expect(mockApi.testProvider).toHaveBeenCalledTimes(calls + 1));
    await screen.findByText("Test finished.");
    await waitFor(() => expect((within(row).getByRole("button", { name: "Test" }) as HTMLButtonElement).disabled).toBe(false));
  }

  it("offers Your default and the five levels, labelled, beside Test, and no runtime option", async () => {
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    const select = picker(row);
    expect(select.tagName).toBe("SELECT");
    expect(select.value).toBe("");
    expect(Array.from(select.options).map((o) => [o.value, o.textContent])).toEqual([
      ["", "Your default"], ["low", "low"], ["medium", "medium (uzi default)"], ["high", "high"], ["xhigh", "xhigh"], ["max", "max"],
    ]);
    const controls = within(row).getByTestId("test-controls-p1");
    expect(within(controls).getByRole("button", { name: "Test" })).toBeTruthy();
    expect(controls.contains(select)).toBe(true);
  });

  it("disables the picker with Test when the key cannot be tested", async () => {
    await renderCard(list({ providers: [provider({ key_enabled: false })] }));
    const row = await screen.findByTestId("provider-p1");
    expect(picker(row).disabled).toBe(true);
  });

  it("sends no level by default and the chosen level when one is picked", async () => {
    mockApi.testProvider.mockResolvedValue({ probe: OK_PROBE, effort_check: null });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(mockApi.testProvider.mock.calls[0]).toEqual(["p1", undefined]);
    fireEvent.change(picker(row), { target: { value: "high" } });
    await runTest(row);
    expect(mockApi.testProvider.mock.calls[1]).toEqual(["p1", "high"]);
    // Back to the default: no level again.
    fireEvent.change(picker(row), { target: { value: "" } });
    await runTest(row);
    expect(mockApi.testProvider.mock.calls[2]).toEqual(["p1", undefined]);
  });

  const CASES: { name: string; check: ProviderEffortCheck; text: string; caveat: boolean }[] = [
    { name: "accepted, requested", check: { outcome: "accepted", level: "high", model: "gw-small", source: "requested" },
      text: "Effort high: accepted by the gateway (model gw-small)", caveat: true },
    { name: "rejected, uzi default", check: { outcome: "rejected", level: "medium", model: "gw-small", source: "builtin" },
      text: "Effort medium (uzi default): rejected by the gateway (model gw-small)", caveat: true },
    { name: "inconclusive, your default", check: { outcome: "inconclusive", level: "xhigh", model: "gw-small", source: "user_default" },
      text: "Effort xhigh (your default): check inconclusive (model gw-small)", caveat: true },
    { name: "not run, runtime default", check: { outcome: "not_run", model: "gw-small", source: "user_default", reason: "runtime_default" },
      text: "Effort check not run: Runtime default (no effort level is sent)", caveat: false },
    { name: "not run, authentication", check: { outcome: "not_run", level: "high", model: "gw-small", source: "requested", reason: "auth_not_ok" },
      text: "Effort check not run: authentication did not succeed", caveat: false },
    { name: "not run, level required", check: { outcome: "not_run", model: "gw-small", reason: "level_required" },
      text: "Effort check not run: choose a level to test", caveat: false },
    { name: "accepted, level pinned by the provider model", check: { outcome: "accepted", level: "xhigh", model: "gw-small", source: "provider_model" },
      text: "Effort xhigh (this provider model): accepted by the gateway (model gw-small)", caveat: true },
    { name: "not run, provider model sets effort off", check: { outcome: "not_run", model: "gw-small", reason: "model_effort_off" },
      text: "Effort check not run: this provider model sets effort off (no effort level is sent)", caveat: false },
    { name: "not run, no wire value", check: { outcome: "not_run", level: "max", model: "gw-small", source: "requested", reason: "no_wire_value" },
      text: "Effort check not run: this gateway has no effort value to send for this level", caveat: false },
  ];

  it.each(CASES)("labels $name", async ({ check, text, caveat }) => {
    testReturns(check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(effortLines(row)[0]).toBe(text);
    expect(effortLines(row).includes(CAVEAT)).toBe(caveat);
    // The card is one Test's result: a heading, that Test's own lines, then the effort lines.
    expect(lines(row).slice(0, 3)).toEqual([HEADING, "Authentication worked", "Tool use passed"]);
    // The stored lines stay a block of their own, apart from the card.
    expect(stored(row)).toMatch(/^Authentication worked/);
    expect(within(row).getByTestId("probe-results").contains(block(row))).toBe(false);
  });

  it("says what a rejection means for runs, under the result and above the caveat", async () => {
    testReturns(CASES[1].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(effortLines(row)).toEqual([CASES[1].text, "Runs that send this level through this provider may fail.", CAVEAT]);
    expect(block(row)?.getAttribute("data-outcome")).toBe("rejected");
  });

  it("renders fixed labels, never the raw value, for an outcome, reason or level outside the vocabulary", async () => {
    const raw = "zqrawzq";
    const checks = [
      [{ outcome: raw }, "Effort check result not recognised"],
      [{ outcome: "not_run", reason: raw }, "Effort check not run: reason not recognised"],
      [{ outcome: "accepted", level: raw, source: raw, model: "gw-small" }, "Effort level not recognised: accepted by the gateway (model gw-small)"],
    ] as const;
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    for (const [check, text] of checks) {
      testReturns(check as unknown as ProviderEffortCheck);
      await runTest(row);
      expect(effortLines(row)[0]).toBe(text);
      expect(document.body.innerHTML).not.toContain(raw);
    }
  });

  it("shows the model as plain text, never as markup", async () => {
    const model = "<img src=x onerror=alert(1)>gw\u200e-small";
    testReturns({ outcome: "accepted", level: "low", model, source: "requested" });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(effortLines(row)[0]).toBe("Effort low: accepted by the gateway (model <img src=x onerror=alert(1)>gw-small)");
    expect(block(row)?.querySelector("img")).toBeNull();
  });

  // A reload through the Use as Claude source action, which refreshes the list without touching the
  // row's key, revision or retirement.
  async function reloadWith(row: HTMLElement, p: ProviderDTO) {
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: "p1" });
    mockApi.listProviders.mockResolvedValue(list({ providers: [p] }));
    const loads = mockApi.listProviders.mock.calls.length;
    fireEvent.click(within(row).getByRole("button", { name: "Use as Claude source" }));
    await waitFor(() => expect(mockApi.listProviders.mock.calls.length).toBeGreaterThan(loads));
    await screen.findByText("This provider is now your Claude source.");
    // The action settles (busy ends) only after its reload has been applied.
    await waitFor(() => expect((within(row).getByRole("button", { name: "Use as Claude source" }) as HTMLButtonElement).disabled).toBe(false));
  }

  it("keeps the card through a list reload, and clears it when the next Test starts", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(effortLines(row)[0]).toBe(CASES[0].text);
    // Selecting the provider as the source reloads the list (fresh objects, as a real read is); the
    // row and its card stay.
    await reloadWith(row, provider({ probe: { ...OK_PROBE } }));
    expect(screen.getByTestId("provider-p1")).toBe(row);
    expect(effortLines(row)[0]).toBe(CASES[0].text);
    // The next Test clears it while in flight, and a failed one leaves none behind.
    let fail!: (err: unknown) => void;
    mockApi.testProvider.mockReset();
    mockApi.testProvider.mockReturnValue(new Promise((_, reject) => { fail = reject; }));
    fireEvent.click(within(row).getByRole("button", { name: "Test" }));
    await waitFor(() => expect(block(row)).toBeNull());
    fail(apiError(429, "provider_probe_rate_limited"));
    expect((await screen.findByRole("alert")).textContent).toMatch(/rate limited/);
    expect(block(row)).toBeNull();
  });

  it("clears the card on a key change (Disable key)", async () => {
    mockApi.setProviderKeyEnabled.mockResolvedValue({ provider: provider({ key_enabled: false }) });
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(block(row)).not.toBeNull();
    fireEvent.click(within(row).getByRole("button", { name: "Disable key" }));
    await waitFor(() => expect(mockApi.setProviderKeyEnabled).toHaveBeenCalledWith("p1", false));
    expect(block(row)).toBeNull();
  });

  it("does not bring the card back when the key is disabled and enabled again", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(block(row)).not.toBeNull();
    mockApi.setProviderKeyEnabled.mockResolvedValue({ provider: provider({ key_enabled: false }) });
    mockApi.listProviders.mockResolvedValue(list({ providers: [provider({ key_enabled: false, probe: null })] }));
    fireEvent.click(within(row).getByRole("button", { name: "Disable key" }));
    await waitFor(() => expect(mockApi.setProviderKeyEnabled).toHaveBeenLastCalledWith("p1", false));
    const enable = () => within(row).getByRole("button", { name: "Enable key" }) as HTMLButtonElement;
    await waitFor(() => expect(enable().disabled).toBe(false));
    expect(block(row)).toBeNull();
    // Enabling restores the exact key state the Test described; only the clear keeps the card gone.
    mockApi.setProviderKeyEnabled.mockResolvedValue({ provider: provider() });
    mockApi.listProviders.mockResolvedValue(list({ providers: [provider({ probe: { ...OK_PROBE } })] }));
    fireEvent.click(enable());
    await waitFor(() => expect(mockApi.setProviderKeyEnabled).toHaveBeenLastCalledWith("p1", true));
    await waitFor(() => expect((within(row).getByRole("button", { name: "Disable key" }) as HTMLButtonElement).disabled).toBe(false));
    expect(block(row)).toBeNull();
  });

  it("clears the card on a key rotation, which leaves the key state unchanged", async () => {
    testReturns(CASES[0].check);
    mockApi.putProviderKey.mockResolvedValue({ provider: provider() });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(block(row)).not.toBeNull();
    fireEvent.click(within(row).getByRole("button", { name: "Rotate key" }));
    fireEvent.change(within(row).getByLabelText("Provider key"), { target: { value: "k".repeat(24) } });
    fireEvent.click(within(row).getByRole("button", { name: "Save key" }));
    await screen.findByText("Key saved. It will not be shown again.");
    expect(block(row)).toBeNull();
  });

  // The stored lines are always the list's stored probe. The card is this Test's own result and says
  // so, so the two can differ without one passing for the other.
  it("shows another Test's stored result in the stored lines, and this Test's own lines in the card", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    // The same key was tested elsewhere with a different result: the reload carries it for the same
    // revision, key state and retirement.
    const other = { auth_result: "rejected", tool_result: "not_supported", probed_at: "2026-02-02T00:00:00Z" } as const;
    await reloadWith(row, provider({ probe: { ...other } }));
    expect(stored(row)).toMatch(/^Authentication rejected by the gatewayTool use not supported/);
    expect(lines(row).slice(0, 3)).toEqual([HEADING, "Authentication worked", "Tool use passed"]);
    expect(effortLines(row)[0]).toBe(CASES[0].text);
    // The card is not part of the stored lines.
    expect(within(row).getByTestId("probe-results").contains(block(row))).toBe(false);
    // Once the next Test starts the card is gone and only the stored result remains.
    mockApi.testProvider.mockReset();
    mockApi.testProvider.mockReturnValue(new Promise(() => {}));
    fireEvent.click(within(row).getByRole("button", { name: "Test" }));
    await waitFor(() => expect(block(row)).toBeNull());
    expect(stored(row)).toMatch(/^Authentication rejected by the gatewayTool use not supported/);
  });

  it("shows Not tested yet in the stored lines when a reload carries no stored result, and keeps the card", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    // The key was replaced in another tab: same revision, has_key and key_enabled, but the stored
    // probe belongs to the key it tested, so it is gone.
    await reloadWith(row, provider({ probe: null }));
    expect(within(row).queryByTestId("probe-results")).toBeNull();
    expect(within(row).getByText("Not tested yet.")).toBeTruthy();
    // The card is its own Test's result and says so; it does not claim to be the stored one.
    expect(lines(row).slice(0, 3)).toEqual([HEADING, "Authentication worked", "Tool use passed"]);
    expect(effortLines(row)[0]).toBe(CASES[0].text);
  });

  it("shows the stored result after every reload, and the card stays through them", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    // A key replaced elsewhere, then tested there before this page reloaded: the stored lines follow
    // each read, whatever the Test here said.
    await reloadWith(row, provider({ probe: null }));
    expect(within(row).getByText("Not tested yet.")).toBeTruthy();
    const later = { auth_result: "inconclusive", tool_result: "inconclusive", probed_at: "2026-03-03T00:00:00Z" } as const;
    await reloadWith(row, provider({ probe: { ...later } }));
    expect(stored(row)).toMatch(/^Authentication check inconclusiveTool use check inconclusive/);
    await reloadWith(row, provider({ probe: { ...OK_PROBE, tool_result: "not_supported" } }));
    expect(stored(row)).toMatch(/^Authentication workedTool use not supported by the gateway/);
    expect(lines(row).slice(0, 3)).toEqual([HEADING, "Authentication worked", "Tool use passed"]);
    expect(effortLines(row)[0]).toBe(CASES[0].text);
  });

  it("says in the card that the Test returned no authentication or tool result, and leaves the stored lines alone", async () => {
    testReturns(CASES[0].check, null);
    const earlier = { auth_result: "rejected", tool_result: "not_supported", probed_at: "2026-02-02T00:00:00Z" } as const;
    await renderCard(list({ providers: [provider({ probe: { ...earlier } })] }));
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    const all = lines(row);
    expect(all[0]).toMatch(/^Your last Test \(.+\)$/);
    expect(all.slice(1)).toEqual(["This Test returned no authentication or tool result", CASES[0].text, CAVEAT]);
    expect(stored(row)).toMatch(/^Authentication rejected by the gatewayTool use not supported/);
  });

  it("hides the card when a reload shows the provider changed elsewhere", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    // Another session edited the model map meanwhile: the reload carries a new revision.
    await reloadWith(row, provider({ current_revision: 2 }));
    await waitFor(() => expect(block(row)).toBeNull());
  });

  it("does not bring the card back after leaving the page", async () => {
    testReturns(CASES[0].check);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(block(row)).not.toBeNull();
    cleanup();
    await renderCard();
    expect(block(await screen.findByTestId("provider-p1"))).toBeNull();
  });
});

describe("Providers — create", () => {
  const form = () => screen.getByRole("form", { name: "Add a provider" });

  it("requires haiku and does not call the API", async () => {
    await renderCard(list({ providers: [] }));
    fireEvent.change(within(form()).getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.change(within(form()).getByLabelText("Base URL"), { target: { value: URL_A } });
    fireEvent.click(within(form()).getByRole("button", { name: "Add provider" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/Haiku model is required/);
    expect(mockApi.createProvider).not.toHaveBeenCalled();
  });

  it("warns for a mapped model without a context window and clears it when set", async () => {
    await renderCard(list({ providers: [] }));
    expect(screen.queryByTestId("ctx-warning-haiku")).toBeNull();
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    expect(screen.getByTestId("ctx-warning-haiku").textContent).toMatch(/smallest window configured on any model applies to all of them, and uzi assumes 200k tokens if none is configured; set the gateway model's real window/);
    fireEvent.change(within(form()).getByLabelText("Haiku context window"), { target: { value: "65536" } });
    expect(screen.queryByTestId("ctx-warning-haiku")).toBeNull();
  });

  it("warns the CLI may apply its own window for a name containing claude, with or without a window", async () => {
    await renderCard(list({ providers: [] }));
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "us.anthropic.Claude-haiku-4-5" } });
    // No window: both the 200k-assumed warning and the claude caveat show.
    expect(screen.getByTestId("ctx-warning-haiku").textContent).toMatch(/uzi assumes 200k tokens if none is configured/);
    expect(screen.getByTestId("ctx-unenforced-haiku").textContent).toMatch(
      /may apply its own window to model names it recognizes as Anthropic models.*ignoring both a configured window and uzi's 200k default \(measured at Claude Code 2\.1\.325\)/,
    );
    // With a window: the no-window warning clears, the caveat stays.
    fireEvent.change(within(form()).getByLabelText("Haiku context window"), { target: { value: "65536" } });
    expect(screen.queryByTestId("ctx-warning-haiku")).toBeNull();
    expect(screen.getByTestId("ctx-unenforced-haiku").textContent).toMatch(/may apply its own window/);
    // A non-claude name drops the caveat.
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    expect(screen.queryByTestId("ctx-unenforced-haiku")).toBeNull();
  });

  it("rejects an out-of-range context window", async () => {
    await renderCard(list({ providers: [] }));
    fireEvent.change(within(form()).getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.change(within(form()).getByLabelText("Base URL"), { target: { value: URL_A } });
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.change(within(form()).getByLabelText("Haiku context window"), { target: { value: "100" } });
    fireEvent.click(within(form()).getByRole("button", { name: "Add provider" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/context window must be/);
    expect(mockApi.createProvider).not.toHaveBeenCalled();
  });

  it("submits the allowlisted URL, auth style and model map", async () => {
    mockApi.createProvider.mockResolvedValue({ provider: provider() });
    await renderCard(list({ providers: [] }));
    fireEvent.change(within(form()).getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.change(within(form()).getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(within(form()).getByLabelText("Auth style"), { target: { value: "x_api_key" } });
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.change(within(form()).getByLabelText("Haiku context window"), { target: { value: "65536" } });
    fireEvent.click(within(form()).getByRole("button", { name: "Add provider" }));
    await waitFor(() =>
      expect(mockApi.createProvider).toHaveBeenCalledWith({
        engine: "claude",
        protocol: "anthropic_messages",
        name: "gw",
        base_url: URL_B,
        auth_style: "x_api_key",
        model_map: { haiku: { model: "gw-small", context_window: 65536 } },
      }),
    );
  });
});

describe("Providers — key", () => {
  it("sends the key, then clears the field and never echoes it", async () => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider() });
    const secret = "k".repeat(24);
    const { container } = await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Rotate key" }));
    const input = within(row).getByLabelText("Provider key") as HTMLInputElement;
    expect(input.type).toBe("password");
    fireEvent.change(input, { target: { value: secret } });
    fireEvent.click(within(row).getByRole("button", { name: "Save key" }));
    await waitFor(() => expect(mockApi.putProviderKey).toHaveBeenCalledWith("p1", secret));
    await waitFor(() => expect(within(row).queryByLabelText("Provider key")).toBeNull());
    expect(container.textContent).not.toContain(secret);
    expect(container.innerHTML).not.toContain(secret);
  });

  it("rejects a too-short key without calling the API", async () => {
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Rotate key" }));
    fireEvent.change(within(row).getByLabelText("Provider key"), { target: { value: "short" } });
    fireEvent.click(within(row).getByRole("button", { name: "Save key" }));
    expect(await within(row).findByText(/16-4096 printable ASCII/)).toBeTruthy();
    expect(mockApi.putProviderKey).not.toHaveBeenCalled();
  });
});

describe("Providers — key trimming and actions", () => {
  it("trims the pasted key before validating and sending", async () => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider() });
    const secret = "k".repeat(20);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Rotate key" }));
    fireEvent.change(within(row).getByLabelText("Provider key"), { target: { value: `  ${secret}\n` } });
    fireEvent.click(within(row).getByRole("button", { name: "Save key" }));
    await waitFor(() => expect(mockApi.putProviderKey).toHaveBeenCalledWith("p1", secret));
  });

  it("disables and enables the key", async () => {
    mockApi.setProviderKeyEnabled.mockResolvedValue({ provider: provider() });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Disable key" }));
    await waitFor(() => expect(mockApi.setProviderKeyEnabled).toHaveBeenCalledWith("p1", false));
  });

  it("enables a disabled key", async () => {
    mockApi.setProviderKeyEnabled.mockResolvedValue({ provider: provider() });
    await renderCard(list({ providers: [provider({ key_enabled: false })] }));
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Enable key" }));
    await waitFor(() => expect(mockApi.setProviderKeyEnabled).toHaveBeenCalledWith("p1", true));
  });

  it("asks before deleting the key, and Cancel deletes nothing", async () => {
    mockApi.deleteProviderKey.mockResolvedValue(null);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Delete key" }));
    expect(mockApi.deleteProviderKey).not.toHaveBeenCalled();
    fireEvent.click(within(row).getByRole("button", { name: "Cancel" }));
    expect(mockApi.deleteProviderKey).not.toHaveBeenCalled();
    fireEvent.click(within(row).getByRole("button", { name: "Delete key" }));
    fireEvent.click(within(row).getByRole("button", { name: "Confirm delete key" }));
    await waitFor(() => expect(mockApi.deleteProviderKey).toHaveBeenCalledWith("p1"));
  });

  it("retires a provider", async () => {
    mockApi.retireProvider.mockResolvedValue({ provider: provider({ retired: true }) });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Retire" }));
    await waitFor(() => expect(mockApi.retireProvider).toHaveBeenCalledWith("p1"));
  });

  it("tells the user to delete (not retire) at the provider limit", async () => {
    mockApi.createProvider.mockRejectedValue(apiError(409, "provider_limit_reached"));
    await renderCard(list({ providers: [] }));
    const f = screen.getByRole("form", { name: "Add a provider" });
    fireEvent.change(within(f).getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.change(within(f).getByLabelText("Base URL"), { target: { value: URL_A } });
    fireEvent.change(within(f).getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.click(within(f).getByRole("button", { name: "Add provider" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/Delete one first\./);
  });
});

// PRD #4322 D38: a key save or Test can answer key_shape_warning when up-to-date workers would
// refuse cross-checks with that key. The row shows fixed copy for the two known values, nothing
// for any other value, and drops the advisory on its next action.
describe("Providers — cross-check key-shape advisory (PRD #4322 D38)", () => {
  const TEXT = {
    structural_character:
      "Up-to-date workers refuse cross-checks on team-gateway with this key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one without those characters.",
    number_only:
      "Up-to-date workers refuse cross-checks on team-gateway with this key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one that also has other characters.",
  } as const;
  const VALUES = ["structural_character", "number_only"] as const;
  const OK_PROBE = { auth_result: "ok", tool_result: "passed", probed_at: "2026-01-01T00:00:00Z" } as const;
  const warning = (row: HTMLElement) => within(row).queryByTestId("key-shape-warning-p1");
  // Every row control is disabled while an action (and its list reload) runs.
  const idle = (row: HTMLElement) =>
    waitFor(() => expect((within(row).getByRole("button", { name: /^(Rotate|Set) key$/ }) as HTMLButtonElement).disabled).toBe(false));

  async function saveKey(row: HTMLElement) {
    const calls = mockApi.putProviderKey.mock.calls.length;
    fireEvent.click(within(row).getByRole("button", { name: /^(Rotate|Set) key$/ }));
    fireEvent.change(within(row).getByLabelText("Provider key"), { target: { value: "k".repeat(24) } });
    fireEvent.click(within(row).getByRole("button", { name: "Save key" }));
    await waitFor(() => expect(mockApi.putProviderKey).toHaveBeenCalledTimes(calls + 1));
    await idle(row);
  }
  async function runTest(row: HTMLElement) {
    const calls = mockApi.testProvider.mock.calls.length;
    fireEvent.click(within(row).getByRole("button", { name: "Test" }));
    await waitFor(() => expect(mockApi.testProvider).toHaveBeenCalledTimes(calls + 1));
    await screen.findByText("Test finished.");
    await idle(row);
  }

  it.each(VALUES)("shows the fixed %s copy after a key save, outside the closed key form", async (value) => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider(), key_shape_warning: value });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    expect(warning(row)).toBeNull();
    await saveKey(row);
    expect(within(row).queryByLabelText("Provider key")).toBeNull();
    expect(warning(row)?.textContent).toBe(TEXT[value]);
    expect(within(warning(row)!).getByRole("status").textContent).toBe(TEXT[value]);
  });

  it.each(VALUES)("shows the fixed %s copy after a Test, beside the new result", async (value) => {
    mockApi.testProvider.mockResolvedValue({ effort_check: null, probe: OK_PROBE, key_shape_warning: value });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(within(row).getByTestId("probe-results").textContent).toMatch(/Authentication worked/);
    expect(warning(row)?.textContent).toBe(TEXT[value]);
  });

  it("shows nothing when the save and Test answers carry no advisory", async () => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider() });
    mockApi.testProvider.mockResolvedValue({ effort_check: null, probe: OK_PROBE });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await saveKey(row);
    expect(warning(row)).toBeNull();
    await runTest(row);
    expect(warning(row)).toBeNull();
    expect(row.textContent).not.toMatch(/refuse cross-checks/);
  });

  it("renders nothing for an unknown value, and the raw value reaches neither the page, the URL nor storage", async () => {
    const unknown = "x-unknown" as never;
    mockApi.putProviderKey.mockResolvedValue({ provider: provider(), key_shape_warning: unknown });
    mockApi.testProvider.mockResolvedValue({ effort_check: null, probe: OK_PROBE, key_shape_warning: unknown });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await saveKey(row);
    expect(await screen.findByText("Key saved. It will not be shown again.")).toBeTruthy();
    expect(warning(row)).toBeNull();
    await runTest(row);
    expect(warning(row)).toBeNull();
    expect(row.textContent).not.toMatch(/refuse cross-checks/);
    expect(document.body.innerHTML).not.toContain("x-unknown");
    expect(window.location.href).not.toContain("x-unknown");
    for (const store of [window.localStorage, window.sessionStorage]) {
      for (let i = 0; i < store.length; i++) expect(store.getItem(store.key(i)!) ?? "").not.toContain("x-unknown");
    }
  });

  it("names the provider without format characters", async () => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider(), key_shape_warning: "structural_character" });
    await renderCard(list({ providers: [provider({ name: "team‮-gateway" })] }));
    const row = await screen.findByTestId("provider-p1");
    await saveKey(row);
    expect(warning(row)?.textContent).toBe(TEXT.structural_character);
  });

  it("keeps the advisory through the list reload that follows the save", async () => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider(), key_shape_warning: "number_only" });
    await renderCard(list({ providers: [provider({ has_key: false, key_enabled: false })] }));
    const row = await screen.findByTestId("provider-p1");
    expect(within(row).getByText("No key")).toBeTruthy();
    // The reload after the save reads the key as set: its badge proves the reload landed.
    mockApi.listProviders.mockResolvedValue(list());
    await saveKey(row);
    await within(row).findByText("Key enabled");
    expect(mockApi.listProviders).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("provider-p1")).toBe(row);
    expect(warning(row)?.textContent).toBe(TEXT.number_only);
  });

  it("keeps the stored result when a Test answers a null probe, and still shows its advisory", async () => {
    const stored = { auth_result: "rejected", tool_result: "not_run", probed_at: "2026-01-01T00:00:00Z" } as const;
    mockApi.testProvider.mockResolvedValue({ effort_check: null, probe: null, key_shape_warning: "structural_character" });
    await renderCard(list({ providers: [provider({ probe: stored })] }));
    const row = await screen.findByTestId("provider-p1");
    await runTest(row);
    expect(within(row).getByTestId("probe-results").textContent).toMatch(/Authentication rejected by the gateway/);
    expect(warning(row)?.textContent).toBe(TEXT.structural_character);
  });

  const LATER_ACTIONS: { name: string; act: (row: HTMLElement) => Promise<void> }[] = [
    {
      name: "a key delete",
      act: async (row) => {
        mockApi.deleteProviderKey.mockResolvedValue(null);
        fireEvent.click(within(row).getByRole("button", { name: "Delete key" }));
        fireEvent.click(within(row).getByRole("button", { name: "Confirm delete key" }));
        await waitFor(() => expect(mockApi.deleteProviderKey).toHaveBeenCalledWith("p1"));
        await screen.findByText("Key deleted.");
      },
    },
    {
      name: "a key disable",
      act: async (row) => {
        mockApi.setProviderKeyEnabled.mockResolvedValue({ provider: provider({ key_enabled: false }) });
        fireEvent.click(within(row).getByRole("button", { name: "Disable key" }));
        await waitFor(() => expect(mockApi.setProviderKeyEnabled).toHaveBeenCalledWith("p1", false));
        await screen.findByText("Key disabled.");
      },
    },
    {
      name: "a save without an advisory",
      act: async (row) => {
        mockApi.putProviderKey.mockResolvedValue({ provider: provider() });
        await saveKey(row);
        await screen.findByText("Key saved. It will not be shown again.");
      },
    },
  ];

  it.each(LATER_ACTIONS)("clears the advisory after $name", async ({ act }) => {
    mockApi.putProviderKey.mockResolvedValue({ provider: provider(), key_shape_warning: "structural_character" });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await saveKey(row);
    expect(warning(row)?.textContent).toBe(TEXT.structural_character);
    await act(row);
    await idle(row);
    expect(warning(row)).toBeNull();
  });
});

describe("Providers — edit", () => {
  const openEdit = async () => {
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Edit name and models" }));
    return row;
  };

  it("a rename sends only the name", async () => {
    mockApi.patchProvider.mockResolvedValue({ provider: provider() });
    await renderCard();
    const row = await openEdit();
    fireEvent.change(within(row).getByLabelText("Provider name"), { target: { value: "  renamed " } });
    fireEvent.click(within(row).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.patchProvider).toHaveBeenCalledTimes(1));
    expect(mockApi.patchProvider.mock.calls[0]).toEqual(["p1", { name: "renamed" }]);
  });

  it("a model change sends only the model map", async () => {
    mockApi.patchProvider.mockResolvedValue({ provider: provider() });
    await renderCard();
    const row = await openEdit();
    fireEvent.change(within(row).getByLabelText("Haiku context window"), { target: { value: "65536" } });
    fireEvent.click(within(row).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.patchProvider).toHaveBeenCalledTimes(1));
    expect(mockApi.patchProvider.mock.calls[0]).toEqual([
      "p1",
      { model_map: { haiku: { model: "gw-small", context_window: 65536 }, sonnet: { model: "gw-large" } } },
    ]);
  });

  it("makes no request when nothing changed", async () => {
    await renderCard();
    const row = await openEdit();
    fireEvent.click(within(row).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(within(row).queryByRole("button", { name: "Save changes" })).toBeNull());
    expect(mockApi.patchProvider).not.toHaveBeenCalled();
  });

  it("endpoint edit sends the chosen URL and auth style", async () => {
    mockApi.patchProviderEndpoint.mockResolvedValue({ provider: provider() });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Edit endpoint" }));
    fireEvent.change(within(row).getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(within(row).getByLabelText("Auth style"), { target: { value: "x_api_key" } });
    fireEvent.click(within(row).getByRole("button", { name: "Save endpoint" }));
    await waitFor(() =>
      expect(mockApi.patchProviderEndpoint).toHaveBeenCalledWith("p1", { base_url: URL_B, auth_style: "x_api_key" }),
    );
  });
});

describe("Providers — delete", () => {
  it("asks for confirmation, then shows a clear message on 409 provider_in_use_as_source", async () => {
    mockApi.deleteProvider.mockRejectedValue(apiError(409, "provider_in_use_as_source"));
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    fireEvent.click(within(row).getByRole("button", { name: "Delete" }));
    expect(mockApi.deleteProvider).not.toHaveBeenCalled();
    fireEvent.click(within(row).getByRole("button", { name: "Confirm delete" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/still in use as a model source/);
  });
});

describe("Providers — Claude source (PRD #4320 M7)", () => {
  const USE = { name: "Use as Claude source" };

  it("shows Anthropic as the current source and the redirect warning by default", async () => {
    await renderCard();
    const box = await screen.findByTestId("claude-source");
    expect(box.textContent).toMatch(/Current Claude source: Anthropic/);
    expect(box.textContent).toMatch(/Use only a gateway you trust not to redirect/);
    expect(box.textContent).toMatch(/your key to another path on the same host/);
    expect(box.textContent).toMatch(/Bearer auth limits this/);
    expect(box.textContent).not.toMatch(/Only allowlist gateways/);
    expect(box.textContent).not.toMatch(/Bearer auth is safer/);
    expect(box.textContent).not.toMatch(/wait in the queue until workers support providers/);
  });

  it("selects a provider, then reloads and shows it as the source with Stop using", async () => {
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: "p1" });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1" } } as never);
    fireEvent.click(within(row).getByRole("button", USE));
    await waitFor(() => expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith("p1"));
    await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toMatch(/Current Claude source: team-gateway/));
    expect(within(row).getByText("Claude source")).toBeTruthy();
    expect(within(row).queryByRole("button", USE)).toBeNull();
  });

  it("shows the PUT response's source even when the settings reload fails", async () => {
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: "p1" });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    mockApi.getMySettings.mockRejectedValue(new Error("boom"));
    fireEvent.click(within(row).getByRole("button", USE));
    await waitFor(() => expect(mockApi.getMySettings).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toMatch(/Current Claude source: team-gateway/));
    expect(within(row).getByText("Claude source")).toBeTruthy();
  });

  it("disables Delete on the current Claude source and says why", async () => {
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1" } } as never);
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await waitFor(() => expect(screen.getByTestId("delete-blocked-p1").textContent).toMatch(/Stop using it before you delete it/));
    const del = within(row).getByRole("button", { name: "Delete" }) as HTMLButtonElement;
    expect(del.disabled).toBe(true);
    expect(del.title).toMatch(/Stop using it before you delete it/);
  });

  it("Stop using reverts to Anthropic", async () => {
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1" } } as never);
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: null });
    await renderCard();
    const row = await screen.findByTestId("provider-p1");
    await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toMatch(/team-gateway/));
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null } } as never);
    fireEvent.click(within(row).getByRole("button", { name: "Stop using Claude source" }));
    await waitFor(() => expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith(null));
    await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toMatch(/Anthropic/));
  });

  it.each([
    ["retired", { retired: true }, /retired provider cannot be your model source/],
    ["keyless", { has_key: false, key_enabled: false }, /Set a key before using/],
    ["key disabled", { key_enabled: false }, /Enable the key before using/],
  ])("disables Use as Claude source for a %s provider and says why", async (_n, over, reason) => {
    await renderCard(list({ providers: [provider(over)] }));
    const row = await screen.findByTestId("provider-p1");
    const btn = within(row).getByRole("button", USE) as HTMLButtonElement;
    expect(btn.disabled).toBe(true);
    expect(btn.title).toMatch(reason);
    expect(screen.getByTestId("source-blocked-p1").textContent).toMatch(reason);
  });

  it("offers no source controls when the feature is off and Anthropic is selected", async () => {
    await renderCard(list({ enabled: false, allowed_base_urls: [], providers: [] }));
    expect(screen.queryByTestId("claude-source")).toBeNull();
    expect(screen.queryByRole("button", USE)).toBeNull();
  });

  it("can stop using a selected source while the feature is off", async () => {
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1" } } as never);
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: null });
    await renderCard(list({ enabled: false, allowed_base_urls: [], providers: [] }));
    const stop = await screen.findByRole("button", { name: "Stop using Claude source" });
    // A failed refresh must not hide the successful clear returned by the PUT.
    mockApi.getMySettings.mockRejectedValue(new Error("refresh unavailable"));
    fireEvent.click(stop);
    await waitFor(() => expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith(null));
    expect(await screen.findByText("Claude runs use the native source again.")).toBeTruthy();
    await waitFor(() => expect(screen.queryByRole("button", { name: "Stop using Claude source" })).toBeNull());
    expect(screen.queryByRole("button", USE)).toBeNull();
    expect(screen.queryByRole("button", { name: "Add provider" })).toBeNull();
  });

  it("keeps the feature-off clear control available when clearing fails", async () => {
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1" } } as never);
    mockApi.setClaudeProviderSource.mockRejectedValue(new Error("clear unavailable"));
    await renderCard(list({ enabled: false, allowed_base_urls: [], providers: [] }));
    fireEvent.click(await screen.findByRole("button", { name: "Stop using Claude source" }));
    expect(await screen.findByRole("alert")).toBeTruthy();
    const retry = screen.getByRole("button", { name: "Stop using Claude source" }) as HTMLButtonElement;
    await waitFor(() => expect(retry.disabled).toBe(false));
    expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith(null);
  });

  it("surfaces a provider_source_unusable refusal", async () => {
    mockApi.setClaudeProviderSource.mockRejectedValue(apiError(409, "provider_source_unusable"));
    await renderCard();
    fireEvent.click(within(await screen.findByTestId("provider-p1")).getByRole("button", USE));
    expect((await screen.findByRole("alert")).textContent).toMatch(/cannot be your model source/);
  });

  it("still renders the list when the settings read fails", async () => {
    mockApi.getMySettings.mockRejectedValue(new Error("boom"));
    await renderCard();
    expect(await screen.findByTestId("provider-p1")).toBeTruthy();
    expect(screen.getByTestId("claude-source").textContent).toMatch(/unknown/);
  });
});


it("creates all nine Codex mappings and resets incompatible engine drafts", async () => {
  await renderCard(list({ providers: [] }));
  const f = within(screen.getByRole("form", { name: "Add a provider" }));
  fireEvent.change(f.getByLabelText("Haiku model (required)"), { target: { value: "old" } });
  fireEvent.change(f.getByLabelText("Auth style"), { target: { value: "x_api_key" } });
  fireEvent.change(f.getByLabelText("Engine"), { target: { value: "codex" } });
  expect(f.queryByLabelText("Haiku model (required)")).toBeNull();
  expect((f.getByLabelText("Auth style") as HTMLSelectElement).options.length).toBe(1);
  fireEvent.change(f.getByLabelText("Provider name"), { target: { value: "code" } });
  fireEvent.change(f.getByLabelText("Base URL"), { target: { value: URL_A } });
  fireEvent.click(f.getByRole("button", { name: "Add provider" }));
  expect((await screen.findByRole("alert")).textContent).toContain("Default model is required");
  const map: Record<string, { model: string; context_window: number }> = {};
  for (const [role, label] of [["default", "Default"], ...["gpt-6-astra", "gpt-5.6-sol", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra", "gpt-6-luna"].map(r => [r, r])]) {
    fireEvent.change(f.getByLabelText(label + " model" + (role === "default" ? " (required)" : "")), { target: { value: "gw-" + role } });
    if (role === "default") expect(screen.getByTestId("ctx-warning-default").textContent).toContain("runtime fallback");
    fireEvent.change(f.getByLabelText(label + " context window"), { target: { value: "32768" } });
    map[role] = { model: "gw-" + role, context_window: 32768 };
  }
  fireEvent.click(f.getByRole("button", { name: "Add provider" }));
  await waitFor(() => expect(mockApi.createProvider).toHaveBeenCalledWith({ engine: "codex", protocol: "openai_responses", name: "code", base_url: URL_A, auth_style: "bearer", model_map: map }));
});

it("edits Codex maps without changing engine and selects only the Codex source", async () => {
  const code = provider({ id: "code", name: "code", engine: "codex", protocol: "openai_responses", model_map: { default: { model: "gw", context_window: 32768 }, "gpt-6-luna": { model: "moon", context_window: 65536 }, "gpt-6.2-sol": { model: "sun", context_window: 100000 }, "gpt-6.2-astra": { model: "star", context_window: 200000 } } });
  mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1", codex_provider_id: null } } as never);
  mockApi.setCodexProviderSource.mockResolvedValue({ codex_provider_id: "code" });
  await renderCard(list({ providers: [provider(), code] }));
  const row = within(await screen.findByTestId("provider-code"));
  fireEvent.click(row.getByRole("button", { name: "Edit name and models" }));
  expect(row.queryByLabelText("Engine")).toBeNull();
  expect((row.getByLabelText("gpt-6-luna context window") as HTMLInputElement).value).toBe("65536");
  for (const [slot, context] of [["gpt-6.2-sol", "100000"], ["gpt-6.2-astra", "200000"]]) {
    expect((row.getByLabelText(slot + " context window") as HTMLInputElement).value).toBe(context);
  }
  fireEvent.change(row.getByLabelText("Default context window"), { target: { value: "8192" } });
  fireEvent.click(row.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(mockApi.patchProvider).toHaveBeenCalledWith("code", { model_map: { default: { model: "gw", context_window: 8192 }, "gpt-6-luna": { model: "moon", context_window: 65536 }, "gpt-6.2-sol": { model: "sun", context_window: 100000 }, "gpt-6.2-astra": { model: "star", context_window: 200000 } } }));
  mockApi.getMySettings.mockRejectedValue(new Error("advisory unavailable"));
  fireEvent.click(row.getByRole("button", { name: "Use as Codex source" }));
  await waitFor(() => expect(mockApi.setCodexProviderSource).toHaveBeenCalledWith("code"));
  await waitFor(() => expect(screen.getByTestId("codex-source").textContent).toContain("code"));
  expect(screen.getByTestId("claude-source").textContent).toContain("team-gateway");
  expect((row.getByRole("button", { name: "Delete" }) as HTMLButtonElement).disabled).toBe(true);
});

it("clears each feature-off source independently", async () => {
  mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "p1", codex_provider_id: "c1" } } as never);
  mockApi.setCodexProviderSource.mockResolvedValue({ codex_provider_id: null });
  await renderCard(list({ enabled: false }));
  const stop = await screen.findByRole("button", { name: "Stop using Codex source" });
  mockApi.getMySettings.mockRejectedValue(new Error("advisory unavailable"));
  fireEvent.click(stop);
  await waitFor(() => expect(screen.queryByRole("button", { name: "Stop using Codex source" })).toBeNull());
  expect(screen.getByRole("button", { name: "Stop using Claude source" })).toBeTruthy();
});

// PRD #4324: an admin-shared definition (credential_mode "per_user_key") in the user's list.
describe("Providers — admin-shared definitions (PRD #4324)", () => {
  const shared = (over: Partial<ProviderDTO> = {}) =>
    provider({ id: "s1", name: "platform-gateway", credential_mode: "per_user_key", base_url: URL_B, ...over });
  const OWNER_ACTIONS = ["Edit name and models", "Edit endpoint", "Retire", "Delete"];

  it("badges a shared row and offers only key actions, Test and select", async () => {
    await renderCard(list({ providers: [provider(), shared()] }));
    const row = within(await screen.findByTestId("provider-s1"));
    expect(row.getByText("Managed by your admin")).toBeTruthy();
    for (const name of OWNER_ACTIONS) expect(row.queryByRole("button", { name })).toBeNull();
    for (const name of ["Rotate key", "Disable key", "Delete key", "Test", "Use as Claude source"]) {
      expect(row.getByRole("button", { name })).toBeTruthy();
    }
    expect(row.getByText("(fixed by your admin)")).toBeTruthy();
    expect(row.getByText("Latest test of your key")).toBeTruthy();
    // The personal row beside it keeps every owner action and carries no badge.
    const own = within(screen.getByTestId("provider-p1"));
    expect(own.queryByText("Managed by your admin")).toBeNull();
    for (const name of OWNER_ACTIONS) expect(own.getByRole("button", { name })).toBeTruthy();
  });

  it("shows the custody disclosure before a key is attached, then saves only the key", async () => {
    mockApi.putProviderKey.mockResolvedValue({ provider: shared({ has_key: true }) });
    await renderCard(list({ providers: [shared({ has_key: false, key_enabled: false })] }));
    const row = within(await screen.findByTestId("provider-s1"));
    expect(row.queryByTestId("shared-disclosure-s1")).toBeNull();
    fireEvent.click(row.getByRole("button", { name: "Set key" }));
    const box = row.getByRole("region", { name: "Before you attach your key" });
    const text = box.textContent ?? "";
    expect(text).toContain("your key is sent as Authorization: Bearer");
    expect(text).toContain(URL_B);
    expect(text).toMatch(/fixed when your admin created this definition\. Your admin cannot repoint your key to a different gateway\./);
    // No absolute promise: the gateway itself can still redirect (the line below says so).
    expect(text).not.toMatch(/never moved/);
    expect(text).toMatch(/Your key is personal and in your own custody/);
    expect(text).toMatch(/your admin cannot see it/);
    expect(text).toMatch(/Your key is sent to that endpoint on every request\. If the gateway redirects/);
    expect(text).toMatch(/Model map: your admin chooses which gateway model serves each uzi model/);
    // PRD #4324 trust decision: the admin's map decides what the user's own key pays for.
    expect(text).toMatch(/decides which model and context window your own key pays for on your next fresh run\. An admin edit changes that/);
    // The key input is described by the disclosure it sits under.
    const keyInput = row.getByLabelText("Provider key");
    const keyDesc = document.getElementById(keyInput.getAttribute("aria-describedby") ?? "");
    expect(keyDesc && box.contains(keyDesc) && !keyDesc.hasAttribute("aria-label")).toBe(true);
    expect(keyDesc?.textContent).toMatch(/your admin\s+cannot see it/);
    expect(row.queryByTestId("shared-disclosure-xapikey-s1")).toBeNull();
    fireEvent.change(row.getByLabelText("Provider key"), { target: { value: "k".repeat(24) } });
    fireEvent.click(row.getByRole("button", { name: "Save key" }));
    await waitFor(() => expect(mockApi.putProviderKey).toHaveBeenCalledWith("s1", "k".repeat(24)));
    expect(mockApi.patchProvider).not.toHaveBeenCalled();
    expect(mockApi.patchProviderEndpoint).not.toHaveBeenCalled();
  });

  it("adds the cross-host line for an x-api-key definition", async () => {
    await renderCard(list({ providers: [shared({ auth_style: "x_api_key", has_key: false, key_enabled: false })] }));
    const row = within(await screen.findByTestId("provider-s1"));
    fireEvent.click(row.getByRole("button", { name: "Set key" }));
    const box = row.getByRole("region", { name: "Before you attach your key" });
    expect(box.textContent).toContain("your key is sent as x-api-key");
    expect(row.getByTestId("shared-disclosure-xapikey-s1").textContent).toBe(
      "With x-api-key auth, a redirect can also forward the key itself to another host. Bearer auth limits this.",
    );
  });

  it("selects only after the disclosure is confirmed, and names the source as admin-managed", async () => {
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: "s1" });
    await renderCard(list({ providers: [shared({ auth_style: "x_api_key" })] }));
    const row = within(await screen.findByTestId("provider-s1"));
    const use = row.getByRole("button", { name: "Use as Claude source" });
    fireEvent.click(use);
    expect(mockApi.setClaudeProviderSource).not.toHaveBeenCalled();
    expect(use.getAttribute("aria-expanded")).toBe("true");
    const box = row.getByRole("region", { name: "Before you use this provider" });
    expect(box.textContent).toMatch(/your admin cannot see it/);
    expect(box.textContent).toMatch(/your own key pays for on your next fresh run/);
    expect(box.textContent).not.toMatch(/never moved/);
    expect(row.getByTestId("shared-disclosure-xapikey-s1")).toBeTruthy();
    // Focus lands on the disclosure, so the next Tab reaches Confirm rather than Rotate/Disable/Delete/Test.
    expect(document.activeElement).toBe(box);
    expect(box.getAttribute("tabindex")).toBe("-1");
    const confirm = row.getByRole("button", { name: "Confirm and use as Claude source" });
    const confirmDesc = document.getElementById(confirm.getAttribute("aria-describedby") ?? "");
    expect(confirmDesc && box.contains(confirmDesc) && !confirmDesc.hasAttribute("aria-label")).toBe(true);
    expect(confirmDesc?.textContent).toMatch(/your admin\s+cannot see it/);
    const focusable = Array.from(document.querySelectorAll<HTMLElement>("button:not(:disabled), input, select, textarea"));
    const after = focusable.filter((el) => box.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING);
    expect(after[0]).toBe(confirm);
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "s1" } } as never);
    fireEvent.click(row.getByRole("button", { name: "Confirm and use as Claude source" }));
    await waitFor(() => expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith("s1"));
    await waitFor(() =>
      expect(screen.getByTestId("claude-source").textContent).toMatch(/Current Claude source: platform-gateway \(managed by your admin\)/),
    );
    expect(row.queryByRole("region", { name: "Before you use this provider" })).toBeNull();
    // Clearing a selected shared source works like a personal one; there is still no Delete.
    expect(row.getByRole("button", { name: "Stop using Claude source" })).toBeTruthy();
    expect(row.queryByRole("button", { name: "Delete" })).toBeNull();
  });

  // Issue #4633: a shared Codex definition sits in the Codex picker with Codex redirect wording.
  it("discloses Codex redirect behaviour for a shared Codex definition, then selects it as the Codex source", async () => {
    const codex = shared({ engine: "codex", protocol: "openai_responses", auth_style: "bearer", model_map: { default: { model: "gw-code" } } });
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null, codex_provider_id: null } } as never);
    mockApi.setCodexProviderSource.mockResolvedValue({ codex_provider_id: "s1" });
    await renderCard(list({ providers: [codex] }));
    const row = within(await screen.findByTestId("provider-s1"));
    expect(row.queryByRole("button", { name: "Use as Claude source" })).toBeNull();
    fireEvent.click(row.getByRole("button", { name: "Use as Codex source" }));
    expect(mockApi.setCodexProviderSource).not.toHaveBeenCalled();
    const box = row.getByRole("region", { name: "Before you use this provider" });
    const redirect = row.getByTestId("shared-disclosure-redirect-s1").textContent ?? "";
    expect(redirect).toMatch(/Codex runtime redirects may forward request bodies and\s+authentication headers/);
    expect(redirect).not.toMatch(/another path on the same host/);
    expect(row.queryByTestId("shared-disclosure-xapikey-s1")).toBeNull();
    expect(box.textContent).toContain("your key is sent as Authorization: Bearer");
    expect(document.activeElement).toBe(box);
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null, codex_provider_id: "s1" } } as never);
    fireEvent.click(row.getByRole("button", { name: "Confirm and use as Codex source" }));
    await waitFor(() => expect(mockApi.setCodexProviderSource).toHaveBeenCalledWith("s1"));
    expect(mockApi.setClaudeProviderSource).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(screen.getByTestId("codex-source").textContent).toMatch(/Current Codex source: platform-gateway \(managed by your admin\)/),
    );
  });

  it("cancelling the select disclosure selects nothing", async () => {
    await renderCard(list({ providers: [shared()] }));
    const row = within(await screen.findByTestId("provider-s1"));
    fireEvent.click(row.getByRole("button", { name: "Use as Claude source" }));
    fireEvent.click(row.getByRole("button", { name: "Cancel" }));
    expect(row.queryByRole("region", { name: "Before you use this provider" })).toBeNull();
    expect(mockApi.setClaudeProviderSource).not.toHaveBeenCalled();
  });

  it("keeps disable and delete key on a retired shared definition, but no rotate, select or owner action", async () => {
    await renderCard(list({ providers: [shared({ retired: true })] }));
    const row = within(await screen.findByTestId("provider-s1"));
    expect(row.getByRole("button", { name: "Disable key" })).toBeTruthy();
    expect(row.getByRole("button", { name: "Delete key" })).toBeTruthy();
    expect(row.queryByRole("button", { name: "Rotate key" })).toBeNull();
    for (const name of OWNER_ACTIONS) expect(row.queryByRole("button", { name })).toBeNull();
    expect((row.getByRole("button", { name: "Use as Claude source" }) as HTMLButtonElement).disabled).toBe(true);
    expect((row.getByRole("button", { name: "Test" }) as HTMLButtonElement).disabled).toBe(true);
    expect(row.getByTestId("shared-note-s1").textContent).toMatch(/Your admin retired this definition/);
  });

  // PRD #4324 L117: retirement does not clear a source or fall back; the selection stays,
  // unusable, and the user clears it explicitly.
  it("keeps a retired shared definition that is the current source as the source, unusable, with only Stop using", async () => {
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "s1" } } as never);
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: null });
    await renderCard(list({ providers: [shared({ retired: true })] }));
    await waitFor(() =>
      expect(screen.getByTestId("claude-source").textContent).toMatch(
        /Current Claude source: platform-gateway \(managed by your admin\), retired: new runs cannot use it/,
      ),
    );
    const row = within(screen.getByTestId("provider-s1"));
    expect(row.getByText("Claude source")).toBeTruthy();
    expect(row.getByText("Retired")).toBeTruthy();
    expect(row.queryByRole("button", { name: "Use as Claude source" })).toBeNull();
    expect(row.queryByRole("button", { name: /Confirm and use/ })).toBeNull();
    expect(row.getByTestId("shared-note-s1").textContent).toMatch(
      /still your Claude source, so new runs cannot start on it\. Stop using it or choose another source/,
    );
    const stop = row.getByRole("button", { name: "Stop using Claude source" }) as HTMLButtonElement;
    expect(stop.disabled).toBe(false);
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null } } as never);
    fireEvent.click(stop);
    await waitFor(() => expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith(null));
    await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toMatch(/Current Claude source: Anthropic/));
  });
});

// PRD #4540 R7: an organization-funded definition (credential_mode "operator_key") in a granted
// recipient's list. has_key / key_enabled project the ORGANIZATION key; probe is always null.
describe("Providers — organization-funded definitions (PRD #4540 R7)", () => {
  const org = (over: Partial<ProviderDTO> = {}) =>
    provider({ id: "o1", name: "org-gateway", credential_mode: "operator_key", base_url: URL_B, ...over });
  const KEY_AND_OWNER_ACTIONS = [
    "Set key", "Rotate key", "Disable key", "Enable key", "Delete key", "Test",
    "Edit name and models", "Edit endpoint", "Retire", "Delete",
  ];
  const USE = { name: "Use as Claude source" };

  it("badges the row, says the organization provides the key, and offers no key action or Test", async () => {
    await renderCard(list({ providers: [org()] }));
    const row = within(await screen.findByTestId("provider-o1"));
    expect(row.getByText("Organization key")).toBeTruthy();
    expect(row.queryByText("Managed by your admin")).toBeNull();
    expect(row.getByTestId("operator-note-o1").textContent).toBe("Managed by your admin; your organization provides the key.");
    for (const name of KEY_AND_OWNER_ACTIONS) expect(row.queryByRole("button", { name })).toBeNull();
    expect(row.queryByText("Latest test")).toBeNull();
    expect(row.queryByText("Not tested yet.")).toBeNull();
    expect(row.queryByText(/Testing needs a key/)).toBeNull();
    expect(row.queryByText("Key enabled")).toBeNull();
    expect(row.getByText("(fixed by your admin)")).toBeTruthy();
  });

  it("selects a usable organization-funded definition directly, with no disclosure, and names it as organization-funded", async () => {
    mockApi.setClaudeProviderSource.mockResolvedValue({ claude_provider_id: "o1" });
    await renderCard(list({ providers: [org()] }));
    const row = within(await screen.findByTestId("provider-o1"));
    const use = row.getByRole("button", USE) as HTMLButtonElement;
    expect(use.disabled).toBe(false);
    expect(row.queryByTestId("source-blocked-o1")).toBeNull();
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "o1" } } as never);
    fireEvent.click(use);
    expect(row.queryByRole("region", { name: "Before you use this provider" })).toBeNull();
    await waitFor(() => expect(mockApi.setClaudeProviderSource).toHaveBeenCalledWith("o1"));
    await waitFor(() => expect(screen.getByTestId("claude-source").textContent).toMatch(/Current Claude source: org-gateway \(organization key\)/));
    expect(row.getByRole("button", { name: "Stop using Claude source" })).toBeTruthy();
  });

  it.each([
    ["keyless", { has_key: false, key_enabled: false }, "No organization key", /Your organization has no key for this provider yet\. Ask an admin to add one\./],
    ["key disabled", { key_enabled: false }, "Organization key disabled", /Your organization's key for this provider is disabled\. Ask an admin to enable it\./],
    ["retired", { retired: true }, "Retired", /Your admin retired this provider, so it cannot be your model source\. Ask an admin/],
  ])("shows a %s organization-funded definition but blocks it with ask-an-admin copy", async (_n, over, badge, reason) => {
    await renderCard(list({ providers: [org(over)] }));
    const row = within(await screen.findByTestId("provider-o1"));
    expect(row.getByText(badge)).toBeTruthy();
    const use = row.getByRole("button", USE) as HTMLButtonElement;
    expect(use.disabled).toBe(true);
    expect(use.title).toMatch(reason);
    const blocked = row.getByTestId("source-blocked-o1").textContent ?? "";
    expect(blocked).toMatch(reason);
    expect(blocked).not.toMatch(/Set a key/);
    expect(use.title).not.toMatch(/Set a key/);
    for (const name of KEY_AND_OWNER_ACTIONS) expect(row.queryByRole("button", { name })).toBeNull();
  });

  it("keeps a selected organization-funded definition whose key was disabled as the source, says why, and allows Stop using", async () => {
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: "o1" } } as never);
    await renderCard(list({ providers: [org({ key_enabled: false })] }));
    const row = within(await screen.findByTestId("provider-o1"));
    await waitFor(() => expect(row.getByText("Claude source")).toBeTruthy());
    expect(row.getByTestId("source-blocked-o1").textContent).toMatch(/Ask an admin to enable it/);
    expect(row.getByRole("button", { name: "Stop using Claude source" })).toBeTruthy();
    expect(screen.queryByTestId("claude-source-missing")).toBeNull();
  });

  it("explains a provider_key_managed_by_organization refusal", async () => {
    mockApi.setClaudeProviderSource.mockRejectedValue(apiError(409, "provider_key_managed_by_organization"));
    await renderCard(list({ providers: [org()] }));
    fireEvent.click(within(await screen.findByTestId("provider-o1")).getByRole("button", USE));
    expect((await screen.findByRole("alert")).textContent).toBe("Your organization manages this provider's key. Ask an admin to change it.");
  });

  it("keeps personal and Codex rows unchanged beside an organization-funded one", async () => {
    const code = provider({ id: "cx", name: "code", engine: "codex", protocol: "openai_responses", model_map: { default: { model: "gw" } }, has_key: false, key_enabled: false });
    await renderCard(list({ providers: [provider(), org(), code] }));
    const own = within(await screen.findByTestId("provider-p1"));
    for (const name of ["Rotate key", "Disable key", "Delete key", "Test", "Edit name and models", "Delete"]) expect(own.getByRole("button", { name })).toBeTruthy();
    const cx = within(screen.getByTestId("provider-cx"));
    expect(cx.getByRole("button", { name: "Set key" })).toBeTruthy();
    expect(cx.getByTestId("source-blocked-cx").textContent).toBe("Set a key before using this provider.");
    expect(cx.queryByText("Organization key")).toBeNull();
  });

  // PRD #5028 M2: a granted Codex organization-funded definition is a recipient row like a Claude
  // one, selected directly as the Codex source and never as the Claude source.
  it("shows a granted Codex organization-funded row and selects it as the Codex source, with no key editing", async () => {
    const codexOrg = org({ engine: "codex", protocol: "openai_responses", model_map: { default: { model: "org-code" } } });
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null, codex_provider_id: null } } as never);
    mockApi.setCodexProviderSource.mockReset().mockResolvedValue({ codex_provider_id: "o1" });
    await renderCard(list({ providers: [codexOrg] }));
    const row = within(await screen.findByTestId("provider-o1"));
    expect(row.getByText("Codex")).toBeTruthy();
    expect(row.getByText("Organization key")).toBeTruthy();
    expect(row.getByText("OpenAI Responses")).toBeTruthy();
    expect(row.getByTestId("operator-note-o1").textContent).toBe("Managed by your admin; your organization provides the key.");
    for (const name of KEY_AND_OWNER_ACTIONS) expect(row.queryByRole("button", { name })).toBeNull();
    expect(row.queryByLabelText("Provider key")).toBeNull();
    expect(row.queryByText("Latest test")).toBeNull();
    expect(row.queryByText("Key enabled")).toBeNull();
    expect(row.queryByRole("button", USE)).toBeNull();
    const use = row.getByRole("button", { name: "Use as Codex source" }) as HTMLButtonElement;
    expect(use.disabled).toBe(false);
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null, codex_provider_id: "o1" } } as never);
    fireEvent.click(use);
    expect(row.queryByRole("region", { name: "Before you use this provider" })).toBeNull();
    await waitFor(() => expect(mockApi.setCodexProviderSource).toHaveBeenCalledWith("o1"));
    expect(mockApi.setClaudeProviderSource).not.toHaveBeenCalled();
    await waitFor(() => expect(screen.getByTestId("codex-source").textContent).toMatch(/Current Codex source: org-gateway \(organization key\)/));
    expect(screen.getByTestId("claude-source").textContent).toMatch(/Current Claude source: Anthropic/);
    expect(row.getByText("Codex source")).toBeTruthy();
    expect(row.getByRole("button", { name: "Stop using Codex source" })).toBeTruthy();
    for (const name of KEY_AND_OWNER_ACTIONS) expect(row.queryByRole("button", { name })).toBeNull();
  });

  it("mentions organization-funded providers in the intro", async () => {
    await renderCard();
    expect(screen.getByText(/Some providers are funded by your organization, which provides the key, so you can use them without one\./)).toBeTruthy();
  });
});

// PRD #4540 R7: a selected source missing from the list (deleted, or no longer shared) renders a
// top-level Stop using with the same opaque copy for both causes and both engines.
describe("Providers — missing selection (PRD #4540 R7)", () => {
  const MISSING = "Your selected provider is no longer available.";

  it.each([
    ["deleted personal", "claude", "p-gone"],
    ["revoked organization-funded", "claude", "o-revoked"],
    ["deleted Codex", "codex", "c-gone"],
  ] as const)("offers a top-level Stop using for a %s selection with mode-neutral copy", async (_n, engine, id) => {
    const label = engine === "claude" ? "Claude" : "Codex";
    const native = engine === "claude" ? "Anthropic" : "OpenAI";
    const setter = engine === "claude" ? mockApi.setClaudeProviderSource : mockApi.setCodexProviderSource;
    setter.mockReset().mockResolvedValue((engine === "claude" ? { claude_provider_id: null } : { codex_provider_id: null }) as never);
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null, codex_provider_id: null, [`${engine}_provider_id`]: id } } as never);
    await renderCard();
    const box = await screen.findByTestId(`${engine}-source-missing`);
    expect(box.textContent).toContain(MISSING);
    expect(box.textContent).not.toMatch(/no longer exists|shared|revoked|deleted/);
    expect(box.textContent).not.toContain(id);
    expect(screen.getByTestId(`${engine}-source`).textContent).toMatch(new RegExp(`Current ${label} source: unavailable`));
    // The other engine is untouched.
    const other = engine === "claude" ? "codex" : "claude";
    expect(screen.queryByTestId(`${other}-source-missing`)).toBeNull();
    mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: null, codex_provider_id: null } } as never);
    fireEvent.click(within(box).getByRole("button", { name: `Stop using ${label} source` }));
    await waitFor(() => expect(setter).toHaveBeenCalledWith(null));
    await waitFor(() => expect(screen.queryByTestId(`${engine}-source-missing`)).toBeNull());
    expect(screen.getByTestId(`${engine}-source`).textContent).toMatch(new RegExp(`Current ${label} source: ${native}`));
  });

  it("renders the deleted and revoked cases identically", async () => {
    const texts: string[] = [];
    for (const id of ["p-deleted", "o-revoked"]) {
      mockApi.getMySettings.mockResolvedValue({ settings: { claude_provider_id: id } } as never);
      const view = await renderCard();
      texts.push((await screen.findByTestId("claude-source")).textContent ?? "");
      view.unmount();
    }
    expect(texts[0]).toBe(texts[1]);
    expect(texts[0]).toContain(MISSING);
  });
});

describe("Providers — per-model effort (issue #5115)", () => {
  const form = () => screen.getByRole("form", { name: "Add a provider" });
  const select = (scope: HTMLElement, label: string) => within(scope).getByLabelText(label) as HTMLSelectElement;
  const openEdit = async (id = "p1") => {
    const row = await screen.findByTestId(`provider-${id}`);
    fireEvent.click(within(row).getByRole("button", { name: "Edit name and models" }));
    return row;
  };
  const sentMap = (call: unknown[][]) => (call[0][1] as { model_map: Record<string, Record<string, unknown>> }).model_map;

  it("offers Not set, the five levels and off on every role, Not set by default", async () => {
    await renderCard(list({ providers: [] }));
    for (const label of ["Haiku effort", "Sonnet effort", "Opus effort", "Fable effort"]) {
      const el = select(form(), label);
      expect(el.tagName).toBe("SELECT");
      expect(el.value).toBe("");
      expect(Array.from(el.options).map((o) => [o.value, o.textContent])).toEqual([
        ["", "Not set"], ["low", "low"], ["medium", "medium"], ["high", "high"], ["xhigh", "xhigh"], ["max", "max"], ["off", "off (send no effort)"],
      ]);
    }
  });

  it("creates with a level, with off and with an unset role that carries no effort key", async () => {
    mockApi.createProvider.mockResolvedValue({ provider: provider() });
    await renderCard(list({ providers: [] }));
    fireEvent.change(within(form()).getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.change(within(form()).getByLabelText("Base URL"), { target: { value: URL_A } });
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.change(select(form(), "Haiku effort"), { target: { value: "high" } });
    fireEvent.change(within(form()).getByLabelText("Sonnet model"), { target: { value: "gw-large" } });
    fireEvent.change(select(form(), "Sonnet effort"), { target: { value: "off" } });
    fireEvent.change(within(form()).getByLabelText("Opus model"), { target: { value: "gw-opus" } });
    fireEvent.click(within(form()).getByRole("button", { name: "Add provider" }));
    await waitFor(() => expect(mockApi.createProvider).toHaveBeenCalledTimes(1));
    const map = mockApi.createProvider.mock.calls[0][0].model_map as Record<string, Record<string, unknown>>;
    expect(map.haiku).toEqual({ model: "gw-small", effort: "high" });
    expect(map.sonnet).toEqual({ model: "gw-large", effort: "off" });
    expect(Object.keys(map.opus)).toEqual(["model"]);
  });

  it("round-trips an edit: set, change, off, then back to Not set drops the key", async () => {
    mockApi.patchProvider.mockResolvedValue({ provider: provider() });
    await renderCard(list({ providers: [provider({ model_map: { haiku: { model: "gw-small", effort: "high" }, sonnet: { model: "gw-large" } } })] }));
    const row = await openEdit();
    // The stored level is what the select shows.
    expect(select(row, "Haiku effort").value).toBe("high");
    expect(select(row, "Sonnet effort").value).toBe("");

    fireEvent.change(select(row, "Haiku effort"), { target: { value: "xhigh" } });
    fireEvent.change(select(row, "Sonnet effort"), { target: { value: "off" } });
    fireEvent.click(within(row).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.patchProvider).toHaveBeenCalledTimes(1));
    expect(sentMap(mockApi.patchProvider.mock.calls)).toEqual({ haiku: { model: "gw-small", effort: "xhigh" }, sonnet: { model: "gw-large", effort: "off" } });

    // A second edit from the saved shape clears both back to Not set: the keys are gone, not "".
    mockApi.patchProvider.mockClear();
    const row2 = await openEdit();
    fireEvent.change(select(row2, "Haiku effort"), { target: { value: "" } });
    fireEvent.change(select(row2, "Sonnet effort"), { target: { value: "" } });
    fireEvent.click(within(row2).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.patchProvider).toHaveBeenCalledTimes(1));
    const cleared = sentMap(mockApi.patchProvider.mock.calls);
    expect(Object.keys(cleared.haiku)).toEqual(["model"]);
    expect(Object.keys(cleared.sonnet)).toEqual(["model"]);
  });

  it("treats a changed effort alone as a change, and an untouched one as none", async () => {
    mockApi.patchProvider.mockResolvedValue({ provider: provider() });
    await renderCard(list({ providers: [provider({ model_map: { haiku: { model: "gw-small", effort: "off" } } })] }));
    let row = await openEdit();
    fireEvent.click(within(row).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(within(row).queryByRole("button", { name: "Save changes" })).toBeNull());
    expect(mockApi.patchProvider).not.toHaveBeenCalled();

    row = await openEdit();
    fireEvent.change(select(row, "Haiku effort"), { target: { value: "" } });
    fireEvent.click(within(row).getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.patchProvider).toHaveBeenCalledTimes(1));
  });

  it("refuses off on one role and not on another that names the same gateway model, without calling the API", async () => {
    await renderCard(list({ providers: [] }));
    fireEvent.change(within(form()).getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.change(within(form()).getByLabelText("Base URL"), { target: { value: URL_A } });
    fireEvent.change(within(form()).getByLabelText("Haiku model (required)"), { target: { value: "Gw-Shared" } });
    fireEvent.change(select(form(), "Haiku effort"), { target: { value: "off" } });
    fireEvent.change(within(form()).getByLabelText("Sonnet model"), { target: { value: "gw-shared" } });
    fireEvent.click(within(form()).getByRole("button", { name: "Add provider" }));
    expect((await screen.findByRole("alert")).textContent).toBe(
      "Haiku and Sonnet use the same gateway model, so both or neither must set effort off.",
    );
    expect(mockApi.createProvider).not.toHaveBeenCalled();
    // Both off is accepted.
    mockApi.createProvider.mockResolvedValue({ provider: provider() });
    fireEvent.change(select(form(), "Sonnet effort"), { target: { value: "off" } });
    fireEvent.click(within(form()).getByRole("button", { name: "Add provider" }));
    await waitFor(() => expect(mockApi.createProvider).toHaveBeenCalledTimes(1));
  });

  it("shows each mapped model's effort in the provider's row", async () => {
    await renderCard(list({ providers: [provider({
      model_map: { haiku: { model: "gw-small", context_window: 32768, effort: "high" }, sonnet: { model: "gw-large", effort: "off" }, opus: { model: "gw-opus" } },
    })] }));
    const row = await screen.findByTestId("provider-p1");
    const items = Array.from(row.querySelectorAll("li")).map((li) => li.textContent);
    expect(items).toContain("Haiku: gw-small (32,768 tokens), effort high");
    expect(items.find((t) => t?.startsWith("Sonnet:"))).toMatch(/^Sonnet: gw-large.*, effort off \(no effort level is sent\)$/);
    expect(items.find((t) => t?.startsWith("Opus:"))).not.toMatch(/effort/);
  });

  it("renders a Codex provider's model effort too, and an unknown effort value as nothing", async () => {
    const raw = "zqrawzq";
    await renderCard(list({ providers: [provider({
      id: "cx", engine: "codex", protocol: "openai_responses",
      model_map: { default: { model: "gw-code", effort: "max" }, "gpt-6-sol": { model: "gw-sol", effort: raw as never } },
    })] }));
    const row = await screen.findByTestId("provider-cx");
    expect(row.textContent).toContain("effort max");
    expect(row.textContent).not.toContain(raw);
    fireEvent.click(within(row).getByRole("button", { name: "Edit name and models" }));
    expect(select(row, "Default effort").value).toBe("max");
  });
});
