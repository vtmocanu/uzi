// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { AdminHoldoutImages } from "./AdminHoldoutImages";
import { AuthProvider } from "../auth/AuthContext";
import { AdminRoute } from "../components/RouteGuards";
import { api, ApiError } from "../lib/api";
import type { SessionResponse } from "../lib/api";

vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      me: vi.fn(),
      getAdminHealth: vi.fn().mockRejectedValue(new Error("health unavailable")),
      adminListHoldoutImages: vi.fn(),
      adminPutHoldoutImage: vi.fn(),
      adminDeleteHoldoutImage: vi.fn(),
    },
  };
});

const mockApi = vi.mocked(api);

const DIGEST_A = `sha256:${"a".repeat(64)}`;
const DIGEST_B = `sha256:${"0123456789abcdef".repeat(4)}`;

beforeEach(() => {
  localStorage.clear();
  mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [] });
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function renderPage() {
  return render(
    <MemoryRouter>
      <AdminHoldoutImages />
    </MemoryRouter>,
  );
}

const field = () => screen.getByLabelText("Image digest") as HTMLInputElement;

function typeDigest(value: string) {
  fireEvent.change(field(), { target: { value } });
}

describe("AdminHoldoutImages", () => {
  it("lists the approved digests as escaped monospace text", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A, DIGEST_B] });
    renderPage();
    const list = await screen.findByRole("list", { name: /approved holdout images/i });
    const items = within(list).getAllByRole("listitem");
    expect(items.map((li) => li.querySelector("code")?.textContent)).toEqual([DIGEST_A, DIGEST_B]);
    expect(within(list).getByRole("button", { name: `Remove ${DIGEST_A}` })).toBeTruthy();
  });

  it("explains the allowlist and the holdouts-enabled requirement without the raw setting name", async () => {
    renderPage();
    await screen.findByText(/no approved holdout images/i);
    expect(screen.getByText(/owners cannot list this allowlist/i)).toBeTruthy();
    expect(screen.getByText(/enabled for this instance \(off by default; see the evals guide\)/i)).toBeTruthy();
    expect(screen.queryByText(/eval_holdouts_enabled/)).toBeNull();
  });

  it("shows an empty state when nothing is approved", async () => {
    renderPage();
    expect(await screen.findByText(/no approved holdout images/i)).toBeTruthy();
    expect(screen.queryByRole("list", { name: /approved holdout images/i })).toBeNull();
  });

  it("approves a valid digest with the raw string, clears the field and refetches", async () => {
    mockApi.adminPutHoldoutImage.mockResolvedValue(undefined);
    renderPage();
    await screen.findByText(/no approved holdout images/i);
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });

    typeDigest(`  ${DIGEST_A}  `);
    fireEvent.click(screen.getByRole("button", { name: /approve image/i }));

    await waitFor(() => expect(mockApi.adminPutHoldoutImage).toHaveBeenCalledWith(DIGEST_A));
    await waitFor(() => expect(mockApi.adminListHoldoutImages).toHaveBeenCalledTimes(2));
    expect(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` })).toBeTruthy();
    expect(field().value).toBe("");
  });

  it("keeps the field enabled while approving, announces the result and returns focus to it", async () => {
    let finish: () => void = () => {};
    mockApi.adminPutHoldoutImage.mockReturnValue(new Promise<void>((resolve) => (finish = resolve)));
    renderPage();
    await screen.findByText(/no approved holdout images/i);
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });

    typeDigest(DIGEST_A);
    field().focus();
    fireEvent.click(screen.getByRole("button", { name: /approve image/i }));

    await screen.findByRole("button", { name: /approving/i });
    expect(field().disabled).toBe(false);
    expect(field().readOnly).toBe(true);
    expect(field().getAttribute("aria-busy")).toBe("true");

    finish();
    expect((await screen.findByRole("status")).textContent).toBe(`Approved ${DIGEST_A}`);
    await waitFor(() => expect(field().readOnly).toBe(false));
    expect(document.activeElement).toBe(field());
  });

  it("still sends the idempotent PUT for a digest the loaded list shows (the list may be stale)", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });
    renderPage();
    await screen.findByRole("button", { name: `Remove ${DIGEST_A}` });

    typeDigest(DIGEST_A);
    fireEvent.click(screen.getByRole("button", { name: /approve image/i }));

    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(`Approved ${DIGEST_A}`));
    // The loaded list may be stale (another admin may have removed it), so the PUT is always sent.
    expect(mockApi.adminPutHoldoutImage).toHaveBeenCalledWith(DIGEST_A);
    expect(document.activeElement).toBe(field());
  });

  it.each([
    ["an empty value", ""],
    ["a missing prefix", "a".repeat(64)],
    ["a short digest", `sha256:${"a".repeat(63)}`],
    ["a long digest", `sha256:${"a".repeat(65)}`],
    ["uppercase hex", `sha256:${"A".repeat(64)}`],
    ["non-hex characters", `sha256:${"g".repeat(64)}`],
    ["a tag-style reference", "registry.example/app:latest"],
  ])("rejects %s inline without calling the API", async (_name, value) => {
    renderPage();
    await screen.findByText(/no approved holdout images/i);

    typeDigest(value);
    fireEvent.click(screen.getByRole("button", { name: /approve image/i }));

    const error = await screen.findByText(/exactly 64 lowercase hex characters/i);
    expect(mockApi.adminPutHoldoutImage).not.toHaveBeenCalled();
    expect(field().getAttribute("aria-invalid")).toBe("true");
    expect(field().getAttribute("aria-describedby")?.split(" ")).toContain(error.id);
  });

  it("clears the inline error once the field is edited", async () => {
    renderPage();
    await screen.findByText(/no approved holdout images/i);
    typeDigest("nope");
    fireEvent.click(screen.getByRole("button", { name: /approve image/i }));
    await screen.findByText(/exactly 64 lowercase hex characters/i);

    typeDigest("sha256:");
    expect(screen.queryByText(/exactly 64 lowercase hex characters/i)).toBeNull();
    expect(field().getAttribute("aria-invalid")).toBeNull();
  });

  it("removes a digest only after confirming, then refetches", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A, DIGEST_B] });
    mockApi.adminDeleteHoldoutImage.mockResolvedValue(undefined);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` }));

    const dialog = await screen.findByRole("dialog", { name: /remove approved holdout image/i });
    expect(within(dialog).getByText(DIGEST_A)).toBeTruthy();
    expect(mockApi.adminDeleteHoldoutImage).not.toHaveBeenCalled();

    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_B] });
    fireEvent.click(within(dialog).getByRole("button", { name: /^remove image$/i }));

    await waitFor(() => expect(mockApi.adminDeleteHoldoutImage).toHaveBeenCalledWith(DIGEST_A));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(screen.queryByRole("button", { name: `Remove ${DIGEST_A}` })).toBeNull());
    expect(screen.getByRole("button", { name: `Remove ${DIGEST_B}` })).toBeTruthy();
  });

  it("focuses Cancel when the confirmation opens", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` }));
    const dialog = await screen.findByRole("dialog");
    expect(document.activeElement).toBe(within(dialog).getByRole("button", { name: /cancel/i }));
  });

  it("announces a removal and moves focus to the next row's Remove button", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A, DIGEST_B] });
    mockApi.adminDeleteHoldoutImage.mockResolvedValue(undefined);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` }));
    const dialog = await screen.findByRole("dialog");

    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_B] });
    fireEvent.click(within(dialog).getByRole("button", { name: /^remove image$/i }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(screen.queryByRole("button", { name: `Remove ${DIGEST_A}` })).toBeNull());
    expect(screen.getByRole("status").textContent).toBe(`Removed ${DIGEST_A}`);
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("button", { name: `Remove ${DIGEST_B}` })));
  });

  it("moves focus to the field when the last approved image is removed", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });
    mockApi.adminDeleteHoldoutImage.mockResolvedValue(undefined);
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` }));
    const dialog = await screen.findByRole("dialog");

    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [] });
    fireEvent.click(within(dialog).getByRole("button", { name: /^remove image$/i }));

    await screen.findByText(/no approved holdout images/i);
    await waitFor(() => expect(document.activeElement).toBe(field()));
  });

  it("cancelling the confirmation leaves the digest approved", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /cancel/i }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(mockApi.adminDeleteHoldoutImage).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: `Remove ${DIGEST_A}` })).toBeTruthy();
  });

  it("shows a server refusal when approving fails and keeps the typed value", async () => {
    mockApi.adminPutHoldoutImage.mockRejectedValue(new ApiError(503, "<b>holdout store unavailable</b>"));
    renderPage();
    await screen.findByText(/no approved holdout images/i);

    typeDigest(DIGEST_A);
    fireEvent.click(screen.getByRole("button", { name: /approve image/i }));

    const alert = await screen.findByRole("alert");
    // Rendered as text, never parsed as markup.
    expect(alert.textContent).toBe("<b>holdout store unavailable</b>");
    expect(alert.querySelector("b")).toBeNull();
    expect(field().value).toBe(DIGEST_A);
  });

  it("shows a server refusal inside the dialog when removing fails and keeps it open", async () => {
    mockApi.adminListHoldoutImages.mockResolvedValue({ digests: [DIGEST_A] });
    mockApi.adminDeleteHoldoutImage.mockRejectedValue(new ApiError(500, "could not remove the image"));
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: `Remove ${DIGEST_A}` }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /^remove image$/i }));

    expect(await within(dialog).findByText("could not remove the image")).toBeTruthy();
    expect(screen.getByRole("dialog")).toBe(dialog);
    expect(mockApi.adminListHoldoutImages).toHaveBeenCalledTimes(1);
  });

  it("shows the load error when the list cannot be fetched", async () => {
    mockApi.adminListHoldoutImages.mockRejectedValue(new ApiError(500, "list unavailable"));
    renderPage();
    expect(await screen.findByText("list unavailable")).toBeTruthy();
  });
});

describe("AdminHoldoutImages route guard", () => {
  const session = (isAdmin: boolean) =>
    ({
      user: { id: "u1", email: "a@uzi.local", display_name: "A", is_admin: isAdmin },
      uzi_label: "uzi",
      autopilot_label: "autopilot",
      appearance: {
        mode: "dark",
        light_theme: "hall",
        dark_theme: "ember",
        typeface: "system",
        overrides: { mode: null, light_theme: null, dark_theme: null, typeface: null },
        defaults: { mode: "dark", light_theme: "hall", dark_theme: "ember", typeface: "system" },
      },
      theme: "ember",
      theme_override: null,
      default_theme: "ember",
    }) as unknown as SessionResponse;

  function renderGuarded() {
    return render(
      <MemoryRouter initialEntries={["/admin/holdout-images"]}>
        <AuthProvider>
          <Routes>
            <Route
              path="/admin/holdout-images"
              element={
                <AdminRoute>
                  <AdminHoldoutImages />
                </AdminRoute>
              }
            />
            <Route path="/dashboard" element={<div>dashboard page</div>} />
            <Route path="/login" element={<div>login page</div>} />
          </Routes>
        </AuthProvider>
      </MemoryRouter>,
    );
  }

  it("redirects a non-admin to the dashboard and never fetches the allowlist", async () => {
    mockApi.me.mockResolvedValue(session(false));
    renderGuarded();
    expect(await screen.findByText("dashboard page")).toBeTruthy();
    expect(screen.queryByLabelText("Image digest")).toBeNull();
    expect(mockApi.adminListHoldoutImages).not.toHaveBeenCalled();
  });

  it("renders the page for an admin", async () => {
    mockApi.me.mockResolvedValue(session(true));
    renderGuarded();
    expect(await screen.findByLabelText("Image digest")).toBeTruthy();
    expect(screen.queryByText("dashboard page")).toBeNull();
  });
});
