// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { CliTokens } from "./CliTokens";
import { api, type CliToken, type User } from "../lib/api";
import { ApiError } from "../lib/apiError";
import { useAuth } from "../auth/AuthContext";

vi.mock("../lib/api", async (importActual) => {
  const actual = await importActual<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      listCliTokens: vi.fn(),
      createCliToken: vi.fn(),
      revokeCliToken: vi.fn(),
      revokeAllCliTokens: vi.fn(),
    },
  };
});
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));

const mockApi = vi.mocked(api);

const NOW = Date.now();
const daysAgo = (d: number) => new Date(NOW - d * 86_400_000).toISOString();
const minsAgo = (m: number) => new Date(NOW - m * 60_000).toISOString();

function aToken(over: Partial<CliToken> = {}): CliToken {
  return {
    id: "t1",
    name: "laptop",
    token_prefix: "uzc_a1b2",
    scope: "user",
    revoked: false,
    created_at: daysAgo(10),
    last_used_at: minsAgo(9),
    last_used_ip: "192.168.1.24",
    expires_at: null,
    ...over,
  };
}

function asUser(isAdmin: boolean): void {
  vi.mocked(useAuth).mockReturnValue({
    user: { id: "u1", is_admin: isAdmin } as User,
  } as unknown as ReturnType<typeof useAuth>);
}

