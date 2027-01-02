// @vitest-environment jsdom
// PRD #4324 M4: Admin → Shared providers. Pins keyless create, name/model-map edit with the
// endpoint shown read-only, retire, the delete confirmation's key and selection counts, and
// the 409 refusals (selected-as-source, name collision). Issue #4633: the engine select
// (Claude by default, or Codex) and the per-engine copy, slots and auth.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AdminSharedProviders } from "./AdminSharedProviders";
import { api, type AdminProviderGrants, type AdminSharedProvider, type ProviderEffortCheck, type ProviderProbe, type User } from "../lib/api";
import { ApiError } from "../lib/apiError";

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      adminListSharedProviders: vi.fn(),
      adminCreateSharedProvider: vi.fn(),
      adminPatchSharedProvider: vi.fn(),
      adminRetireSharedProvider: vi.fn(),
      adminDeleteSharedProvider: vi.fn(),
      adminPutOperatorKey: vi.fn(),
      adminSetOperatorKeyEnabled: vi.fn(),
      adminDeleteOperatorKey: vi.fn(),
      adminTestOperatorKey: vi.fn(),
      adminListProviderGrants: vi.fn(),
      adminPutProviderGrant: vi.fn(),
      adminDeleteProviderGrant: vi.fn(),
      adminSetProviderAllUsers: vi.fn(),
      adminRevokeProviderRecipients: vi.fn(),
      listUsers: vi.fn(),
      listProviders: vi.fn(),
    },
  };
});

const mockApi = vi.mocked(api);
const URL_A = "https://gw.example.com/anthropic";
const URL_B = "https://other.example.com/v1";

function shared(over: Partial<AdminSharedProvider> = {}): AdminSharedProvider {
  return {
    id: "s1",
    name: "platform-gateway",
    engine: "claude",
    retired: false,
    current_revision: 2,
    protocol: "anthropic_messages",
    base_url: URL_A,
    auth_style: "x_api_key",
    model_map: { haiku: { model: "gw-small", context_window: 32768 } },
    credential_mode: "per_user_key",
    selected_user_count: 0,
    attached_key_count: 3,
    operator_all_users: false,
    named_grant_count: 0,
    ...over,
  };
}

function conflict(reason: string): ApiError {
  return new ApiError(409, "server text", { error: "server text", reason });
}

async function renderPage(rows: AdminSharedProvider[] = [shared()]) {
  mockApi.adminListSharedProviders.mockResolvedValue({ providers: rows });
  render(
    <MemoryRouter>
      <AdminSharedProviders />
    </MemoryRouter>,
  );
  if (rows.length) await screen.findByRole("list", { name: "Shared providers" });
  else await screen.findByText("No shared providers yet");
}

const USERS = [
  { id: "u-ana", email: "ana@example.com", display_name: "Ana Pop", is_admin: false, is_active: true },
  { id: "u-bo", email: "bo@example.com", display_name: null, is_admin: false, is_active: true },
  { id: "u-cy", email: "cy@example.com", display_name: "Cy Ion", is_admin: true, is_active: true },
] as User[];

function grantsPage(ids: string[], over: Partial<AdminProviderGrants> = {}): AdminProviderGrants {
  return { operator_all_users: false, named_grant_count: ids.length, grants: ids.map((user_id) => ({ user_id })), next_cursor: null, ...over };
}

beforeEach(() => {
  mockApi.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [URL_A, URL_B], providers: [] });
  mockApi.listUsers.mockResolvedValue({ users: USERS });
  mockApi.adminListProviderGrants.mockResolvedValue(grantsPage([]));
});
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

describe("AdminSharedProviders — list", () => {
  it("shows the counts and the fixed endpoint and auth style without any key field", async () => {
    await renderPage([shared({ selected_user_count: 1, attached_key_count: 3 })]);
    expect(screen.getByTestId("selected-count-s1").textContent).toBe("Selected by 1 user");
    expect(screen.getByTestId("key-count-s1").textContent).toBe("3 personal keys attached");
    const fixed = within(screen.getByTestId("fixed-facts"));
    expect(fixed.getByText("Fixed at creation")).toBeTruthy();
    expect(fixed.getByText(URL_A)).toBeTruthy();
    expect(fixed.getByText("x-api-key")).toBeTruthy();
    expect(screen.queryByLabelText(/key/i)).toBeNull();
  });

  it("renders an untrusted name as plain text", async () => {
    await renderPage([shared({ name: "<img src=x onerror=alert(1)>" })]);
    expect(screen.getByRole("heading", { name: "<img src=x onerror=alert(1)>" })).toBeTruthy();
    expect(document.querySelector("img")).toBeNull();
  });
});

