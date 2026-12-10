import "../index.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { EvalView } from "./EvalView";
import { EvalNew } from "./EvalNew";
import { Evals } from "./Evals";
import { api, type Repo } from "../lib/api";
import type { EvalView as EvalViewData } from "../lib/apiTypes";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import { providersApi } from "../mocks/mockApi/providers";

// PRD #4814 M1: the eval detail page at phone width, in a light and a dark theme. The trial table
// scrolls sideways inside its own wrapper while the trial label column stays pinned, nothing pushes
// the page wider than the viewport, and Tab walks every control in document order with the
// design system's visible ring.

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "browser-owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: {
    getEval: vi.fn(),
    getEvalReport: vi.fn(),
    getEvalPatch: vi.fn(),
    cancelEval: vi.fn(),
    deleteEval: vi.fn(),
    listRepos: vi.fn(),
    listEvals: vi.fn(),
    compareEvals: vi.fn(),
    putEvalWeights: vi.fn(),
    listProviders: vi.fn(),
    getBoard: vi.fn(),
    createEval: vi.fn(),
    getEvalPublicationPolicy: vi.fn(),
    putEvalPublicationPolicy: vi.fn(),
  },
}));

const WIDTH = 390;

// A running eval with all six trial rows (three per candidate): two admitted, one failed.
async function sixTrialEval(): Promise<EvalViewData> {
  const draft = await evalsApi.createEval({
    repo_id: "repo-uzi",
    issue_iid: 4814,
    idempotency_key: "browser-six",
    candidates: [
      { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 3 },
      { label: "b", harness: "codex", model: "gpt-5.5", trials: 3 },
    ],
    lead_reviewer: { harness: "claude", model: "claude-opus-4-7" },
    cross_reviewer: { harness: "codex", model: "gpt-5.5" },
    publish: "draft-pr",
  });
  const trials = (draft.trials ?? []).map((t, i) =>
    i === 0
      ? { ...t, status: "completed" as const, run_id: "run-eval-a1" }
      : i === 1
        ? { ...t, status: "failed" as const, run_id: "run-eval-b1", failure_reason: "eval_trial_failed" }
        : i === 2
          ? { ...t, status: "running" as const, run_id: "run-eval-a2" }
          : t,
  );
  return { ...draft, status: "running", revision: 2, trials };
}

const originalTheme = document.documentElement.getAttribute("data-theme");

beforeEach(() => {
  ctl.reset("empty");
});

afterEach(() => {
  cleanup();
  vi.resetAllMocks();
  if (originalTheme === null) document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", originalTheme);
});

