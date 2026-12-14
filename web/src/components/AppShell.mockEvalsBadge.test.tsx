// @vitest-environment jsdom
//
// The Evals nav badge against the REAL mockApi (the demo data the shipped mock build serves):
// a signed-in mock session sees the seeded running eval counted, and the seeded foreign running
// eval left out. Hand-built api stubs elsewhere cannot catch the mock drifting from the contract.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { AppShell } from "./AppShell";
import { useAuth } from "../auth/AuthContext";
import { mockApi } from "../mocks/mockApi";
import { evalMockControls } from "../mocks/mockApi/evals";

vi.mock("../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/api")>()),
  MOCK_MODE: true,
  api: (await import("../mocks/mockApi")).mockApi,
}));
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));

beforeEach(async () => {
  evalMockControls.reset("fixtures");
  const session = await mockApi.login("vlad@uzi.local", "x");
  vi.mocked(useAuth).mockReturnValue({
    user: session.user,
    loading: false,
    logout: vi.fn(),
    refresh: vi.fn(),
  } as unknown as ReturnType<typeof useAuth>);
});
afterEach(() => cleanup());

describe("Evals nav badge in mock mode", () => {
  it("shows the seeded running eval as 1 in progress", async () => {
    render(
      <MemoryRouter initialEntries={["/dashboard"]}>
        <AppShell>
          <div>content</div>
        </AppShell>
      </MemoryRouter>,
    );
    const evals = await screen.findByRole("link", { name: /Evals/ });
    await waitFor(() => expect(within(evals).getByLabelText("1 in progress").textContent).toBe("1"));
  });
});