describe("AdminSharedProviders — create", () => {
  it("creates a keyless definition from the allowlist and reloads", async () => {
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: shared({ id: "s2", name: "new-gw" }) });
    await renderPage([]);
    fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
    const form = within(screen.getByRole("form", { name: "New shared provider" }));
    expect(form.queryByLabelText(/key/i)).toBeNull();
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "  new-gw " } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(form.getByLabelText("Auth style"), { target: { value: "x_api_key" } });
    expect(form.getByTestId("auth-advice").textContent).toMatch(/forward each user's key to another host\. Bearer is recommended/);
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.change(form.getByLabelText("Haiku context window"), { target: { value: "32768" } });
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    await waitFor(() =>
      expect(mockApi.adminCreateSharedProvider).toHaveBeenCalledWith({
        engine: "claude",
        name: "new-gw",
        base_url: URL_B,
        auth_style: "x_api_key",
        model_map: { haiku: { model: "gw-small", context_window: 32768 } },
      }),
    );
    expect(await screen.findByText(/Shared provider new-gw created/)).toBeTruthy();
    expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(2);
  });

  it("defaults to Claude, then switching to Codex resets the map and auth and creates a Codex definition", async () => {
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: shared({ id: "s2", name: "codex-gw", engine: "codex", protocol: "openai_responses", auth_style: "bearer" }) });
    await renderPage([]);
    fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
    const form = within(screen.getByRole("form", { name: "New shared provider" }));
    const engine = form.getByLabelText("Engine") as HTMLSelectElement;
    // Before any switch: Claude, its slots and both auth styles.
    expect(engine.value).toBe("claude");
    expect(form.getByTestId("engine-protocol").textContent).toBe("Protocol: Anthropic Messages");
    expect(form.getByLabelText("Haiku model (required)")).toBeTruthy();
    expect(form.queryByLabelText("Default model (required)")).toBeNull();
    const authValues = () => [...(form.getByLabelText("Auth style") as HTMLSelectElement).options].map((o) => o.value);
    expect(authValues()).toEqual(["bearer", "x_api_key"]);
    fireEvent.change(form.getByLabelText("Auth style"), { target: { value: "x_api_key" } });
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "typed-before-switch" } });

    fireEvent.change(engine, { target: { value: "codex" } });
    expect(form.getByTestId("engine-protocol").textContent).toBe("Protocol: OpenAI Responses");
    expect(authValues()).toEqual(["bearer"]);
    expect((form.getByLabelText("Auth style") as HTMLSelectElement).value).toBe("bearer");
    expect(form.queryByLabelText("Haiku model (required)")).toBeNull();
    const advice = form.getByTestId("auth-advice").textContent ?? "";
    expect(advice).toMatch(/Codex runtime redirects may forward request bodies and authentication headers/);
    expect(advice).not.toMatch(/but not another host/);

    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "codex-gw" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    expect((await form.findByRole("alert")).textContent).toBe("Default model is required.");
    expect(mockApi.adminCreateSharedProvider).not.toHaveBeenCalled();

    fireEvent.change(form.getByLabelText("Default model (required)"), { target: { value: "gw-code" } });
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    await waitFor(() =>
      expect(mockApi.adminCreateSharedProvider).toHaveBeenCalledWith({
        engine: "codex",
        name: "codex-gw",
        base_url: URL_B,
        auth_style: "bearer",
        model_map: { default: { model: "gw-code" } },
      }),
    );
  });

  it("validates locally before calling the server", async () => {
    await renderPage([]);
    fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
    const form = within(screen.getByRole("form", { name: "New shared provider" }));
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "gw" } });
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    expect((await form.findByRole("alert")).textContent).toBe("Pick a base URL.");
    expect(mockApi.adminCreateSharedProvider).not.toHaveBeenCalled();
  });

  it("explains a 409 name collision inside the form", async () => {
    mockApi.adminCreateSharedProvider.mockRejectedValue(conflict("provider_name_taken"));
    await renderPage([]);
    fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
    const form = within(screen.getByRole("form", { name: "New shared provider" }));
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "Platform-Gateway" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_A } });
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    expect((await form.findByRole("alert")).textContent).toMatch(/A shared provider with that name already exists\. Shared names are unique regardless of case/);
  });

  it("offers no create when custom providers are off", async () => {
    mockApi.listProviders.mockResolvedValue({ enabled: false, allowed_base_urls: [], providers: [] });
    await renderPage([]);
    expect(screen.getByText(/UZI_PROVIDER_ALLOWED_BASE_URLS/)).toBeTruthy();
    expect((screen.getByRole("button", { name: "New shared provider" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("AdminSharedProviders — edit", () => {
  it("edits name and model map, with the endpoint read-only, sending only what changed", async () => {
    mockApi.adminPatchSharedProvider.mockResolvedValue({ provider: shared({ name: "renamed" }) });
    await renderPage();
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    expect(form.queryByLabelText("Base URL")).toBeNull();
    expect(form.queryByLabelText("Auth style")).toBeNull();
    expect(within(form.getByTestId("fixed-facts")).getByText(URL_A)).toBeTruthy();
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "renamed" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.adminPatchSharedProvider).toHaveBeenCalledWith("s1", { name: "renamed" }));
    expect(await screen.findByText("Changes to renamed saved.")).toBeTruthy();
  });

  it("sends a model-map-only change without the name", async () => {
    mockApi.adminPatchSharedProvider.mockResolvedValue({ provider: shared() });
    await renderPage();
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.change(form.getByLabelText("Sonnet model"), { target: { value: "gw-large" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() =>
      expect(mockApi.adminPatchSharedProvider).toHaveBeenCalledWith("s1", {
        model_map: { haiku: { model: "gw-small", context_window: 32768 }, sonnet: { model: "gw-large" } },
      }),
    );
  });

  it("explains a 409 name collision on rename", async () => {
    mockApi.adminPatchSharedProvider.mockRejectedValue(conflict("provider_name_taken"));
    await renderPage();
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "taken" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    expect((await form.findByRole("alert")).textContent).toMatch(/A shared provider with that name already exists/);
  });

  it("labels a Codex definition by its engine and edits it with the Codex slots", async () => {
    const codex = shared({ engine: "codex", protocol: "openai_responses", auth_style: "bearer", model_map: { default: { model: "gw-code" } } });
    mockApi.adminPatchSharedProvider.mockResolvedValue({ provider: codex });
    await renderPage([codex]);
    expect(screen.getByText("Codex, OpenAI Responses, revision 2")).toBeTruthy();
    expect(screen.getByText(/^Default:/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    expect(form.queryByLabelText("Haiku model (required)")).toBeNull();
    expect((form.getByLabelText("Default model (required)") as HTMLInputElement).value).toBe("gw-code");
    fireEvent.change(form.getByLabelText("gpt-6-luna model"), { target: { value: "gw-luna" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() =>
      expect(mockApi.adminPatchSharedProvider).toHaveBeenCalledWith("s1", {
        model_map: { default: { model: "gw-code" }, "gpt-6-luna": { model: "gw-luna" } },
      }),
    );
  });

  it("offers no edit or retire on a retired definition, only delete", async () => {
    await renderPage([shared({ retired: true })]);
    expect(screen.getByText("Retired")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Edit platform-gateway" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Retire platform-gateway" })).toBeNull();
    expect(screen.getByRole("button", { name: "Delete platform-gateway" })).toBeTruthy();
  });
});

describe("AdminSharedProviders — retire", () => {
  it("asks for confirmation, explains the effect, then retires", async () => {
    mockApi.adminRetireSharedProvider.mockResolvedValue({ provider: shared({ retired: true }) });
    await renderPage([shared({ selected_user_count: 2 })]);
    fireEvent.click(screen.getByRole("button", { name: "Retire platform-gateway" }));
    expect(mockApi.adminRetireSharedProvider).not.toHaveBeenCalled();
    const box = within(screen.getByRole("group", { name: "Confirm retiring platform-gateway" }));
    expect(box.getByText(/2 users keep it selected but cannot use it/)).toBeTruthy();
    expect(box.getByText(/runs already started keep their binding/)).toBeTruthy();
    expect(document.activeElement).toBe(box.getByRole("button", { name: "Cancel" }));
    fireEvent.click(box.getByRole("button", { name: "Retire definition" }));
    await waitFor(() => expect(mockApi.adminRetireSharedProvider).toHaveBeenCalledWith("s1"));
    expect(await screen.findByText("platform-gateway retired.")).toBeTruthy();
  });
});

describe("AdminSharedProviders — delete", () => {
  it("warns how many keys go with it, then reports the deleted key count", async () => {
    mockApi.adminDeleteSharedProvider.mockResolvedValue({ deleted: true, deleted_key_count: 3 });
    await renderPage([shared({ selected_user_count: 0, attached_key_count: 3 })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete platform-gateway" }));
    expect(mockApi.adminDeleteSharedProvider).not.toHaveBeenCalled();
    const group = screen.getByRole("group", { name: "Confirm deleting platform-gateway" });
    const box = within(group);
    expect(box.getByTestId("delete-keys-s1").textContent).toMatch(/This also deletes 3 personal keys users attached to it/);
    expect(box.getByTestId("delete-selected-s1").textContent).toBe("No user has it selected as their Claude source.");
    const confirm = box.getByRole("button", { name: "Delete definition and keys" });
    // Focus starts on the safe choice, so an Enter right after opening cannot delete.
    expect(document.activeElement).toBe(box.getByRole("button", { name: "Cancel" }));
    fireEvent.click(confirm);
    await waitFor(() => expect(mockApi.adminDeleteSharedProvider).toHaveBeenCalledWith("s1"));
    expect(await screen.findByText("platform-gateway deleted, with 3 attached keys.")).toBeTruthy();
  });

  it("shows the selected-user count and refuses to confirm while anyone has it selected", async () => {
    await renderPage([shared({ selected_user_count: 2, attached_key_count: 1 })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete platform-gateway" }));
    const box = within(screen.getByRole("group", { name: "Confirm deleting platform-gateway" }));
    // The refusal leads; the confirm box never asks a question it will refuse to act on.
    const lead = box.getByTestId("delete-selected-s1");
    expect(lead.textContent).toMatch(/^platform-gateway can't be deleted yet: 2 users have it selected as their Claude source\./);
    expect(box.queryByText(/Delete platform-gateway\?/)).toBeNull();
    expect(lead.compareDocumentPosition(box.getByTestId("delete-keys-s1")) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(box.getByTestId("delete-keys-s1").textContent).toMatch(/would also delete 1 personal key users attached/);
    expect((box.getByRole("button", { name: "Delete definition and keys" }) as HTMLButtonElement).disabled).toBe(true);
    expect(document.activeElement).toBe(box.getByRole("button", { name: "Cancel" }));
  });

  it("does not tell the admin to retire an already-retired definition that is still selected", async () => {
    await renderPage([shared({ retired: true, selected_user_count: 1, attached_key_count: 1 })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete platform-gateway" }));
    const box = within(screen.getByRole("group", { name: "Confirm deleting platform-gateway" }));
    const lead = box.getByTestId("delete-selected-s1").textContent ?? "";
    expect(lead).toMatch(/1 user has it selected as their Claude source\. Ask them to choose another source\./);
    expect(lead).not.toMatch(/Retire it/);
  });

  it("names the Codex source for a Codex definition in the delete confirmation and its refusal", async () => {
    const codex = (over: Partial<AdminSharedProvider>) => shared({ engine: "codex", protocol: "openai_responses", auth_style: "bearer", model_map: { default: { model: "gw" } }, ...over });
    mockApi.adminDeleteSharedProvider.mockRejectedValue(conflict("provider_in_use_as_source"));
    await renderPage([codex({ selected_user_count: 0 })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete platform-gateway" }));
    const group = screen.getByRole("group", { name: "Confirm deleting platform-gateway" });
    expect(within(group).getByTestId("delete-selected-s1").textContent).toBe("No user has it selected as their Codex source.");
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [codex({ selected_user_count: 2 })] });
    fireEvent.click(within(group).getByRole("button", { name: "Delete definition and keys" }));
    expect((await within(group).findByRole("alert")).textContent).toMatch(/selected as their Codex source/);
    await waitFor(() =>
      expect(screen.getByTestId("delete-selected-s1").textContent).toMatch(/2 users have it selected as their Codex source\./),
    );
  });

  it("reloads on a 404, so a definition another admin deleted leaves no ghost card", async () => {
    mockApi.adminDeleteSharedProvider.mockRejectedValue(new ApiError(404, "not found", { error: "not found" }));
    await renderPage([shared({ selected_user_count: 0 })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete platform-gateway" }));
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [] });
    const group = screen.getByRole("group", { name: "Confirm deleting platform-gateway" });
    fireEvent.click(within(group).getByRole("button", { name: "Delete definition and keys" }));
    expect(await screen.findByText("No shared providers yet")).toBeTruthy();
    expect(screen.queryByTestId("selected-count-s1")).toBeNull();
    expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(2);
  });

  it("reloads on a 404 from retire too", async () => {
    mockApi.adminRetireSharedProvider.mockRejectedValue(new ApiError(404, "not found", { error: "not found" }));
    await renderPage([shared()]);
    fireEvent.click(screen.getByRole("button", { name: "Retire platform-gateway" }));
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [] });
    fireEvent.click(within(screen.getByRole("group", { name: "Confirm retiring platform-gateway" })).getByRole("button", { name: "Retire definition" }));
    expect(await screen.findByText("No shared providers yet")).toBeTruthy();
  });

  it("surfaces a 409 in-use refusal from stale counts inside the confirmation and refreshes them", async () => {
    mockApi.adminDeleteSharedProvider.mockRejectedValue(conflict("provider_in_use_as_source"));
    await renderPage([shared({ selected_user_count: 0 })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete platform-gateway" }));
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [shared({ selected_user_count: 1 })] });
    const group = screen.getByRole("group", { name: "Confirm deleting platform-gateway" });
    fireEvent.click(within(group).getByRole("button", { name: "Delete definition and keys" }));
    expect((await within(group).findByRole("alert")).textContent).toMatch(
      /Delete refused: at least one user still has this definition selected as their Claude source/,
    );
    await waitFor(() => expect(screen.getByTestId("selected-count-s1").textContent).toBe("Selected by 1 user"));
    expect(screen.getByRole("group", { name: "Confirm deleting platform-gateway" })).toBeTruthy();
  });
});

// PRD #4540 M3: organization-funded (operator_key) definitions.
function operator(over: Partial<AdminSharedProvider> = {}): AdminSharedProvider {
  return shared({
    id: "o1",
    name: "org-gateway",
    credential_mode: "operator_key",
    attached_key_count: 0,
    auth_style: "bearer",
    operator_key: { present: true, enabled: true, set_at: "2026-11-20T10:00:00Z" },
    ...over,
  });
}

function codexOperator(over: Partial<AdminSharedProvider> = {}): AdminSharedProvider {
  return operator({
    id: "c1",
    name: "codex-org",
    engine: "codex",
    protocol: "openai_responses",
    model_map: { default: { model: "gw-code" } },
    ...over,
  });
}

async function openOperatorForm() {
  await renderPage([]);
  fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
  const form = within(screen.getByRole("form", { name: "New shared provider" }));
  fireEvent.change(form.getByLabelText("Credential source"), { target: { value: "operator_key" } });
  return form;
}

describe("AdminSharedProviders — organization key create", () => {
  it("offers an organization key on both engines and resets mode, acknowledgment, model map and auth when switching", async () => {
    const form = await openOperatorForm();
    const source = form.getByLabelText("Credential source") as HTMLSelectElement;
    const engine = form.getByLabelText("Engine");
    expect([...source.options].map((o) => o.value)).toEqual(["per_user_key", "operator_key"]);
    fireEvent.change(form.getByLabelText("Auth style"), { target: { value: "x_api_key" } });
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "claude-draft" } });
    fireEvent.click(form.getByRole("checkbox", { name: /acknowledge/i }));

    fireEvent.change(engine, { target: { value: "codex" } });
    expect(source.value).toBe("per_user_key");
    expect([...source.options].map((o) => o.value)).toEqual(["per_user_key", "operator_key"]);
    expect(form.queryByRole("group", { name: "Organization key disclosures" })).toBeNull();
    const auth = form.getByLabelText("Auth style") as HTMLSelectElement;
    expect(auth.value).toBe("bearer");
    expect([...auth.options].map((o) => o.value)).toEqual(["bearer"]);
    expect(form.queryByLabelText("Haiku model (required)")).toBeNull();
    fireEvent.change(form.getByLabelText("Default model (required)"), { target: { value: "codex-draft" } });
    fireEvent.change(source, { target: { value: "operator_key" } });
    const checkbox = () => form.getByRole("checkbox", { name: /acknowledge/i }) as HTMLInputElement;
    expect(checkbox().checked).toBe(false);
    fireEvent.click(checkbox());

    fireEvent.change(engine, { target: { value: "claude" } });
    expect(source.value).toBe("per_user_key");
    expect((form.getByLabelText("Haiku model (required)") as HTMLInputElement).value).toBe("");
    fireEvent.change(source, { target: { value: "operator_key" } });
    expect(checkbox().checked).toBe(false);
  });

  it("shows the Codex trust terms and creates an organization-funded Responses definition only after acknowledgment", async () => {
    const form = await openOperatorForm();
    fireEvent.change(form.getByLabelText("Engine"), { target: { value: "codex" } });
    fireEvent.change(form.getByLabelText("Credential source"), { target: { value: "operator_key" } });
    const group = within(form.getByRole("group", { name: "Organization key disclosures" }));
    expect(group.getByTestId("access-notice-new").textContent).toBe(
      "No user can see or use this definition until you grant access; granted users' runs receive the organization key. These terms apply to every user you grant access to.",
    );
    expect(group.getByTestId("disclosure-redirect").textContent).toMatch(
      /^Granted users' Codex runs hold the key, and the Codex runtime may forward request bodies and, depending on redirect handling, the Bearer key beyond the allowlisted gateway\. Admin Test refuses redirects\./,
    );
    expect(group.getByTestId("disclosure-product-token").textContent).toBe("Delegated Codex jobs cannot use this key.");
    expect(form.getByTestId("auth-advice").textContent).toBe(
      "Granted users' Codex runs send the organization key as a Bearer token. Use only a gateway you trust not to redirect: allowlist admission is not confinement to that host.",
    );
    expect(group.getByRole("checkbox", { name: "I acknowledge these terms for every user I grant this key to." })).toBeTruthy();
    expect(group.getByTestId("disclosure-copy").textContent).toMatch(/copy it.*per-key spend limits/i);
    expect(group.getByTestId("disclosure-shared-identity").textContent).toMatch(/shared identity.*expose recipients' work/i);
    expect(group.getByTestId("disclosure-authorized-users").textContent).toMatch(/organization's authorized users/i);
    expect(form.getByTestId("engine-protocol").textContent).toMatch(/OpenAI Responses/);

    const row = codexOperator({ operator_key: { present: false, enabled: false } });
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: row });
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [row] });
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "codex-org" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(form.getByLabelText("Default model (required)"), { target: { value: "gw-code" } });
    const save = form.getByRole("button", { name: "Create shared provider" }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    fireEvent.click(save);
    expect(mockApi.adminCreateSharedProvider).not.toHaveBeenCalled();
    fireEvent.click(group.getByRole("checkbox", { name: /acknowledge/i }));
    fireEvent.click(save);
    expect(await screen.findByText("Shared provider codex-org created. Set its organization key and grant access next: no user can see or use it until you do.")).toBeTruthy();
    expect(mockApi.adminCreateSharedProvider).toHaveBeenCalledWith({
      engine: "codex",
      name: "codex-org",
      base_url: URL_B,
      auth_style: "bearer",
      model_map: { default: { model: "gw-code" } },
      credential_mode: "operator_key",
      acknowledge_recipient_trust: true,
    });
    const keyPanel = within(await screen.findByTestId("operator-key-c1"));
    expect(keyPanel.getByRole("button", { name: "Set organization key for codex-org" })).toBeTruthy();
    expect((keyPanel.getByRole("button", { name: "Test organization key for codex-org" }) as HTMLButtonElement).disabled).toBe(true);
    // The new card loads the admin user list for its grant picker, like a Claude one.
    expect(await within(screen.getByTestId("recipients-c1")).findByLabelText("Grant access to a user")).toBeTruthy();
    expect(mockApi.listUsers).toHaveBeenCalledTimes(1);
  });

  it("shows no disclosures for per-user keys", async () => {
    await renderPage([]);
    fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
    const form = within(screen.getByRole("form", { name: "New shared provider" }));
    expect(form.queryByRole("group", { name: "Organization key disclosures" })).toBeNull();
    expect(form.queryByLabelText(/acknowledge/i)).toBeNull();
  });

  const disclosures: [string, RegExp][] = [
    ["disclosure-copy", /receive the key and can copy it.*revoking access in uzi does not take copies back.*rotating the key at the gateway/i],
    ["disclosure-redirect", /redirecting gateway can forward request bodies to the redirect host.*same-host sibling path.*another host with the x_api_key.*Bearer is recommended/i],
    ["disclosure-product-token", /external product's job token.*can spend the key/i],
    ["disclosure-shared-identity", /shared identity.*requests, logs or batches.*expose recipients' work/i],
    ["disclosure-secret-key", /rotating UZI_SECRET_KEY invalidates the stored key/i],
    ["disclosure-authorized-users", /restricted to the organization's authorized users/i],
  ];
  it.each(disclosures)("states disclosure %s", async (testId, pattern) => {
    const form = await openOperatorForm();
    const group = within(form.getByRole("group", { name: "Organization key disclosures" }));
    expect(group.getByTestId(testId).textContent).toMatch(pattern);
  });

  it("lists exactly the six disclosures", async () => {
    const form = await openOperatorForm();
    const group = form.getByRole("group", { name: "Organization key disclosures" });
    expect(group.querySelectorAll("li").length).toBe(6);
  });

  it("keeps Save disabled until the acknowledgment is checked, then sends it", async () => {
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: operator() });
    const form = await openOperatorForm();
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "org-gateway" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    const save = form.getByRole("button", { name: "Create shared provider" }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    const ack = form.getByRole("checkbox", { name: /acknowledge/i }) as HTMLInputElement;
    expect(ack.checked).toBe(false);
    fireEvent.click(ack);
    expect(save.disabled).toBe(false);
    fireEvent.click(ack);
    expect(save.disabled).toBe(true);
    fireEvent.click(ack);
    fireEvent.click(save);
    await waitFor(() =>
      expect(mockApi.adminCreateSharedProvider).toHaveBeenCalledWith({
        engine: "claude",
        name: "org-gateway",
        base_url: URL_B,
        auth_style: "bearer",
        model_map: { haiku: { model: "gw-small" } },
        credential_mode: "operator_key",
        acknowledge_recipient_trust: true,
      }),
    );
  });

  it("drops the acknowledgment when the choice goes back to per-user keys", async () => {
    const form = await openOperatorForm();
    fireEvent.click(form.getByRole("checkbox", { name: /acknowledge/i }));
    fireEvent.change(form.getByLabelText("Credential source"), { target: { value: "per_user_key" } });
    expect((form.getByRole("button", { name: "Create shared provider" }) as HTMLButtonElement).disabled).toBe(false);
    fireEvent.change(form.getByLabelText("Credential source"), { target: { value: "operator_key" } });
    expect((form.getByRole("checkbox", { name: /acknowledge/i }) as HTMLInputElement).checked).toBe(false);
    expect((form.getByRole("button", { name: "Create shared provider" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

// A promise the test settles by hand, so an API reply lands exactly when the test says.
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

describe("AdminSharedProviders — organization key card", () => {
  it("shows the mode, key status and last Test result, and keeps per-user counts off the card", async () => {
    await renderPage([
      operator({ operator_key: { present: true, enabled: false, set_at: "2026-11-20T10:00:00Z", probe: { auth_result: "ok", tool_result: "passed", probed_at: "2026-11-21T00:00:00Z" } } }),
    ]);
    expect(screen.getByTestId("credential-mode-o1").textContent).toBe("Organization key");
    expect(screen.getByTestId("key-status-o1").textContent).toMatch(/Key set, disabled/);
    expect(screen.getByTestId("key-status-o1").textContent).toMatch(/Set /);
    const probe = screen.getByTestId("probe-results-o1").textContent ?? "";
    expect(probe).toMatch(/Authentication worked/);
    expect(probe).toMatch(/Tool use passed/);
    expect(screen.queryByTestId("key-count-o1")).toBeNull();
  });

  it("says when there is no key or no Test yet", async () => {
    await renderPage([operator({ operator_key: { present: false, enabled: false } })]);
    expect(screen.getByTestId("key-status-o1").textContent).toMatch(/No key set/);
    expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/);
    expect(screen.queryByRole("button", { name: /Disable/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /Delete organization key/ })).toBeNull();
    expect((screen.getByRole("button", { name: "Test organization key for org-gateway" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("leaves a per-user card without any organization key controls", async () => {
    await renderPage([shared()]);
    expect(screen.queryByLabelText("Organization key")).toBeNull();
    expect(screen.queryByTestId("credential-mode-s1")).toBeNull();
  });

  it("sets a key through a password input, never echoes it, and clears the input", async () => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator() });
    await renderPage([operator({ operator_key: { present: false, enabled: false } })]);
    const input = screen.getByLabelText("Organization key") as HTMLInputElement;
    expect(input.type).toBe("password");
    expect(input.autocomplete).toBe("new-password");
    const save = screen.getByRole("button", { name: "Set organization key for org-gateway" }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    fireEvent.change(input, { target: { value: "org-secret-value" } });
    expect(save.disabled).toBe(false);
    fireEvent.click(save);
    await waitFor(() => expect(mockApi.adminPutOperatorKey).toHaveBeenCalledWith("o1", "org-secret-value"));
    await waitFor(() => expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(2));
    expect(await screen.findByText(/Organization key for org-gateway saved/)).toBeTruthy();
    expect((screen.getByLabelText("Organization key") as HTMLInputElement).value).toBe("");
    expect(document.body.textContent).not.toContain("org-secret-value");
  });

  it("clears the typed key even when the save is refused", async () => {
    mockApi.adminPutOperatorKey.mockRejectedValue(new ApiError(400, "bad key", { error: "bad key" }));
    await renderPage([operator()]);
    fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "org-secret-value" } });
    fireEvent.click(screen.getByRole("button", { name: "Replace organization key for org-gateway" }));
    expect(await screen.findByText("bad key")).toBeTruthy();
    expect((screen.getByLabelText("Organization key") as HTMLInputElement).value).toBe("");
  });

  it("disables and enables the key with the effect stated", async () => {
    mockApi.adminSetOperatorKeyEnabled.mockResolvedValue({ provider: operator() });
    await renderPage([operator()]);
    expect(screen.getByTestId("disable-effect-o1").textContent).toMatch(
      /stops everyone at the next claim.*copies recipients already obtained are not revoked/i,
    );
    fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
    await waitFor(() => expect(mockApi.adminSetOperatorKeyEnabled).toHaveBeenCalledWith("o1", false));
  });

  it("enables a disabled key", async () => {
    mockApi.adminSetOperatorKeyEnabled.mockResolvedValue({ provider: operator() });
    await renderPage([operator({ operator_key: { present: true, enabled: false } })]);
    fireEvent.click(screen.getByRole("button", { name: "Enable organization key for org-gateway" }));
    await waitFor(() => expect(mockApi.adminSetOperatorKeyEnabled).toHaveBeenCalledWith("o1", true));
  });

  it("deletes the key only after a confirmation that opens on Cancel and names the limit", async () => {
    mockApi.adminDeleteOperatorKey.mockResolvedValue({ provider: operator({ operator_key: { present: false, enabled: false } }) });
    await renderPage([operator()]);
    fireEvent.click(screen.getByRole("button", { name: "Delete organization key for org-gateway" }));
    expect(mockApi.adminDeleteOperatorKey).not.toHaveBeenCalled();
    const group = screen.getByRole("group", { name: "Confirm deleting the organization key of org-gateway" });
    expect(group.textContent).toMatch(/everyone stops at the next claim.*copies recipients already obtained are not taken back/i);
    expect(document.activeElement).toBe(within(group).getByRole("button", { name: "Cancel" }));
    fireEvent.click(within(group).getByRole("button", { name: "Delete key" }));
    await waitFor(() => expect(mockApi.adminDeleteOperatorKey).toHaveBeenCalledWith("o1"));
  });

  it("runs Test and shows its result, naming that it uses the key", async () => {
    const probe = { auth_result: "rejected" as const, tool_result: "not_run" as const, probed_at: "2026-11-21T00:00:00Z" };
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe });
    await renderPage([operator()]);
    // The result shown is the server's, read back after the Test.
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator({ operator_key: { present: true, enabled: true, probe } })] });
    expect(screen.getByTestId("test-effect-o1").textContent).toBe(
      "Makes up to three small requests to the gateway with this key: an authentication check, a single-tool check, then an effort check at the level you choose.",
    );
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    await waitFor(() => expect(mockApi.adminTestOperatorKey).toHaveBeenCalledWith("o1", undefined));
    await waitFor(() => expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Authentication rejected/));
  });

  const OK_PROBE = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
  const withProbe = (over: Partial<AdminSharedProvider> = {}) =>
    operator({ operator_key: { present: true, enabled: true, probe: OK_PROBE }, ...over });

  // Renders a card, runs a Test, and leaves the server's reloaded read showing the result.
  async function testedCard() {
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe: OK_PROBE });
    await renderPage([operator()]);
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [withProbe()] });
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    await waitFor(() => expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Authentication worked/));
  }

  it("drops a shown Test result when a later key write reloads the card without one", async () => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator() });
    await testedCard();
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator()] });
    fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "next-key" } });
    fireEvent.click(screen.getByRole("button", { name: "Replace organization key for org-gateway" }));
    await waitFor(() => expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/));
  });

  it("shows no stale Test result after Retire, once the server read hides it", async () => {
    mockApi.adminRetireSharedProvider.mockResolvedValue({ provider: operator({ retired: true }) });
    await testedCard();
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator({ retired: true })] });
    fireEvent.click(screen.getByRole("button", { name: "Retire org-gateway" }));
    fireEvent.click(screen.getByRole("button", { name: "Retire definition" }));
    await waitFor(() => expect(screen.getByTestId("test-effect-o1").textContent).toMatch(/A retired definition cannot be tested/));
    expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/);
    expect(screen.getByTestId("probe-results-o1").textContent).not.toMatch(/Authentication worked/);
  });

  it("shows no stale Test result after a model-map edit makes a new revision", async () => {
    mockApi.adminPatchSharedProvider.mockResolvedValue({ provider: operator({ current_revision: 2 }) });
    await testedCard();
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator({ current_revision: 2 })] });
    fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit org-gateway" }));
    fireEvent.change(form.getByLabelText("Sonnet model"), { target: { value: "gw-large" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.adminPatchSharedProvider).toHaveBeenCalled());
    await waitFor(() => expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/));
    expect(screen.getByTestId("probe-results-o1").textContent).not.toMatch(/Authentication worked/);
  });

  it("shows the written key state and no old verdict when the refresh after a replace fails", async () => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator() });
    await testedCard();
    mockApi.adminListSharedProviders.mockRejectedValue(new Error("network down"));
    fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "next-key" } });
    fireEvent.click(screen.getByRole("button", { name: "Replace organization key for org-gateway" }));
    await waitFor(() => expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/));
    expect(screen.getByTestId("probe-results-o1").textContent).not.toMatch(/Authentication worked/);
  });

  it("shows the key disabled and no old verdict when the refresh after a disable fails", async () => {
    mockApi.adminSetOperatorKeyEnabled.mockResolvedValue({ provider: operator({ operator_key: { present: true, enabled: false } }) });
    await testedCard();
    mockApi.adminListSharedProviders.mockRejectedValue(new Error("network down"));
    fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
    await waitFor(() => expect(screen.getByTestId("key-status-o1").textContent).toMatch(/Key set, disabled/));
    expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/);
  });

  it("shows the key gone when the refresh after a key delete fails", async () => {
    mockApi.adminDeleteOperatorKey.mockResolvedValue({ provider: operator({ operator_key: { present: false, enabled: false } }) });
    await testedCard();
    mockApi.adminListSharedProviders.mockRejectedValue(new Error("network down"));
    fireEvent.click(screen.getByRole("button", { name: "Delete organization key for org-gateway" }));
    const group = screen.getByRole("group", { name: "Confirm deleting the organization key of org-gateway" });
    fireEvent.click(within(group).getByRole("button", { name: "Delete key" }));
    await waitFor(() => expect(screen.getByTestId("key-status-o1").textContent).toMatch(/No key set/));
    expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/);
  });

  it("shows this Test's result when the refresh after a Test fails", async () => {
    const probe = { auth_result: "rejected" as const, tool_result: "not_run" as const, probed_at: "2026-11-21T00:00:00Z" };
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe });
    await renderPage([operator()]);
    mockApi.adminListSharedProviders.mockRejectedValue(new Error("network down"));
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    await waitFor(() => expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Authentication rejected/));
  });

  // A key action still in flight when the admin clicks Edit: the edit form replaces the card, so
  // the panel that started the action unmounts, and its reply lands on a page that has moved on.
  interface InFlightSite {
    name: string;
    // The page's own completion (close the edit form, show a notice) runs after this action's reply.
    resetsPage: boolean;
    // Starts the action against a deferred API reply and returns the function that delivers it,
    // carrying the revision-1 state the server answered with.
    start: () => () => void;
  }
  const IN_FLIGHT_SITES: InFlightSite[] = [
    {
      name: "replace key",
      resetsPage: true,
      start: () => {
        const reply = deferred<{ provider: AdminSharedProvider }>();
        mockApi.adminPutOperatorKey.mockReturnValue(reply.promise);
        fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "next-key" } });
        fireEvent.click(screen.getByRole("button", { name: "Replace organization key for org-gateway" }));
        return () => reply.resolve({ provider: operator({ current_revision: 1 }) });
      },
    },
    {
      name: "disable key",
      resetsPage: true,
      start: () => {
        const reply = deferred<{ provider: AdminSharedProvider }>();
        mockApi.adminSetOperatorKeyEnabled.mockReturnValue(reply.promise);
        fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
        return () => reply.resolve({ provider: operator({ current_revision: 1, operator_key: { present: true, enabled: false } }) });
      },
    },
    {
      name: "delete key",
      resetsPage: true,
      start: () => {
        const reply = deferred<{ provider: AdminSharedProvider }>();
        mockApi.adminDeleteOperatorKey.mockReturnValue(reply.promise);
        fireEvent.click(screen.getByRole("button", { name: "Delete organization key for org-gateway" }));
        const group = screen.getByRole("group", { name: "Confirm deleting the organization key of org-gateway" });
        fireEvent.click(within(group).getByRole("button", { name: "Delete key" }));
        return () => reply.resolve({ provider: operator({ current_revision: 1, operator_key: { present: false, enabled: false } }) });
      },
    },
    {
      name: "test key",
      resetsPage: false,
      start: () => {
        const reply = deferred<Awaited<ReturnType<typeof api.adminTestOperatorKey>>>();
        mockApi.adminTestOperatorKey.mockReturnValue(reply.promise);
        fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
        return () => reply.resolve({ effort_check: null, probe: OK_PROBE });
      },
    },
  ];
  const listLoads = () => mockApi.adminListSharedProviders.mock.calls.length;

  it.each(IN_FLIGHT_SITES)(
    "keeps the saved edit when the $name reply lands after the card was replaced by the edit form",
    async ({ start }) => {
      await renderPage([operator({ current_revision: 1 })]);
      const deliver = start();
      fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
      const form = within(screen.getByRole("form", { name: "Edit org-gateway" }));
      fireEvent.change(form.getByLabelText("Sonnet model"), { target: { value: "gw-large" } });
      // The edit makes revision 2 and the server's list now reads it.
      mockApi.adminPatchSharedProvider.mockResolvedValue({ provider: operator({ current_revision: 2 }) });
      mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator({ current_revision: 2 })] });
      fireEvent.click(form.getByRole("button", { name: "Save changes" }));
      await screen.findByText(/revision 2/);
      // Flush the revision-2 commit's passive effects first, so the old reply is delivered after them.
      await act(async () => {});
      // The refresh after the late reply fails, so only the reply itself could change what shows.
      mockApi.adminListSharedProviders.mockRejectedValue(new Error("network down"));
      const loadsBefore = listLoads();

      deliver();
      await screen.findByText("Failed to load the shared providers");

      expect(screen.getByText(/revision 2/)).toBeTruthy();
      expect(screen.queryByText(/revision 1/)).toBeNull();
      expect(screen.getByTestId("key-status-o1").textContent).toMatch(/Key set, enabled/);
      expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Not tested yet/);
      expect(screen.getByTestId("probe-results-o1").textContent).not.toMatch(/Authentication worked/);
      // The page's own notice is still the edit's: the late reply did not complete over it.
      expect(screen.getByText("Changes to org-gateway saved.")).toBeTruthy();
      // The list is still reloaded, so the card catches up with the server.
      expect(listLoads()).toBeGreaterThan(loadsBefore);
    },
  );

  it.each(IN_FLIGHT_SITES.filter((s) => s.resetsPage))(
    "keeps an open edit form and its draft when the $name reply lands",
    async ({ start }) => {
      await renderPage([operator()]);
      const deliver = start();
      fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
      const form = within(screen.getByRole("form", { name: "Edit org-gateway" }));
      fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "renamed-draft" } });
      const loadsBefore = listLoads();

      deliver();
      await waitFor(() => expect(listLoads()).toBeGreaterThan(loadsBefore));
      // Flush what the reply scheduled before looking at what it left behind.
      await act(async () => {});

      expect(screen.getByRole("form", { name: "Edit org-gateway" })).toBeTruthy();
      expect((screen.getByLabelText("Provider name") as HTMLInputElement).value).toBe("renamed-draft");
    },
  );

  it("says on create that nobody can use an organization-key definition until access is granted", async () => {
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: operator() });
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator()] });
    const form = await openOperatorForm();
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "org-gateway" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.click(form.getByRole("checkbox", { name: /acknowledge/i }));
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    const notice = await screen.findByText(/Shared provider org-gateway created/);
    expect(notice.textContent).toMatch(/Set its organization key and grant access next: no user can see or use it until you do/);
    expect(notice.textContent).not.toMatch(/attach their own key/);
    expect(notice.textContent).not.toMatch(/staged|later release|not yet available/i);
  });

  it("does not mention an organization key in the delete copy when none is set", async () => {
    mockApi.adminDeleteSharedProvider.mockResolvedValue({ deleted: true, deleted_key_count: 0 });
    await renderPage([operator({ operator_key: { present: false, enabled: false } })]);
    fireEvent.click(screen.getByRole("button", { name: "Delete org-gateway" }));
    const box = within(screen.getByRole("group", { name: "Confirm deleting org-gateway" }));
    expect(box.getByTestId("delete-keys-o1").textContent).not.toMatch(/organization key/i);
    fireEvent.click(box.getByRole("button", { name: "Delete definition" }));
    expect(await screen.findByText("org-gateway deleted.")).toBeTruthy();
  });

  // PRD #4540 M2 retired the M1 "staged / later release" copy for default-deny. Each check pairs the
  // new wording (positive) with a did-the-old-copy-come-back guard on the same element.
  const DENY = /^No user can see or use this definition until you grant access; granted users' runs receive the organization key\./;
  const OLD = /staged|later release|not yet available|once recipients/i;
  it("states default-deny on the card and in the create form, with no staged copy left", async () => {
    await renderPage([operator()]);
    const card = screen.getByTestId("access-notice-o1");
    expect(card.textContent).toMatch(DENY);
    expect(card.textContent).not.toMatch(OLD);
    const keyPanel = screen.getByTestId("operator-key-o1");
    expect(keyPanel.textContent).toMatch(/Copies recipients already obtained keep working until the old key is rotated at the gateway/);
    expect(keyPanel.textContent).not.toMatch(OLD);
    cleanup();
    const form = await openOperatorForm();
    const formNotice = form.getByTestId("access-notice-new");
    expect(formNotice.textContent).toMatch(DENY);
    expect(formNotice.textContent).toMatch(/These terms apply to every user you grant access to\./);
    expect(formNotice.textContent).not.toMatch(OLD);
    const intro = form.getByText(/You set one organization key after creating it\./);
    expect(intro.textContent).toMatch(/until you grant access; granted users' runs receive the organization key/);
    expect(intro.textContent).not.toMatch(OLD);
    // The redirect disclosure is unchanged, and the disclosure group as a whole carries no staged copy.
    expect(form.getByTestId("disclosure-redirect").textContent).toBe(
      "A redirecting gateway can forward request bodies to the redirect host, and can send the key to a same-host sibling path, or to another host with the x_api_key auth style. Bearer is recommended.",
    );
    const group = form.getByRole("group", { name: "Organization key disclosures" });
    expect(group.textContent).toContain("No user can see or use this definition until you grant access");
    expect(group.textContent).not.toMatch(OLD);
    expect(form.getByTestId("disclosure-copy").textContent).toMatch(/rotate at the gateway.*per-key spend limits/i);
  });

  // PRD #5028 M2 retired the M1 staged Codex copy. These mirror the two Claude checks above for a
  // Codex definition: each pairs the default-deny wording (positive) with a guard on the same element
  // against any of the retired staged phrases.
  const CODEX_OLD =
    /staged|for staging|recipient access (is unavailable|cannot be granted)|unavailable while staged|recorded for cleanup|all-users flag|when runtime access becomes available|future recipient access/i;

  it("says on create that nobody can use a Codex organization-key definition until access is granted", async () => {
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: codexOperator() });
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [codexOperator()] });
    const form = await openOperatorForm();
    fireEvent.change(form.getByLabelText("Engine"), { target: { value: "codex" } });
    fireEvent.change(form.getByLabelText("Credential source"), { target: { value: "operator_key" } });
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "codex-org" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(form.getByLabelText("Default model (required)"), { target: { value: "gw-code" } });
    fireEvent.click(form.getByRole("checkbox", { name: /acknowledge/i }));
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    const notice = await screen.findByText(/Shared provider codex-org created/);
    expect(notice.textContent).toMatch(/Set its organization key and grant access next: no user can see or use it until you do/);
    expect(notice.textContent).not.toMatch(/attach their own key/);
    expect(notice.textContent).not.toMatch(CODEX_OLD);
  });

  it("states default-deny on a Codex card and in the Codex create form, with no staged copy left", async () => {
    await renderPage([codexOperator()]);
    const card = screen.getByTestId("access-notice-c1");
    expect(card.textContent).toMatch(DENY);
    expect(card.textContent).not.toMatch(CODEX_OLD);
    const recipientsSection = screen.getByTestId("recipients-c1");
    expect(recipientsSection.textContent).not.toMatch(CODEX_OLD);
    const keyPanel = screen.getByTestId("operator-key-c1");
    expect(keyPanel.textContent).toMatch(/Copies recipients already obtained keep working until the old key is rotated at the gateway/);
    expect(keyPanel.textContent).not.toMatch(CODEX_OLD);
    cleanup();
    const form = await openOperatorForm();
    fireEvent.change(form.getByLabelText("Engine"), { target: { value: "codex" } });
    fireEvent.change(form.getByLabelText("Credential source"), { target: { value: "operator_key" } });
    const formNotice = form.getByTestId("access-notice-new");
    expect(formNotice.textContent).toMatch(DENY);
    expect(formNotice.textContent).toMatch(/These terms apply to every user you grant access to\./);
    expect(formNotice.textContent).not.toMatch(CODEX_OLD);
    const intro = form.getByText(/You set one organization key after creating it\./);
    expect(intro.textContent).toMatch(/until you grant access; granted users' runs receive the organization key/);
    expect(intro.textContent).not.toMatch(CODEX_OLD);
    // The Codex redirect disclosure states the forwarding residual in the present tense.
    const redirect = form.getByTestId("disclosure-redirect").textContent ?? "";
    expect(redirect).toMatch(/Granted users' Codex runs hold the key/);
    expect(redirect).not.toMatch(CODEX_OLD);
    const group = form.getByRole("group", { name: "Organization key disclosures" });
    expect(group.textContent).toContain("No user can see or use this definition until you grant access");
    expect(group.textContent).not.toMatch(CODEX_OLD);
    expect(form.getByTestId("auth-advice").textContent).toMatch(/^Granted users' Codex runs send the organization key as a Bearer token\./);
    expect(form.getByTestId("auth-advice").textContent).not.toMatch(CODEX_OLD);
  });

  it("keeps the key controls on a retired definition but not Test", async () => {
    await renderPage([operator({ retired: true })]);
    expect(screen.getByRole("button", { name: "Replace organization key for org-gateway" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Disable organization key for org-gateway" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Delete organization key for org-gateway" })).toBeTruthy();
    expect((screen.getByRole("button", { name: "Test organization key for org-gateway" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("says an operator definition delete also deletes its organization key", async () => {
    mockApi.adminDeleteSharedProvider.mockResolvedValue({ deleted: true, deleted_key_count: 0 });
    await renderPage([operator()]);
    fireEvent.click(screen.getByRole("button", { name: "Delete org-gateway" }));
    const box = within(screen.getByRole("group", { name: "Confirm deleting org-gateway" }));
    const text = box.getByTestId("delete-keys-o1").textContent ?? "";
    expect(text).toMatch(/organization key and that key's Test result/);
    expect(text).not.toMatch(/personal key/);
    fireEvent.click(box.getByRole("button", { name: "Delete definition and key" }));
    expect(await screen.findByText("org-gateway deleted, with its organization key.")).toBeTruthy();
  });

  it("explains a rate-limited Test", async () => {
    mockApi.adminTestOperatorKey.mockRejectedValue(new ApiError(429, "slow", { error: "slow", reason: "provider_probe_rate_limited" }));
    await renderPage([operator()]);
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/Tests are rate limited/);
  });

  it("explains a stale Test and refreshes the card", async () => {
    mockApi.adminTestOperatorKey.mockRejectedValue(
      new ApiError(409, "the organization key or provider changed while it was being tested; test it again", { error: "the organization key or provider changed while it was being tested; test it again" }),
    );
    await renderPage([operator()]);
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    expect((await screen.findByRole("alert")).textContent).toBe("The provider or key changed while testing; test again.");
    await waitFor(() => expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(2));
  });

  it("explains a key route refused for a per-user definition", async () => {
    mockApi.adminSetOperatorKeyEnabled.mockRejectedValue(conflict("provider_not_operator_key"));
    await renderPage([operator()]);
    fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
    expect((await screen.findByRole("alert")).textContent).toMatch(/not organization-funded/);
  });
});

// Issue #5112: the organization key's effort check. It runs only at a level the admin picks and is
// returned only (never stored), so the panel holds it as a "Your last Test" block with that Test's
// own authentication and tool lines, through the reload that follows the Test. The stored lines
// above it always show the stored probe of the list.
describe("AdminSharedProviders — organization key effort check (issue #5112)", () => {
  const OK_PROBE = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
  const CAVEAT =
    "A pass means only that the gateway accepted this one request; it may ignore effort, or behave differently for another model, a run override or a subagent.";
  const ACCEPTED: ProviderEffortCheck = { outcome: "accepted", level: "high", model: "gw-small", source: "requested" };
  const ACCEPTED_TEXT = "Effort high: accepted by the gateway (model gw-small)";
  const HEADING = `Your last Test (${new Date(OK_PROBE.probed_at).toLocaleString()})`;
  const OWN_LINES = [HEADING, "Authentication worked", "Tool use passed"];
  // Every read builds its own objects, as the API does, so no probe is shared between a Test reply and a reload.
  const withProbe = (probe?: ProviderProbe) =>
    operator({ operator_key: { present: true, enabled: true, set_at: "2026-11-20T10:00:00Z", ...(probe && { probe }) } });
  const tested = () => withProbe({ ...OK_PROBE });
  const testReturns = (check: ProviderEffortCheck | null, probe: ProviderProbe | null = OK_PROBE) =>
    mockApi.adminTestOperatorKey.mockImplementation(async () => ({ probe: probe && { ...probe }, effort_check: check && { ...check } }));
  const picker = () => within(screen.getByTestId("operator-key-o1")).getByLabelText("Effort to check") as HTMLSelectElement;
  const block = () => screen.queryByTestId("effort-check-o1");
  // Every line of the block: the heading, the Test's own authentication and tool lines, then the effort lines.
  const lines = () => Array.from(block()?.querySelectorAll("p") ?? []).map((p) => p.textContent);
  const effortLines = () => lines().slice(3);
  const storedText = () => screen.getByTestId("probe-results-o1").textContent ?? "";
  const testButton = () => screen.getByRole("button", { name: "Test organization key for org-gateway" }) as HTMLButtonElement;

  // Runs a Test whose post-Test reload reads the stored probe back, and waits for that reload to land.
  async function runTest(effortCheck: ProviderEffortCheck | null, probe: ProviderProbe | null = OK_PROBE) {
    testReturns(effortCheck, probe);
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [tested()] }));
    const loads = mockApi.adminListSharedProviders.mock.calls.length;
    const calls = mockApi.adminTestOperatorKey.mock.calls.length;
    fireEvent.click(testButton());
    await waitFor(() => expect(mockApi.adminTestOperatorKey).toHaveBeenCalledTimes(calls + 1));
    await waitFor(() => expect(mockApi.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads));
    await waitFor(() => expect(testButton().disabled).toBe(false));
  }

  // A reload through the All users switch, which reloads the page without touching the key.
  async function reloadWith(provider: AdminSharedProvider) {
    mockApi.adminSetProviderAllUsers.mockResolvedValue(null);
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [provider] }));
    const loads = mockApi.adminListSharedProviders.mock.calls.length;
    fireEvent.click(screen.getByRole("switch", { name: /^All users can use org-gateway/ }));
    await waitFor(() => expect(mockApi.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads));
    await screen.findByText(/^(Every user can now use|All users turned off for) org-gateway/);
  }

  it("offers No effort check and the five levels, labelled, beside Test key, and says a level is required", async () => {
    await renderPage([operator()]);
    const select = picker();
    expect(select.value).toBe("");
    expect(Array.from(select.options).map((o) => [o.value, o.textContent])).toEqual([
      ["", "No effort check"], ["low", "low"], ["medium", "medium (uzi default)"], ["high", "high"], ["xhigh", "xhigh"], ["max", "max"],
    ]);
    expect(within(screen.getByTestId("test-controls-o1")).getByRole("button", { name: "Test organization key for org-gateway" })).toBeTruthy();
    const note = screen.getByTestId("effort-note-o1");
    expect(note.textContent).toBe("An organization key's effort is checked only at a level you choose here; your own effort preference is never used.");
    expect(select.getAttribute("aria-describedby")).toBe(note.id);
  });

  it("disables the picker with Test when the key cannot be tested", async () => {
    await renderPage([operator({ operator_key: { present: true, enabled: false } })]);
    expect(picker().disabled).toBe(true);
  });

  it("sends no level by default and shows level_required, without the caveat", async () => {
    await renderPage([operator()]);
    await runTest({ outcome: "not_run", model: "gw-small", reason: "level_required" });
    expect(mockApi.adminTestOperatorKey.mock.calls[0]).toEqual(["o1", undefined]);
    expect(lines()).toEqual([...OWN_LINES, "Effort check not run: choose a level to test"]);
  });

  it("sends the chosen level and keeps the card through the reload that follows the Test", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    expect(mockApi.adminTestOperatorKey.mock.calls[0]).toEqual(["o1", "high"]);
    // The reload landed (the stored probe is now the server's read) and the card stayed.
    expect(storedText()).toMatch(/^Authentication worked/);
    expect(storedText()).toMatch(/No result certifies full compatibility\./);
    expect(lines()).toEqual([...OWN_LINES, ACCEPTED_TEXT, CAVEAT]);
    // The card is a block of its own, apart from the stored lines.
    expect(screen.getByTestId("probe-results-o1").contains(block())).toBe(false);
  });

  it("shows another admin's stored result in the stored lines, and this Test's own lines in the card", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    // Another admin tested the same key and revision meanwhile, with a different result.
    const other = { auth_result: "rejected" as const, tool_result: "not_supported" as const, probed_at: "2026-11-22T00:00:00Z" };
    testReturns(ACCEPTED);
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [withProbe({ ...other })] }));
    const loads = mockApi.adminListSharedProviders.mock.calls.length;
    fireEvent.click(testButton());
    await waitFor(() => expect(mockApi.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads));
    await waitFor(() => expect(testButton().disabled).toBe(false));
    expect(storedText()).toMatch(/^Authentication rejected by the gatewayTool use not supported/);
    expect(lines()).toEqual([...OWN_LINES, ACCEPTED_TEXT, CAVEAT]);
    // Once the card is gone (the next Test starts), only the stored result remains.
    mockApi.adminTestOperatorKey.mockReset();
    mockApi.adminTestOperatorKey.mockReturnValue(new Promise(() => {}));
    fireEvent.click(testButton());
    await waitFor(() => expect(block()).toBeNull());
    expect(storedText()).toMatch(/^Authentication rejected by the gatewayTool use not supported/);
  });

  it("shows Not tested yet in the stored lines when a reload carries no stored result, and keeps the card", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    expect(storedText()).toMatch(/^Authentication worked/);
    // The key was disabled and enabled elsewhere: the tuple is unchanged, but the stored probe,
    // which belongs to the key it tested, is gone.
    await reloadWith(withProbe());
    expect(storedText()).toBe("Not tested yet.");
    expect(lines()).toEqual([...OWN_LINES, ACCEPTED_TEXT, CAVEAT]);
  });

  it("shows the stored result after every reload, and the card stays through them", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    await reloadWith(withProbe({ ...OK_PROBE, tool_result: "not_supported" }));
    expect(storedText()).toMatch(/^Authentication workedTool use not supported by the gateway/);
    await reloadWith(withProbe({ auth_result: "rejected", tool_result: "not_run", probed_at: "2026-11-23T00:00:00Z" }));
    expect(storedText()).toMatch(/^Authentication rejected by the gatewayTool use check not run/);
    await reloadWith(withProbe({ ...OK_PROBE }));
    expect(storedText()).toMatch(/^Authentication workedTool use passed/);
    expect(lines()).toEqual([...OWN_LINES, ACCEPTED_TEXT, CAVEAT]);
  });

  // A reload that lands while the Test is still running must not cost the card its result.
  it("keeps the card when a reload lands while the Test is still running", async () => {
    mockApi.adminSetProviderAllUsers.mockResolvedValue(null);
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    const reply = deferred<Awaited<ReturnType<typeof api.adminTestOperatorKey>>>();
    mockApi.adminTestOperatorKey.mockReturnValue(reply.promise);
    fireEvent.click(testButton());
    await waitFor(() => expect(testButton().textContent).toBe("Testing…"));
    // The page reloads meanwhile (a recipients change), and the read carries nothing new.
    await reloadWith(operator());
    expect(block()).toBeNull();
    expect(testButton().textContent).toBe("Testing…");
    // The Test lands, and the reload after it reads the stored probe back.
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [tested()] }));
    const loads = mockApi.adminListSharedProviders.mock.calls.length;
    await act(async () => reply.resolve({ probe: { ...OK_PROBE }, effort_check: { ...ACCEPTED } }));
    await waitFor(() => expect(mockApi.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads));
    await waitFor(() => expect(testButton().disabled).toBe(false));
    expect(lines()).toEqual([...OWN_LINES, ACCEPTED_TEXT, CAVEAT]);
    expect(storedText()).toMatch(/^Authentication worked/);
  });

  it("says in the card that the Test returned no authentication or tool result, and leaves the stored lines alone", async () => {
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [tested()] }));
    await renderPage([tested()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED, null);
    const all = lines();
    expect(all[0]).toMatch(/^Your last Test \(.+\)$/);
    expect(all.slice(1)).toEqual(["This Test returned no authentication or tool result", ACCEPTED_TEXT, CAVEAT]);
    expect(storedText()).toMatch(/^Authentication workedTool use passed/);
  });

  it("shows a rejection with its consequence for runs", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "medium" } });
    await runTest({ outcome: "rejected", level: "medium", model: "gw-small", source: "requested" });
    expect(effortLines()).toEqual([
      "Effort medium: rejected by the gateway (model gw-small)",
      "Runs that send this level through this provider may fail.",
      CAVEAT,
    ]);
  });

  it("clears the card when the next Test starts", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    const reply = deferred<Awaited<ReturnType<typeof api.adminTestOperatorKey>>>();
    mockApi.adminTestOperatorKey.mockReset();
    mockApi.adminTestOperatorKey.mockReturnValue(reply.promise);
    fireEvent.click(testButton());
    await waitFor(() => expect(block()).toBeNull());
    reply.resolve({ probe: { ...OK_PROBE }, effort_check: { outcome: "not_run", model: "gw-small", reason: "level_required" } });
    await waitFor(() => expect(effortLines()).toEqual(["Effort check not run: choose a level to test"]));
  });

  const KEY_CHANGES: { name: string; act: () => Promise<void> }[] = [
    {
      name: "replace",
      act: async () => {
        mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator({ operator_key: { present: true, enabled: true, set_at: "2026-11-22T10:00:00Z" } }) });
        fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "next-key" } });
        fireEvent.click(screen.getByRole("button", { name: "Replace organization key for org-gateway" }));
        await waitFor(() => expect(mockApi.adminPutOperatorKey).toHaveBeenCalled());
      },
    },
    {
      name: "disable",
      act: async () => {
        mockApi.adminSetOperatorKeyEnabled.mockResolvedValue({ provider: operator({ operator_key: { present: true, enabled: false } }) });
        fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
        await waitFor(() => expect(mockApi.adminSetOperatorKeyEnabled).toHaveBeenCalledWith("o1", false));
      },
    },
    {
      name: "delete",
      act: async () => {
        mockApi.adminDeleteOperatorKey.mockResolvedValue({ provider: operator({ operator_key: { present: false, enabled: false } }) });
        fireEvent.click(screen.getByRole("button", { name: "Delete organization key for org-gateway" }));
        const group = screen.getByRole("group", { name: "Confirm deleting the organization key of org-gateway" });
        fireEvent.click(within(group).getByRole("button", { name: "Delete key" }));
        await waitFor(() => expect(mockApi.adminDeleteOperatorKey).toHaveBeenCalledWith("o1"));
      },
    },
  ];

  it.each(KEY_CHANGES)("clears the card on a key change ($name)", async ({ act }) => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    expect(block()).not.toBeNull();
    // The reload after the write keeps the old read, so only the action itself can clear the card.
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [tested()] }));
    await act();
    await waitFor(() => expect(block()).toBeNull());
  });

  // Re-enabling restores the exact key state the Test described, so the hide while the key was off
  // comes from the tuple alone; only the panel's own clear on a key write keeps the card from
  // coming back once the reload has landed and the panel is idle again.
  it("does not bring the card back when the key is disabled and enabled again", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    expect(lines()).toEqual([...OWN_LINES, ACCEPTED_TEXT, CAVEAT]);

    const disabled = () => operator({ operator_key: { present: true, enabled: false, set_at: "2026-11-20T10:00:00Z" } });
    mockApi.adminSetOperatorKeyEnabled.mockImplementation(async () => ({ provider: disabled() }));
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [disabled()] }));
    fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
    await waitFor(() => expect(mockApi.adminSetOperatorKeyEnabled).toHaveBeenCalledWith("o1", false));
    await waitFor(() => expect(block()).toBeNull());
    const enableButton = () => screen.getByRole("button", { name: "Enable organization key for org-gateway" }) as HTMLButtonElement;
    await waitFor(() => expect(enableButton().disabled).toBe(false));

    mockApi.adminSetOperatorKeyEnabled.mockImplementation(async () => ({ provider: tested() }));
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [tested()] }));
    const loads = mockApi.adminListSharedProviders.mock.calls.length;
    fireEvent.click(enableButton());
    await waitFor(() => expect(mockApi.adminSetOperatorKeyEnabled).toHaveBeenLastCalledWith("o1", true));
    await waitFor(() => expect(mockApi.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads));
    await waitFor(() => expect(testButton().disabled).toBe(false));
    expect(screen.getByTestId("key-status-o1").textContent).toMatch(/^Key set, enabled\./);
    expect(block()).toBeNull();
  });

  it("hides the card when a reload shows another admin replaced the key", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    // A recipients write reloads the page; the read now carries a key set later than the tested one.
    await reloadWith(operator({ operator_key: { present: true, enabled: true, set_at: "2026-11-23T10:00:00Z" } }));
    await waitFor(() => expect(block()).toBeNull());
  });

  it("does not bring the card back after leaving the page", async () => {
    await renderPage([operator()]);
    fireEvent.change(picker(), { target: { value: "high" } });
    await runTest(ACCEPTED);
    expect(block()).not.toBeNull();
    cleanup();
    await renderPage([tested()]);
    expect(block()).toBeNull();
    expect(picker().value).toBe("");
  });
});

