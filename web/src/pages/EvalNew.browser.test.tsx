import "../index.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { EvalNew } from "./EvalNew";
import { api, type Repo } from "../lib/api";
import type { EvalCreateRequest } from "../lib/apiTypes";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import { providersApi } from "../mocks/mockApi/providers";

// Issue #5136: the create form's "Run A and B together" checkbox in Chromium at phone width, in a
// light and a dark theme. The real label toggles it, the keyboard reaches it with the design
// system's visible ring and toggles it with Space, its hint stays inside the viewport, and the
// request carries `paired: true` only while it is checked.

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "browser-owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: {
    listRepos: vi.fn(),
    listProviders: vi.fn(),
    getBoard: vi.fn(),
    createEval: vi.fn(),
    getEvalPublicationPolicy: vi.fn(),
    putEvalPublicationPolicy: vi.fn(),
  },
}));

const WIDTH = 390;
const originalTheme = document.documentElement.getAttribute("data-theme");

beforeEach(() => {
  ctl.reset("empty");
  vi.mocked(api.listRepos).mockResolvedValue({
    repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi", enabled: true }] as Repo[],
  });
  vi.mocked(api.listProviders).mockResolvedValue({ enabled: true, allowed_base_urls: [], providers: [] });
  vi.spyOn(providersApi, "listProviders").mockImplementation(vi.mocked(api.listProviders));
  vi.mocked(api.getBoard).mockResolvedValue({ board: { cards: [] } } as unknown as Awaited<ReturnType<typeof api.getBoard>>);
  vi.mocked(api.getEvalPublicationPolicy).mockImplementation(evalsApi.getEvalPublicationPolicy);
  vi.mocked(api.putEvalPublicationPolicy).mockImplementation(evalsApi.putEvalPublicationPolicy);
  vi.mocked(api.createEval).mockImplementation(evalsApi.createEval);
});

afterEach(() => {
  cleanup();
  vi.resetAllMocks();
  vi.restoreAllMocks();
  if (originalTheme === null) document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", originalTheme);
});

function renderForm() {
  return render(
    <MemoryRouter initialEntries={["/evals/new"]}>
      <main className="min-w-0 px-4 py-4">
        <Routes>
          <Route path="/evals/new" element={<EvalNew />} />
          <Route path="/evals/:id" element={<p>Eval detail page</p>} />
        </Routes>
      </main>
    </MemoryRouter>,
  );
}

const pairedBox = () => screen.getByRole("checkbox", { name: /^Run A and B together/ }) as HTMLInputElement;

describe("Trial time limit at 390px", () => {
  it("shows its error and focus for a bad value, then sends the override in seconds", async () => {
    await page.viewport(WIDTH, 844);
    renderForm();
    await screen.findByRole("option", { name: "vtmocanu/uzi" });
    await userEvent.selectOptions(screen.getByLabelText("Repository"), "repo-uzi");
    await userEvent.type(screen.getByLabelText("Issue number"), "42");
    await userEvent.type(within(screen.getByRole("group", { name: /Candidate A/ })).getByLabelText("Model"), "opus");
    await userEvent.type(within(screen.getByRole("group", { name: /Candidate B/ })).getByLabelText("Model"), "gpt-6-sol");
    await userEvent.type(within(screen.getByRole("group", { name: "Lead reviewer" })).getByLabelText("Model"), "sonnet");

    const field = screen.getByLabelText("Trial time limit (minutes)") as HTMLInputElement;
    await userEvent.clear(field);
    await userEvent.type(field, "1e");
    await userEvent.click(screen.getByRole("button", { name: "Create draft" }));
    const error = await screen.findByText(/Enter a whole number of minutes, at least 30/);
    await expect.element(error).toBeVisible();
    expect(document.activeElement).toBe(field);
    expect(field.getAttribute("aria-invalid")).toBe("true");
    expect(api.createEval).not.toHaveBeenCalled();

    await userEvent.clear(field);
    await userEvent.type(field, "300");
    await userEvent.click(screen.getByRole("button", { name: "Create draft" }));
    await screen.findByText("Eval detail page");
    const [body] = vi.mocked(api.createEval).mock.calls.map(([b]) => b as EvalCreateRequest);
    expect(body.trial_wall_seconds).toBe(18000);
  });
});

describe.each(["dawn", "ember"])("Run A and B together at %s, 390px", (theme) => {
  it("toggles from its label and the keyboard, rings on focus, fits the viewport, and sends paired: true while checked", async () => {
    await page.viewport(WIDTH, 844);
    document.documentElement.setAttribute("data-theme", theme);
    renderForm();
    await screen.findByRole("option", { name: "vtmocanu/uzi" });

    const box = pairedBox();
    await expect.element(box).toBeVisible();
    expect(box.checked).toBe(false);
    const hint = document.getElementById(box.getAttribute("aria-describedby") ?? "") as HTMLElement;
    await expect.element(hint).toBeVisible();
    expect(hint.textContent).toMatch(/An administrator must enable paired admission on this instance\./);

    // A click on the visible label text toggles the real control.
    await userEvent.click(screen.getByText("Run A and B together"));
    expect(box.checked).toBe(true);
    const candidates = screen.getByRole("heading", { name: "Candidates" }).parentElement as HTMLElement;
    expect(candidates.textContent).toMatch(/Each round admits A's and B's trials together\./);

    // The keyboard reaches it from the last candidate field with the visible ring; Space toggles it.
    const trialsB = within(screen.getByRole("group", { name: /Candidate B/ })).getByLabelText("Trials");
    trialsB.focus();
    await userEvent.tab();
    expect(document.activeElement).toBe(box);
    expect(box.matches(":focus-visible")).toBe(true);
    expect(getComputedStyle(box).boxShadow).not.toBe("none");
    await userEvent.keyboard(" ");
    expect(box.checked).toBe(false);
    expect(candidates.textContent).toMatch(/Trials run one at a time\./);
    await userEvent.keyboard(" ");
    expect(box.checked).toBe(true);

    // The bordered row and its hint wrap inside a phone viewport.
    const row = box.closest("label") as HTMLElement;
    expect(row.getBoundingClientRect().right).toBeLessThanOrEqual(WIDTH);
    expect(hint.scrollWidth).toBeLessThanOrEqual(hint.clientWidth);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);

    await userEvent.selectOptions(screen.getByLabelText("Repository"), "repo-uzi");
    await userEvent.type(screen.getByLabelText("Issue number"), "42");
    await userEvent.type(within(screen.getByRole("group", { name: /Candidate A/ })).getByLabelText("Model"), "opus");
    await userEvent.type(within(screen.getByRole("group", { name: /Candidate B/ })).getByLabelText("Model"), "gpt-6-sol");
    await userEvent.type(within(screen.getByRole("group", { name: "Lead reviewer" })).getByLabelText("Model"), "sonnet");
    await userEvent.click(screen.getByRole("button", { name: "Create draft" }));
    await screen.findByText("Eval detail page");
    const [body] = vi.mocked(api.createEval).mock.calls.map(([b]) => b as EvalCreateRequest);
    expect(body.paired).toBe(true);
  });
});
