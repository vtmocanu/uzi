// @vitest-environment jsdom
//
// ScheduleModal (PRD #241 M5): the two segmented pickers (Target, Timing) must swap
// the fields below them, and the "Next fires" preview must render from the (mocked)
// POST /api/schedules/preview endpoint — never a client-side cron guess — so it
// always matches server truth (Decision 6).
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { ScheduleModal } from "./ScheduleModal";
import { api, ApiError, type Schedule, type SecretMeta } from "../lib/api";
import type { ScheduleSettingsPreview } from "../lib/apiTypes";
import { useAuth } from "../auth/AuthContext";
import { browserTimezone } from "../lib/timezone";
// The REAL mock (distinct from the vi.mock'd `api` above) — used to exercise the mock's
// own updateSchedule repoint branch directly. It ships seeded schedules/repos and starts
// signed in as admin, so no session setup is needed. ApiError survives the api vi.mock
// (importOriginal spreads the real one), so its 422/404 rejections match by `status`.
import { mockApi as realMockApi } from "../mocks/mockApi";

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      listScheduleCatalog: vi.fn().mockResolvedValue({ entries: [], enablements: [] }),
      listRepos: vi.fn().mockResolvedValue({ repos: [] }),
      previewSchedule: vi.fn(),
      previewScheduleSettings: vi.fn(),
      createSchedule: vi.fn(),
      updateSchedule: vi.fn(),
      deleteSchedule: vi.fn(),
      // The sweep branch mounts SweepLabelWarn, which checks labels against the repo.
      checkRepoLabels: vi.fn(),
      ensureRepoLabels: vi.fn(),
      // PRD #1247 M7: the modal's TokenPicker seed loads the user's tokens.
      listSecrets: vi.fn(),
      // PRD #1429 M4a review Fix 1: the owner's default_harness edit-time hint.
      getMySettings: vi.fn(),
    },
  };
});
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));
vi.mock("../lib/timezone", () => ({ browserTimezone: vi.fn() }));

const mockApi = vi.mocked(api);

// Issue #4968: the self_improve token note names the judge's token (Settings → Run defaults
// → Token the judge spends) and the Codex credential, never the worker's binding. The
// apostrophe class accepts a straight or curly rendering.
const SELF_IMPROVE_TOKEN_NOTE =
  /^Self-improvement runs spend the judge['’]s token on Claude \(change it under Settings → Run defaults → Token the judge spends\) and your Codex credential on Codex\. No per-schedule override\.$/;

function renderModal() {
  return render(
    <MemoryRouter>
      <ScheduleModal
        pinned={undefined}
        onClose={vi.fn()}
        onSaved={vi.fn()}
      />
    </MemoryRouter>,
  );
}

beforeEach(async () => {
  vi.mocked(browserTimezone).mockReturnValue("UTC");
  vi.mocked(useAuth).mockReturnValue({ uziLabel: "uzi" } as unknown as ReturnType<typeof useAuth>);
  mockApi.listScheduleCatalog.mockResolvedValue(await realMockApi.listScheduleCatalog());
  mockApi.previewSchedule.mockResolvedValue({ fires: [] });
  mockApi.previewScheduleSettings.mockReset();
  mockApi.listRepos.mockResolvedValue({ repos: [] });
  mockApi.checkRepoLabels.mockResolvedValue({ missing: [] });
  mockApi.ensureRepoLabels.mockResolvedValue({ ensured: [] });
  mockApi.listSecrets.mockResolvedValue({ secrets: [] });
  // PRD #1429 M4a review Fix 1: no owner default_harness preference by default.
  mockApi.getMySettings.mockResolvedValue({
    settings: {
      harness_overflow_enabled: false,
      default_harness: null,
      judge_runs_on: null,
      default_model: null,
      default_effort: null,
      judge_model: null,
      summary_model: null,
      appearance_mode: null,
      light_theme: null,
      dark_theme: null,
      typeface: null,
      theme: null,
    },
  });
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("timezone suggestions", () => {
  it.each([
    {
      timezone: "UTC",
      expected: ["UTC", "Europe/Bucharest", "America/New_York", "Europe/London"],
    },
    {
      timezone: "Europe/Bucharest",
      expected: ["Europe/Bucharest", "UTC", "America/New_York", "Europe/London"],
    },
    {
      timezone: "Asia/Tokyo",
      expected: ["Asia/Tokyo", "UTC", "Europe/Bucharest", "America/New_York", "Europe/London"],
    },
  ])("keeps $timezone first without duplicate options or keys", async ({ timezone, expected }) => {
    vi.mocked(browserTimezone).mockReturnValue(timezone);
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      await act(async () => {
        renderModal();
      });

      const values = Array.from(
        document.querySelectorAll<HTMLOptionElement>("#sched-tz-list option"),
        (option) => option.value,
      );
      expect(new Set(values).size).toBe(values.length);
      expect(values[0]).toBe(timezone);
      expect(values).toEqual(expected);
      expect(
        consoleError.mock.calls.some((args) =>
          args.some((arg) => String(arg).includes("Encountered two children with the same key")),
        ),
      ).toBe(false);
    } finally {
      consoleError.mockRestore();
    }
  });
});

describe("label sweep eligibility copy", () => {
  it.each([
    {
      uziLabel: "uzi",
      expected: "Empty ⇒ the uzi label. A selector chooses candidates; a candidate fires only when it also carries the uzi label or is assigned to the uzi bot.",
    },
    {
      uziLabel: "runnable",
      expected: "Empty ⇒ the runnable label. A selector chooses candidates; a candidate fires only when it also carries the runnable label or is assigned to the uzi bot.",
    },
  ])("explains label or bot-assignment eligibility with $uziLabel", async ({ uziLabel, expected }) => {
    vi.mocked(useAuth).mockReturnValue({ uziLabel } as unknown as ReturnType<typeof useAuth>);
    await act(async () => {
      renderModal();
    });

    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));

    const paragraph = screen.getByText(/Empty ⇒/);
    expect(paragraph.tagName).toBe("P");
    expect(paragraph.textContent?.replace(/\s+/g, " ").trim()).toBe(expected);
  });
});

// Issue #3988: a schedule can fire on Codex (pin, Codex-only/default owner, overflow,
// automatic choice), so the custom header and the limit help name no provider.
describe("provider-neutral credential copy (#3988)", () => {
  it("names no provider in the custom header or the usage-limit help", async () => {
    await act(async () => {
      renderModal();
    });

    const header = screen.getByText("Pick a repo · fires as you, on your own credentials");
    const limitHelp = screen.getByText("Park the run until its usage-limit window reopens instead of failing it");
    expect(header.textContent).not.toContain("Anthropic");
    expect(limitHelp.textContent).not.toContain("Anthropic");
  });
});

describe("target switching swaps the fields", () => {
  it("issue → sweep → prompt reveals the right control each time", async () => {
    renderModal();

    // Default target = issue: an issue-number field, no label/prompt controls.
    expect(screen.getByLabelText("Issue number")).toBeTruthy();
    expect(screen.queryByPlaceholderText("add label…")).toBeNull();

    // Sweep reveals the label multiselect (Decision 9).
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    expect(screen.getByPlaceholderText("add label…")).toBeTruthy();
    expect(screen.queryByLabelText("Issue number")).toBeNull();
    // The uzi-label default hint is stated.
    expect(screen.getByText(/Empty ⇒/i)).toBeTruthy();

    // Prompt reveals the textarea (Decision 10) and drops the label control.
    fireEvent.click(screen.getByRole("radio", { name: /Prompt/ }));
    expect(screen.getByPlaceholderText("hunt for flaky tests and open an MR")).toBeTruthy();
    expect(screen.queryByPlaceholderText("add label…")).toBeNull();
  });
});

describe("the per-schedule output mode control (PRD #929 M1)", () => {
  it("renders the output-mode select for a prompt target and hides it for a non-prompt target", () => {
    renderModal();
    // Default target = issue: no output-mode control (output mode is prompt-only).
    expect(screen.queryByLabelText("Output mode (optional)")).toBeNull();
    // Sweep target: still absent — a sweep run has no proposal channel to steer.
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    expect(screen.queryByLabelText("Output mode (optional)")).toBeNull();
    // Prompt target: the output-mode select appears.
    fireEvent.click(screen.getByRole("radio", { name: /Prompt/ }));
    expect(screen.getByLabelText("Output mode (optional)")).toBeTruthy();
  });

  it("flows a selected output mode into output_mode on a create submit", async () => {
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    mockApi.createSchedule.mockResolvedValue(schedFixture({ target: "prompt", output_mode: "issues" }));
    renderModal();
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());

    // Switch to the prompt target, give it a prompt (required to submit), then pick "Issues".
    fireEvent.click(screen.getByRole("radio", { name: /Prompt/ }));
    fireEvent.change(screen.getByPlaceholderText("hunt for flaky tests and open an MR"), {
      target: { value: "hunt for flaky tests and open an MR" },
    });
    fireEvent.change(screen.getByLabelText("Output mode (optional)"), { target: { value: "issues" } });

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
    // The chosen mode rides through to ScheduleInput.output_mode (2nd arg of createSchedule).
    expect(mockApi.createSchedule.mock.calls[0]?.[1]?.output_mode).toBe("issues");
  });

  it("renders and clears the output-mode override for a DEFAULT prompt schedule (raw-override seed + clear-to-null PATCH)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture({ origin: "default", target: "prompt", output_mode: null }));
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({
            origin: "default",
            target: "prompt",
            catalog_slug: "feature-bingo",
            output_mode: "issues",
          })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    // The selector renders for a DEFAULT prompt job (not just a new/user schedule) and is
    // seeded from the RAW stored override, not a resolved catalog mode.
    const select = screen.getByLabelText("Output mode (optional)") as HTMLSelectElement;
    expect(select.value).toBe("issues");
    // Clearing it to "Job default" sends an explicit null on the default PATCH (clear-to-inherit),
    // which is unreachable without this control — the point of the finding.
    fireEvent.change(select, { target: { value: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.output_mode).toBeNull();
  });
});

describe("timing switching swaps the cadence fields", () => {
  it("recurring shows the preset/cron; once shows the datetime picker", async () => {
    renderModal();

    // Recurring (default): the Cadence preset select is present.
    expect(screen.getByLabelText("Cadence")).toBeTruthy();
    expect(screen.queryByLabelText("Fire at")).toBeNull();

    fireEvent.click(screen.getByRole("radio", { name: /Once/ }));
    expect(screen.getByLabelText("Fire at")).toBeTruthy();
    expect(screen.queryByLabelText("Cadence")).toBeNull();
  });
});

describe("editing a raw cron flips the preset to Custom", () => {
  it("keeps the cron string as the source of truth", () => {
    renderModal();
    // Open Advanced and hand-edit the cron to something no preset produces.
    fireEvent.click(screen.getByText(/Advanced/));
    const cron = screen.getByLabelText("Cron expression") as HTMLInputElement;
    fireEvent.change(cron, { target: { value: "0 2 1 * *" } });
    const preset = screen.getByLabelText("Cadence") as HTMLSelectElement;
    expect(preset.value).toBe("custom");
  });
});

