// @vitest-environment jsdom
// User-level environment variables panel (PRD #4416 M4): the same panel as the repo
// one, driving the /me/env calls.
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { RepoEnvPanel, RunEnvPanel } from "./RepoEnvPanel";
import { api, ApiError, type RunEnvList, type RunEnvVar } from "../lib/api";

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      listMyEnv: vi.fn(),
      putMyEnv: vi.fn(),
      disableMyEnv: vi.fn(),
      enableMyEnv: vi.fn(),
      deleteMyEnv: vi.fn(),
      listRepoEnv: vi.fn(),
    },
  };
});

const mockApi = vi.mocked(api);

// Assembled at runtime so no credential-shaped literal sits in source.
const SECRET_VALUE = ["s3cr", "et-val", "ue-1234"].join("");

let seq = 0;
function envVar(over: Partial<RunEnvVar> & Pick<RunEnvVar, "name">): RunEnvVar {
  return {
    var_id: `00000000-0000-4000-8000-${String(++seq).padStart(12, "0")}`,
    secret: false,
    description: "",
    value: "https://registry.example.com",
    value_withheld: false,
    state: "enabled",
    rev: 1,
    disabled_at: null,
    created_at: "2026-07-01T10:00:00Z",
    updated_at: "2026-07-02T10:00:00Z",
    ...over,
  };
}

function list(vars: RunEnvVar[]): RunEnvList {
  return {
    variables: vars,
    counts: {
      total: vars.length,
      disabled: vars.filter((v) => v.state === "disabled").length,
      pending_deletion: vars.filter((v) => v.state === "pending_deletion").length,
      limit: 50,
    },
    vault_locked: false,
  };
}

const REGISTRY = envVar({ name: "NPM_REGISTRY_URL", description: "Mirror" });
const TOKEN = envVar({ name: "REGISTRY_TOKEN", secret: true, value: null });

