// @vitest-environment jsdom
//
// The eval list (PRD #4814 M1) against the in-memory eval server: columns, the repo label and its
// UUID fallback, issue links, status as text, and server paging through next_cursor.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { Evals } from "./Evals";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: { listEvals: vi.fn(), listRepos: vi.fn(), compareEvals: vi.fn(), putEvalWeights: vi.fn() },
}));

let authOwnerID = "owner";
vi.mock("../auth/AuthContext", () => ({ useOptionalAuth: () => ({ user: { id: authOwnerID } }) }));

const mocked = vi.mocked(api);

function RouterState() {
  return <output data-testid="router-state">{JSON.stringify(useLocation().state)}</output>;
}

function listRoute(state?: unknown) {
  return (
    <MemoryRouter initialEntries={[{ pathname: "/evals", state }]}>
      <Routes>
        <Route path="/evals" element={<Evals />} />
      </Routes>
      <RouterState />
    </MemoryRouter>
  );
}

function renderList(state?: unknown) {
  return render(listRoute(state));
}

const table = async () => screen.findByRole("table", { name: "Your evals, newest first" });
const bodyRows = (t: HTMLElement) => within(t).getAllByRole("row").slice(1);

beforeEach(() => {
  vi.resetAllMocks();
  authOwnerID = "owner";
  ctl.reset("fixtures");
  mocked.listEvals.mockImplementation(evalsApi.listEvals);
  mocked.compareEvals.mockImplementation(evalsApi.compareEvals);
  mocked.putEvalWeights.mockImplementation(evalsApi.putEvalWeights);
  // repo-atlas is deliberately absent: its rows fall back to the UUID.
  mocked.listRepos.mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[] });
});

afterEach(() => cleanup());