describe("keyboard: Escape closes the dialog", () => {
  it("calls the close handler (same as the × button) on Escape", () => {
    const onClose = vi.fn();
    render(
      <MemoryRouter>
        <ScheduleModal pinned={undefined} onClose={onClose} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});

// A recurring-sweep schedule fixture, submittable as-is (PRD #300 model round-trip).
function schedFixture(over: Partial<Schedule> = {}): Schedule {
  return {
    id: "sch-1",
    repo_id: "repo-uzi",
    repo_path: "vtmocanu/uzi",
    target: "sweep",
    issue_iid: null,
    labels: ["bug"],
    prompt: "",
    timing: "recurring",
    cron_expr: "0 2 * * 1-5",
    run_at: null,
    timezone: "UTC",
    next_fire_at: null,
    last_fired_at: null,
    last_fire: null,
    auto_approve: true,
    wait_on_limit: true,
    remove_label_on_dispatch: false,
    capacity_limit: null,
    capacity_room_needed: null,
    max_issues: 10,
    guidance: null,
    baked_guidance: null,
    model: "fable",
    output_mode: null,
    override_subagent_model: false,
    enabled: true,
    status: "active",
    origin: "user",
    catalog_slug: null,
    customized: false,
    sibling_group_id: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    next_fires: [],
    ...over,
  };
}

describe("schedule providers", () => {
  const gateway = { id: "cb527013-a6ea-48b3-a5fa-7edfad8c26e2", engine: "codex", name: "Team Gateway" };
  const alternate = { id: "fe61690d-fc22-445a-a5ae-e1c154cc0923", engine: "claude", name: "One Repo Gateway" };
  const preview: ScheduleSettingsPreview = {
    version: 1, provider_candidates: [], harness: null, refusal: null, refusal_detail: null,
    worker_model: null, worker_effort: null, credential: null, subagents: null, notes: [],
  };
  const providerPicker = () => screen.getByRole("combobox", { name: "Provider" });
  const chooseProvider = (value: string) => fireEvent.change(providerPicker(), { target: { value } });
  const saveButton = () => screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement;
  const setRepos = () => mockApi.listRepos.mockResolvedValue({
    repos: [
      { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" },
      { id: "repo-other", path_with_namespace: "vtmocanu/other" },
    ] as Awaited<ReturnType<typeof api.listRepos>>["repos"],
  });
  const openEdit = (editing: Schedule, onSaved = vi.fn()) => render(
    <MemoryRouter><ScheduleModal editing={editing} onClose={vi.fn()} onSaved={onSaved} /></MemoryRouter>,
  );

  it.each(["user", "default"] as const)("clears an unavailable saved choice with a sparse %s patch", async (origin) => {
    const saved = schedFixture({
      origin, provider: gateway.id, provider_name: "Old\u202e gateway",
      model: "sonnet", harness: "claude", credential_override: { mode: "pinned", label: "Existing token" },
      capacity_limit: 4, capacity_room_needed: 2,
      ...(origin === "user" ? { target: "issue", issue_iid: 142, timing: "once", run_at: "2020-01-01T04:30:25Z" } : {}),
    });
    mockApi.previewScheduleSettings.mockResolvedValue({ ...preview, refusal: "provider_source_unusable" });
    mockApi.updateSchedule.mockResolvedValue(saved);
    openEdit(saved);
    const unavailable = await within(providerPicker()).findByRole("option", { name: "Old gateway (unavailable)" });
    expect((unavailable as HTMLOptionElement).disabled).toBe(true);
    expect((providerPicker() as HTMLSelectElement).value).toBe(gateway.id);
    chooseProvider("");
    expect(saveButton().disabled).toBe(false);
    fireEvent.click(saveButton());
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledWith(saved.id, { provider: null }));
  });

  it("keeps a saved unavailable provider on an ordinary edit and shows the server save refusal", async () => {
    const saved = schedFixture({ provider: gateway.id });
    const onSaved = vi.fn();
    mockApi.previewScheduleSettings.mockResolvedValue({ ...preview, refusal: "provider_source_unusable" });
    mockApi.updateSchedule.mockRejectedValue(new ApiError(409, "The provider binding changed"));
    openEdit(saved, onSaved);
    await within(providerPicker()).findByRole("option", { name: gateway.id + " (unavailable)" });
    fireEvent.change(screen.getByLabelText("Guidance (optional)"), { target: { value: "Use regression tests" } });
    expect(saveButton().disabled).toBe(false);
    fireEvent.click(saveButton());
    await screen.findByText("The provider binding changed");
    const [, submitted] = mockApi.updateSchedule.mock.calls[0];
    expect(submitted.guidance).toBe("Use regression tests");
    expect(submitted).not.toHaveProperty("provider");
    expect(onSaved).not.toHaveBeenCalled();
  });

  it("blocks converting a schedule with a saved choice until it is cleared and saved", async () => {
    mockApi.previewScheduleSettings.mockResolvedValue(preview);
    openEdit(schedFixture({ provider: "none" }));
    expect((providerPicker() as HTMLSelectElement).value).toBe("none");
    fireEvent.click(screen.getByRole("radio", { name: /Prompt/ }));
    fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "Review dependencies" } });
    expect(screen.queryByRole("combobox", { name: "Provider" })).toBeNull();
    expect(screen.getByText(/save before changing to this target/)).toBeTruthy();
    expect(saveButton().disabled).toBe(true);
    expect(mockApi.updateSchedule).not.toHaveBeenCalled();
  });

  it("omits a previous draft choice when saving an unsupported target", async () => {
    setRepos();
    mockApi.previewScheduleSettings.mockResolvedValue(preview);
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();
    chooseProvider("none");
    fireEvent.click(screen.getByRole("radio", { name: /Prompt/ }));
    fireEvent.change(screen.getByLabelText("Prompt"), { target: { value: "Review dependencies" } });
    expect(screen.queryByRole("combobox", { name: "Provider" })).toBeNull();
    const create = screen.getByRole<HTMLButtonElement>("button", { name: "Create schedule" });
    await waitFor(() => expect(create.disabled).toBe(false));
    fireEvent.click(create);
    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledTimes(1));
    expect(mockApi.createSchedule.mock.calls[0][1]).not.toHaveProperty("provider");
    await waitFor(() => expect(mockApi.previewScheduleSettings).toHaveBeenCalledWith(
      expect.objectContaining({ target: "prompt" }), expect.any(AbortSignal),
    ));
    expect(mockApi.previewScheduleSettings.mock.lastCall?.[0]).not.toHaveProperty("provider");
  });

  it("checks each selected sweep repo once per draft and saves only a named provider eligible on both", async () => {
    setRepos();
    mockApi.previewScheduleSettings.mockImplementation(async ({ repo_id }) => ({
      ...preview,
      provider_candidates: repo_id === "repo-uzi" ? [gateway, alternate] : [gateway],
    }));
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    await screen.findByRole("option", { name: "One Repo Gateway · Claude" });
    fireEvent.click(screen.getByLabelText("vtmocanu/other"));
    expect(screen.queryByRole("option", { name: "One Repo Gateway · Claude" })).toBeNull();
    await screen.findByRole("option", { name: "Team Gateway · Codex" });
    expect(within(providerPicker()).queryByRole("option", { name: "One Repo Gateway · Claude" })).toBeNull();
    expect(screen.getByText(/Harness labels are checked on each issue/)).toBeTruthy();

    mockApi.previewScheduleSettings.mockClear();
    chooseProvider(gateway.id);
    const create = screen.getByRole("button", { name: "Create schedule" }) as HTMLButtonElement;
    expect(create.disabled).toBe(true);
    await waitFor(() => expect(create.disabled).toBe(false));
    expect(mockApi.previewScheduleSettings.mock.calls.map(([r]) => [r.repo_id, r.provider, r.issue_iid])).toEqual([
      ["repo-uzi", gateway.id, undefined], ["repo-other", gateway.id, undefined],
    ]);
    fireEvent.click(create);
    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledTimes(2));
    expect(mockApi.createSchedule.mock.calls.map(([repo, body]) => [repo, body.provider])).toEqual([
      ["repo-uzi", gateway.id], ["repo-other", gateway.id],
    ]);
  });

  it.each(["2020-01-01T04:30:25Z", "2099-01-01T04:30:25Z"])(
    "preserves the stored once instant %s when saving provider and guidance",
    async (runAt) => {
      const saved = schedFixture({ target: "issue", issue_iid: 142, timing: "once", run_at: runAt });
      mockApi.updateSchedule.mockResolvedValue(saved);
      openEdit(saved);
      chooseProvider("none");
      fireEvent.change(screen.getByLabelText("Guidance (optional)"), { target: { value: "Use regression tests" } });
      fireEvent.click(saveButton());

      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledExactlyOnceWith(
        saved.id, expect.objectContaining({ provider: "none", guidance: "Use regression tests" }),
      ));
      const submitted = JSON.parse(JSON.stringify(mockApi.updateSchedule.mock.calls[0][1]));
      expect(submitted).not.toHaveProperty("run_at");
    },
  );

  it("sends a changed once time alongside the provider", async () => {
    const saved = schedFixture({ target: "issue", issue_iid: 142, timing: "once", run_at: "2099-01-01T04:30:25Z" });
    mockApi.updateSchedule.mockResolvedValue(saved);
    openEdit(saved);
    chooseProvider("none");
    const newTime = "2099-02-01T12:15";
    fireEvent.change(screen.getByLabelText("Fire at"), { target: { value: newTime } });
    fireEvent.click(saveButton());

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledExactlyOnceWith(
      saved.id, expect.objectContaining({ provider: "none", run_at: new Date(newTime).toISOString() }),
    ));
  });

  it("keeps an issue edit on its stored repo and ignores discarded sweep controls", async () => {
    const saved = schedFixture({ target: "issue", issue_iid: 142, labels: [] });
    setRepos();
    mockApi.updateSchedule.mockResolvedValue(saved);
    openEdit(saved);
    const repo = screen.getByRole<HTMLSelectElement>("combobox", { name: "Repo" });
    await within(repo).findByRole("option", { name: "vtmocanu/other" });
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    fireEvent.change(repo, { target: { value: "repo-other" } });
    expect(repo.selectedOptions[0].textContent).toBe("vtmocanu/other");
    const label = screen.getByPlaceholderText("add label…");
    fireEvent.change(label, { target: { value: "draft-sweep-label" } });
    fireEvent.keyDown(label, { key: "Enter" });
    expect(screen.getByRole("button", { name: "Remove draft-sweep-label" })).toBeTruthy();
    fireEvent.change(label, { target: { value: "uncommitted-label" } });
    fireEvent.click(screen.getByRole("radio", { name: "IssuePin one issue" }));

    expect(repo.disabled).toBe(true);
    expect(repo.selectedOptions[0].textContent).toBe("vtmocanu/uzi");
    chooseProvider("none");
    fireEvent.click(saveButton());
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledExactlyOnceWith(saved.id, { provider: "none" }));
  });

  it.each([" ", "\u0085"])("keeps a provider edit sparse for outer model whitespace %j", async (whitespace) => {
    const saved = schedFixture({ target: "issue", issue_iid: 142, model: "claude-custom" });
    mockApi.updateSchedule.mockResolvedValue(saved);
    openEdit(saved);
    fireEvent.change(screen.getByLabelText("Custom model ID"), { target: { value: `claude-custom${whitespace}` } });
    chooseProvider("none");
    fireEvent.click(saveButton());
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledExactlyOnceWith(saved.id, { provider: "none" }));
  });

  it("refuses a model suffix that the server treats as a format character", async () => {
    const saved = schedFixture({ target: "issue", issue_iid: 142, model: "claude-custom" });
    openEdit(saved);
    fireEvent.change(screen.getByLabelText("Custom model ID"), { target: { value: "claude-custom\uFEFF" } });
    chooseProvider("none");
    expect(screen.getByText(/Model contains a newline, control, or format character/)).toBeTruthy();
    expect(saveButton().disabled).toBe(true);
    fireEvent.click(saveButton());
    expect(mockApi.updateSchedule).not.toHaveBeenCalled();
  });

  it("clears a catalog model pin along with a provider edit", async () => {
    const saved = schedFixture({ origin: "default", catalog_slug: "bug-triage", target: "sweep", model: "sonnet" });
    mockApi.updateSchedule.mockResolvedValue(saved);
    openEdit(saved);
    const model = screen.getByLabelText("Model (optional)");
    fireEvent.change(model, { target: { value: "inherit" } });
    chooseProvider("none");
    await waitFor(() => expect(saveButton().disabled).toBe(false));
    fireEvent.click(saveButton());
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledExactlyOnceWith(
      saved.id, expect.objectContaining({ provider: "none", model: "" }),
    ));
  });

  it("distinguishes providers with the same displayed name and engine", async () => {
    const duplicate = { ...gateway, id: alternate.id, name: "Team\u202e Gateway" };
    mockApi.previewScheduleSettings.mockResolvedValue({ ...preview, provider_candidates: [gateway, duplicate] });
    openEdit(schedFixture());

    for (const { id } of [gateway, duplicate]) {
      const option = await within(providerPicker()).findByRole<HTMLOptionElement>("option", { name: `Team Gateway · Codex · ${id}` });
      expect(option.value).toBe(id);
    }
  });

  it("saves an explicit vendor choice alongside a changed flag", async () => {
    const saved = schedFixture();
    mockApi.previewScheduleSettings.mockResolvedValue(preview);
    mockApi.updateSchedule.mockResolvedValue(saved);
    openEdit(saved);
    chooseProvider("none");
    fireEvent.click(screen.getByRole("switch", { name: "Wait on usage limit" }));
    fireEvent.click(saveButton());
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledWith(
      saved.id, expect.objectContaining({ provider: "none", wait_on_limit: false }),
    ));
  });
});