function renderPage() {
  return render(
    <MemoryRouter>
      <CliTokens />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  asUser(true);
  mockApi.listCliTokens.mockResolvedValue({ tokens: [] });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("CliTokens forensic surface (Risk 8)", () => {
  it("renders token_prefix, last_used_at and last_used_ip for each token", async () => {
    mockApi.listCliTokens.mockResolvedValue({
      tokens: [aToken({ token_prefix: "uzc_a1b2", last_used_ip: "192.168.1.24" })],
    });
    renderPage();

    expect(await screen.findByText("uzc_a1b2…")).toBeTruthy();
    // The IP is the only detection control — it must render, not be dropped as "metadata".
    expect(screen.getByText(/from 192\.168\.1\.24/)).toBeTruthy();
    expect(screen.getByText(/last used/)).toBeTruthy();
  });

  it("shows 'never used' and 'no IP recorded' for a token that has never been used", async () => {
    mockApi.listCliTokens.mockResolvedValue({
      tokens: [aToken({ last_used_at: null, last_used_ip: null })],
    });
    renderPage();
    expect(await screen.findByText(/never used/)).toBeTruthy();
    expect(screen.getByText(/no IP recorded/)).toBeTruthy();
  });

  it("flags a token unused for 90+ days as stale, and leaves a fresh one unflagged", async () => {
    mockApi.listCliTokens.mockResolvedValue({
      tokens: [
        aToken({ id: "fresh", name: "fresh", last_used_at: minsAgo(5) }),
        aToken({ id: "old", name: "old", last_used_at: daysAgo(120) }),
      ],
    });
    renderPage();
    await screen.findByText("fresh");
    // Exactly one "stale" badge — the 120-day-idle token, not the fresh one.
    expect(screen.getAllByText("stale")).toHaveLength(1);
  });

  it("renders a revoked token WITHOUT a Revoke button (the soft-deleted incident trail)", async () => {
    mockApi.listCliTokens.mockResolvedValue({
      tokens: [aToken({ id: "gone", name: "leaked", revoked: true })],
    });
    renderPage();
    expect(await screen.findByText("revoked")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Revoke" })).toBeNull();
  });

  it("labels an admin_ro token as also writing the owner's own resources (#5190)", async () => {
    mockApi.listCliTokens.mockResolvedValue({
      tokens: [aToken({ token_prefix: "uza_a1b2", scope: "admin_ro" })],
    });
    renderPage();
    expect(await screen.findByText("admin (own writes + read-only admin views)")).toBeTruthy();
  });
});

describe("CliTokens scope picker is admin-only", () => {
  it("offers the scope picker to an admin", async () => {
    asUser(true);
    renderPage();
    await screen.findByRole("button", { name: "Create token" });
    expect(screen.getByLabelText("Scope")).toBeTruthy();
    expect(
      screen.getByRole("option", { name: "Admin (your own reads and writes, plus read-only admin views)" }),
    ).toBeTruthy();
  });

  it("hides the scope picker from a non-admin and mints a user token", async () => {
    asUser(false);
    mockApi.createCliToken.mockResolvedValue({
      token: "uzc_secretvalue",
      cli_token: aToken({ id: "new", name: "ci" }),
    });
    renderPage();

    await screen.findByRole("button", { name: "Create token" });
    expect(screen.queryByLabelText("Scope")).toBeNull();

    fireEvent.change(screen.getByPlaceholderText(/laptop, ci-runner/), { target: { value: "ci" } });
    fireEvent.click(screen.getByRole("button", { name: "Create token" }));
    // A non-admin can only ever mint a 'user' token.
    await waitFor(() => expect(mockApi.createCliToken).toHaveBeenCalledWith("ci", "user"));
  });
});

describe("CliTokens mint is show-once", () => {
  it("shows the plaintext token once with a copy affordance and a you-won't-see-it-again warning", async () => {
    mockApi.createCliToken.mockResolvedValue({
      token: "uzc_deadbeefdeadbeef",
      cli_token: aToken({ id: "new", name: "laptop" }),
    });
    renderPage();

    fireEvent.change(await screen.findByPlaceholderText(/laptop, ci-runner/), { target: { value: "laptop" } });
    fireEvent.click(screen.getByRole("button", { name: "Create token" }));

    expect(await screen.findByText("uzc_deadbeefdeadbeef")).toBeTruthy();
    expect(screen.getByText(/once and never again/i)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Copy" })).toBeTruthy();
  });

  it("announces the minted card via role=status and moves focus to it", async () => {
    mockApi.createCliToken.mockResolvedValue({
      token: "uzc_deadbeefdeadbeef",
      cli_token: aToken({ id: "new", name: "laptop" }),
    });
    renderPage();

    fireEvent.change(await screen.findByPlaceholderText(/laptop, ci-runner/), { target: { value: "laptop" } });
    fireEvent.click(screen.getByRole("button", { name: "Create token" }));

    // The dynamically-shown secret is a live region so a screen reader announces it,
    // and it carries the plaintext token so the announcement is the value itself.
    const status = await screen.findByRole("status");
    expect(status.textContent).toContain("uzc_deadbeefdeadbeef");
    // Focus is moved into the card so a keyboard/SR user lands on the one-time value.
    await waitFor(() => expect(document.activeElement).toBe(status));
  });
});

describe("CliTokens show-once panel is retired with its token", () => {
  const SECRET = "uzc_showoncesecret01";

  async function mintLaptop() {
    mockApi.createCliToken.mockResolvedValue({ token: SECRET, cli_token: aToken({ id: "new", name: "laptop" }) });
    renderPage();
    fireEvent.change(await screen.findByPlaceholderText(/laptop, ci-runner/), { target: { value: "laptop" } });
    // The reload after the mint lists the new row.
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "new", name: "laptop" })] });
    fireEvent.click(screen.getByRole("button", { name: "Create token" }));
    // Positive first, so the absence asserted below is not vacuous.
    expect(await screen.findByText(SECRET)).toBeTruthy();
  }

  it("drops the panel when that token is revoked", async () => {
    await mintLaptop();
    mockApi.revokeCliToken.mockResolvedValue(null);
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "new", name: "laptop", revoked: true })] });
    fireEvent.click(await screen.findByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(mockApi.revokeCliToken).toHaveBeenCalledWith("new"));
    await waitFor(() => expect(screen.queryByText(SECRET)).toBeNull());
    expect(screen.queryByText(/once and never again/i)).toBeNull();
  });

  it("drops the panel after a confirmed Revoke all", async () => {
    await mintLaptop();
    mockApi.revokeAllCliTokens.mockResolvedValue(null);
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "new", name: "laptop", revoked: true })] });
    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    // Arming the confirm alone leaves the secret on screen.
    expect(screen.getByText(SECRET)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Revoke all anyway" }));
    await waitFor(() => expect(mockApi.revokeAllCliTokens).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.queryByText(SECRET)).toBeNull());
    expect(screen.queryByText(/once and never again/i)).toBeNull();
  });
});