// PRD #4322 D38: an organization key save or Test can answer key_shape_warning when up-to-date
// workers would refuse cross-checks with that key. The panel shows fixed copy for the two known
// values, nothing for any other value, and drops the advisory on its next action.
describe("AdminSharedProviders — cross-check key-shape advisory (PRD #4322 D38)", () => {
  const TEXT = {
    structural_character:
      "Up-to-date workers refuse cross-checks on org-gateway with this organization key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.",
    number_only:
      "Up-to-date workers refuse cross-checks on org-gateway with this organization key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.",
  } as const;
  const VALUES = ["structural_character", "number_only"] as const;
  const OK_PROBE = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
  const warning = () => screen.queryByTestId("key-shape-warning-o1");
  // The key controls are disabled while an action (and the page reload after it) runs.
  const idle = () =>
    waitFor(() =>
      expect((screen.getByRole("button", { name: /^(Disable|Enable) organization key for org-gateway$/ }) as HTMLButtonElement).disabled).toBe(false),
    );

  async function saveKey() {
    const calls = mockApi.adminPutOperatorKey.mock.calls.length;
    fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "next-key" } });
    fireEvent.click(screen.getByRole("button", { name: "Replace organization key for org-gateway" }));
    await waitFor(() => expect(mockApi.adminPutOperatorKey).toHaveBeenCalledTimes(calls + 1));
    await screen.findByText("Organization key for org-gateway saved.");
    await idle();
  }
  async function runTest() {
    const calls = mockApi.adminTestOperatorKey.mock.calls.length;
    const loads = mockApi.adminListSharedProviders.mock.calls.length;
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    await waitFor(() => expect(mockApi.adminTestOperatorKey).toHaveBeenCalledTimes(calls + 1));
    await waitFor(() => expect(mockApi.adminListSharedProviders.mock.calls.length).toBeGreaterThan(loads));
    await idle();
  }

  it.each(VALUES)("shows the fixed %s copy in the panel after a key save", async (value) => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator(), key_shape_warning: value });
    await renderPage([operator()]);
    expect(warning()).toBeNull();
    await saveKey();
    const shown = within(screen.getByTestId("operator-key-o1")).getByTestId("key-shape-warning-o1");
    expect(shown.textContent).toBe(TEXT[value]);
    expect(within(shown).getByRole("status").textContent).toBe(TEXT[value]);
  });

  it.each(VALUES)("shows the fixed %s copy in the panel after a Test", async (value) => {
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe: OK_PROBE, key_shape_warning: value });
    await renderPage([operator()]);
    await runTest();
    expect(within(screen.getByTestId("operator-key-o1")).getByTestId("key-shape-warning-o1").textContent).toBe(TEXT[value]);
  });

  it("shows nothing when the save and Test answers carry no advisory", async () => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator() });
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe: OK_PROBE });
    await renderPage([operator()]);
    await saveKey();
    expect(warning()).toBeNull();
    await runTest();
    expect(warning()).toBeNull();
    expect(document.body.textContent).not.toMatch(/refuse cross-checks/);
  });

  it("renders nothing for an unknown value, and the raw value reaches neither the page, the URL nor storage", async () => {
    const unknown = "x-unknown" as never;
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator(), key_shape_warning: unknown });
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe: OK_PROBE, key_shape_warning: unknown });
    await renderPage([operator()]);
    await saveKey();
    expect(warning()).toBeNull();
    await runTest();
    expect(warning()).toBeNull();
    expect(document.body.textContent).not.toMatch(/refuse cross-checks/);
    expect(document.body.innerHTML).not.toContain("x-unknown");
    expect(window.location.href).not.toContain("x-unknown");
    for (const store of [window.localStorage, window.sessionStorage]) {
      for (let i = 0; i < store.length; i++) expect(store.getItem(store.key(i)!) ?? "").not.toContain("x-unknown");
    }
  });

  it("keeps the advisory through the page reload that follows the save", async () => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator(), key_shape_warning: "number_only" });
    await renderPage([operator()]);
    const panel = screen.getByTestId("operator-key-o1");
    // The reload after the save reads a newer revision: its text proves the reload landed.
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator({ current_revision: 3 })] });
    await saveKey();
    await screen.findByText(/revision 3/);
    expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("operator-key-o1")).toBe(panel);
    expect(warning()?.textContent).toBe(TEXT.number_only);
  });

  it("shows a null-probe Test's advisory but no new result, even when the refresh fails", async () => {
    const stored = { auth_result: "rejected" as const, tool_result: "not_run" as const, probed_at: "2026-11-21T00:00:00Z" };
    mockApi.adminTestOperatorKey.mockResolvedValue({ effort_check: null, probe: null, key_shape_warning: "structural_character" });
    await renderPage([operator({ operator_key: { present: true, enabled: true, probe: stored } })]);
    // A failed refresh leaves only this Test's own answer to change what shows.
    mockApi.adminListSharedProviders.mockRejectedValue(new Error("network down"));
    fireEvent.click(screen.getByRole("button", { name: "Test organization key for org-gateway" }));
    await screen.findByText("Failed to load the shared providers");
    await idle();
    expect(screen.getByTestId("probe-results-o1").textContent).toMatch(/Authentication rejected/);
    expect(warning()?.textContent).toBe(TEXT.structural_character);
  });

  const LATER_ACTIONS: { name: string; act: () => Promise<void> }[] = [
    {
      name: "a key delete",
      act: async () => {
        mockApi.adminDeleteOperatorKey.mockResolvedValue({ provider: operator({ operator_key: { present: false, enabled: false } }) });
        fireEvent.click(screen.getByRole("button", { name: "Delete organization key for org-gateway" }));
        const group = screen.getByRole("group", { name: "Confirm deleting the organization key of org-gateway" });
        fireEvent.click(within(group).getByRole("button", { name: "Delete key" }));
        await waitFor(() => expect(mockApi.adminDeleteOperatorKey).toHaveBeenCalledWith("o1"));
        await screen.findByText("Organization key for org-gateway deleted.");
      },
    },
    {
      name: "a key disable",
      act: async () => {
        mockApi.adminSetOperatorKeyEnabled.mockResolvedValue({ provider: operator({ operator_key: { present: true, enabled: false } }) });
        fireEvent.click(screen.getByRole("button", { name: "Disable organization key for org-gateway" }));
        await waitFor(() => expect(mockApi.adminSetOperatorKeyEnabled).toHaveBeenCalledWith("o1", false));
        await screen.findByText("Organization key for org-gateway disabled.");
      },
    },
    {
      name: "a save without an advisory",
      act: async () => {
        mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator() });
        await saveKey();
      },
    },
  ];

  // PRD #5028 M2: a Codex organization key reaches Codex runs and the judge, never jobs or chat, so a
  // Codex card's advisory names only those.
  it.each(VALUES)("shows the Codex wording for %s on a Codex card after a key save", async (value) => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: codexOperator(), key_shape_warning: value });
    await renderPage([codexOperator()]);
    fireEvent.change(screen.getByLabelText("Organization key"), { target: { value: "next-key" } });
    fireEvent.click(screen.getByRole("button", { name: "Replace organization key for codex-org" }));
    const shown = await within(screen.getByTestId("operator-key-c1")).findByTestId("key-shape-warning-c1");
    expect(shown.textContent).toBe(
      TEXT[value].replace("org-gateway", "codex-org").replace("Runs, the judge, jobs and chat still use it.", "Codex runs and the judge still use it."),
    );
    expect(shown.textContent).toMatch(/Codex runs and the judge still use it\./);
    expect(shown.textContent).not.toMatch(/jobs and chat/);
  });

  it.each(LATER_ACTIONS)("clears the advisory after $name", async ({ act: later }) => {
    mockApi.adminPutOperatorKey.mockResolvedValue({ provider: operator(), key_shape_warning: "structural_character" });
    await renderPage([operator()]);
    await saveKey();
    expect(warning()?.textContent).toBe(TEXT.structural_character);
    await later();
    await act(async () => {});
    expect(warning()).toBeNull();
  });
});