describe.each(["dawn", "ember"])("eval detail at %s, 390px", (theme) => {
  it("pins the trial labels while the table scrolls, keeps the page inside the viewport, and rings each focus stop", async () => {
    await page.viewport(WIDTH, 844);
    document.documentElement.setAttribute("data-theme", theme);
    const view = await sixTrialEval();
    vi.mocked(api.getEval).mockResolvedValue(view);
    vi.mocked(api.listRepos).mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[] });

    const { container } = render(
      <MemoryRouter initialEntries={[`/evals/${view.id}`]}>
        <main className="min-w-0 px-4 py-4">
          <Routes>
            <Route path="/evals/:id" element={<EvalView />} />
          </Routes>
        </main>
      </MemoryRouter>,
    );
    await screen.findByRole("heading", { level: 1, name: /Issue #4814/ });

    // The scroller, not the page, takes the overflow.
    const scroller = screen.getByTestId("trial-scroller");
    expect(scroller.scrollWidth).toBeGreaterThan(scroller.clientWidth);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);

    const table = within(scroller).getByRole("table");
    const rowHeaders = within(table).getAllByRole("rowheader");
    expect(rowHeaders.map((th) => th.textContent)).toEqual(["AA1", "BB1", "AA2", "BB2", "AA3", "BB3"]);
    // Status cells carry the status as text, not colour alone.
    for (const row of within(table).getAllByRole("row").slice(1)) {
      expect((row.querySelectorAll("td")[0].textContent ?? "").trim().length).toBeGreaterThan(0);
    }

    scroller.scrollLeft = scroller.scrollWidth;
    await new Promise((r) => requestAnimationFrame(() => r(null)));
    expect(scroller.scrollLeft).toBeGreaterThan(0);
    const box = scroller.getBoundingClientRect();
    for (const th of [within(table).getByRole("columnheader", { name: "Trial" }), ...rowHeaders]) {
      const r = th.getBoundingClientRect();
      expect(r.left, `${th.textContent} pinned left`).toBeGreaterThanOrEqual(box.left - 1);
      expect(r.right).toBeLessThanOrEqual(WIDTH);
      expect(getComputedStyle(th).position).toBe("sticky");
    }
    // The header meanings are all still there after the scroll.
    expect(within(table).getAllByRole("columnheader").map((th) => th.textContent)).toEqual(["Trial", "Status", "Reason", "Run"]);
    // The pinned cell paints an opaque background, so scrolled cells never show through it.
    expect(getComputedStyle(rowHeaders[0]).backgroundColor).not.toMatch(/rgba\(0, 0, 0, 0\)|transparent/);
    // Its right divider is painted by the cell itself (an inset shadow), so it travels with the
    // pinned column instead of staying behind in the collapsed table grid.
    for (const th of [within(table).getByRole("columnheader", { name: "Trial" }), ...rowHeaders]) {
      const shadow = getComputedStyle(th).boxShadow;
      expect(shadow, `${th.textContent} divider`).toMatch(/inset/);
      expect(shadow).toMatch(/-1px 0px 0px 0px/);
    }

    // Tab walks every focus stop in document order, each with the visible ring.
    const stops = Array.from(
      container.querySelectorAll<HTMLElement>('a[href], button:not([disabled]), summary, [tabindex]:not([tabindex="-1"])'),
    );
    expect(stops.length).toBeGreaterThan(6);
    expect(stops).toContain(scroller);
    (document.activeElement as HTMLElement | null)?.blur();
    for (const stop of stops) {
      await userEvent.tab();
      expect(document.activeElement, stop.outerHTML.slice(0, 80)).toBe(stop);
      expect(stop.matches(":focus-visible")).toBe(true);
      const style = getComputedStyle(stop);
      expect(style.boxShadow, `${stop.tagName} ring`).not.toBe("none");
    }
  });
  it("keeps the settled evidence readable and reachable by keyboard", async () => {
    await page.viewport(WIDTH, 844);
    document.documentElement.setAttribute("data-theme", theme);
    ctl.reset("fixtures");
    vi.mocked(api.getEval).mockImplementation(evalsApi.getEval);
    vi.mocked(api.getEvalReport).mockImplementation(evalsApi.getEvalReport);
    vi.mocked(api.listRepos).mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[] });

    render(
      <MemoryRouter initialEntries={["/evals/eval-completed"]}>
        <main className="min-w-0 px-4 py-4">
          <Routes><Route path="/evals/:id" element={<EvalView />} /></Routes>
        </main>
      </MemoryRouter>,
    );
    await screen.findByRole("columnheader", { name: "Cross grade" });
    const scroller = screen.getByRole("region", { name: "Trial table" });
    const rows = within(scroller).getAllByRole("rowheader");
    expect(rows.map((th) => th.textContent)).toEqual(["AA1", "BB1", "AA2", "BB2"]);
    const a1 = within(rows[0].closest("tr")!);
    expect(a1.getByText("Limit waits").nextElementSibling?.textContent).toBe("1");
    const a2 = within(rows[2].closest("tr")!);
    expect(a2.getByText("Reviewers disagree")).toBeTruthy();
    expect(a2.getByText("Ungradable")).toBeTruthy();
    const cost = a2.getByText("Trial cost").nextElementSibling;
    expect(cost?.textContent).toBe("Unavailable");
    const publication = screen.getByRole("region", { name: "Publication evidence" });
    expect(within(publication).getByText(/optional browser tests.*app 15368/, { selector: "li" }).textContent).toContain("Ungraded");
    expect(screen.getByText("Active time includes any usage-limit waits.")).toBeTruthy();

    scroller.focus();
    await userEvent.tab();
    expect(document.activeElement).toBe(a1.getByRole("link", { name: "Open the run for trial A1" }));
    await userEvent.tab();
    const lead = a1.getAllByText("Rubric and reviewer")[0];
    expect(document.activeElement).toBe(lead);
    expect(lead.matches(":focus-visible")).toBe(true);
    expect(getComputedStyle(lead).boxShadow).not.toBe("none");
    await userEvent.keyboard("{Enter}");
    expect(lead.closest("details")?.open).toBe(true);
    expect(a1.getByText("Same model as trial")).toBeTruthy();
    expect(a1.getAllByText("Score 5 of 5").length).toBeGreaterThan(0);
    await userEvent.tab();
    await userEvent.tab();
    expect(document.activeElement).toBe(a1.getByText("Holdout evidence"));
    await userEvent.tab();
    const download = a1.getByRole("button", { name: "Download patch for trial A1" });
    expect(document.activeElement).toBe(download);
    const buttonBounds = download.getBoundingClientRect();
    expect(buttonBounds.left).toBeGreaterThan(rows[0].getBoundingClientRect().right);
    expect(buttonBounds.right).toBeLessThan(scroller.getBoundingClientRect().right);
    expect(api.getEvalPatch).not.toHaveBeenCalled();

    scroller.scrollLeft = scroller.scrollWidth;
    await new Promise((resolve) => requestAnimationFrame(resolve));
    const box = scroller.getBoundingClientRect();
    expect(scroller.scrollLeft).toBeGreaterThan(0);
    for (const cell of rows) {
      expect(getComputedStyle(cell).position).toBe("sticky");
      expect(Math.abs(cell.getBoundingClientRect().left - box.left)).toBeLessThan(2);
    }
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);
  });
});