describe("the per-schedule model control (PRD #300)", () => {
  it("shows the frozen model when editing and flows a change into the submitted input", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ model: "fable" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );

    // The stored model prefills the shared ModelSelect (shown for every target).
    const select = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
    expect(select.value).toBe("fable");

    // Changing it to another alias flows into ScheduleInput.model on save.
    fireEvent.change(select, { target: { value: "opus" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.model).toBe("opus");
  });

  it("clearing the control to Inherit sends explicit null (clear-to-inherit)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture({ model: null }));
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ model: "fable" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );

    const select = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
    fireEvent.change(select, { target: { value: "inherit" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.model).toBeNull();
  });
});

describe("the output-mode control on a DEFAULT prompt schedule (PRD #929, F5)", () => {
  const defaultPrompt = (over: Partial<Schedule> = {}) =>
    schedFixture({ origin: "default", target: "prompt", catalog_slug: "feature-bingo", ...over });

  it("prefills from the RAW override and flows a change into output_mode on save", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    render(
      <MemoryRouter>
        <ScheduleModal editing={defaultPrompt({ output_mode: "issues" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    // The selector is rendered for a default prompt (regression: it was omitted) and seeded
    // from the raw override, not the resolved catalog mode.
    const select = screen.getByLabelText("Output mode (optional)") as HTMLSelectElement;
    expect(select.value).toBe("issues");

    fireEvent.change(select, { target: { value: "mr" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.output_mode).toBe("mr");
  });

  it("clearing to Job default sends explicit null (clear-to-inherit)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    render(
      <MemoryRouter>
        <ScheduleModal editing={defaultPrompt({ output_mode: "issues" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    const select = screen.getByLabelText("Output mode (optional)") as HTMLSelectElement;
    fireEvent.change(select, { target: { value: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.output_mode).toBeNull();
  });
});

describe('the "apply model also to agents" toggle (PRD #305)', () => {
  it("renders always enabled, including when Model is Inherit/empty", () => {
    renderModal();
    // A fresh create leaves Model on Default (empty). The toggle is first-class on
    // Inherit (Decision 3), so it must render and never be disabled.
    const model = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
    expect(model.value).toBe("inherit");
    const toggle = screen.getByRole("switch", { name: "Use the run's resolved model for subagents too" });
    expect(toggle.hasAttribute("disabled")).toBe(false);
    expect(toggle.getAttribute("aria-checked")).toBe("false");
  });

  it("reflects the stored override_subagent_model when editing", () => {
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ override_subagent_model: true })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    const toggle = screen.getByRole("switch", { name: "Use the run's resolved model for subagents too" });
    expect(toggle.getAttribute("aria-checked")).toBe("true");
  });

  it("flows the flag into the submitted ScheduleInput", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture({ override_subagent_model: true }));
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ override_subagent_model: false })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    fireEvent.click(screen.getByRole("switch", { name: "Use the run's resolved model for subagents too" }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.override_subagent_model).toBe(true);
  });
});

describe("the per-schedule MR-rework tri-state control (PRD #841)", () => {
  const LABEL = "Auto-rework MR review comments";

  // Drive a fresh CREATE with the tri-state set to one of the three states, returning
  // the ScheduleInput handed to createSchedule (the 2nd arg). "inherit" leaves the
  // control at its default so the null path is exercised without touching it.
  async function createWith(value: "inherit" | "on" | "off") {
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    const select = screen.getByLabelText(LABEL) as HTMLSelectElement;
    // Default create leaves the control at Inherit.
    expect(select.value).toBe("inherit");
    if (value !== "inherit") {
      fireEvent.change(select, { target: { value } });
    }

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);
    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
    return mockApi.createSchedule.mock.calls[0]?.[1];
  }

  it("defaults to Inherit and sends mr_rework_enabled: null", async () => {
    const input = await createWith("inherit");
    expect(input?.mr_rework_enabled).toBeNull();
  });

  it("On sends mr_rework_enabled: true", async () => {
    const input = await createWith("on");
    expect(input?.mr_rework_enabled).toBe(true);
  });

  it("Off sends mr_rework_enabled: false (never collapsed from inherit)", async () => {
    const input = await createWith("off");
    expect(input?.mr_rework_enabled).toBe(false);
  });

  it("prefills the stored override when editing (false → 'off')", () => {
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ mr_rework_enabled: false })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    expect((screen.getByLabelText(LABEL) as HTMLSelectElement).value).toBe("off");
  });

  it("edit: changing to Inherit sends explicit null (clear-to-inherit)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ mr_rework_enabled: true })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    const select = screen.getByLabelText(LABEL) as HTMLSelectElement;
    expect(select.value).toBe("on");
    fireEvent.change(select, { target: { value: "inherit" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.mr_rework_enabled).toBeNull();
  });
});

describe("the create-only Enabled toggle (PRD #344 Feature B)", () => {
  it("renders the Enabled toggle in create mode", () => {
    renderModal();
    const toggle = screen.getByRole("switch", { name: "Enabled" });
    expect(toggle).toBeTruthy();
    // Default is on (a schedule is created active unless the user turns it off).
    expect(toggle.getAttribute("aria-checked")).toBe("true");
  });

  it("does NOT render the Enabled toggle in edit mode", () => {
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    // Edit-mode enable/disable is the job of pause/resume, so the toggle is absent.
    expect(screen.queryByRole("switch", { name: "Enabled" })).toBeNull();
  });

  it("toggling it off and submitting a create sends enabled: false", async () => {
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    mockApi.createSchedule.mockResolvedValue(schedFixture({ enabled: false }));
    renderModal();

    // Wait for the repo picker to seed repoId from the loaded repos.
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());

    // Default target = issue: give it a valid issue number so the form can submit.
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    // Turn Enabled off, then create.
    fireEvent.click(screen.getByRole("switch", { name: "Enabled" }));
    await waitFor(() =>
      expect(screen.getByRole("switch", { name: "Enabled" }).getAttribute("aria-checked")).toBe("false"),
    );

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
    // createSchedule(repoId, input): the input is the second arg.
    expect(mockApi.createSchedule.mock.calls[0]?.[1]?.enabled).toBe(false);
  });

  it("leaves enabled default (true) in the created input when untouched", async () => {
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
    expect(mockApi.createSchedule.mock.calls[0]?.[1]?.enabled).toBe(true);
  });

  it("an EDIT submit never sends enabled (enable/disable stays pause/resume)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ auto_approve: true })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );

    // Make a config change (flip a run option) so this is a real edit submit.
    fireEvent.click(screen.getByRole("switch", { name: "Auto-approve the plan" }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    // buildInput guards enabled to create-only, so an edit leaves it absent (undefined).
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.enabled).toBeUndefined();
  });
});

describe("auto-approve is hidden for a self_improve schedule (PRD #590 follow-up 2)", () => {
  it("hides the Auto-approve toggle and drops the approve segment from the footer", () => {
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ target: "self_improve", origin: "user", auto_approve: true })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    // A self_improve run is always server-forced to auto_approve, so the toggle must not
    // render (showing it would misrepresent a fixed value as a user choice).
    expect(screen.queryByRole("switch", { name: "Auto-approve the plan" })).toBeNull();

    // The footer summary drops the approve segment entirely but still names the target.
    const footer = screen.getByText(/self-improve/);
    expect(footer.textContent).not.toMatch(/auto-approve/);
    expect(footer.textContent).not.toMatch(/manual approve/);
  });

  it("still renders the Auto-approve toggle for a non-self_improve schedule (control)", () => {
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ target: "sweep", auto_approve: true })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    expect(screen.getByRole("switch", { name: "Auto-approve the plan" })).toBeTruthy();
  });
});

describe("the edit-mode repo selector (PRD #344 Feature A)", () => {
  // Two repos so an edit can pick a different one than the schedule's current repo.
  function twoRepos() {
    return {
      repos: [
        { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" },
        { id: "repo-other", path_with_namespace: "vtmocanu/other" },
      ] as unknown as Awaited<ReturnType<typeof api.listRepos>>["repos"],
    };
  }

  it("renders an enabled Repo select when editing a sweep-target schedule", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );

    // Repos load in edit mode now, so the picker seeds with both options.
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    const select = screen.getByLabelText("Repo") as HTMLSelectElement;
    expect(select).toBeTruthy();
    // A sweep schedule can be repointed, so the control is interactive.
    expect(select.hasAttribute("disabled")).toBe(false);
    // It prefills the schedule's current repo.
    await waitFor(() => expect(select.value).toBe("repo-uzi"));
  });

  it("disables the Repo select and shows a hint for an issue-target schedule", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ target: "issue", issue_iid: 142, labels: null })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    const select = screen.getByLabelText("Repo") as HTMLSelectElement;
    // An issue target is repo-relative and cannot be repointed (server 422).
    expect(select.hasAttribute("disabled")).toBe(true);
    expect(screen.getByText(/can't be repointed/i)).toBeTruthy();
  });

  it("flows a changed repo selection into repo_id on an edit submit", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    mockApi.updateSchedule.mockResolvedValue(schedFixture({ repo_id: "repo-other", repo_path: "vtmocanu/other" }));
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    const select = screen.getByLabelText("Repo") as HTMLSelectElement;
    fireEvent.change(select, { target: { value: "repo-other" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.repo_id).toBe("repo-other");
  });

  it("does NOT send repo_id on create (the repo comes from the URL)", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
    expect(mockApi.createSchedule.mock.calls[0]?.[1]?.repo_id).toBeUndefined();
  });

  it("does NOT send repo_id when editing an issue-target schedule (target-gate)", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    mockApi.updateSchedule.mockResolvedValue(
      schedFixture({ target: "issue", issue_iid: 142, labels: null }),
    );
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ target: "issue", issue_iid: 142, labels: null })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    // An innocuous config change so the edit is a genuine submit.
    fireEvent.click(screen.getByRole("switch", { name: "Auto-approve the plan" }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    // buildInput gates repo_id to non-issue targets, so an issue-target edit never sends
    // it — closing the path where a user picks a new repo then switches target to issue
    // and provokes a server 422.
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.repo_id).toBeUndefined();
  });

  it("shows a DEFAULT job's actual repo read-only, not repos[0] (issue #731)", async () => {
    // listRepos deliberately omits the job's repo, so a <select> would fall back to
    // its first option (an unrelated repo). A default renders read-only instead.
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-other", path_with_namespace: "vtmocanu/other" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({
            origin: "default",
            catalog_slug: "prd-sweep",
            repo_id: "repo-uzi",
            repo_path: "vtmocanu/uzi",
          })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    // The actual repo is shown from the DTO's repo_path, not the first listRepos result.
    expect(screen.getByText("vtmocanu/uzi")).toBeTruthy();
    // No editable Repo select at all for a default.
    expect(screen.queryByLabelText("Repo")).toBeNull();
    // The unrelated repo is never presented.
    expect(screen.queryByText("vtmocanu/other")).toBeNull();
  });

  it("selects the actual repo even when listRepos omits it, for a non-default edit (issue #731)", async () => {
    // The job's repo is missing from listRepos, so without a synthetic option the native
    // select would render repo-other as its value. The synthetic leading option prevents it.
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-other", path_with_namespace: "vtmocanu/other" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ repo_id: "repo-uzi", repo_path: "vtmocanu/uzi" })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    const select = screen.getByLabelText("Repo") as HTMLSelectElement;
    await waitFor(() => expect(select.value).toBe("repo-uzi"));
  });
});