beforeEach(() => {
  mockApi.listMyEnv.mockResolvedValue(list([TOKEN, REGISTRY]));
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

async function openPanel(): Promise<HTMLElement> {
  render(
    <MemoryRouter>
      <RunEnvPanel scope={{ kind: "user" }} />
    </MemoryRouter>,
  );
  const g = await screen.findByRole("group", { name: "Environment variables for all your repos" });
  await within(g).findByText("REGISTRY_TOKEN");
  return g;
}

describe("RunEnvPanel in the user scope", () => {
  it("lists variables from /me/env with counts, masked secrets and the precedence copy", async () => {
    const panel = await openPanel();
    expect(mockApi.listRepoEnv).not.toHaveBeenCalled();
    expect(within(panel).getByText("2 of 50, 0 disabled, 0 pending deletion")).toBeTruthy();
    expect(within(panel).getByText("https://registry.example.com")).toBeTruthy();
    expect(within(panel).getAllByLabelText("Secret value, set").length).toBe(1);
    expect(panel.textContent).toContain("These apply to every repo you own.");
    expect(panel.textContent).toContain("A repo variable with the same name wins");
    expect(panel.textContent).toContain("disabling a repo variable hides this one for that repo");
    expect(panel.textContent).toContain("The agent can read every value, secret or not.");
    expect(panel.textContent).toContain("uzi only sets these variables in the run’s environment");
  });

  it("creates a secret through putMyEnv and never renders the value back", async () => {
    mockApi.putMyEnv.mockResolvedValue({ variable: envVar({ name: "NEW_TOKEN", secret: true, value: null }) });
    const panel = await openPanel();
    fireEvent.click(within(panel).getByRole("button", { name: "Add variable" }));
    fireEvent.change(within(panel).getByLabelText("Name"), { target: { value: "NEW_TOKEN" } });
    fireEvent.change(within(panel).getByLabelText("Value"), { target: { value: SECRET_VALUE } });
    mockApi.listMyEnv.mockResolvedValue(list([TOKEN, REGISTRY, envVar({ name: "NEW_TOKEN", secret: true, value: null })]));
    fireEvent.click(within(panel).getByRole("button", { name: "Save variable" }));
    await waitFor(() => expect(mockApi.putMyEnv).toHaveBeenCalledWith("NEW_TOKEN", { value: SECRET_VALUE, secret: true, description: "" }));
    await within(panel).findByText("NEW_TOKEN");
    expect(document.body.innerHTML).not.toContain(SECRET_VALUE);
  });

  it("edits a plain value, sending only the changed value", async () => {
    mockApi.putMyEnv.mockResolvedValue({ variable: REGISTRY });
    const panel = await openPanel();
    fireEvent.click(within(panel).getByRole("button", { name: "Edit NPM_REGISTRY_URL" }));
    expect((within(panel).getByLabelText("Value") as HTMLInputElement).value).toBe("https://registry.example.com");
    fireEvent.change(within(panel).getByLabelText("Value"), { target: { value: "https://other.example.com" } });
    fireEvent.click(within(panel).getByRole("button", { name: "Save variable" }));
    await waitFor(() =>
      expect(mockApi.putMyEnv).toHaveBeenCalledWith("NPM_REGISTRY_URL", { value: "https://other.example.com", description: "Mirror" }),
    );
  });

  it("disables and re-enables through the /me/env calls", async () => {
    mockApi.disableMyEnv.mockResolvedValue({ variable: REGISTRY });
    mockApi.enableMyEnv.mockResolvedValue({ variable: REGISTRY });
    const panel = await openPanel();
    fireEvent.click(within(panel).getByRole("button", { name: "Disable NPM_REGISTRY_URL" }));
    await waitFor(() => expect(mockApi.disableMyEnv).toHaveBeenCalledWith("NPM_REGISTRY_URL"));
    mockApi.listMyEnv.mockResolvedValue(list([TOKEN, { ...REGISTRY, state: "disabled" }]));
    fireEvent.click(within(panel).getByRole("button", { name: "Disable REGISTRY_TOKEN" }));
    await waitFor(() => expect(mockApi.disableMyEnv).toHaveBeenCalledWith("REGISTRY_TOKEN"));
    fireEvent.click(await within(panel).findByRole("button", { name: "Enable NPM_REGISTRY_URL" }));
    await waitFor(() => expect(mockApi.enableMyEnv).toHaveBeenCalledWith("NPM_REGISTRY_URL"));
  });

  it("confirms a delete and reports a pending deletion", async () => {
    mockApi.deleteMyEnv.mockResolvedValue({ state: "pending_deletion" });
    const panel = await openPanel();
    fireEvent.click(within(panel).getByRole("button", { name: "Delete REGISTRY_TOKEN" }));
    expect(mockApi.deleteMyEnv).not.toHaveBeenCalled();
    fireEvent.click(within(panel).getByRole("button", { name: "Confirm delete" }));
    await waitFor(() => expect(mockApi.deleteMyEnv).toHaveBeenCalledWith("REGISTRY_TOKEN"));
    await within(panel).findByText("REGISTRY_TOKEN: Pending deletion, kept to mask runs");
  });

  it("names the runs holding secret versions when a write is refused with env_history_full", async () => {
    mockApi.putMyEnv.mockRejectedValue(new ApiError(409, "history full", { code: "env_history_full", held_by_runs: ["run-42"] }));
    const panel = await openPanel();
    fireEvent.click(within(panel).getByRole("button", { name: "Edit REGISTRY_TOKEN" }));
    fireEvent.change(within(panel).getByLabelText("Value"), { target: { value: SECRET_VALUE } });
    fireEvent.click(within(panel).getByRole("button", { name: "Save variable" }));
    expect((await within(panel).findByRole("link", { name: "run-42" })).getAttribute("href")).toBe("/runs/run-42");
  });

  it("drops plain values loaded before the vault locks and reloads them withheld", async () => {
    const view = render(
      <MemoryRouter>
        <RunEnvPanel scope={{ kind: "user" }} vaultUnlocked={true} />
      </MemoryRouter>,
    );
    const panel = await screen.findByRole("group", { name: "Environment variables for all your repos" });
    await within(panel).findByText("https://registry.example.com");
    // An open edit form carries the plain value too.
    fireEvent.click(within(panel).getByRole("button", { name: "Edit NPM_REGISTRY_URL" }));
    expect((within(panel).getByLabelText("Value") as HTMLInputElement).value).toBe("https://registry.example.com");

    let resolveLocked: (l: RunEnvList) => void = () => {};
    mockApi.listMyEnv.mockReturnValue(new Promise<RunEnvList>((r) => (resolveLocked = r)));
    view.rerender(
      <MemoryRouter>
        <RunEnvPanel scope={{ kind: "user" }} vaultUnlocked={false} />
      </MemoryRouter>,
    );
    // Cleared at once, before the reload answers.
    await waitFor(() => expect(document.body.innerHTML).not.toContain("https://registry.example.com"));
    expect(mockApi.listMyEnv).toHaveBeenCalledTimes(2);

    resolveLocked({ ...list([TOKEN, { ...REGISTRY, value: null, value_withheld: true }]), vault_locked: true });
    await screen.findByText(/Your vault is locked: plain values are withheld/);
    expect(screen.getByText("NPM_REGISTRY_URL")).toBeTruthy();
    expect(screen.queryByLabelText("Value")).toBeNull();
    expect(document.body.innerHTML).not.toContain("https://registry.example.com");
  });

  it("never lets a list read before the lock land after the withheld one", async () => {
    let resolveStale: (l: RunEnvList) => void = () => {};
    let resolveLocked: (l: RunEnvList) => void = () => {};
    mockApi.listMyEnv
      .mockReturnValueOnce(new Promise<RunEnvList>((r) => (resolveStale = r)))
      .mockReturnValueOnce(new Promise<RunEnvList>((r) => (resolveLocked = r)));
    const view = render(
      <MemoryRouter>
        <RunEnvPanel scope={{ kind: "user" }} vaultUnlocked={true} />
      </MemoryRouter>,
    );
    view.rerender(
      <MemoryRouter>
        <RunEnvPanel scope={{ kind: "user" }} vaultUnlocked={false} />
      </MemoryRouter>,
    );
    await waitFor(() => expect(mockApi.listMyEnv).toHaveBeenCalledTimes(2));
    resolveLocked({ ...list([TOKEN, { ...REGISTRY, value: null, value_withheld: true }]), vault_locked: true });
    await screen.findByText(/Your vault is locked: plain values are withheld/);
    resolveStale(list([TOKEN, REGISTRY]));
    // Let the stale answer settle, then check it was dropped.
    await new Promise((r) => setTimeout(r, 0));
    expect(document.body.innerHTML).not.toContain("https://registry.example.com");
    expect(screen.getByText(/Your vault is locked: plain values are withheld/)).toBeTruthy();
  });

  it("does not reload when the vault state is unknown", async () => {
    const view = render(
      <MemoryRouter>
        <RunEnvPanel scope={{ kind: "user" }} />
      </MemoryRouter>,
    );
    await screen.findByText("https://registry.example.com");
    view.rerender(
      <MemoryRouter>
        <RunEnvPanel scope={{ kind: "user" }} vaultUnlocked={false} />
      </MemoryRouter>,
    );
    expect(screen.getByText("https://registry.example.com")).toBeTruthy();
    expect(mockApi.listMyEnv).toHaveBeenCalledTimes(1);
  });

  it("drops a repo panel's plain values when the vault locks", async () => {
    mockApi.listRepoEnv.mockResolvedValue(list([REGISTRY]));
    const onLive = vi.fn();
    const view = render(<RepoEnvPanel repoId="repo-1" repoLabel="acme/app" onLiveCount={onLive} vaultUnlocked={true} />);
    await screen.findByText("https://registry.example.com");
    mockApi.listRepoEnv.mockResolvedValue({ ...list([{ ...REGISTRY, value: null, value_withheld: true }]), vault_locked: true });
    view.rerender(<RepoEnvPanel repoId="repo-1" repoLabel="acme/app" onLiveCount={onLive} vaultUnlocked={false} />);
    await screen.findByText(/Your vault is locked: plain values are withheld/);
    expect(mockApi.listRepoEnv).toHaveBeenCalledTimes(2);
    expect(document.body.innerHTML).not.toContain("https://registry.example.com");
  });
});