describe("AdminSharedProviders — recipients (PRD #4540 M2)", () => {
  const recipients = () => within(screen.getByTestId("recipients-o1"));

  it("renders the recipients section only on an organization-key card", async () => {
    await renderPage([shared(), operator()]);
    expect(screen.getByTestId("recipients-o1")).toBeTruthy();
    expect(screen.queryByTestId("recipients-s1")).toBeNull();
    expect(screen.queryByRole("switch")).not.toBeNull();
    expect(screen.getAllByRole("switch")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: /Revoke all recipients of platform-gateway/ })).toBeNull();
    await waitFor(() => expect(mockApi.adminListProviderGrants).toHaveBeenCalledWith("o1", { cursor: undefined, limit: 50 }));
    expect(mockApi.adminListProviderGrants).not.toHaveBeenCalledWith("s1", expect.anything());
  });

  it("reads neither users nor grants when no card is organization-funded", async () => {
    await renderPage([shared()]);
    expect(mockApi.listUsers).not.toHaveBeenCalled();
    expect(mockApi.adminListProviderGrants).not.toHaveBeenCalled();
  });

  // PRD #5028 M2: a Codex organization-key card has the Claude recipient features: names from the
  // admin user list, the grant picker and a working all-users switch. Its key panel keeps the
  // Codex-only Test line.
  it("gives a Codex-only list the user directory, the grant picker and a working all-users switch", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    mockApi.adminSetProviderAllUsers.mockResolvedValue(null);
    await renderPage([codexOperator({ named_grant_count: 1 })]);
    const cx = within(screen.getByTestId("recipients-c1"));
    expect(await cx.findByRole("button", { name: "Remove Ana Pop from codex-org" })).toBeTruthy();
    expect(within(cx.getByRole("list", { name: "Users granted codex-org" })).getByText("ana@example.com")).toBeTruthy();
    expect(cx.getByTestId("access-notice-c1").textContent).toBe(
      "No user can see or use this definition until you grant access; granted users' runs receive the organization key.",
    );
    expect(cx.getByTestId("recipient-summary-c1").textContent).toBe("1 named user has access.");
    const picker = (await cx.findByLabelText("Grant access to a user")) as HTMLSelectElement;
    expect([...picker.options].map((o) => o.value)).toEqual(["", "u-bo", "u-cy"]);
    expect(cx.getByTestId("revoke-effect-c1").textContent).toMatch(/^\s*Turns all users off and removes every named grant\. Takes effect at the next claim/);
    expect(cx.getByTestId("stop-scope-c1").textContent).toMatch(/Retire stops fresh use only/);
    expect(cx.getByTestId("all-users-effect-c1").textContent).toMatch(/only the named users below have access/);
    const toggle = cx.getByRole("switch", { name: "All users can use codex-org" }) as HTMLButtonElement;
    expect(toggle.getAttribute("aria-describedby")).toBe(cx.getByTestId("all-users-effect-c1").id);
    expect(toggle.disabled).toBe(false);
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [codexOperator({ named_grant_count: 1, operator_all_users: true })] });
    fireEvent.click(toggle);
    await waitFor(() => expect(mockApi.adminSetProviderAllUsers).toHaveBeenCalledExactlyOnceWith("c1", true));
    expect(await screen.findByText("Every user can now use codex-org.")).toBeTruthy();
    await waitFor(() => expect(cx.getByTestId("recipient-summary-c1").textContent).toMatch(/^All users have access\. 1 named grant is kept/));
    expect(mockApi.adminListProviderGrants).toHaveBeenCalledWith("c1", { cursor: undefined, limit: 50 });
    expect(mockApi.listUsers).toHaveBeenCalledTimes(1);

    const keyPanel = within(screen.getByTestId("operator-key-c1"));
    expect(keyPanel.getByRole("button", { name: "Replace organization key for codex-org" })).toBeTruthy();
    expect((keyPanel.getByRole("button", { name: "Test organization key for codex-org" }) as HTMLButtonElement).disabled).toBe(false);
    expect(keyPanel.getByTestId("test-effect-c1").textContent).toMatch(/single-tool check, then an effort check at the level you choose\. Admin Test refuses redirects\.$/);
    expect(keyPanel.getByTestId("disable-effect-c1").textContent).toMatch(/^Stops everyone at the next claim/);
    expect(keyPanel.getByTestId("delete-key-effect-c1").textContent).toMatch(/^\s*Stops everyone at the next claim/);
    fireEvent.click(screen.getByRole("button", { name: "Retire codex-org" }));
    expect(screen.getByTestId("retire-effect-c1").textContent).toMatch(
      /^Retire stops fresh use only: runs already created, and the MR rework, task review and then-fix runs that continue them, keep the organization key/,
    );
  });

  it("uses the refreshed Codex grant summary when the provider list fails to reload", async () => {
    mockApi.adminSetProviderAllUsers.mockResolvedValue(null);
    await renderPage([codexOperator()]);
    const cx = within(screen.getByTestId("recipients-c1"));
    const toggle = cx.getByRole<HTMLButtonElement>("switch", { name: "All users can use codex-org" });
    await waitFor(() => expect(mockApi.adminListProviderGrants).toHaveBeenCalledTimes(1));
    expect(toggle.getAttribute("aria-checked")).toBe("false");

    mockApi.adminListSharedProviders.mockRejectedValueOnce(new Error("Provider list reload failed"));
    mockApi.adminListProviderGrants.mockResolvedValueOnce(grantsPage(["u-ana"], { operator_all_users: true }));
    fireEvent.click(toggle);

    expect(await screen.findByText("Failed to load the shared providers")).toBeTruthy();
    await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("true"));
    expect(cx.getByTestId("recipient-summary-c1").textContent).toMatch(/^All users have access\. 1 named grant is kept/);
    expect(mockApi.adminSetProviderAllUsers).toHaveBeenCalledExactlyOnceWith("c1", true);
    expect(mockApi.adminListProviderGrants).toHaveBeenCalledTimes(2);

    const probe = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
    mockApi.adminTestOperatorKey.mockResolvedValueOnce({ effort_check: null, probe });
    mockApi.adminListSharedProviders.mockRejectedValueOnce(new Error("Provider list reload after Test failed"));
    const testKey = screen.getByRole<HTMLButtonElement>("button", { name: "Test organization key for codex-org" });
    fireEvent.click(testKey);
    await waitFor(() => {
      expect(testKey.disabled).toBe(false);
      expect(screen.getByTestId("probe-results-c1").textContent).toMatch(/Authentication worked/);
      expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(3);
    });
    expect(screen.getByText("Failed to load the shared providers")).toBeTruthy();
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    expect(cx.getByTestId("recipient-summary-c1").textContent).toMatch(/^All users have access\. 1 named grant is kept/);

    // The later successful list reload has the same counts as the initial list.
    // It still supersedes the write's summary and any older reply in flight.
    const pendingPage = deferred<AdminProviderGrants>();
    mockApi.adminListProviderGrants.mockReturnValueOnce(pendingPage.promise);
    mockApi.adminListSharedProviders.mockResolvedValueOnce({ providers: [codexOperator()] });
    await waitFor(() => expect(toggle.disabled).toBe(false));
    fireEvent.click(toggle);

    await waitFor(() => expect(mockApi.adminSetProviderAllUsers).toHaveBeenLastCalledWith("c1", false));
    await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"));
    expect(cx.getByTestId("recipient-summary-c1").textContent).toBe("No recipients yet.");
    await act(async () => pendingPage.resolve(grantsPage([], { operator_all_users: true })));
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(cx.getByTestId("recipient-summary-c1").textContent).toBe("No recipients yet.");
    expect(mockApi.adminListProviderGrants).toHaveBeenCalledTimes(3);
  });

  it("loads one user directory for both engines and manages Codex grants by name", async () => {
    const claude = operator();
    let codex = codexOperator({ named_grant_count: 2, operator_all_users: true });
    mockApi.adminListProviderGrants.mockImplementation(async (id, opts) => {
      if (id !== codex.id || codex.named_grant_count === 0) return grantsPage([]);
      const page = { named_grant_count: codex.named_grant_count, operator_all_users: codex.operator_all_users };
      if (codex.named_grant_count === 1) return grantsPage(["u-ana"], page);
      return opts?.cursor ? grantsPage(["u-bo"], page) : grantsPage(["u-ana"], { ...page, next_cursor: "u-ana" });
    });
    await renderPage([claude, codex]);
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [claude, codex] }));
    const cx = within(screen.getByTestId("recipients-c1"));
    expect(await recipients().findByLabelText("Grant access to a user")).toBeTruthy();
    expect(await cx.findByLabelText("Grant access to a user")).toBeTruthy();
    expect(mockApi.listUsers).toHaveBeenCalledTimes(1);
    expect(await cx.findByRole("button", { name: "Remove Ana Pop from codex-org" })).toBeTruthy();
    fireEvent.click(cx.getByRole("button", { name: "Show more recipients" }));
    const remove = await cx.findByRole("button", { name: "Remove bo@example.com from codex-org" });
    expect(mockApi.adminListProviderGrants).toHaveBeenCalledWith("c1", { cursor: "u-ana", limit: 50 });
    // The redirect line is keyed to the engine: Codex cards only.
    expect(screen.getByTestId("test-effect-c1").textContent).toMatch(/Admin Test refuses redirects/);
    expect(screen.getByTestId("test-effect-o1").textContent).not.toMatch(/refuses redirects/);

    // A grant to a user deleted meanwhile refreshes the one directory, as on a Claude card.
    mockApi.adminPutProviderGrant.mockRejectedValueOnce(new ApiError(404, "user not found", { error: "user not found", reason: "user_not_found" }));
    fireEvent.change(cx.getByLabelText("Grant access to a user"), { target: { value: "u-cy" } });
    fireEvent.click(cx.getByRole("button", { name: "Grant codex-org to the chosen user" }));
    expect((await cx.findByRole("alert")).textContent).toBe(
      "That user no longer exists, so access was not granted. The user list has been refreshed; pick another.",
    );
    await waitFor(() => expect(mockApi.listUsers).toHaveBeenCalledTimes(2));
    expect((cx.getByLabelText("Grant access to a user") as HTMLSelectElement).value).toBe("");
    await waitFor(() => expect((remove as HTMLButtonElement).disabled).toBe(false));

    mockApi.adminDeleteProviderGrant.mockImplementation(async () => {
      codex = { ...codex, named_grant_count: 1 };
      return null;
    });
    fireEvent.click(remove);
    expect(
      await screen.findByText("Removed bo@example.com's named grant on codex-org. bo@example.com still has access because codex-org is shared with all users."),
    ).toBeTruthy();
    expect(mockApi.adminDeleteProviderGrant).toHaveBeenLastCalledWith("c1", "u-bo");

    mockApi.adminSetProviderAllUsers.mockImplementation(async (_id, enabled) => {
      codex = { ...codex, operator_all_users: enabled };
      return null;
    });
    const toggle = cx.getByRole("switch", { name: "All users can use codex-org" }) as HTMLButtonElement;
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(toggle);
    expect(await screen.findByText("All users turned off for codex-org; named grants still apply.")).toBeTruthy();
    await waitFor(() => expect(toggle.getAttribute("aria-checked")).toBe("false"));
    // Unlike the retired M1 flag, the switch stays usable: all users can be turned back on.
    await waitFor(() => expect(toggle.disabled).toBe(false));
    expect(mockApi.adminSetProviderAllUsers).toHaveBeenCalledExactlyOnceWith("c1", false);

    mockApi.adminRevokeProviderRecipients.mockImplementation(async () => {
      codex = { ...codex, named_grant_count: 0 };
      return { named_grants_removed: 1 };
    });
    fireEvent.click(cx.getByRole("button", { name: "Revoke all recipients of codex-org" }));
    const confirm = within(cx.getByRole("group", { name: "Confirm revoking all recipients of codex-org" }));
    expect(confirm.getByText(/Nobody can start a run on it from the next claim\./)).toBeTruthy();
    fireEvent.click(confirm.getByRole("button", { name: "Revoke all recipients" }));
    expect(
      await screen.findByText(/^Revoked every recipient of codex-org: all users turned off and 1 named grant removed\. Runs stop receiving the key at their next claim/),
    ).toBeTruthy();
    expect(mockApi.adminRevokeProviderRecipients).toHaveBeenCalledExactlyOnceWith("c1");
    expect(mockApi.adminPutProviderGrant).toHaveBeenCalledExactlyOnceWith("c1", "u-cy");
  });

  it("keeps the first Claude directory load pending across opening and canceling Edit", async () => {
    const directory = deferred<{ users: User[] }>();
    mockApi.listUsers.mockReturnValueOnce(directory.promise);
    await renderPage([operator(), codexOperator()]);
    // An effect starts the load, and the list can be on screen before that effect has run.
    await waitFor(() => expect(mockApi.listUsers).toHaveBeenCalledTimes(1));

    fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit org-gateway" }));
    fireEvent.click(form.getByRole("button", { name: "Cancel" }));

    expect(mockApi.listUsers).toHaveBeenCalledTimes(1);
    await act(async () => directory.resolve({ users: USERS }));
    expect(await recipients().findByLabelText("Grant access to a user")).toBeTruthy();
  });

  // A Codex recipient write completes without the page reset (RecipientWrites): another card's open
  // draft survives, and the first grant page is refetched at once, so a "Show more" reply still in
  // flight cannot bring back grants the write removed.
  it("preserves a Claude draft and discards an old grant page when a Codex recipient change finishes", async () => {
    const claude = operator();
    let codex = codexOperator({ named_grant_count: 2, operator_all_users: true });
    const oldPage = deferred<AdminProviderGrants>();
    const newPage = deferred<AdminProviderGrants>();
    const revoke = deferred<{ named_grants_removed: number }>();
    const reload = deferred<{ providers: AdminSharedProvider[] }>();
    const grant = deferred<null>();
    mockApi.adminListProviderGrants.mockImplementation(async (id, opts) => {
      if (id !== codex.id) return grantsPage([]);
      if (codex.named_grant_count === 0) return newPage.promise;
      if (codex.named_grant_count === 1) return grantsPage(["u-cy"]);
      return opts?.cursor ? oldPage.promise : grantsPage(["u-ana"], { named_grant_count: 2, next_cursor: "u-ana" });
    });
    mockApi.adminRevokeProviderRecipients.mockReturnValueOnce(revoke.promise);
    mockApi.adminPutProviderGrant.mockReturnValueOnce(grant.promise);
    await renderPage([claude, codex]);
    mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [claude, codex] }));
    mockApi.adminListSharedProviders.mockReturnValueOnce(reload.promise);

    const cx = within(screen.getByTestId("recipients-c1"));
    // The directory names the first page's grant, so the label negatives below cannot pass vacuously.
    expect(await cx.findByRole("button", { name: "Remove Ana Pop from codex-org" })).toBeTruthy();
    fireEvent.click(cx.getByRole("button", { name: "Show more recipients" }));
    fireEvent.click(cx.getByRole("button", { name: "Revoke all recipients of codex-org" }));
    const confirm = within(cx.getByRole("group", { name: "Confirm revoking all recipients of codex-org" }));
    fireEvent.click(confirm.getByRole("button", { name: "Revoke all recipients" }));
    fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit org-gateway" }));
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "claude-draft" } });

    codex = { ...codex, named_grant_count: 0, operator_all_users: false };
    await act(async () => revoke.resolve({ named_grants_removed: 2 }));
    expect(await screen.findByText(/^Revoked every recipient of codex-org: all users turned off and 2 named grants removed\./)).toBeTruthy();
    await act(async () => oldPage.resolve(grantsPage(["u-bo"])));
    expect(cx.getByTestId("named-count-c1").textContent).toBe("Named users: 2");
    expect(mockApi.adminListProviderGrants).toHaveBeenLastCalledWith("c1", { cursor: undefined, limit: 50 });
    expect(cx.getByText("Loading recipients…")).toBeTruthy();
    expect(cx.queryByRole("button", { name: /show more recipients|loading/i })).toBeNull();
    expect(cx.queryByRole("button", { name: "Remove Ana Pop from codex-org" })).toBeNull();
    expect(cx.queryByRole("button", { name: "Remove bo@example.com from codex-org" })).toBeNull();
    expect(cx.queryAllByRole("button", { name: /^Remove / })).toHaveLength(0);

    await act(async () => reload.resolve({ providers: [claude, codex] }));
    await waitFor(() => expect(cx.getByTestId("named-count-c1").textContent).toBe("Named users: 0"));
    await act(async () => newPage.resolve(grantsPage([])));
    const liveForm = within(screen.getByRole("form", { name: "Edit org-gateway" }));
    expect((liveForm.getByLabelText("Provider name") as HTMLInputElement).value).toBe("claude-draft");
    expect(cx.queryByRole("button", { name: "Remove bo@example.com from codex-org" })).toBeNull();
    expect(cx.queryByRole("button", { name: "Remove Ana Pop from codex-org" })).toBeNull();
    expect(cx.queryAllByRole("button", { name: /^Remove / })).toHaveLength(0);

    // A named grant (PUT) keeps the draft and refreshes the first grant page at once.
    // The row and count must both come from that page while the list reload is still pending.
    const reloadAfterGrant = deferred<{ providers: AdminSharedProvider[] }>();
    mockApi.adminListSharedProviders.mockReturnValueOnce(reloadAfterGrant.promise);
    fireEvent.change(cx.getByLabelText("Grant access to a user"), { target: { value: "u-cy" } });
    fireEvent.click(cx.getByRole("button", { name: "Grant codex-org to the chosen user" }));
    codex = { ...codex, named_grant_count: 1 };
    const pagesBeforeGrant = mockApi.adminListProviderGrants.mock.calls.length;
    await act(async () => grant.resolve(null));
    expect(await screen.findByText("Cy Ion can now use codex-org; their runs receive the organization key.")).toBeTruthy();
    expect(mockApi.adminPutProviderGrant).toHaveBeenCalledExactlyOnceWith("c1", "u-cy");
    expect(mockApi.adminListProviderGrants.mock.calls.length).toBeGreaterThan(pagesBeforeGrant);
    expect(mockApi.adminListProviderGrants).toHaveBeenLastCalledWith("c1", { cursor: undefined, limit: 50 });
    expect(await cx.findByRole("button", { name: "Remove Cy Ion from codex-org" })).toBeTruthy();
    expect(cx.getByTestId("named-count-c1").textContent).toBe("Named users: 1");
    await act(async () => reloadAfterGrant.resolve({ providers: [claude, codex] }));
    await waitFor(() => expect(cx.getByTestId("named-count-c1").textContent).toBe("Named users: 1"));
    const afterGrant = within(screen.getByRole("form", { name: "Edit org-gateway" }));
    expect((afterGrant.getByLabelText("Provider name") as HTMLInputElement).value).toBe("claude-draft");
  });

  it("shows the named-grant count and the granted users joined to their names", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana", "u-bo", "u-gone"]));
    await renderPage([operator({ named_grant_count: 3 })]);
    expect(recipients().getByTestId("named-count-o1").textContent).toBe("Named users: 3");
    expect(recipients().getByTestId("recipient-summary-o1").textContent).toBe("3 named users have access.");
    const list = within(await recipients().findByRole("list", { name: "Users granted org-gateway" }));
    expect(list.getByText("Ana Pop")).toBeTruthy();
    expect(list.getByText("ana@example.com")).toBeTruthy();
    expect(list.getByText("bo@example.com")).toBeTruthy();
    // A grant the user list does not know shows its id, never a blank row.
    expect(list.getByText("Unknown user")).toBeTruthy();
    expect(list.getByText("u-gone")).toBeTruthy();
  });

  it("says nobody has access yet on a fresh definition", async () => {
    await renderPage([operator()]);
    expect(recipients().getByTestId("recipient-summary-o1").textContent).toBe("No recipients yet.");
    expect((recipients().getByRole("switch", { name: "All users can use org-gateway" })).getAttribute("aria-checked")).toBe("false");
  });

  it("pages the grant list with the cursor", async () => {
    mockApi.adminListProviderGrants
      .mockResolvedValueOnce(grantsPage(["u-ana"], { named_grant_count: 2, next_cursor: "u-ana" }))
      .mockResolvedValueOnce(grantsPage(["u-bo"], { named_grant_count: 2 }));
    await renderPage([operator({ named_grant_count: 2 })]);
    fireEvent.click(await recipients().findByRole("button", { name: "Show more recipients" }));
    await waitFor(() => expect(mockApi.adminListProviderGrants).toHaveBeenLastCalledWith("o1", { cursor: "u-ana", limit: 50 }));
    const list = within(await recipients().findByRole("list", { name: "Users granted org-gateway" }));
    await waitFor(() => expect(list.getByText("bo@example.com")).toBeTruthy());
    expect(list.getByText("Ana Pop")).toBeTruthy();
    expect(recipients().queryByRole("button", { name: "Show more recipients" })).toBeNull();
  });

  it("grants a picked user through PUT and offers only users not already named", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    mockApi.adminPutProviderGrant.mockResolvedValue(null);
    await renderPage([operator({ named_grant_count: 1 })]);
    await recipients().findByText("Ana Pop");
    const picker = recipients().getByLabelText("Grant access to a user") as HTMLSelectElement;
    expect([...picker.options].map((o) => o.value)).toEqual(["", "u-bo", "u-cy"]);
    const grant = recipients().getByRole("button", { name: "Grant org-gateway to the chosen user" }) as HTMLButtonElement;
    expect(grant.disabled).toBe(true);
    fireEvent.change(picker, { target: { value: "u-cy" } });
    fireEvent.click(grant);
    await waitFor(() => expect(mockApi.adminPutProviderGrant).toHaveBeenCalledWith("o1", "u-cy"));
    expect(await screen.findByText(/Cy Ion can now use org-gateway; their runs receive the organization key/)).toBeTruthy();
    expect(mockApi.adminListSharedProviders).toHaveBeenCalledTimes(2);
  });

  it("removes a granted user through DELETE", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    mockApi.adminDeleteProviderGrant.mockResolvedValue(null);
    await renderPage([operator({ named_grant_count: 1 })]);
    fireEvent.click(await recipients().findByRole("button", { name: "Remove Ana Pop from org-gateway" }));
    await waitFor(() => expect(mockApi.adminDeleteProviderGrant).toHaveBeenCalledWith("o1", "u-ana"));
    expect(await screen.findByText(/Removed Ana Pop's named grant on org-gateway\. Their runs stop receiving the key at the next claim/)).toBeTruthy();
  });

  it("does not claim access ended when a named grant is removed while all users is on", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"], { operator_all_users: true }));
    mockApi.adminDeleteProviderGrant.mockResolvedValue(null);
    await renderPage([operator({ operator_all_users: true, named_grant_count: 1 })]);
    fireEvent.click(await recipients().findByRole("button", { name: "Remove Ana Pop from org-gateway" }));
    await waitFor(() => expect(mockApi.adminDeleteProviderGrant).toHaveBeenCalledWith("o1", "u-ana"));
    const notice = await screen.findByText(/Removed Ana Pop's named grant on org-gateway/);
    expect(notice.textContent).toMatch(/still has access because org-gateway is shared with all users/);
    expect(notice.textContent).not.toMatch(/no longer has access|stop receiving/);
  });

  it("turns all users on and off through the all-users PUT, with the effect stated", async () => {
    mockApi.adminSetProviderAllUsers.mockResolvedValue(null);
    await renderPage([operator()]);
    expect(recipients().getByTestId("all-users-effect-o1").textContent).toMatch(/only the named users below have access/);
    const sw = recipients().getByRole("switch", { name: "All users can use org-gateway" });
    expect(sw.getAttribute("aria-describedby")).toBe(recipients().getByTestId("all-users-effect-o1").id);
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [operator({ operator_all_users: true })] });
    fireEvent.click(sw);
    await waitFor(() => expect(mockApi.adminSetProviderAllUsers).toHaveBeenCalledWith("o1", true));
    await waitFor(() => expect(recipients().getByRole("switch", { name: "All users can use org-gateway" }).getAttribute("aria-checked")).toBe("true"));
    expect(recipients().getByTestId("recipient-summary-o1").textContent).toBe("All users have access.");
    fireEvent.click(recipients().getByRole("switch", { name: "All users can use org-gateway" }));
    await waitFor(() => expect(mockApi.adminSetProviderAllUsers).toHaveBeenLastCalledWith("o1", false));
  });

  it("revokes every recipient only after a confirmation on Cancel, and reports the removed count", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana", "u-bo"], { operator_all_users: true }));
    mockApi.adminRevokeProviderRecipients.mockResolvedValue({ named_grants_removed: 2 });
    await renderPage([operator({ operator_all_users: true, named_grant_count: 2 })]);
    expect(recipients().getByTestId("revoke-effect-o1").textContent).toMatch(
      /Turns all users off and removes every named grant\. Takes effect at the next claim; copies already obtained are revoked only by rotating the key at the gateway\./,
    );
    fireEvent.click(recipients().getByRole("button", { name: "Revoke all recipients of org-gateway" }));
    expect(mockApi.adminRevokeProviderRecipients).not.toHaveBeenCalled();
    const group = within(screen.getByRole("group", { name: "Confirm revoking all recipients of org-gateway" }));
    expect(document.activeElement).toBe(group.getByRole("button", { name: "Cancel" }));
    expect(group.getByText(/2 named grants are removed/)).toBeTruthy();
    fireEvent.click(group.getByRole("button", { name: "Revoke all recipients" }));
    await waitFor(() => expect(mockApi.adminRevokeProviderRecipients).toHaveBeenCalledWith("o1"));
    expect(await screen.findByText(/Revoked every recipient of org-gateway: all users turned off and 2 named grants removed/)).toBeTruthy();
  });

  it("labels each incident stop with its effect", async () => {
    await renderPage([operator()]);
    expect(screen.getByTestId("disable-effect-o1").textContent).toMatch(/^Stops everyone at the next claim/);
    expect(screen.getByTestId("delete-key-effect-o1").textContent).toMatch(/^\s*Stops everyone at the next claim/);
    expect(recipients().getByTestId("stop-scope-o1").textContent).toMatch(/Retire stops fresh use only/);
    fireEvent.click(screen.getByRole("button", { name: "Retire org-gateway" }));
    expect(screen.getByTestId("retire-effect-o1").textContent).toMatch(/Retire stops fresh use only: runs already started keep the organization key/);
  });

  it("explains a grant refused at the cap", async () => {
    mockApi.adminPutProviderGrant.mockRejectedValue(conflict("provider_grant_cap_reached"));
    await renderPage([operator()]);
    await recipients().findByLabelText("Grant access to a user");
    fireEvent.change(recipients().getByLabelText("Grant access to a user"), { target: { value: "u-bo" } });
    fireEvent.click(recipients().getByRole("button", { name: "Grant org-gateway to the chosen user" }));
    expect((await recipients().findByRole("alert")).textContent).toMatch(/already has 10,000 named recipients, the limit\. Remove one first, or give access to all users/);
  });

  it("explains a grant to a user who no longer exists and refreshes the user list", async () => {
    mockApi.adminPutProviderGrant.mockRejectedValue(new ApiError(404, "user not found", { error: "user not found", reason: "user_not_found" }));
    await renderPage([operator()]);
    await recipients().findByLabelText("Grant access to a user");
    fireEvent.change(recipients().getByLabelText("Grant access to a user"), { target: { value: "u-bo" } });
    fireEvent.click(recipients().getByRole("button", { name: "Grant org-gateway to the chosen user" }));
    expect((await recipients().findByRole("alert")).textContent).toMatch(/That user no longer exists, so access was not granted/);
    await waitFor(() => expect(mockApi.listUsers).toHaveBeenCalledTimes(2));
  });

  it("keeps removal but no new grant on a retired definition", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    await renderPage([operator({ retired: true, named_grant_count: 1 })]);
    expect(await recipients().findByRole("button", { name: "Remove Ana Pop from org-gateway" })).toBeTruthy();
    expect(recipients().getByRole("button", { name: "Revoke all recipients of org-gateway" })).toBeTruthy();
    expect(recipients().queryByLabelText("Grant access to a user")).toBeNull();
    expect((recipients().getByRole("switch", { name: "All users can use org-gateway" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("warns that recipients cannot run while the key is missing or disabled", async () => {
    await renderPage([operator({ named_grant_count: 1, operator_key: { present: true, enabled: false } })]);
    expect(recipients().getByTestId("recipients-blocked-o1").textContent).toMatch(/cannot run on it until its key is set and enabled/);
  });
});

// PRD #5028 M2: the Claude recipient checks above, mirrored on a Codex organization-key card.
describe("AdminSharedProviders — Codex recipients (PRD #5028 M2)", () => {
  const cx = () => within(screen.getByTestId("recipients-c1"));

  it("says nobody has access yet on a fresh Codex definition, with the all-users switch off and usable", async () => {
    await renderPage([codexOperator()]);
    expect(cx().getByTestId("recipient-summary-c1").textContent).toBe("No recipients yet.");
    const sw = cx().getByRole("switch", { name: "All users can use codex-org" }) as HTMLButtonElement;
    expect(sw.getAttribute("aria-checked")).toBe("false");
    expect(sw.disabled).toBe(false);
  });

  it("removes a granted Codex user through DELETE and says their runs stop at the next claim", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    mockApi.adminDeleteProviderGrant.mockResolvedValue(null);
    await renderPage([codexOperator({ named_grant_count: 1 })]);
    fireEvent.click(await cx().findByRole("button", { name: "Remove Ana Pop from codex-org" }));
    await waitFor(() => expect(mockApi.adminDeleteProviderGrant).toHaveBeenCalledWith("c1", "u-ana"));
    expect(await screen.findByText("Removed Ana Pop's named grant on codex-org. Their runs stop receiving the key at the next claim.")).toBeTruthy();
  });

  it("explains a Codex grant refused at the cap", async () => {
    mockApi.adminPutProviderGrant.mockRejectedValue(conflict("provider_grant_cap_reached"));
    await renderPage([codexOperator()]);
    fireEvent.change(await cx().findByLabelText("Grant access to a user"), { target: { value: "u-bo" } });
    fireEvent.click(cx().getByRole("button", { name: "Grant codex-org to the chosen user" }));
    expect((await cx().findByRole("alert")).textContent).toMatch(/already has 10,000 named recipients, the limit\. Remove one first, or give access to all users/);
    expect(mockApi.adminPutProviderGrant).toHaveBeenCalledExactlyOnceWith("c1", "u-bo");
  });

  it("keeps removal but no new grant on a retired Codex definition", async () => {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    await renderPage([codexOperator({ retired: true, named_grant_count: 1 })]);
    expect(await cx().findByRole("button", { name: "Remove Ana Pop from codex-org" })).toBeTruthy();
    expect(cx().getByRole("button", { name: "Revoke all recipients of codex-org" })).toBeTruthy();
    expect(cx().getByText("Retired: no new grants. You can still remove recipients.")).toBeTruthy();
    expect(cx().queryByLabelText("Grant access to a user")).toBeNull();
    expect((cx().getByRole("switch", { name: "All users can use codex-org" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("warns that Codex recipients cannot run while the key is missing or disabled", async () => {
    await renderPage([codexOperator({ named_grant_count: 1, operator_key: { present: true, enabled: false } })]);
    expect(cx().getByTestId("recipients-blocked-c1").textContent).toBe(
      "Recipients can see this definition but cannot run on it until its key is set and enabled.",
    );
  });

  // Retire on a Codex organization key, in the server's terms: no new run, CI fix, judge or
  // cross-check; runs already created and their inherited successors keep the key. The Claude card
  // on the same page keeps its own wording, so the Codex copy is keyed to the engine.
  it("explains a Codex organization-key retire in the server's terms, next to an unchanged Claude card", async () => {
    mockApi.adminRetireSharedProvider.mockResolvedValue({ provider: codexOperator({ retired: true }) });
    await renderPage([operator(), codexOperator({ selected_user_count: 2 })]);
    const keeps = "runs already created, and the MR rework, task review and then-fix runs that continue them, keep the organization key";
    expect(cx().getByTestId("stop-scope-c1").textContent).toBe(
      `Disabling or deleting the key stops everyone at the next claim. Retire stops fresh use only: ${keeps}.`,
    );
    expect(screen.getByTestId("stop-scope-o1").textContent).toBe(
      "Disabling or deleting the key stops everyone at the next claim. Retire stops fresh use only: runs already started keep the key.",
    );

    fireEvent.click(screen.getByRole("button", { name: "Retire codex-org" }));
    const box = within(screen.getByRole("group", { name: "Confirm retiring codex-org" }));
    expect(box.getByText(/^Retire codex-org\?/).textContent).toBe(
      "Retire codex-org? No new run, CI fix, judge or cross-check can start on it, and nobody can newly select it. " +
        "2 users keep it selected but cannot use it until they choose another source. This cannot be undone.",
    );
    expect(box.getByTestId("retire-effect-c1").textContent).toBe(
      `Retire stops fresh use only: ${keeps} while their owner stays granted, the key stays unchanged and enabled, and the endpoint stays allowed. To stop everyone, disable or delete the key.`,
    );
    expect(box.queryByText(/staged|can no longer be edited or tested/)).toBeNull();
    expect(document.activeElement).toBe(box.getByRole("button", { name: "Cancel" }));
    fireEvent.click(box.getByRole("button", { name: "Cancel" }));

    fireEvent.click(screen.getByRole("button", { name: "Retire org-gateway" }));
    const claudeBox = within(screen.getByRole("group", { name: "Confirm retiring org-gateway" }));
    expect(claudeBox.getByText(/^Retire org-gateway\?/).textContent).toBe(
      "Retire org-gateway? No new run can start on it and nobody can newly select it. 0 users keep it selected but cannot use it " +
        "until they choose another source; runs already started keep their binding. This cannot be undone.",
    );
    expect(claudeBox.getByTestId("retire-effect-o1").textContent).toBe(
      "Retire stops fresh use only: runs already started keep the organization key. To stop everyone, disable or delete the key.",
    );
    fireEvent.click(claudeBox.getByRole("button", { name: "Cancel" }));

    fireEvent.click(screen.getByRole("button", { name: "Retire codex-org" }));
    fireEvent.click(within(screen.getByRole("group", { name: "Confirm retiring codex-org" })).getByRole("button", { name: "Retire definition" }));
    await waitFor(() => expect(mockApi.adminRetireSharedProvider).toHaveBeenCalledExactlyOnceWith("c1"));
    expect(await screen.findByText("codex-org retired.")).toBeTruthy();
  });
});

// Issue #4926: a card or recipients action still in flight when the admin clicks Edit. The edit
// form replaces the card, so the component that started the action unmounts; its successful reply
// must then only reload the list and never run the page's completion, which closes the edit form.
describe("AdminSharedProviders — late action replies", () => {
  interface LateSite {
    name: string;
    // The page notice a mounted success shows.
    notice: RegExp;
    // Starts the action against a deferred API reply and returns the function that delivers it.
    start: () => () => void;
  }
  const recipients = () => within(screen.getByTestId("recipients-o1"));
  const SITES: LateSite[] = [
    {
      name: "grant",
      notice: /Cy Ion can now use org-gateway/,
      start: () => {
        const reply = deferred<null>();
        mockApi.adminPutProviderGrant.mockReturnValue(reply.promise);
        fireEvent.change(recipients().getByLabelText("Grant access to a user"), { target: { value: "u-cy" } });
        fireEvent.click(recipients().getByRole("button", { name: "Grant org-gateway to the chosen user" }));
        return () => reply.resolve(null);
      },
    },
    {
      name: "remove",
      notice: /Removed Ana Pop's named grant on org-gateway/,
      start: () => {
        const reply = deferred<null>();
        mockApi.adminDeleteProviderGrant.mockReturnValue(reply.promise);
        fireEvent.click(recipients().getByRole("button", { name: "Remove Ana Pop from org-gateway" }));
        return () => reply.resolve(null);
      },
    },
    {
      name: "all users",
      notice: /Every user can now use org-gateway/,
      start: () => {
        const reply = deferred<null>();
        mockApi.adminSetProviderAllUsers.mockReturnValue(reply.promise);
        fireEvent.click(recipients().getByRole("switch", { name: "All users can use org-gateway" }));
        return () => reply.resolve(null);
      },
    },
    {
      name: "revoke all",
      notice: /Revoked every recipient of org-gateway/,
      start: () => {
        const reply = deferred<{ named_grants_removed: number }>();
        mockApi.adminRevokeProviderRecipients.mockReturnValue(reply.promise);
        fireEvent.click(recipients().getByRole("button", { name: "Revoke all recipients of org-gateway" }));
        const group = within(screen.getByRole("group", { name: "Confirm revoking all recipients of org-gateway" }));
        fireEvent.click(group.getByRole("button", { name: "Revoke all recipients" }));
        return () => reply.resolve({ named_grants_removed: 1 });
      },
    },
    {
      name: "retire",
      notice: /^org-gateway retired\.$/,
      start: () => {
        const reply = deferred<{ provider: AdminSharedProvider }>();
        mockApi.adminRetireSharedProvider.mockReturnValue(reply.promise);
        fireEvent.click(screen.getByRole("button", { name: "Retire org-gateway" }));
        const group = within(screen.getByRole("group", { name: "Confirm retiring org-gateway" }));
        fireEvent.click(group.getByRole("button", { name: "Retire definition" }));
        return () => reply.resolve({ provider: operator({ retired: true, named_grant_count: 1 }) });
      },
    },
    {
      name: "delete",
      notice: /org-gateway deleted/,
      start: () => {
        const reply = deferred<{ deleted: boolean; deleted_key_count: number }>();
        mockApi.adminDeleteSharedProvider.mockReturnValue(reply.promise);
        fireEvent.click(screen.getByRole("button", { name: "Delete org-gateway" }));
        const group = within(screen.getByRole("group", { name: "Confirm deleting org-gateway" }));
        fireEvent.click(group.getByRole("button", { name: "Delete definition and key" }));
        return () => reply.resolve({ deleted: true, deleted_key_count: 0 });
      },
    },
  ];
  const listLoads = () => mockApi.adminListSharedProviders.mock.calls.length;

  // One granted user, so remove has a row and grant has other users to pick.
  async function renderOperatorCard(extra: AdminSharedProvider[] = []) {
    mockApi.adminListProviderGrants.mockResolvedValue(grantsPage(["u-ana"]));
    await renderPage([operator({ named_grant_count: 1 }), ...extra]);
    await recipients().findByRole("list", { name: "Users granted org-gateway" });
    // The picker lists users only once the user list has loaded.
    await waitFor(() => expect(recipients().getByRole("option", { name: /Cy Ion/ })).toBeTruthy());
  }

  it.each(SITES)("completes normally when the $name reply lands on the card that sent it", async ({ notice, start }) => {
    await renderOperatorCard();
    const deliver = start();
    const loadsBefore = listLoads();

    deliver();
    expect(await screen.findByText(notice)).toBeTruthy();
    expect(listLoads()).toBeGreaterThan(loadsBefore);
  });

  it.each(SITES)("keeps an open edit form and its draft when the $name reply lands after Edit", async ({ notice, start }) => {
    await renderOperatorCard();
    const deliver = start();
    fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit org-gateway" }));
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "renamed-draft" } });
    const loadsBefore = listLoads();

    deliver();
    // The list is still reloaded, so the page catches up with the server.
    await waitFor(() => expect(listLoads()).toBeGreaterThan(loadsBefore));
    // Flush what the reply scheduled before looking at what it left behind.
    await act(async () => {});

    expect(screen.getByRole("form", { name: "Edit org-gateway" })).toBeTruthy();
    expect((screen.getByLabelText("Provider name") as HTMLInputElement).value).toBe("renamed-draft");
    expect(screen.queryByText(notice)).toBeNull();
  });

  it("drops a deleted row and keeps another row's draft when the delete reply lands late", async () => {
    await renderOperatorCard([shared()]);
    const deliver = SITES.find((s) => s.name === "delete")!.start();
    // Edit the deleting row, then a different one: the deleting row is back as a fresh card.
    fireEvent.click(screen.getByRole("button", { name: "Edit org-gateway" }));
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    expect(screen.getByRole("button", { name: "Edit org-gateway" })).toBeTruthy();
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "second-draft" } });
    // The server deleted org-gateway, so the next list read no longer has it.
    mockApi.adminListSharedProviders.mockResolvedValue({ providers: [shared()] });

    deliver();
    await waitFor(() => expect(screen.queryByTestId("recipients-o1")).toBeNull());
    await act(async () => {});

    expect(screen.queryByRole("button", { name: "Edit org-gateway" })).toBeNull();
    expect(screen.getByRole("form", { name: "Edit platform-gateway" })).toBeTruthy();
    expect((screen.getByLabelText("Provider name") as HTMLInputElement).value).toBe("second-draft");
    expect(screen.queryByText(/org-gateway deleted/)).toBeNull();
  });
});

describe("AdminSharedProviders — per-model effort (issue #5115)", () => {
  const select = (scope: ReturnType<typeof within>, label: string) => scope.getByLabelText(label) as HTMLSelectElement;
  const sentMap = () => mockApi.adminPatchSharedProvider.mock.calls[0][1].model_map as Record<string, Record<string, unknown>>;

  it("creates with a level and off on two roles and no effort key on the unset one", async () => {
    mockApi.adminCreateSharedProvider.mockResolvedValue({ provider: shared({ id: "s2", name: "new-gw" }) });
    await renderPage([]);
    fireEvent.click(screen.getByRole("button", { name: "New shared provider" }));
    const form = within(screen.getByRole("form", { name: "New shared provider" }));
    expect(select(form, "Haiku effort").value).toBe("");
    fireEvent.change(form.getByLabelText("Provider name"), { target: { value: "new-gw" } });
    fireEvent.change(form.getByLabelText("Base URL"), { target: { value: URL_B } });
    fireEvent.change(form.getByLabelText("Haiku model (required)"), { target: { value: "gw-small" } });
    fireEvent.change(select(form, "Haiku effort"), { target: { value: "max" } });
    fireEvent.change(form.getByLabelText("Sonnet model"), { target: { value: "gw-large" } });
    fireEvent.change(select(form, "Sonnet effort"), { target: { value: "off" } });
    fireEvent.change(form.getByLabelText("Opus model"), { target: { value: "gw-opus" } });
    fireEvent.click(form.getByRole("button", { name: "Create shared provider" }));
    await waitFor(() => expect(mockApi.adminCreateSharedProvider).toHaveBeenCalledTimes(1));
    const map = mockApi.adminCreateSharedProvider.mock.calls[0][0].model_map as Record<string, Record<string, unknown>>;
    expect(map.haiku).toEqual({ model: "gw-small", effort: "max" });
    expect(map.sonnet).toEqual({ model: "gw-large", effort: "off" });
    expect(Object.keys(map.opus)).toEqual(["model"]);
  });

  it("shows the stored effort in the row, and in the edit form's select", async () => {
    await renderPage([shared({ model_map: { haiku: { model: "gw-small", effort: "low" }, sonnet: { model: "gw-large", effort: "off" } } })]);
    const items = Array.from(screen.getByRole("list", { name: "Shared providers" }).querySelectorAll("li")).map((li) => li.textContent ?? "");
    expect(items.some((t) => /^Haiku: gw-small.*, effort low$/.test(t))).toBe(true);
    expect(items.some((t) => /^Sonnet: gw-large.*, effort off \(no effort level is sent\)$/.test(t))).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    expect(select(form, "Haiku effort").value).toBe("low");
    expect(select(form, "Sonnet effort").value).toBe("off");
  });

  it("round-trips an edit: change a level, set off, then clear back to Not set drops the key", async () => {
    mockApi.adminPatchSharedProvider.mockResolvedValue({ provider: shared() });
    await renderPage([shared({ model_map: { haiku: { model: "gw-small", effort: "low" }, sonnet: { model: "gw-large" } } })]);
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    let form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.change(select(form, "Haiku effort"), { target: { value: "high" } });
    fireEvent.change(select(form, "Sonnet effort"), { target: { value: "off" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.adminPatchSharedProvider).toHaveBeenCalledTimes(1));
    expect(sentMap()).toEqual({ haiku: { model: "gw-small", effort: "high" }, sonnet: { model: "gw-large", effort: "off" } });

    // A fresh page on the saved shape; clearing both back to Not set sends no effort key at all.
    mockApi.adminPatchSharedProvider.mockClear();
    cleanup();
    await renderPage([shared({ model_map: { haiku: { model: "gw-small", effort: "high" }, sonnet: { model: "gw-large", effort: "off" } } })]);
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.change(select(form, "Haiku effort"), { target: { value: "" } });
    fireEvent.change(select(form, "Sonnet effort"), { target: { value: "" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(mockApi.adminPatchSharedProvider).toHaveBeenCalledTimes(1));
    const cleared = sentMap();
    expect(Object.keys(cleared.haiku)).toEqual(["model"]);
    expect(Object.keys(cleared.sonnet)).toEqual(["model"]);
  });

  it("sends nothing when only the unchanged stored effort is saved", async () => {
    await renderPage([shared({ model_map: { haiku: { model: "gw-small", effort: "off" } } })]);
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(screen.queryByRole("form", { name: "Edit platform-gateway" })).toBeNull());
    expect(mockApi.adminPatchSharedProvider).not.toHaveBeenCalled();
  });

  it("refuses off on one role but not the other when both name the same gateway model", async () => {
    await renderPage([shared({ model_map: { haiku: { model: "gw-small" }, sonnet: { model: "GW-Small" } } })]);
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    fireEvent.change(select(form, "Sonnet effort"), { target: { value: "off" } });
    fireEvent.click(form.getByRole("button", { name: "Save changes" }));
    expect((await form.findByRole("alert")).textContent).toBe(
      "Haiku and Sonnet use the same gateway model, so both or neither must set effort off.",
    );
    expect(mockApi.adminPatchSharedProvider).not.toHaveBeenCalled();
  });

  it("offers a Codex definition the same effort select on every slot", async () => {
    const codex = shared({ engine: "codex", protocol: "openai_responses", auth_style: "bearer", model_map: { default: { model: "gw-code", effort: "xhigh" } } });
    await renderPage([codex]);
    fireEvent.click(screen.getByRole("button", { name: "Edit platform-gateway" }));
    const form = within(screen.getByRole("form", { name: "Edit platform-gateway" }));
    expect(select(form, "Default effort").value).toBe("xhigh");
    expect(select(form, "gpt-6-luna effort").value).toBe("");
  });

  it("labels an organization key's effort check for the provider-model source and for effort off", async () => {
    const probe = { auth_result: "ok" as const, tool_result: "passed" as const, probed_at: "2026-11-21T00:00:00Z" };
    const checks: [ProviderEffortCheck, string][] = [
      [{ outcome: "accepted", level: "high", model: "gw-small", source: "provider_model" }, "Effort high (this provider model): accepted by the gateway (model gw-small)"],
      [{ outcome: "not_run", model: "gw-small", reason: "model_effort_off" }, "Effort check not run: this provider model sets effort off (no effort level is sent)"],
    ];
    const tested = () => operator({ operator_key: { present: true, enabled: true, set_at: "2026-11-20T10:00:00Z", probe: { ...probe } } });
    await renderPage([operator()]);
    for (const [check, text] of checks) {
      mockApi.adminTestOperatorKey.mockImplementation(async () => ({ probe: { ...probe }, effort_check: { ...check } }));
      mockApi.adminListSharedProviders.mockImplementation(async () => ({ providers: [tested()] }));
      const calls = mockApi.adminTestOperatorKey.mock.calls.length;
      const button = () => screen.getByRole("button", { name: "Test organization key for org-gateway" }) as HTMLButtonElement;
      fireEvent.click(button());
      await waitFor(() => expect(mockApi.adminTestOperatorKey).toHaveBeenCalledTimes(calls + 1));
      await waitFor(() => expect(button().disabled).toBe(false));
      const lines = Array.from(screen.getByTestId("effort-check-o1").querySelectorAll("p")).map((p) => p.textContent);
      expect(lines[3]).toBe(text);
    }
  });
});