describe.each(["dawn", "ember"])("eval list at %s, 390px", (theme) => {
  it("keeps the repo label readable and lets the keyboard reach the columns past the edge", async () => {
    await page.viewport(WIDTH, 844);
    document.documentElement.setAttribute("data-theme", theme);
    ctl.reset("fixtures");
    vi.mocked(api.listEvals).mockImplementation(evalsApi.listEvals);
    vi.mocked(api.listRepos).mockResolvedValue({
      repos: [
        { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" },
        { id: "repo-atlas", path_with_namespace: "vtmocanu/atlas-api" },
      ] as Repo[],
    });

    render(
      <MemoryRouter initialEntries={["/evals"]}>
        <main className="min-w-0 px-4 py-4">
          <Routes>
            <Route path="/evals" element={<Evals />} />
          </Routes>
        </main>
      </MemoryRouter>,
    );
    const scroller = await screen.findByRole("region", { name: "Eval list" });
    const atlas = await screen.findByRole("link", { name: "Open eval: vtmocanu/atlas-api, issue #290" });

    // The list scrolls inside its own region, which Tab reaches with the visible ring.
    expect(scroller.tabIndex).toBe(0);
    expect(scroller.scrollWidth).toBeGreaterThan(scroller.clientWidth);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);
    (document.activeElement as HTMLElement | null)?.blur();
    let reached = false;
    for (let i = 0; i < 10 && !reached; i++) {
      await userEvent.tab();
      reached = document.activeElement === scroller;
    }
    expect(reached).toBe(true);
    expect(scroller.matches(":focus-visible")).toBe(true);
    expect(getComputedStyle(scroller).boxShadow).not.toBe("none");

    // The repo label keeps whole words on a line instead of one character per line.
    const cell = atlas.closest("td") as HTMLElement;
    expect(cell.getBoundingClientRect().width).toBeGreaterThanOrEqual(150);
    const lineHeight = parseFloat(getComputedStyle(atlas).lineHeight);
    expect(atlas.getBoundingClientRect().height).toBeLessThanOrEqual(lineHeight * 2 + 1);
  });
});