describe("Evals list", () => {
  it("renders the columns, repo labels with a UUID fallback, issue links, status text and a local timestamp", async () => {
    renderList();
    const t = await table();
    expect(within(t).getAllByRole("columnheader").map((th) => th.textContent)).toEqual([
      "Select",
      "Repo",
      "Issue",
      "Status",
      "Revision",
      "Created",
      "Reason",
    ]);
    await waitFor(() => expect(within(t).getAllByText("vtmocanu/uzi").length).toBeGreaterThan(0));
    const rows = bodyRows(t);
    // Newest first, with two older finished evals for fingerprint discovery.
    expect(rows.map((r) => r.querySelectorAll("td")[1].textContent)).toEqual([
      "vtmocanu/uzi",
      "vtmocanu/uzi",
      "repo-atlas",
      "vtmocanu/uzi",
      "vtmocanu/uzi",
      "vtmocanu/uzi",
    ]);
    const [running, , cancelled, failed] = rows.map((r) => within(r));
    expect(running.getByRole("link", { name: "Open eval: vtmocanu/uzi, issue #4810" }).getAttribute("href")).toBe("/evals/eval-running");
    expect(running.getByRole("link", { name: "#4810" }).getAttribute("href")).toBe("/repos/repo-uzi/issues/4810");
    expect(cancelled.getByRole("link", { name: "Open eval: repo-atlas, issue #290" }).getAttribute("href")).toBe("/evals/eval-cancelled");
    expect(cancelled.getByRole("link", { name: "#290" }).getAttribute("href")).toBe("/repos/repo-atlas/issues/290");
    // Status is text; revision and created are their own cells; the reason shows only when set.
    expect(rows.map((r) => r.querySelectorAll("td")[3].textContent)).toEqual(["Running", "Completed", "Cancelled", "Failed", "Completed", "Completed"]);
    expect(rows.map((r) => r.querySelectorAll("td")[4].textContent)).toEqual(["2", "3", "2", "2", "3", "3"]);
    const created = rows[0].querySelectorAll("td")[5].querySelector("time");
    const listed = (await evalsApi.listEvals()).evals[0];
    expect(created?.getAttribute("dateTime")).toBe(listed.created_at);
    expect(created?.textContent).toBe(new Date(listed.created_at).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" }));
    expect(failed.getByText("Configuration invalidated")).toBeTruthy();
    expect(rows[0].querySelectorAll("td")[6].textContent).toBe("");
    expect(screen.getByRole("link", { name: "Create eval" }).getAttribute("href")).toBe("/evals/new");
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });

  it("pages through next_cursor with Load more until the last page", async () => {
    ctl.reset("empty");
    ctl.seedCompleted(120);
    renderList();
    const t = await table();
    expect(bodyRows(t)).toHaveLength(50);
    expect(mocked.listEvals).toHaveBeenLastCalledWith(undefined, expect.any(AbortSignal));
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(bodyRows(t)).toHaveLength(100));
    expect(mocked.listEvals.mock.calls[1][0]).toEqual(expect.any(String));
    const lastPage = screen.getByRole("button", { name: "Load more" });
    lastPage.focus();
    fireEvent.click(lastPage);
    await waitFor(() => expect(bodyRows(t)).toHaveLength(120));
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(mocked.listEvals).toHaveBeenCalledTimes(3);
    const ids = bodyRows(t).map((r) => within(r).getAllByRole("link")[0].getAttribute("href"));
    expect(new Set(ids).size).toBe(120);
    expect(document.activeElement).toBe(screen.getByText("120 evals"));
  });

  it("invites the owner to create one when there are no evals", async () => {
    ctl.reset("empty");
    renderList();
    expect(await screen.findByRole("heading", { name: "No evals yet" })).toBeTruthy();
    expect(screen.getAllByRole("link", { name: "Create eval" })).toHaveLength(2);
  });

  it("shows the server's reason with a retry when the first page fails", async () => {
    mocked.listEvals.mockRejectedValueOnce(new ApiError(429, "too many requests", { error: "too many requests" }));
    renderList();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toBe("too many requests");
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    // The button leaves with the error; focus lands on the page heading, not <body>.
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Evals" }));
    await table();
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Evals" }));
  });

  it("puts the table in a keyboard-reachable scroll region", async () => {
    renderList();
    const t = await table();
    const scroller = screen.getByRole("region", { name: "Eval list" });
    expect(scroller.getAttribute("tabindex")).toBe("0");
    expect(scroller.contains(t)).toBe(true);
  });

  it("confirms a delete the detail page reported, then clears the router state so it does not repeat", async () => {
    renderList({ evalDeleted: true });
    expect(await screen.findByText("Eval deleted.")).toBeTruthy();
    await waitFor(() => expect(screen.getByTestId("router-state").textContent).toBe("null"));
    // The notice stays for this visit.
    expect(screen.getByText("Eval deleted.")).toBeTruthy();
  });
});


function choose(issue: number) {
  fireEvent.click(screen.getByRole("checkbox", { name: new RegExp(`issue #${issue},`) }));
}

function compare() {
  fireEvent.click(screen.getByRole("button", { name: "Compare selected evals" }));
}

function editQualityOnly() {
  fireEvent.change(screen.getByRole("spinbutton", { name: "Quality weight" }), { target: { value: "75.01" } });
  fireEvent.change(screen.getByRole("spinbutton", { name: "Active time weight" }), { target: { value: "0" } });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail; });
  return { promise, resolve, reject };
}