describe("the mock updateSchedule repoint branch (PRD #344 Feature A)", () => {
  // Exercises the REAL mock's repoint logic directly. The component tests above stub
  // updateSchedule via mockResolvedValue, so the mock's own 422/404/move branch is
  // otherwise uncovered. Seeded ids: sch-7kd2 (sweep, repo-uzi), sch-3bf1 (issue,
  // repo-uzi); repos repo-uzi (vtmocanu/uzi) and repo-atlas (vtmocanu/atlas-api).
  it("moves repo_path for a sweep schedule, and rejects issue-target (422) + unknown repo (404)", async () => {
    // An issue-target schedule is repo-relative and cannot be repointed.
    await expect(
      realMockApi.updateSchedule("sch-3bf1", {
        target: "issue",
        timing: "recurring",
        cron_expr: "0 3 * * *",
        repo_id: "repo-atlas",
      }),
    ).rejects.toMatchObject({ status: 422 });

    // An unknown/unowned repo on a repointable (sweep) schedule is a 404, checked before
    // the move so the schedule is left untouched.
    await expect(
      realMockApi.updateSchedule("sch-7kd2", {
        target: "sweep",
        timing: "recurring",
        cron_expr: "0 9 * * 1",
        repo_id: "repo-does-not-exist",
      }),
    ).rejects.toMatchObject({ status: 404 });

    // A valid repoint moves repo_id and refreshes repo_path (mirrors the server).
    const moved = await realMockApi.updateSchedule("sch-7kd2", {
      target: "sweep",
      timing: "recurring",
      cron_expr: "0 9 * * 1",
      repo_id: "repo-atlas",
    });
    expect(moved.repo_id).toBe("repo-atlas");
    expect(moved.repo_path).toBe("vtmocanu/atlas-api");
  });
});