describe.each(["dawn", "ember"])("eval comparison at %s, 390px", (theme) => {
  it("supports keyboard selection and discovery with readable stats and owner weights", async () => {
    await page.viewport(WIDTH, 844);
    document.documentElement.setAttribute("data-theme", theme);
    ctl.reset("fixtures");
    vi.mocked(api.listEvals).mockImplementation(evalsApi.listEvals);
    vi.mocked(api.compareEvals).mockImplementation(evalsApi.compareEvals);
    vi.mocked(api.putEvalWeights).mockImplementation(evalsApi.putEvalWeights);
    vi.mocked(api.listRepos).mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[],
    });
    render(
      <MemoryRouter initialEntries={["/evals"]}>
        <main className="min-w-0 px-4 py-4">
          <Routes><Route path="/evals" element={<Evals />} /></Routes>
        </main>
      </MemoryRouter>,
    );

    const list = await screen.findByRole("region", { name: "Eval list" });
    const checkbox = within(list).getByRole<HTMLInputElement>("checkbox", { name: /issue #4801,/ });
    within(list).getByRole("link", { name: "#4810" }).focus();
    await userEvent.tab();
    expect(document.activeElement).toBe(checkbox);
    expect(checkbox.matches(":focus-visible")).toBe(true);
    expect(getComputedStyle(checkbox).boxShadow).not.toBe("none");
    const box = checkbox.getBoundingClientRect();
    expect(box.left).toBeGreaterThanOrEqual(list.getBoundingClientRect().left);
    expect(box.right).toBeLessThanOrEqual(WIDTH);
    await userEvent.keyboard(" ");
    expect(checkbox.checked).toBe(true);

    const submit = screen.getByRole("button", { name: "Compare selected evals" });
    list.focus();
    await userEvent.tab({ shift: true });
    expect(document.activeElement).toBe(submit);
    await userEvent.keyboard("{Enter}");
    await screen.findByText("Pass-rate difference: Insufficient data");
    expect(document.activeElement).toBe(screen.getByRole("heading", { name: "Compare evals" }));
    const passTable = screen.getByRole("table", { name: "Model-review pass rates" });
    expect(within(passTable).getAllByRole("cell", { name: "9.453% to 90.547%" })).toHaveLength(2);
    expect(screen.getByText("Active selector: Explicit IDs · 1 selected")).toBeTruthy();

    await userEvent.tab();
    await userEvent.tab();
    await userEvent.tab();
    const discover = screen.getByRole("button", { name: "Discover evals by fingerprint" });
    expect(document.activeElement).toBe(discover);
    expect(discover.matches(":focus-visible")).toBe(true);
    await userEvent.keyboard("{Enter}");
    await screen.findByText("Pass-rate difference: not assessed");
    expect(screen.getByRole("heading", { name: "Eligible evals (3)" })).toBeTruthy();

    const refresh = screen.getByRole("button", { name: "Refresh comparison" });
    const passRates = screen.getByRole("region", { name: "Pass rates table" });
    refresh.focus();
    await userEvent.tab();
    expect(document.activeElement).toBe(passRates);
    expect(passRates.matches(":focus-visible")).toBe(true);
    expect(passRates.scrollWidth).toBeGreaterThan(passRates.clientWidth);
    await userEvent.keyboard("{ArrowRight}");
    await expect.poll(() => passRates.scrollLeft).toBeGreaterThan(0);

    const paired = screen.getByRole("region", { name: "Paired differences table" });
    expect(paired.tabIndex).toBe(0);
    expect(paired.scrollWidth).toBeGreaterThan(paired.clientWidth);
    const pairedTable = within(paired).getByRole("table", { name: "Paired issue differences" });
    expect(within(pairedTable).getByRole("cell", { name: "0.25 to 0.75" })).toBeTruthy();
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);

    const quality = screen.getByRole("spinbutton", { name: "Quality weight" });
    const cost = screen.getByRole("spinbutton", { name: "Cost weight" });
    const activeTime = screen.getByRole("spinbutton", { name: "Active time weight" });
    await page.getByRole("spinbutton", { name: "Quality weight" }).fill("75.01");
    expect(document.activeElement).toBe(quality);
    await userEvent.tab();
    expect(document.activeElement).toBe(cost);
    await userEvent.tab();
    expect(document.activeElement).toBe(activeTime);
    expect(getComputedStyle(activeTime).boxShadow).not.toBe("none");
    await page.getByRole("spinbutton", { name: "Active time weight" }).fill("0");
    await userEvent.tab();
    const save = screen.getByRole("button", { name: "Save weights" });
    expect(document.activeElement).toBe(save);
    await userEvent.keyboard("{Enter}");
    await screen.findByRole("columnheader", { name: "Saved weights" });
    expect(screen.getByText("Weights saved.")).toBeTruthy();
    expect(api.putEvalWeights).toHaveBeenCalledTimes(1);
    const comparisonCalls = vi.mocked(api.compareEvals).mock.calls;
    expect(comparisonCalls).toHaveLength(3);
    expect(comparisonCalls[2][0]).toEqual(comparisonCalls[1][0]);
    expect(document.activeElement).toBe(save);

    refresh.focus();
    await userEvent.keyboard("{Enter}");
    await screen.findByRole("columnheader", { name: "Saved weights" });
    await expect.poll(() => refresh.getAttribute("aria-disabled")).toBe("false");
    expect(document.activeElement).toBe(refresh);
    expect(comparisonCalls).toHaveLength(4);
    expect(comparisonCalls[3][0]).toEqual(comparisonCalls[2][0]);

    await page.getByRole("spinbutton", { name: "Quality weight" }).fill("60");
    await userEvent.keyboard("{Enter}");
    await expect.poll(() => vi.mocked(api.putEvalWeights).mock.calls.length).toBe(2);
    await expect.poll(() => save.getAttribute("aria-disabled")).toBe("false");
    expect(document.activeElement).toBe(quality);
    expect((quality as HTMLInputElement).value).toBe("60");
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(WIDTH);
  });
});