describe("CliTokens revoke", () => {
  it("revokes a single token and reloads", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "t9", name: "laptop" })] });
    mockApi.revokeCliToken.mockResolvedValue(null);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(mockApi.revokeCliToken).toHaveBeenCalledWith("t9"));
  });

  it("Revoke all asks to confirm first, then revokes everything", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "a" }), aToken({ id: "b", name: "ci" })] });
    mockApi.revokeAllCliTokens.mockResolvedValue(null);
    renderPage();

    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    // Does NOT revoke on the first click — it arms a confirmation.
    expect(mockApi.revokeAllCliTokens).not.toHaveBeenCalled();
    expect(screen.getByRole("group", { name: "Confirm revoking all CLI tokens, product tokens and connected products" })).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Revoke all anyway" }));
    await waitFor(() => expect(mockApi.revokeAllCliTokens).toHaveBeenCalledTimes(1));
  });

  it("Revoke all names the product tokens it also revokes and tells the page to refresh them (PRD #1907 D8)", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "a" })] });
    mockApi.revokeAllCliTokens.mockResolvedValue(null);
    const onRevokedAll = vi.fn();
    render(
      <MemoryRouter>
        <CliTokens productTokenActiveCount={2} onRevokedAll={onRevokedAll} />
      </MemoryRouter>,
    );

    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/Revoke all 1 CLI token and 2 product tokens\?/)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Revoke all anyway" }));
    await waitFor(() => expect(onRevokedAll).toHaveBeenCalledTimes(1));
    expect(mockApi.revokeAllCliTokens).toHaveBeenCalledTimes(1);
  });

  it("offers Revoke all when only product tokens are active", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [] });
    render(
      <MemoryRouter>
        <CliTokens productTokenActiveCount={1} />
      </MemoryRouter>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/Revoke all 1 product token\?/)).toBeTruthy();
  });

  it("offers Revoke all when only a connection is live and names it (PRD #1910 D6)", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [] });
    render(
      <MemoryRouter>
        <CliTokens oauthConnectionCount={1} />
      </MemoryRouter>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/^Revoke all 1 connected product\?/)).toBeTruthy();
    // A connection has no token to mint: the product must connect again.
    expect(screen.getByText(/until you mint a new token, and every connected product must connect again\./)).toBeTruthy();
  });

  it("says nothing of reconnecting when no connection is live", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "a" })] });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/until you mint a new token\. This cannot be undone\./)).toBeTruthy();
    expect(screen.queryByText(/connect again/)).toBeNull();
  });

  it("hides Revoke all with no CLI token, product token or connection", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [] });
    renderPage();
    await screen.findByText("No CLI tokens yet");
    expect(screen.queryByRole("button", { name: "Revoke all" })).toBeNull();
  });

  it("keeps Revoke all when the connection count is unknown, naming no connection number", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "a" })] });
    render(
      <MemoryRouter>
        <CliTokens oauthConnectionCount={null} />
      </MemoryRouter>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/^Revoke all 1 CLI token and every connected product\?/)).toBeTruthy();
  });

  it("keeps Revoke all when the product count is unknown, naming no product number", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "a" })] });
    render(
      <MemoryRouter>
        <CliTokens productTokenActiveCount={null} />
      </MemoryRouter>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/^Revoke all 1 CLI token and every product token\?/)).toBeTruthy();
  });

  it("on a failed CLI load shows only the error and keeps Revoke all available", async () => {
    mockApi.listCliTokens.mockRejectedValue(new ApiError(500, "database unavailable"));
    render(
      <MemoryRouter>
        <CliTokens productTokenActiveCount={0} />
      </MemoryRouter>,
    );
    expect((await screen.findByRole("alert")).textContent).toBe("database unavailable");
    expect(screen.queryByText("No CLI tokens yet")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Revoke all" }));
    expect(screen.getByText(/^Revoke every CLI token\?/)).toBeTruthy();
  });

  it("hides Revoke all when there is nothing active to revoke", async () => {
    mockApi.listCliTokens.mockResolvedValue({ tokens: [aToken({ id: "x", revoked: true })] });
    renderPage();
    await screen.findByText("revoked");
    expect(screen.queryByRole("button", { name: "Revoke all" })).toBeNull();
  });
});