// ── PRD #589 M6: a catalog default renders read-only; a clone is editable ──────
describe("editing a catalog default (PRD #589)", () => {
  // A prompt-target default: its prompt is catalog-owned (baked), so the modal shows
  // it read-only with a Clone-to-edit affordance and no editable prompt textarea.
  function defaultFixture(over: Partial<Schedule> = {}): Schedule {
    return schedFixture({
      id: "sch-def-1",
      origin: "default",
      catalog_slug: "docs-hygiene",
      target: "prompt",
      prompt: "Audit the docs for dead links and stale references.",
      labels: null,
      guidance: null,
      model: "",
      customized: false,
      ...over,
    });
  }

  it("shows the DEFAULT chip and the locked, read-only baked prompt (not an editable textarea)", () => {
    render(
      <MemoryRouter>
        <ScheduleModal editing={defaultFixture()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );

    // The DEFAULT chip marks it as catalog-owned.
    expect(screen.getByText("DEFAULT")).toBeTruthy();
    // The baked prompt renders (read-only display)...
    expect(screen.getByText("Audit the docs for dead links and stale references.")).toBeTruthy();
    // ...and crucially NOT as the editable prompt textarea a user schedule shows. The
    // placeholder is unique to the editable control, so its absence is non-vacuous.
    expect(screen.queryByPlaceholderText("hunt for flaky tests and open an MR")).toBeNull();
    // The read-only label states it plainly.
    expect(screen.getByText(/Baked prompt/)).toBeTruthy();
  });

  it("offers Clone to edit, which hands the schedule to onCloneToEdit", () => {
    const onCloneToEdit = vi.fn();
    const fixture = defaultFixture();
    render(
      <MemoryRouter>
        <ScheduleModal editing={fixture} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={onCloneToEdit} />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole("button", { name: /Clone to edit/ }));
    expect(onCloneToEdit).toHaveBeenCalledWith(fixture);
  });

  it("saving a default sends the editable fields including the subagent flag — not the catalog-owned prompt/target", async () => {
    mockApi.updateSchedule.mockResolvedValue(defaultFixture());
    render(
      <MemoryRouter>
        <ScheduleModal editing={defaultFixture({ cron_expr: "0 3 * * 1" })} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    // Change the cadence via the raw cron (Advanced), the one thing editable on a default.
    fireEvent.click(screen.getByText(/Advanced/));
    fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "0 5 * * 1" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    const input = mockApi.updateSchedule.mock.calls[0]?.[1];
    // The edited cadence flows through...
    expect(input?.cron_expr).toBe("0 5 * * 1");
    // ...while the catalog-owned fields are omitted entirely (server rejects editing them).
    expect(input?.prompt).toBeUndefined();
    expect(input?.target).toBeUndefined();
    expect(input?.labels).toBeUndefined();
    // Guidance is the ONE editable exception on a PROMPT default (issue #662): it IS sent,
    // with replace-semantics — explicit null here since the fixture's guidance is empty
    // (a blank textarea clears owner guidance back to none). Not omitted like the rest.
    expect(input && "guidance" in input).toBe(true);
    expect(input?.guidance).toBeNull();
    // override_subagent_model is NO LONGER catalog-owned (issue #691): the server now
    // accepts it on a default patch, so buildDefaultInput sends it with replace-semantics.
    // The fixture leaves the flag unset, so the toggle defaults to false — assert both that
    // the value is false AND that the KEY is present (sent, not omitted like the fields below).
    expect(input?.override_subagent_model).toBe(false);
    expect(input && "override_subagent_model" in input).toBe(true);
    // timing is catalog-owned too: the server keeps timing="recurring" itself and 400s ANY
    // default patch that carries it, so buildDefaultInput must NOT send it. This is the field
    // that actually broke the real backend — assert its key is absent, not merely its value.
    expect(input?.timing).toBeUndefined();
    expect(input && "timing" in input).toBe(false);
    // repo_id / issue_iid / run_at are catalog-owned on a default and never sent either.
    expect(input?.repo_id).toBeUndefined();
    expect(input?.issue_iid).toBeUndefined();
    expect(input?.run_at).toBeUndefined();
  });

  it("renders the subagent-model toggle on a default, and submits override_subagent_model:true when turned on (issue #691)", async () => {
    mockApi.updateSchedule.mockResolvedValue(defaultFixture({ override_subagent_model: true }));
    render(
      <MemoryRouter>
        <ScheduleModal editing={defaultFixture()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );

    // The toggle is now rendered for a DEFAULT (it was previously hidden on defaults). The
    // fixture leaves the flag unset, so it starts off.
    const toggle = screen.getByRole("switch", { name: "Use the run's resolved model for subagents too" });
    expect(toggle.getAttribute("aria-checked")).toBe("false");

    // Turn it on and save — the flag flows through buildDefaultInput.
    fireEvent.click(toggle);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.override_subagent_model).toBe(true);
  });
});

// ── issue #662 M3: a prompt DEFAULT gets an editable owner-guidance field ───────
describe("owner guidance on a prompt default (issue #662)", () => {
  function promptDefault(over: Partial<Schedule> = {}): Schedule {
    return schedFixture({
      id: "sch-def-prompt",
      origin: "default",
      catalog_slug: "docs-hygiene",
      target: "prompt",
      prompt: "Audit the docs for dead links and stale references.",
      labels: null,
      guidance: null,
      model: "",
      customized: false,
      ...over,
    });
  }

  it("shows an EDITABLE guidance textarea alongside the read-only baked prompt", () => {
    render(
      <MemoryRouter>
        <ScheduleModal editing={promptDefault()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    // The baked prompt is still read-only (shown, but never in the editable prompt textarea)...
    expect(screen.getByText("Audit the docs for dead links and stale references.")).toBeTruthy();
    expect(screen.getByText(/Baked prompt/)).toBeTruthy();
    expect(screen.queryByPlaceholderText("hunt for flaky tests and open an MR")).toBeNull();
    // ...while guidance IS editable: the guidance textarea is present and writable.
    const guidance = screen.getByPlaceholderText("always add a failing test first") as HTMLTextAreaElement;
    expect(guidance.hasAttribute("readonly")).toBe(false);
    expect(guidance.hasAttribute("disabled")).toBe(false);
  });

  it("seeds the guidance textarea from the stored owner guidance", () => {
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={promptDefault({ guidance: "prefer the smallest safe change" })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
          onCloneToEdit={vi.fn()}
        />
      </MemoryRouter>,
    );
    const guidance = screen.getByPlaceholderText("always add a failing test first") as HTMLTextAreaElement;
    expect(guidance.value).toBe("prefer the smallest safe change");
  });

  it("submitting sends the edited guidance in the patch input", async () => {
    mockApi.updateSchedule.mockResolvedValue(promptDefault());
    render(
      <MemoryRouter>
        <ScheduleModal editing={promptDefault()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.change(screen.getByPlaceholderText("always add a failing test first"), {
      target: { value: "keep the diff tiny" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    const input = mockApi.updateSchedule.mock.calls[0]?.[1];
    expect(input?.guidance).toBe("keep the diff tiny");
    // The baked prompt itself is still catalog-owned and never sent.
    expect(input?.prompt).toBeUndefined();
    expect(input?.target).toBeUndefined();
  });

});

// ── issue #675 M2: a sweep DEFAULT gets an editable owner-guidance OVERLAY, shown
// ── alongside its read-only baked catalog guidance (the two are separate DTO fields) ──
describe("owner guidance overlay on a sweep default (issue #675)", () => {
  // The baked catalog guidance (read-only) and the owner overlay (editable) MUST be
  // DIFFERENT values here: with the old single-field shape both the read-only panel and
  // the editable textarea were fed the same `guidance`, so equal values would let this
  // test pass vacuously and hide that exact collision. Keeping them distinct is essential.
  const BAKED = "Triage the bug: reproduce, root-cause, and fix if small.";
  const OVERLAY = "prefer a failing test first, then the smallest fix";

  function sweepDefault(over: Partial<Schedule> = {}): Schedule {
    return schedFixture({
      id: "sch-def-sweep",
      origin: "default",
      catalog_slug: "bug-triage",
      target: "sweep",
      labels: ["bug"],
      prompt: "",
      baked_guidance: BAKED,
      guidance: OVERLAY,
      model: "",
      customized: true,
      ...over,
    });
  }

  it("shows the baked catalog guidance read-only (never the overlay) in the Baked guidance panel", () => {
    render(
      <MemoryRouter>
        <ScheduleModal editing={sweepDefault()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    expect(screen.getByText(/Baked guidance/)).toBeTruthy();
    // The read-only panel shows the BAKED text (as static text, not a textarea), never
    // the owner overlay — the collision the old single-field shape would have produced.
    const bakedEl = screen.getByText(BAKED);
    expect(bakedEl.tagName).not.toBe("TEXTAREA");
    // The overlay does appear on screen, but ONLY in the editable textarea (not the panel).
    const overlayEl = screen.getByText(OVERLAY);
    expect(overlayEl.tagName).toBe("TEXTAREA");
    expect(overlayEl).not.toBe(bakedEl);
  });

  it("shows an EDITABLE guidance textarea seeded from the owner overlay (not the baked value)", () => {
    render(
      <MemoryRouter>
        <ScheduleModal editing={sweepDefault()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    const guidance = screen.getByPlaceholderText("always add a failing test first") as HTMLTextAreaElement;
    expect(guidance.hasAttribute("readonly")).toBe(false);
    expect(guidance.hasAttribute("disabled")).toBe(false);
    // Seeded from the OVERLAY, never the baked catalog guidance.
    expect(guidance.value).toBe(OVERLAY);
    expect(guidance.value).not.toBe(BAKED);
  });

  it("submitting sends the edited overlay in the patch input, never the baked value", async () => {
    mockApi.updateSchedule.mockResolvedValue(sweepDefault());
    render(
      <MemoryRouter>
        <ScheduleModal editing={sweepDefault()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.change(screen.getByPlaceholderText("always add a failing test first"), {
      target: { value: "keep the change tiny and reversible" },
    });
    await waitFor(() => expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    const input = mockApi.updateSchedule.mock.calls[0]?.[1];
    expect(input?.guidance).toBe("keep the change tiny and reversible");
    // The baked catalog guidance is never round-tripped through the overlay patch.
    expect(input?.guidance).not.toBe(BAKED);
    // Labels/target stay catalog-owned and are never sent.
    expect(input?.labels).toBeUndefined();
    expect(input?.target).toBeUndefined();
  });

  it("clearing the guidance textarea sends guidance:null (explicit clear), never baked_guidance", async () => {
    mockApi.updateSchedule.mockResolvedValue(sweepDefault({ guidance: null, customized: false }));
    render(
      <MemoryRouter>
        <ScheduleModal editing={sweepDefault()} onClose={vi.fn()} onSaved={vi.fn()} onCloneToEdit={vi.fn()} />
      </MemoryRouter>,
    );
    fireEvent.change(screen.getByPlaceholderText("always add a failing test first"), {
      target: { value: "" },
    });
    await waitFor(() => expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    const input = mockApi.updateSchedule.mock.calls[0]?.[1];
    // A cleared overlay is sent as an EXPLICIT null, not undefined, so the server drops it.
    expect(input?.guidance).toBeNull();
    // The read-only baked catalog guidance is never round-tripped through the overlay patch.
    // (ScheduleInput has no baked_guidance field; assert the emitted patch carries no such key.)
    expect(Object.keys(input ?? {})).not.toContain("baked_guidance");
  });
});

describe("a cloned/user schedule keeps its prompt editable (PRD #589)", () => {
  it("renders the prompt in the editable textarea with no Clone-to-edit lock", () => {
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({
            origin: "user",
            catalog_slug: null,
            target: "prompt",
            prompt: "cloned prompt, now editable",
            labels: null,
          })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
          onCloneToEdit={vi.fn()}
        />
      </MemoryRouter>,
    );
    // The prompt is in the editable textarea, prefilled and writable...
    const textarea = screen.getByPlaceholderText("hunt for flaky tests and open an MR") as HTMLTextAreaElement;
    expect(textarea.value).toBe("cloned prompt, now editable");
    expect(textarea.hasAttribute("readonly")).toBe(false);
    expect(textarea.hasAttribute("disabled")).toBe(false);
    // ...and a user row is not catalog-owned, so there is no Clone-to-edit lock here.
    expect(screen.queryByRole("button", { name: /Clone to edit/ })).toBeNull();
    expect(screen.queryByText("DEFAULT")).toBeNull();
  });
});

// ── PRD #636 M2: multi-repo create fan-out ─────────────────────────────────────
describe("multi-repo create (PRD #636 M2)", () => {
  // Two repos so a create can fan out over both.
  function twoRepos() {
    return {
      repos: [
        { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" },
        { id: "repo-other", path_with_namespace: "vtmocanu/other" },
      ] as unknown as Awaited<ReturnType<typeof api.listRepos>>["repos"],
    };
  }

  it("fans out 2 createSchedule calls carrying the SAME sibling_group_id", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    // The first repo is seeded; select the second so the fan-out spans both.
    fireEvent.click(screen.getByLabelText("vtmocanu/other"));
    // Default target = issue: give a valid number so the form submits.
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledTimes(2));
    const g0 = mockApi.createSchedule.mock.calls[0]?.[1]?.sibling_group_id;
    const g1 = mockApi.createSchedule.mock.calls[1]?.[1]?.sibling_group_id;
    // Both siblings share ONE client-generated id (assert cross-call equality, not a fixed
    // uuid), and it is a non-empty string — the group tag that renders them as one group.
    expect(typeof g0).toBe("string");
    expect(g0).not.toBe("");
    expect(g0).toBe(g1);
  });

  it("a single-repo create carries NO sibling_group_id (standalone)", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    mockApi.createSchedule.mockResolvedValue(schedFixture());
    renderModal();

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    // Leave the seeded single repo selected (N==1).
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledTimes(1));
    // A standalone create must not carry the group tag (→ NULL server-side).
    expect(mockApi.createSchedule.mock.calls[0]?.[1]?.sibling_group_id).toBeUndefined();
  });

  it("create mode renders RepoMultiSelect; edit mode renders the single repoint Select", async () => {
    // Create mode: the multi-select summary is present, the single "Repo" select is not.
    mockApi.listRepos.mockResolvedValue(twoRepos());
    const { unmount } = renderModal();
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    expect(screen.queryByLabelText(/Repos — \d+ selected/)).toBeTruthy();
    // The per-checkbox controls of the multi-select are present (one per repo).
    expect(screen.getByLabelText("vtmocanu/other")).toBeTruthy();
    unmount();

    // Edit mode: the single repoint <Select> is present and the multi-select is absent.
    mockApi.listRepos.mockResolvedValue(twoRepos());
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    expect(screen.getByLabelText("Repo")).toBeTruthy();
    expect(screen.queryByLabelText(/Repos — \d+ selected/)).toBeNull();
  });

  it("surfaces a 'created N of M, K failed' message on partial failure and keeps the modal open", async () => {
    mockApi.listRepos.mockResolvedValue(twoRepos());
    // First create lands, second rejects — Promise.allSettled keeps the landed row.
    mockApi.createSchedule
      .mockResolvedValueOnce(schedFixture())
      .mockRejectedValueOnce(new ApiError(500, "boom"));
    const onSaved = vi.fn();
    render(
      <MemoryRouter>
        <ScheduleModal pinned={undefined} onClose={vi.fn()} onSaved={onSaved} />
      </MemoryRouter>,
    );

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    fireEvent.click(screen.getByLabelText("vtmocanu/other"));
    fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });

    const createBtn = screen.getByRole("button", { name: "Create schedule" });
    await waitFor(() => expect(createBtn.hasAttribute("disabled")).toBe(false));
    fireEvent.click(createBtn);

    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledTimes(2));
    // Partial failure does not roll back; the message names what landed and what failed.
    await waitFor(() => expect(screen.getByText(/Created 1 of 2 schedules; 1 failed\./)).toBeTruthy());
    // The modal stays open (no close/refresh) so the user can read the message.
    expect(onSaved).not.toHaveBeenCalled();
  });

  it("shows a per-repo sweep-warn when a selector label is missing on a selected repo", async () => {
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
        ReturnType<typeof api.listRepos>
      >["repos"],
    });
    // The selector label does not exist on the repo → advisory warn (never blocks create).
    mockApi.checkRepoLabels.mockResolvedValue({ missing: ["bug"] });
    renderModal();

    await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
    // Switch to the sweep target and add the missing selector label.
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    fireEvent.change(screen.getByPlaceholderText("add label…"), { target: { value: "bug" } });
    fireEvent.keyDown(screen.getByPlaceholderText("add label…"), { key: "Enter" });

    // The per-repo SweepLabelWarn checks the label and warns it matches nothing.
    await waitFor(
      () => expect(screen.getByText(/doesn't exist on vtmocanu\/uzi/)).toBeTruthy(),
      { timeout: 2000 },
    );
  });
});

describe("the Next fires preview renders from the mocked endpoint", () => {
  it("shows the server-computed fires, not a client guess", async () => {
    const future = new Date(Date.now() + 2 * 86_400_000 + 3 * 3_600_000).toISOString();
    mockApi.previewSchedule.mockResolvedValue({ fires: [future] });

    renderModal();

    // The debounced effect calls the preview endpoint and renders its result.
    await waitFor(() => expect(mockApi.previewSchedule).toHaveBeenCalled(), { timeout: 2000 });
    await waitFor(() => expect(screen.getByText("in 2d 3h")).toBeTruthy(), { timeout: 2000 });

    // It asked for a recurring preview with the default weekdays cron (canonical form).
    const calls = mockApi.previewSchedule.mock.calls;
    const call = calls[calls.length - 1]?.[0];
    expect(call?.timing).toBe("recurring");
    expect(call?.cron_expr).toBe("0 2 * * 1-5");
  });
});

// PRD #1247 M6/M7: the per-schedule Anthropic credential picker must decide omit-vs-send
// correctly through the build path — an UNRELATED edit omits credential_override so the
// server's seed-and-keep preserves the stored value, an explicit CLEAR sends {mode:"inherit"},
// and a real PICK sends {mode:"pinned", secret_id}. A self_improve schedule never sends one.
function anthropicToken(over: Partial<SecretMeta> = {}): SecretMeta {
  return {
    id: "sec-console",
    kind: "anthropic_token",
    label: "console-key",
    is_default: false,
    enabled: true,
    disabled_at: null,
    auto_eligible: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

describe("the per-schedule credential picker (PRD #1247 M6/M7)", () => {
  it("OMITS credential_override on an unrelated edit (seed-and-keep)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());

    // Touch ONLY the model — the credential picker is left untouched.
    fireEvent.change(screen.getByLabelText("Model (optional)"), { target: { value: "opus" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());

    const input = mockApi.updateSchedule.mock.calls[0]?.[1];
    // The unrelated edit flowed (positive control) and credential_override was omitted.
    expect(input?.model).toBe("opus");
    expect(input?.credential_override).toBeUndefined();
  });

  it("sends {mode:'inherit'} when the user explicitly clears a stored override", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ credential_override: { mode: "auto", label: null } })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());

    const select = screen.getByLabelText("Anthropic token for this schedule") as HTMLSelectElement;
    // Seeded from the stored auto override (positive control before the clear).
    const seededAuto = within(select).getByRole("option", { name: /Auto-select/ }) as HTMLOptionElement;
    expect(select.value).toBe(seededAuto.value);

    // Clear it back to Inherit — an EXPLICIT clear that must reach the validator.
    const inheritOption = within(select).getByRole("option", { name: /Default · worker/ }) as HTMLOptionElement;
    fireEvent.change(select, { target: { value: inheritOption.value } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());

    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.credential_override).toEqual({ mode: "inherit" });
  });

  it("sends {mode:'pinned', secret_id} when the user pins a token", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());

    const select = screen.getByLabelText("Anthropic token for this schedule") as HTMLSelectElement;
    // The token option appears once listSecrets resolves; pin to it.
    const tokenOption = await within(select).findByRole("option", { name: /console-key/ });
    fireEvent.change(select, { target: { value: (tokenOption as HTMLOptionElement).value } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());

    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.credential_override).toEqual({
      mode: "pinned",
      secret_id: "sec-console",
    });
  });

  it("hides the picker and never sends an override for a self_improve schedule", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture({ target: "self_improve" }));
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ origin: "default", target: "self_improve", catalog_slug: "self-improve" })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());

    // The picker is replaced by an explanation, so no token control renders…
    expect(screen.queryByLabelText("Anthropic token for this schedule")).toBeNull();
    const tokenGroup = screen.getByRole("group", { name: "Where it runs: harness, model & token" });
    expect(within(tokenGroup).getByText(SELF_IMPROVE_TOKEN_NOTE)).toBeTruthy();
    expect(tokenGroup.textContent).not.toMatch(/worker['’]s token/i);

    // …and a save never carries a credential override for this lane.
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.credential_override).toBeUndefined();
  });
});

function codexKey(over: Partial<SecretMeta> = {}): SecretMeta {
  return {
    id: "sec-codex",
    kind: "openai_api_key",
    label: "codex-key",
    is_default: true,
    enabled: true,
    disabled_at: null,
    auto_eligible: false,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

// PRD #1429 M4a: the per-schedule harness pin.
describe("the per-schedule harness picker (PRD #1429 M4a)", () => {
  it("hides the picker for a Claude-only user (today's flow, unchanged)", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());
    expect(screen.queryByLabelText("Harness for this schedule")).toBeNull();
    // The Anthropic picker is unaffected.
    expect(screen.getByLabelText("Anthropic token for this schedule")).toBeTruthy();
  });

  it("shows the picker once both harnesses are usable, seeded from the stored pin", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ harness: "codex" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());
    const picker = (await screen.findByLabelText("Harness for this schedule")) as HTMLSelectElement;
    expect(picker.value).toBe("codex");
  });

  it("OMITS harness on an unrelated edit (seed-and-keep)", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ harness: "codex" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());

    // Touch ONLY the model — the harness picker is left untouched.
    fireEvent.change(screen.getByLabelText("Model (optional)"), { target: { value: "gpt-6-astra" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());

    const input = mockApi.updateSchedule.mock.calls[0]?.[1];
    expect(input?.model).toBe("gpt-6-astra");
    expect(input?.harness).toBeUndefined();
  });

  it("sends null when the user explicitly clears a stored pin", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ harness: "codex" })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    const picker = (await screen.findByLabelText("Harness for this schedule")) as HTMLSelectElement;
    fireEvent.change(picker, { target: { value: "inherit" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.harness).toBeNull();
  });

  it("sends the bare harness string when the user pins one", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture());
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    const picker = (await screen.findByLabelText("Harness for this schedule")) as HTMLSelectElement;
    fireEvent.change(picker, { target: { value: "codex" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.harness).toBe("codex");
  });

  it("is allowed (not hidden, not blocked) on a self_improve schedule, unlike credential_override", async () => {
    mockApi.updateSchedule.mockResolvedValue(schedFixture({ target: "self_improve" }));
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal
          editing={schedFixture({ origin: "default", target: "self_improve", catalog_slug: "self-improve" })}
          onClose={vi.fn()}
          onSaved={vi.fn()}
        />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());
    const picker = (await screen.findByLabelText("Harness for this schedule")) as HTMLSelectElement;
    fireEvent.change(picker, { target: { value: "codex" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
    // Unlike credential_override (always undefined for self_improve), harness DOES ride.
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.harness).toBe("codex");
    expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.credential_override).toBeUndefined();
  });

  it("hides the Anthropic token picker and offers the Codex model vocabulary once harness=codex is picked", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    const picker = (await screen.findByLabelText("Harness for this schedule")) as HTMLSelectElement;
    fireEvent.change(picker, { target: { value: "codex" } });

    expect(screen.queryByLabelText("Anthropic token for this schedule")).toBeNull();
    expect(screen.getByText(/spends a Codex credential/)).toBeTruthy();
    const modelSelect = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
    expect(within(modelSelect).getByRole("option", { name: "gpt-6-astra" })).toBeTruthy();
    expect(within(modelSelect).queryByRole("option", { name: "opus" })).toBeNull();
  });

  // Fix 2 (M4a review): a Codex-only owner never sees the harness picker (only one
  // harness is usable — D2), so the schedule's harness pin stays unset/"inherit" even
  // though every run this schedule fires WILL resolve to Codex implicitly. Gating the
  // Anthropic TokenPicker on the raw picker value alone left it visible for this owner.
  it("hides the Anthropic token picker for a Codex-only owner, even with no explicit pin", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listSecrets).toHaveBeenCalled());
    // Single-harness owner: no redundant harness picker either (D2).
    expect(screen.queryByLabelText("Harness for this schedule")).toBeNull();
    expect(screen.queryByLabelText("Anthropic token for this schedule")).toBeNull();
    expect(screen.getByText(/fires on Codex/)).toBeTruthy();
  });

  // PR #1449 review: the model vocabulary must follow the EFFECTIVE harness too. Keyed on
  // the raw pin, an "inherit" schedule that resolves to Codex offered Claude aliases, and
  // the API accepted a pick that claim assembly then dropped for the Codex default.
  it("offers the Codex model vocabulary to a Codex-only owner, even with no explicit pin", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await screen.findByText(/fires on Codex/);
    expect(screen.queryByLabelText("Harness for this schedule")).toBeNull();
    const modelSelect = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
    expect(within(modelSelect).getByRole("option", { name: "gpt-6-astra" })).toBeTruthy();
    expect(within(modelSelect).queryByRole("option", { name: "opus" })).toBeNull();
    expect(modelSelect.options[0]?.text).toBe("Default · your Codex worker model");
  });

  it("labels the model Default by the effective harness (#3255)", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture()} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    const picker = (await screen.findByLabelText("Harness for this schedule")) as HTMLSelectElement;
    const modelSelect = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
    expect(modelSelect.options[0]?.text).toBe("Default · your worker model");
    fireEvent.change(picker, { target: { value: "claude" } });
    expect(modelSelect.options[0]?.text).toBe("Default · your Claude worker model");
    fireEvent.change(picker, { target: { value: "codex" } });
    expect(modelSelect.options[0]?.text).toBe("Default · your Codex worker model");
  });
});