describe.each(["dawn", "ember"])("eval create form at %s, 390px", (theme) => {
  it("shows the candidate effort select with the setting-based default label", async () => {
    await page.viewport(WIDTH, 844);
    document.documentElement.setAttribute("data-theme", theme);
    vi.mocked(api.listRepos).mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi", enabled: true }] as Repo[],
    });
    vi.mocked(api.listProviders).mockResolvedValue({ enabled: true, allowed_base_urls: [], providers: [] });
    vi.spyOn(providersApi, "listProviders").mockImplementation(vi.mocked(api.listProviders));
    vi.mocked(api.getBoard).mockResolvedValue({ board: { cards: [] } } as unknown as Awaited<ReturnType<typeof api.getBoard>>);
    vi.mocked(api.getEvalPublicationPolicy).mockImplementation(evalsApi.getEvalPublicationPolicy);
    vi.mocked(api.putEvalPublicationPolicy).mockImplementation(evalsApi.putEvalPublicationPolicy);
    vi.mocked(api.createEval).mockImplementation(evalsApi.createEval);

    render(
      <MemoryRouter initialEntries={["/evals/new"]}>
        <main className="min-w-0 px-4 py-4">
          <Routes>
            <Route path="/evals/new" element={<EvalNew />} />
          </Routes>
        </main>
      </MemoryRouter>,
    );
    const candidate = await screen.findByRole("group", { name: /Candidate A/ });
    const effort = within(candidate).getByLabelText("Effort") as HTMLSelectElement;
    await expect.element(effort).toBeVisible();
    expect(effort.options[0].text).toBe("Use your effort setting for this harness");
  });
});