describe("Evals comparison", () => {
  it("uses at most 50 explicit IDs from both pages and preserves that selection after discovery is refused", async () => {
    ctl.reset("empty");
    ctl.seedCompleted(51);
    renderList();
    const list = await table();
    const firstPage = within(list).getAllByRole<HTMLInputElement>("checkbox");
    expect(firstPage).toHaveLength(50);
    const submit = screen.getByRole<HTMLButtonElement>("button", { name: "Compare selected evals" });
    expect(submit.disabled).toBe(true);
    firstPage.forEach((checkbox) => fireEvent.click(checkbox));

    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(within(list).getAllByRole("checkbox")).toHaveLength(51));
    const last = within(list).getAllByRole<HTMLInputElement>("checkbox")[50];
    expect(firstPage.every((checkbox) => checkbox.checked)).toBe(true);
    expect(last.disabled).toBe(true);
    expect(screen.getByText("50 of 50 selected")).toBeTruthy();
    fireEvent.click(firstPage[0]);
    expect(last.disabled).toBe(false);
    fireEvent.click(last);
    compare();

    const discover = await screen.findByRole("button", { name: "Discover evals by fingerprint" });
    expect(mocked.compareEvals).toHaveBeenCalledTimes(1);
    const [explicit, signal] = mocked.compareEvals.mock.calls[0];
    const pageRows = [...(await evalsApi.listEvals()).evals, ...(await evalsApi.listEvals(mocked.listEvals.mock.calls[1][0])).evals];
    expect(explicit).toEqual({ ids: pageRows.slice(1).map((row) => row.id) });
    expect(screen.getByText("Active selector: Explicit IDs · 50 selected")).toBeTruthy();

    fireEvent.click(discover);
    expect(signal?.aborted).toBe(true);
    expect(screen.getByText(/^Active selector: Fingerprint/)).toBeTruthy();
    expect((await screen.findByRole("alert")).textContent).toContain("fingerprint matches more than 50 evals, use explicit eval IDs");
    expect(last.checked).toBe(true);
    expect(firstPage[0].checked).toBe(false);
    fireEvent.click(screen.getByRole("button", { name: "Return to explicit IDs" }));
    await screen.findByRole("heading", { name: "Eligible evals (50)" });
    expect(mocked.compareEvals).toHaveBeenLastCalledWith(explicit, expect.any(AbortSignal));
  });

  it("shows owner data, Wilson intervals, nullable pair statistics, and every kind of returned exclusion", async () => {
    mocked.compareEvals.mockImplementationOnce(async (selector, signal) => {
      const result = await evalsApi.compareEvals(selector, signal);
      result.candidates[0].infrastructure_failures = ["trial-infra"];
      result.candidates[0].stopped_trials = [{ id: "trial-stopped", reason: "cancelled" }];
      result.candidates[1].quality_excluded_trials = ["trial-incomplete-rubric"];
      result.candidates[1].ungraded = 2;
      result.candidates[1].pending = 1;
      return result;
    });
    renderList();
    await table();
    choose(4801);
    choose(4810);
    compare();

    const pass = await screen.findByRole("region", { name: "Model-review pass rates" });
    const passTable = within(pass).getByRole("table", { name: "Model-review pass rates" });
    expect(within(passTable).getAllByRole("columnheader").map((th) => th.textContent)).toEqual([
      "Candidate", "Pass rate", "95% Wilson interval", "Passes", "Sample size (n)", "Ungraded", "Pending",
    ]);
    for (const [label, ungraded, pending] of [["a", "0", "0"], ["b", "2", "1"]]) {
      const row = within(passTable).getByRole("rowheader", { name: label }).closest("tr")!;
      expect(within(row).getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
        "50%", "9.453% to 90.547%", "1", "2", ungraded, pending,
      ]);
    }
    expect(within(pass).getByText("Pass-rate difference: Insufficient data")).toBeTruthy();
    const estimates = screen.getByRole("region", { name: "Candidate estimates" });
    expect(within(estimates).getByText("4.5 (n = 1)")).toBeTruthy();
    expect(within(estimates).getByText("Unknown cost (n = 0)")).toBeTruthy();
    const paired = screen.getByRole("table", { name: "Paired issue differences" });
    const cost = within(paired).getByRole("rowheader", { name: "Cost (USD)" }).closest("tr")!;
    expect(within(cost).getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
      "Unavailable", "Unavailable", "0", "Insufficient data",
    ]);
    const quality = within(paired).getByRole("rowheader", { name: "Quality (1–5)" }).closest("tr")!;
    expect(within(quality).getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
      "0.5", "Unavailable", "1", "Insufficient data",
    ]);
    const evidence = screen.getByRole("region", { name: "Eligible evals and exclusions" });
    expect(within(evidence).getByRole("heading", { name: "Eligible evals (1)" })).toBeTruthy();
    expect(within(evidence).getByText(/Fingerprint mismatch/)).toBeTruthy();
    expect(within(evidence).getByText("Stopped trials can count as failures in the pass rate.")).toBeTruthy();
    for (const reason of ["Infrastructure failure · trial-infra", "Stopped trial · Cancelled · trial-stopped", "Excluded from quality · trial-incomplete-rubric"]) {
      expect(within(evidence).getByText(reason)).toBeTruthy();
    }
    const tradeOff = screen.getByRole("region", { name: "Descriptive trade-offs" });
    expect(within(tradeOff).getByText("Unknown cost").nextElementSibling?.textContent).toBe("a");
    const composite = screen.getByRole("region", { name: "Descriptive composite" });
    expect(within(composite).getByText("Dropped terms").nextElementSibling?.textContent).toBe("Cost");
    expect(within(composite).getByText("0.6875")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Discover evals by fingerprint" }));
    await screen.findByText("Pass-rate difference: not assessed");
    expect(screen.getByRole("heading", { name: "Eligible evals (3)" })).toBeTruthy();
    const completeQuality = within(screen.getByRole("table", { name: "Paired issue differences" }))
      .getByRole("rowheader", { name: "Quality (1–5)" }).closest("tr")!;
    expect(within(completeQuality).getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
      "0.5", "0.25 to 0.75", "3", "separated · Favors a",
    ]);
  });

  it("labels null comparison values as unavailable and retains the server assessment", async () => {
    renderList();
    await table();
    choose(4810);
    compare();

    const composite = await screen.findByRole("region", { name: "Descriptive composite" });
    expect(within(composite).getAllByText("Unavailable")).toHaveLength(2);
    const pass = screen.getByRole("region", { name: "Model-review pass rates" });
    const passTable = within(pass).getByRole("table", { name: "Model-review pass rates" });
    const first = within(passTable).getByRole("rowheader", { name: "Candidate A" }).closest("tr")!;
    expect(within(first).getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
      "Unavailable", "Unavailable", "0", "0", "0", "0",
    ]);
    expect(within(pass).getByText("Pass-rate difference: Insufficient data")).toBeTruthy();
    const estimates = screen.getByRole("region", { name: "Candidate estimates" });
    expect(within(estimates).getAllByText("Unavailable (n = 0)")).toHaveLength(6);
  });

  it("keeps the PUT single flight after switching to B and refreshes B when A's save succeeds", async () => {
    const save = deferred<void>();
    mocked.putEvalWeights.mockImplementationOnce(async (weights) => {
      await save.promise;
      return evalsApi.putEvalWeights(weights);
    });
    renderList();
    await table();
    choose(4801);
    compare();
    await screen.findByRole("spinbutton", { name: "Quality weight" });
    editQualityOnly();
    const form = screen.getByRole("button", { name: "Save weights" }).closest("form")!;
    fireEvent.submit(form);
    fireEvent.submit(form);
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(1);

    choose(4801);
    choose(4772);
    choose(4753);
    compare();
    await screen.findByRole("heading", { name: "Eligible evals (2)" });
    const saveB = screen.getByRole("button", { name: "Save weights" });
    expect(saveB.getAttribute("aria-disabled")).toBe("true");
    fireEvent.submit(saveB.closest("form")!);
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(1);
    expect(screen.getByText("Saving weights…")).toBeTruthy();

    await act(async () => save.resolve(undefined));
    await screen.findByRole("columnheader", { name: "Saved weights" });
    expect(screen.getByText("Weights saved.")).toBeTruthy();
    expect(mocked.compareEvals.mock.calls.map(([selector]) => selector)).toEqual([
      { ids: ["eval-completed"] },
      { ids: ["eval-completed-cursor", "eval-completed-search"] },
      { ids: ["eval-completed-cursor", "eval-completed-search"] },
    ]);
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(1);
    expect(mocked.putEvalWeights).toHaveBeenCalledWith({ quality: 75.01, cost: 100, active_time: 0 });
    const composite = screen.getByRole("region", { name: "Descriptive composite" });
    expect(within(composite).getByText("0.75")).toBeTruthy();
    expect(within(composite).getByText("75.01")).toBeTruthy();
    expect(within(composite).getByText("100%")).toBeTruthy();
  });

  it.each(["saved", "refused"])("keeps the PUT single flight after reopening Evals when the save is %s", async (outcome) => {
    const save = deferred<void>();
    mocked.putEvalWeights.mockImplementationOnce(async (weights) => {
      await save.promise;
      return evalsApi.putEvalWeights(weights);
    });
    const first = renderList();
    await table();
    choose(4801);
    compare();
    await screen.findByRole("spinbutton", { name: "Quality weight" });
    editQualityOnly();
    fireEvent.submit(screen.getByRole("button", { name: "Save weights" }).closest("form")!);
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(1);

    first.unmount();
    renderList();
    await table();
    choose(4772);
    compare();
    const button = await screen.findByRole("button", { name: "Save weights" });
    expect(button.getAttribute("aria-disabled")).toBe("true");
    fireEvent.submit(button.closest("form")!);
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(1);

    if (outcome === "refused") {
      await act(async () => save.reject(new ApiError(403, "refused")));
      expect((await screen.findByRole("alert")).textContent).toBe("Could not save weights. The pending save did not complete. Try again.");
      expect(mocked.compareEvals).toHaveBeenCalledTimes(2);
      expect(button.getAttribute("aria-disabled")).toBe("false");
      return;
    }

    await act(async () => save.resolve(undefined));
    await screen.findByRole("columnheader", { name: "Saved weights" });
    expect(mocked.compareEvals.mock.calls.map(([selector]) => selector)).toEqual([
      { ids: ["eval-completed"] },
      { ids: ["eval-completed-cursor"] },
      { ids: ["eval-completed-cursor"] },
    ]);
    const quality = screen.getByRole<HTMLInputElement>("spinbutton", { name: "Quality weight" });
    expect(quality.value).toBe("75.01");
    expect(button.getAttribute("aria-disabled")).toBe("false");
  });

  it("isolates pending saves and failures from another owner in the same tab", async () => {
    const save = deferred<void>();
    mocked.putEvalWeights.mockReturnValueOnce(save.promise);
    const first = renderList();
    await table();
    choose(4801);
    compare();
    fireEvent.submit((await screen.findByRole("button", { name: "Save weights" })).closest("form")!);

    authOwnerID = "different-owner";
    first.rerender(listRoute());
    await table();
    expect(screen.queryByRole("button", { name: "Save weights" })).toBeNull();
    choose(4772);
    compare();
    const button = await screen.findByRole("button", { name: "Save weights" });
    expect(button.getAttribute("aria-disabled")).toBe("false");
    expect(screen.queryByText("Saving weights…")).toBeNull();

    await act(async () => save.reject(new ApiError(403, "refused")));
    expect(screen.queryByRole("alert")).toBeNull();
    expect(mocked.compareEvals).toHaveBeenCalledTimes(2);
  });

  it("discards the previous owner's in-flight comparison on a session change", async () => {
    const read = deferred<Awaited<ReturnType<typeof api.compareEvals>>>();
    mocked.compareEvals.mockReturnValueOnce(read.promise);
    const list = renderList();
    await table();
    choose(4801);
    compare();
    expect(screen.getByText("Loading comparison…")).toBeTruthy();

    authOwnerID = "different-owner";
    list.rerender(listRoute());
    await table();
    expect(mocked.compareEvals.mock.calls[0][1]?.aborted).toBe(true);
    expect(screen.queryByText("Loading comparison…")).toBeNull();
    expect(screen.queryByRole("button", { name: "Refresh comparison" })).toBeNull();

    const expired = await evalsApi.compareEvals({ ids: ["eval-completed"] });
    await act(async () => read.resolve(expired));
    expect(screen.queryByRole("button", { name: "Save weights" })).toBeNull();
    choose(4772);
    compare();
    await screen.findByRole("button", { name: "Save weights" });
  });

  it("refreshes changed saved weights without clearing unsaved edits", async () => {
    renderList();
    await table();
    choose(4801);
    compare();
    const quality = await screen.findByRole<HTMLInputElement>("spinbutton", { name: "Quality weight" });
    fireEvent.change(quality, { target: { value: "65" } });
    await evalsApi.putEvalWeights({ quality: 80, cost: 50, active_time: 100 });
    fireEvent.click(screen.getByRole("button", { name: "Refresh comparison" }));
    await screen.findByRole("columnheader", { name: "Saved weights" });
    const cost = screen.getByRole<HTMLInputElement>("spinbutton", { name: "Cost weight" });
    await waitFor(() => expect(cost.value).toBe("50"));
    expect(within(screen.getByRole("table", { name: "Composite weights" })).getByText("80")).toBeTruthy();
    expect(screen.getByRole("spinbutton", { name: "Quality weight" })).toBe(quality);
    expect(quality.value).toBe("65");
  });

  it("reconciles submitted fields to the latest owner weights returned after a save", async () => {
    mocked.putEvalWeights.mockImplementationOnce(async (weights) => {
      await evalsApi.putEvalWeights(weights);
      // A newer save commits before this tab's follow-up comparison reads the weights.
      await evalsApi.putEvalWeights({ ...weights, quality: 80 });
    });
    renderList();
    await table();
    choose(4801);
    compare();
    const quality = await screen.findByRole<HTMLInputElement>("spinbutton", { name: "Quality weight" });
    fireEvent.change(quality, { target: { value: "65" } });
    fireEvent.submit(screen.getByRole("button", { name: "Save weights" }).closest("form")!);
    await screen.findByRole("columnheader", { name: "Saved weights" });
    await waitFor(() => expect(quality.value).toBe("80"));
    expect(screen.getByRole("spinbutton", { name: "Quality weight" })).toBe(quality);
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(1);
  });

  it("ignores an older response even when the client resolves it after abort", async () => {
    const old = deferred<Awaited<ReturnType<typeof api.compareEvals>>>();
    mocked.compareEvals.mockReturnValueOnce(old.promise);
    renderList();
    await table();
    choose(4801);
    compare();
    choose(4772);
    compare();
    await screen.findByRole("heading", { name: "Eligible evals (2)" });
    expect(mocked.compareEvals.mock.calls[0][1]?.aborted).toBe(true);
    const expired = await evalsApi.compareEvals({ ids: ["eval-completed"] });
    await act(async () => old.resolve(expired));
    expect(screen.getByRole("heading", { name: "Eligible evals (2)" })).toBeTruthy();
    expect(screen.queryByRole("heading", { name: "Eligible evals (1)" })).toBeNull();
  });

  it("distinguishes a refused PUT from a failed read after a successful PUT and retries only the GET", async () => {
    mocked.putEvalWeights.mockRejectedValueOnce(new ApiError(403, "refused", { error: "Weights refused" }));
    renderList();
    await table();
    choose(4801);
    compare();
    await screen.findByRole("spinbutton", { name: "Quality weight" });
    editQualityOnly();
    fireEvent.click(screen.getByRole("button", { name: "Save weights" }));
    expect((await screen.findByRole("alert")).textContent).toBe("Could not save weights. Weights refused (HTTP 403)");
    expect(mocked.compareEvals).toHaveBeenCalledTimes(1);

    mocked.compareEvals.mockRejectedValueOnce(new ApiError(429, "limited", { error: "Slow down" }));
    fireEvent.click(screen.getByRole("button", { name: "Save weights" }));
    await screen.findByText("Weights saved.");
    expect((await screen.findByRole("alert")).textContent).toBe("Could not load comparison. Slow down (HTTP 429)");
    fireEvent.click(screen.getByRole("button", { name: "Refresh comparison" }));
    await screen.findByRole("columnheader", { name: "Saved weights" });
    expect(mocked.putEvalWeights).toHaveBeenCalledTimes(2);
    expect(mocked.compareEvals).toHaveBeenCalledTimes(3);
  });
});