describe("capacity-gated recurring label sweeps", () => {
  function edit(over: Partial<Schedule> = {}) {
    return render(<MemoryRouter><ScheduleModal editing={schedFixture(over)}
      onClose={vi.fn()} onSaved={vi.fn()} /></MemoryRouter>);
  }
  const toggle = () => screen.getByRole("switch", { name: "Limit by unfinished runs" });
  const batch = () => screen.getByRole("spinbutton", { name: "Issues to send at a time" });
  const save = () => fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  it("shares N across standalone/inline controls and sends the pair, nullable N, and both-null clear", async () => {
    edit();
    fireEvent.change(batch(), { target: { value: "7" } });
    fireEvent.click(toggle());
    expect((batch() as HTMLInputElement).value).toBe("7");
    expect(screen.getByRole("group", { name: "When to send issues" }).textContent).toContain("Only send when I have room");
    fireEvent.change(screen.getByLabelText("Unfinished-run limit"), { target: { value: "6" } });
    fireEvent.change(screen.getByLabelText("Room needed to send"), { target: { value: "3" } });
    fireEvent.change(batch(), { target: { value: "" } });
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledWith("sch-1",
      expect.objectContaining({ capacity_limit: 6, capacity_room_needed: 3, max_issues: null })));
    fireEvent.click(toggle());
    expect((batch() as HTMLInputElement).value).toBe("");
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1",
      expect.objectContaining({ capacity_limit: null, capacity_room_needed: null, max_issues: null })));
  });
  it("seeds edits and clears on unsupported target/timing without resurrecting the gate", () => {
    edit({ capacity_limit: 8, capacity_room_needed: 3, max_issues: 2 });
    expect(toggle().getAttribute("aria-checked")).toBe("true");
    expect((screen.getByLabelText("Unfinished-run limit") as HTMLInputElement).value).toBe("8");
    fireEvent.click(screen.getByRole("radio", { name: /Once/ }));
    expect(screen.queryByRole("switch", { name: "Limit by unfinished runs" })).toBeNull();
    fireEvent.click(screen.getByRole("radio", { name: /Recurring/ }));
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    fireEvent.click(toggle());
    fireEvent.click(screen.getByRole("radio", { name: /Prompt/ }));
    expect(screen.queryByRole("switch", { name: "Limit by unfinished runs" })).toBeNull();
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    expect(toggle().getAttribute("aria-checked")).toBe("false");
    save();
    expect(mockApi.updateSchedule).toHaveBeenCalledWith("sch-1",
      expect.objectContaining({ capacity_limit: null, capacity_room_needed: null }));
  });
  it.each([[0, 1], [51, 1], [4, 5], [4, 0], [4.5, 2], [4, 1.5]])("blocks invalid C=%s K=%s", (c, k) => {
    edit({ capacity_limit: 4, capacity_room_needed: 2 });
    fireEvent.change(screen.getByLabelText("Unfinished-run limit"), { target: { value: String(c) } });
    fireEvent.change(screen.getByLabelText("Room needed to send"), { target: { value: String(k) } });
    expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(true);
  });
  it("uses the existing 10000 batch bound, independently of capacity", () => {
    edit({ capacity_limit: 4, capacity_room_needed: 2 });
    fireEvent.change(batch(), { target: { value: "10000" } });
    expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(false);
    fireEvent.change(batch(), { target: { value: "10001" } });
    expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(true);
  });
  it.each(["label", "assigned"])("resolves default selector %s from catalog rather than labels", async (selector_kind) => {
    const catalog = await realMockApi.listScheduleCatalog();
    const entry = catalog.entries.find((e) => e.slug === "bug-triage")!;
    mockApi.listScheduleCatalog.mockResolvedValueOnce({ entries: [{ ...entry, selector_kind }], enablements: [] });
    edit({ origin: "default", catalog_slug: entry.slug, labels: [] });
    await waitFor(() => expect(mockApi.listScheduleCatalog).toHaveBeenCalled());
    if (selector_kind === "label") {
      await waitFor(() => expect(toggle()).toBeTruthy());
      fireEvent.click(toggle());
      save();
      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalledWith("sch-1",
        expect.objectContaining({ capacity_limit: 4, capacity_room_needed: 2 })));
      expect(mockApi.updateSchedule.mock.calls[0][1].target).toBeUndefined();
    } else {
      await waitFor(() => expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(false));
      expect(screen.queryByRole("switch", { name: "Limit by unfinished runs" })).toBeNull();
      expect(batch()).toBeTruthy();
    }
  });
  it.each([{ labels: [] }, { labels: ["bug", "Planned"] }])("allows custom labels %j and fans the pair out to every repo", async ({ labels }) => {
    mockApi.listRepos.mockResolvedValue({ repos: [
      { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" },
      { id: "repo-atlas", path_with_namespace: "vtmocanu/atlas" },
    ] } as Awaited<ReturnType<typeof api.listRepos>>);
    renderModal();
    await waitFor(() => expect(screen.getByRole("checkbox", { name: /vtmocanu\/atlas/ })).toBeTruthy());
    fireEvent.click(screen.getByRole("checkbox", { name: /vtmocanu\/atlas/ }));
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    for (const label of labels) {
      const field = screen.getByPlaceholderText(/add label/i);
      fireEvent.change(field, { target: { value: label } });
      fireEvent.keyDown(field, { key: "Enter" });
    }
    fireEvent.click(toggle());
    fireEvent.click(screen.getByRole("button", { name: /Create schedule/ }));
    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledTimes(2));
    for (const [, input] of mockApi.createSchedule.mock.calls) {
      expect(input).toMatchObject({ labels, capacity_limit: 4, capacity_room_needed: 2, max_issues: 10 });
      expect(input.sibling_group_id).toBeTruthy();
    }
  });
});

describe("selector label removal", () => {
  const name = "Remove the selector label when a run starts";
  function edit(over: Partial<Schedule> = {}) {
    return render(<MemoryRouter><ScheduleModal editing={schedFixture(over)} onClose={vi.fn()} onSaved={vi.fn()} /></MemoryRouter>);
  }
  const save = () => fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  it("seeds stored true and sends explicit false when switched off", async () => {
    edit({ labels: ["on-deck"], remove_label_on_dispatch: true });
    const toggle = screen.getByRole("switch", { name });
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1", expect.objectContaining({ remove_label_on_dispatch: true })));
    fireEvent.click(toggle);
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1", expect.objectContaining({ remove_label_on_dispatch: false })));
  });
  it.each([[[]], [["bug", "other"]], [["uzi"]]])("disables with a visible reason for %j and never sends true", async (labels) => {
    edit({ labels, remove_label_on_dispatch: true });
    expect((screen.getByRole("switch", { name }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(labels.length === 1 ? "The uzi eligibility label cannot be removed." : "Needs a single selector label.")).toBeTruthy();
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1", expect.objectContaining({ remove_label_on_dispatch: false })));
  });
  it("uses the live custom uzi label and allows the old uzi name", () => {
    vi.mocked(useAuth).mockReturnValue({ uziLabel: "runnable" } as ReturnType<typeof useAuth>);
    const view = edit({ labels: ["runnable"] });
    expect((screen.getByRole("switch", { name }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText("The runnable eligibility label cannot be removed.")).toBeTruthy();
    view.unmount();
    edit({ labels: ["uzi"] });
    expect((screen.getByRole("switch", { name }) as HTMLButtonElement).disabled).toBe(false);
  });
  it.each([{ target: "prompt" as const }, { target: "issue" as const }, { timing: "once" as const }])("hides on unsupported target/timing %j", (over) => {
    edit(over);
    expect(screen.queryByRole("switch", { name })).toBeNull();
  });
  it.each(["label", "assigned"])("uses effective default catalog selector %s, with explicit false", async (selector_kind) => {
    const catalog = await realMockApi.listScheduleCatalog();
    const entry = catalog.entries.find((e) => e.slug === "bug-triage")!;
    mockApi.listScheduleCatalog.mockResolvedValueOnce({ entries: [{ ...entry, selector_kind, labels: ["on-deck"] }], enablements: [] });
    edit({ origin: "default", catalog_slug: entry.slug, labels: ["uzi"] });
    if (selector_kind === "label") {
      const toggle = await screen.findByRole("switch", { name });
      expect((toggle as HTMLButtonElement).disabled).toBe(false);
      fireEvent.click(toggle);
      save();
      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1", expect.objectContaining({ remove_label_on_dispatch: true })));
      fireEvent.click(toggle);
    } else {
      await waitFor(() => expect(mockApi.listScheduleCatalog).toHaveBeenCalled());
      expect(screen.queryByRole("switch", { name })).toBeNull();
    }
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1", expect.objectContaining({ remove_label_on_dispatch: false })));
  });
  it("blocks saving during pending catalog load and retains stored true after resolution", async () => {
    let resolve!: (value: Awaited<ReturnType<typeof api.listScheduleCatalog>>) => void;
    mockApi.listScheduleCatalog.mockReturnValueOnce(new Promise((done) => { resolve = done; }));
    edit({ origin: "default", catalog_slug: "bug-triage", labels: [], remove_label_on_dispatch: true });
    save();
    expect((screen.getByRole("button", { name: "Save changes" }) as HTMLButtonElement).disabled).toBe(true);
    expect(mockApi.updateSchedule).not.toHaveBeenCalled();
    resolve(await realMockApi.listScheduleCatalog());
    const toggle = await screen.findByRole("switch", { name });
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    save();
    await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenLastCalledWith("sch-1", expect.objectContaining({ remove_label_on_dispatch: true })));
  });
  it("sends removal on create for a supported custom sweep", async () => {
    mockApi.listRepos.mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "owner/repo" }] } as Awaited<ReturnType<typeof api.listRepos>>);
    renderModal();
    fireEvent.click(screen.getByRole("radio", { name: /Label sweep/ }));
    fireEvent.change(screen.getByPlaceholderText("add label…"), { target: { value: "on-deck" } });
    fireEvent.keyDown(screen.getByPlaceholderText("add label…"), { key: "Enter" });
    fireEvent.click(screen.getByRole("switch", { name }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Create schedule" }).hasAttribute("disabled")).toBe(false));
    fireEvent.click(screen.getByRole("button", { name: "Create schedule" }));
    await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalledWith("repo-uzi", expect.objectContaining({ remove_label_on_dispatch: true })));
  });
});

describe("M2 minute cadence controls", () => {
  it("uses the fixed minute choices, normalizes hours 23 and can return to hours from minutes 30", async () => {
    renderModal();
    const preset = await screen.findByLabelText("Cadence");
    fireEvent.change(preset, { target: { value: "everyNHours" } });
    fireEvent.change(screen.getByLabelText("Every N hours"), { target: { value: "23" } });
    fireEvent.change(preset, { target: { value: "everyNMinutes" } });
    const minutes = screen.getByLabelText("Every N minutes") as HTMLSelectElement;
    expect(Array.from(minutes.options, (o) => Number(o.value))).toEqual([1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30]);
    expect(minutes.value).toBe("10");
    expect((screen.getByLabelText("Cron expression") as HTMLInputElement).value).toBe("*/10 * * * *");
    for (const n of [1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30]) {
      fireEvent.change(minutes, { target: { value: String(n) } });
      expect((screen.getByLabelText("Cron expression") as HTMLInputElement).value).toBe(`*/${n} * * * *`);
    }
    fireEvent.change(preset, { target: { value: "everyNHours" } });
    expect((screen.getByLabelText("Every N hours") as HTMLInputElement).value).toBe("6");
    fireEvent.change(screen.getByLabelText("Cron expression"), { target: { value: "*/40 * * * *" } });
    expect((preset as HTMLSelectElement).value).toBe("custom");
  });
  it.each([["*/10 * * * *", "everyNMinutes"], ["*/40 * * * *", "custom"]])("reopens %s as %s", async (cron, preset) => {
    const row = await realMockApi.enableCatalogSchedule("repo-uzi", "ondeck-sweep");
    render(<MemoryRouter><ScheduleModal editing={{ ...row, cron_expr: cron }} onClose={vi.fn()} onSaved={vi.fn()} /></MemoryRouter>);
    expect((await screen.findByLabelText("Cadence") as HTMLSelectElement).value).toBe(preset);
    if (preset === "everyNMinutes") {
      expect((screen.getByLabelText("Every N minutes") as HTMLSelectElement).value).toBe("10");
    } else {
      expect(screen.queryByLabelText("Every N minutes")).toBeNull();
    }
  });
});

// Issue #3256: the "Where it runs" fieldset words the Default options by what the owner's
// settings and the schedule's own pins imply, without changing any request body.
describe("the Where it runs fieldset (issue #3256)", () => {
  const GROUP = "Where it runs: harness, model & token";
  const OVERFLOW_CLAUDE = "Default · Claude (your default; may overflow to Codex when it fires)";
  const OVERFLOW_CODEX = "Default · Codex (your default; may overflow to Claude when it fires)";

  function settings(over: Record<string, unknown> = {}) {
    mockApi.getMySettings.mockResolvedValue({
      settings: {
        harness_overflow_enabled: false,
        default_harness: null,
        default_model: null,
        default_effort: null,
        judge_model: null,
        summary_model: null,
        appearance_mode: null,
        light_theme: null,
        dark_theme: null,
        typeface: null,
        theme: null,
        ...over,
      },
    } as Awaited<ReturnType<typeof api.getMySettings>>);
  }

  async function open(over: Partial<Schedule> = {}) {
    const view = render(
      <MemoryRouter>
        <ScheduleModal editing={schedFixture({ model: "", ...over })} onClose={vi.fn()} onSaved={vi.fn()} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.getMySettings).toHaveBeenCalled());
    // Let the settings/secrets state land before reading option text.
    await act(async () => {});
    return view;
  }

  const harnessOpts = () =>
    Array.from((screen.getByLabelText("Harness for this schedule") as HTMLSelectElement).options, (o) => o.text);
  const modelDefault = () => (screen.getByLabelText("Model (optional)") as HTMLSelectElement).options[0]?.text;

  it("groups the harness, model, token and subagent controls in one named fieldset", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    await open();
    const group = screen.getByRole("group", { name: GROUP });
    expect(within(group).getByLabelText("Harness for this schedule")).toBeTruthy();
    expect(within(group).getByLabelText("Model (optional)")).toBeTruthy();
    expect(within(group).getByLabelText("Anthropic token for this schedule")).toBeTruthy();
    expect(within(group).getByRole("switch", { name: "Use the run's resolved model for subagents too" })).toBeTruthy();
    expect(within(group).getByText(/Leave a field on Default to follow Settings\./)).toBeTruthy();
  });

  it("never claims effort is pinned by the schedule", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
    await open();
    const dialogText = document.body.textContent ?? "";
    const efforts = (dialogText.match(/[^.]*\beffort\b[^.]*\./gi) ?? []).map((t) => t.trim());
    expect(efforts).toEqual(["Effort is not changed."]);
  });

  it("names the token Default as the worker binding and keeps the Default wording in help", async () => {
    mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
    await open();
    const token = screen.getByLabelText("Anthropic token for this schedule") as HTMLSelectElement;
    expect(token.options[0]?.text).toBe("Default · worker's token (worker binding)");
    expect(screen.getByText(/Leave on Default to follow the worker.s binding\./)).toBeTruthy();
  });

  describe("overflow wording", () => {
    const both = () => mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });

    it.each(["sweep", "issue"] as const)("Claude default, %s target: may overflow to Codex, model Default is unnamed", async (target) => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude", default_claude_model: "opus" });
      await open({ target, issue_iid: target === "issue" ? 7 : null });
      expect(harnessOpts()[0]).toBe(OVERFLOW_CLAUDE);
      expect(modelDefault()).toBe("Default · your worker model");
    });

    it("Codex default: may overflow to Claude, model Default never names the Codex lane, Codex models stay offered", async () => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "codex", default_codex_model: "gpt-6-astra" });
      await open();
      expect(harnessOpts()[0]).toBe(OVERFLOW_CODEX);
      expect(modelDefault()).toBe("Default · your worker model");
      const modelSelect = screen.getByLabelText("Model (optional)") as HTMLSelectElement;
      expect(within(modelSelect).getByRole("option", { name: "gpt-6-astra" })).toBeTruthy();
    });

    it("overflow off: precise labels", async () => {
      both();
      settings({ harness_overflow_enabled: false, default_harness: "claude", default_claude_model: "opus" });
      await open();
      expect(harnessOpts()[0]).toBe("Default · Claude (your default)");
      expect(modelDefault()).toBe("Default · opus (your Claude default)");
    });

    it("overflow off, Codex default: precise Codex lane label", async () => {
      both();
      settings({ default_harness: "codex", default_codex_model: "gpt-6-astra" });
      await open();
      expect(harnessOpts()[0]).toBe("Default · Codex (your default)");
      expect(modelDefault()).toBe("Default · gpt-6-astra (your Codex default)");
    });

    it.each(["prompt", "self_improve", "ci_watch"] as const)("%s target: precise labels even with overflow on", async (target) => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude", default_claude_model: "opus" });
      await open({ target });
      expect(harnessOpts()[0]).toBe("Default · Claude (your default)");
      expect(modelDefault()).toBe("Default · opus (your Claude default)");
    });

    it("no explicit default: automatic wording, neutral model Default", async () => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: null });
      await open();
      expect(harnessOpts()[0]).toBe("Default · automatic (chosen when it fires)");
      expect(modelDefault()).toBe("Default · your worker model");
    });

    it.each(["prompt", "self_improve", "ci_watch"] as const)("no explicit default, %s target: Claude, not automatic", async (target) => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: null, default_claude_model: "opus" });
      await open({ target });
      expect(harnessOpts()[0]).toBe("Default · Claude (no usable default set)");
      expect(modelDefault()).toBe("Default · opus (your Claude default)");
    });

    it("an explicit default that is not usable falls back to automatic wording", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey({ is_default: false })] });
      settings({ harness_overflow_enabled: true, default_harness: "codex" });
      await open();
      // Codex is not usable, so no picker: nothing to label.
      expect(screen.queryByLabelText("Harness for this schedule")).toBeNull();
    });

    it("an explicit harness pin gives a precise model label", async () => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude", default_codex_model: "gpt-6-astra" });
      await open({ harness: "codex" });
      expect(modelDefault()).toBe("Default · gpt-6-astra (your Codex default)");
      // The harness Default option describes choosing Default, where overflow may apply.
      expect(harnessOpts()[0]).toBe("Default · Claude (your default; may overflow to Codex when it fires)");
    });

    it("a model pin removes the overflow wording from the harness Default", async () => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude" });
      await open({ model: "opus" });
      expect(harnessOpts()[0]).toBe("Default · Claude (your default)");
    });

    it.each(["default", "auto"] as const)("a %s token override removes the overflow wording", async (mode) => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude" });
      await open();
      expect(harnessOpts()[0]).toBe(OVERFLOW_CLAUDE);
      fireEvent.change(screen.getByLabelText("Anthropic token for this schedule"), { target: { value: `mode:${mode}` } });
      expect(harnessOpts()[0]).toBe("Default · Claude (your default)");
    });

    it("a pinned token removes the overflow wording", async () => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude" });
      await open();
      fireEvent.change(screen.getByLabelText("Anthropic token for this schedule"), { target: { value: "sec-console" } });
      expect(harnessOpts()[0]).toBe("Default · Claude (your default)");
    });

    it("picking a model in the form removes the overflow wording", async () => {
      both();
      settings({ harness_overflow_enabled: true, default_harness: "claude" });
      await open();
      fireEvent.change(screen.getByLabelText("Model (optional)"), { target: { value: "opus" } });
      expect(harnessOpts()[0]).toBe("Default · Claude (your default)");
    });

    it("Claude-only user: no picker, model Default names the Claude lane", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
      settings({ harness_overflow_enabled: true, default_claude_model: "opus" });
      await open();
      expect(screen.queryByLabelText("Harness for this schedule")).toBeNull();
      expect(modelDefault()).toBe("Default · opus (your Claude default)");
    });

    it("Codex-only user: no picker, model Default names the Codex lane", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [codexKey()] });
      settings({ harness_overflow_enabled: true, default_codex_model: "gpt-6-astra" });
      await open();
      expect(screen.queryByLabelText("Harness for this schedule")).toBeNull();
      expect(modelDefault()).toBe("Default · gpt-6-astra (your Codex default)");
    });

    it("renders a lane value as plain text, not markup", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken()] });
      settings({ default_claude_model: "<b>x</b>" });
      await open();
      expect(modelDefault()).toBe("Default · <b>x</b> (your Claude default)");
    });
  });

  describe("auto-rework Default option", () => {
    const rework = () => (screen.getByLabelText("Auto-rework MR review comments") as HTMLSelectElement).options[0]?.text;

    it.each([
      { value: null, text: "Default · on (your setting)" },
      { value: true, text: "Default · on (your setting)" },
      { value: false, text: "Default · off (your setting)" },
    ])("settings mr_rework_enabled=$value", async ({ value, text }) => {
      settings({ mr_rework_enabled: value });
      await open();
      expect(rework()).toBe(text);
    });

    it("settings not loaded", async () => {
      mockApi.getMySettings.mockRejectedValue(new Error("boom"));
      await open();
      expect(rework()).toBe("Default · your account setting");
      expect((screen.getByLabelText("Auto-rework MR review comments") as HTMLSelectElement).value).toBe("inherit");
    });
  });

  describe("request bodies are unchanged", () => {
    it("untouched overflow-state edit sends the same body as before, without harness/credential/model keys", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
      settings({ harness_overflow_enabled: true, default_harness: "claude", default_claude_model: "opus" });
      mockApi.updateSchedule.mockResolvedValue(schedFixture());
      await open();
      expect(harnessOpts()[0]).toBe(OVERFLOW_CLAUDE);
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
      const body = mockApi.updateSchedule.mock.calls[0]?.[1] as Record<string, unknown>;
      // JSON round trip drops undefined keys, i.e. exactly what goes on the wire.
      expect(JSON.parse(JSON.stringify(body))).toEqual({
        target: "sweep",
        labels: ["bug"],
        max_issues: 10,
        remove_label_on_dispatch: false,
        capacity_limit: null,
        capacity_room_needed: null,
        guidance: null,
        timing: "recurring",
        cron_expr: "0 2 * * 1-5",
        timezone: "UTC",
        auto_approve: true,
        wait_on_limit: true,
        mr_rework_enabled: null,
        model: null,
        override_subagent_model: false,
        repo_id: "repo-uzi",
      });
    });

    it("untouched create sends the same body as before", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
      settings({ harness_overflow_enabled: true, default_harness: "claude" });
      mockApi.listRepos.mockResolvedValue({
        repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
          ReturnType<typeof api.listRepos>
        >["repos"],
      });
      mockApi.createSchedule.mockResolvedValue(schedFixture());
      renderModal();
      await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
      await act(async () => {});
      fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });
      const btn = screen.getByRole("button", { name: "Create schedule" });
      await waitFor(() => expect(btn.hasAttribute("disabled")).toBe(false));
      fireEvent.click(btn);
      await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
      const body = mockApi.createSchedule.mock.calls[0]?.[1] as Record<string, unknown>;
      expect(JSON.parse(JSON.stringify(body))).toEqual({
        target: "issue",
        issue_iid: 142,
        remove_label_on_dispatch: false,
        capacity_limit: null,
        capacity_room_needed: null,
        guidance: null,
        timing: "recurring",
        cron_expr: "0 2 * * 1-5",
        timezone: "UTC",
        auto_approve: true,
        wait_on_limit: true,
        mr_rework_enabled: null,
        model: null,
        override_subagent_model: false,
        enabled: true,
      });
    });

    it("untouched Codex-default overflow-state edit sends the same body as before", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
      settings({ harness_overflow_enabled: true, default_harness: "codex", default_codex_model: "gpt-6-astra" });
      mockApi.updateSchedule.mockResolvedValue(schedFixture());
      await open();
      expect(harnessOpts()[0]).toBe(OVERFLOW_CODEX);
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
      const body = mockApi.updateSchedule.mock.calls[0]?.[1] as Record<string, unknown>;
      expect(JSON.parse(JSON.stringify(body))).toEqual({
        target: "sweep",
        labels: ["bug"],
        max_issues: 10,
        remove_label_on_dispatch: false,
        capacity_limit: null,
        capacity_room_needed: null,
        guidance: null,
        timing: "recurring",
        cron_expr: "0 2 * * 1-5",
        timezone: "UTC",
        auto_approve: true,
        wait_on_limit: true,
        mr_rework_enabled: null,
        model: null,
        override_subagent_model: false,
        repo_id: "repo-uzi",
      });
    });

    it("untouched Codex-default overflow-state create sends the same body as before", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
      settings({ harness_overflow_enabled: true, default_harness: "codex", default_codex_model: "gpt-6-astra" });
      mockApi.listRepos.mockResolvedValue({
        repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as unknown as Awaited<
          ReturnType<typeof api.listRepos>
        >["repos"],
      });
      mockApi.createSchedule.mockResolvedValue(schedFixture());
      renderModal();
      await waitFor(() => expect(mockApi.listRepos).toHaveBeenCalled());
      await act(async () => {});
      fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: "142" } });
      expect(harnessOpts()[0]).toBe(OVERFLOW_CODEX);
      const btn = screen.getByRole("button", { name: "Create schedule" });
      await waitFor(() => expect(btn.hasAttribute("disabled")).toBe(false));
      fireEvent.click(btn);
      await waitFor(() => expect(mockApi.createSchedule).toHaveBeenCalled());
      const body = mockApi.createSchedule.mock.calls[0]?.[1] as Record<string, unknown>;
      expect(JSON.parse(JSON.stringify(body))).toEqual({
        target: "issue",
        issue_iid: 142,
        remove_label_on_dispatch: false,
        capacity_limit: null,
        capacity_room_needed: null,
        guidance: null,
        timing: "recurring",
        cron_expr: "0 2 * * 1-5",
        timezone: "UTC",
        auto_approve: true,
        wait_on_limit: true,
        mr_rework_enabled: null,
        model: null,
        override_subagent_model: false,
        enabled: true,
      });
    });

    it.each([true, false])("subagent toggle submits override_subagent_model=%s", async (initial) => {
      mockApi.updateSchedule.mockResolvedValue(schedFixture());
      await open({ override_subagent_model: !initial });
      fireEvent.click(screen.getByRole("switch", { name: "Use the run's resolved model for subagents too" }));
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
      expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.override_subagent_model).toBe(initial);
    });

    it("self_improve shows the fixed-token note and sends no credential_override", async () => {
      mockApi.listSecrets.mockResolvedValue({ secrets: [anthropicToken(), codexKey()] });
      mockApi.updateSchedule.mockResolvedValue(schedFixture({ target: "self_improve" }));
      await open({ target: "self_improve" });
      const group = screen.getByRole("group", { name: GROUP });
      expect(within(group).getByText(SELF_IMPROVE_TOKEN_NOTE)).toBeTruthy();
      expect(group.textContent).not.toMatch(/worker['’]s token/i);
      expect(screen.queryByLabelText("Anthropic token for this schedule")).toBeNull();
      fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
      await waitFor(() => expect(mockApi.updateSchedule).toHaveBeenCalled());
      expect(mockApi.updateSchedule.mock.calls[0]?.[1]?.credential_override).toBeUndefined();
    });
  });
});
