// @vitest-environment jsdom
//
// The eval detail page (PRD #4814 M1) against the in-memory eval server (mocks/mockApi/evals.ts),
// which keeps the real API's owner scoping, refusal order and reason codes. The page's api methods
// are spies that delegate to it, so a test can both drive the server (evalMockControls, or a call
// "from another client") and count the page's reads.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation, useNavigationType } from "react-router-dom";
import { EvalView } from "./EvalView";
import { ProtectedRoute } from "../components/RouteGuards";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import type { EvalReport, EvalView as EvalViewData } from "../lib/apiTypes";
import { evalReasonText } from "../lib/evalReasons";
import { useAuth, useOptionalAuth } from "../auth/AuthContext";
import { setDemoMode } from "../lib/demoMode";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  // A draft also reads its holdout metadata (M2's review panel, covered in EvalView.draft.test.tsx).
  api: {
    getEval: vi.fn(), getEvalReport: vi.fn(), getEvalPatch: vi.fn(), verifyEvalPublicationCleanup: vi.fn(),
    cancelEval: vi.fn(), deleteEval: vi.fn(), listRepos: vi.fn(), getEvalHoldout: vi.fn(),
  },
}));

vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn(), useOptionalAuth: vi.fn() }));

const mocked = vi.mocked(api);
const REPOS = [
  { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" },
  { id: "repo-atlas", path_with_namespace: "vtmocanu/atlas-api" },
] as Repo[];

function signedIn(user: { id: string } | null = { id: "owner" }) {
  const session = { user, loading: false, serverUnreachable: false } as ReturnType<typeof useAuth>;
  vi.mocked(useAuth).mockReturnValue(session);
  vi.mocked(useOptionalAuth).mockReturnValue(session);
}

function Where() {
  return (
    <>
      <output data-testid="where">{useLocation().pathname}</output>
      <output data-testid="nav-type">{useNavigationType()}</output>
      <output data-testid="router-state">{JSON.stringify(useLocation().state)}</output>
    </>
  );
}

// The protected route exactly as App.tsx wraps it, plus the list and login targets it can leave for.
function evalRoute(path: string) {
  return (
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/evals" element={<p>Eval list page</p>} />
        <Route
          path="/evals/:id"
          element={
            <ProtectedRoute>
              <EvalView />
            </ProtectedRoute>
          }
        />
        <Route path="/login" element={<p>Login page</p>} />
      </Routes>
      <Where />
    </MemoryRouter>
  );
}

function renderAt(path: string) {
  return render(evalRoute(path));
}

// The page heading once the first read settled ("Eval" is the loading placeholder's title).
const heading = () => screen.findByRole("heading", { level: 1, name: (name) => name !== "Eval" });
const dialog = () => screen.getByRole("dialog");
// The focused notice: a tabIndex=-1 wrapper around the Alert.
const focusedText = () => (document.activeElement as HTMLElement | null)?.textContent ?? "";

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("fixtures");
  signedIn();
  mocked.getEval.mockImplementation(evalsApi.getEval);
  mocked.getEvalReport.mockImplementation(evalsApi.getEvalReport);
  mocked.getEvalPatch.mockImplementation(evalsApi.getEvalPatch);
  mocked.verifyEvalPublicationCleanup.mockImplementation(evalsApi.verifyEvalPublicationCleanup);
  mocked.cancelEval.mockImplementation(evalsApi.cancelEval);
  mocked.deleteEval.mockImplementation(evalsApi.deleteEval);
  mocked.listRepos.mockResolvedValue({ repos: REPOS });
  mocked.getEvalHoldout.mockImplementation(evalsApi.getEvalHoldout);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("EvalView", () => {
  it("loads an active eval from a direct link: frozen header, candidates and trials with run links", async () => {
    renderAt("/evals/eval-running");
    expect((await heading()).textContent).toBe("Evals / vtmocanu/uzi · Issue #4810");
    expect(mocked.getEval).toHaveBeenCalledWith("eval-running", expect.any(AbortSignal));
    expect(screen.getAllByText("Running").length).toBeGreaterThan(0);
    expect(screen.getByRole("button", { name: "Cancel eval" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Delete eval" })).toBeNull();
    expect(screen.getByRole("link", { name: "#4810" }).getAttribute("href")).toBe("/repos/repo-uzi/issues/4810");
    expect(screen.getByText("In-run cross-check: off for trials")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Candidate A" })).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Candidate B" })).toBeTruthy();

    const table = within(screen.getByRole("region", { name: "Trial table" })).getByRole("table");
    expect(within(table).getAllByRole("columnheader").map((th) => th.textContent)).toEqual(["Trial", "Status", "Reason", "Run"]);
    const rowHeaders = within(table).getAllByRole("rowheader");
    expect(rowHeaders.map((th) => th.textContent)).toEqual(["AA1", "BB1", "AA2", "BB2"]);
    expect(rowHeaders.every((th) => th.getAttribute("scope") === "row")).toBe(true);
    // Only the admitted trial has a run.
    const runLink = within(table).getByRole("link", { name: "Open the run for trial A1" });
    expect(runLink.getAttribute("href")).toBe("/runs/e7a1000a-0000-4000-8000-000000000001");
    expect(within(table).getAllByText("No run yet")).toHaveLength(3);
    // No cost or timing columns in M1.
    expect(within(table).queryByText(/cost|active|elapsed/i)).toBeNull();
  });

  it("shows Reconnecting after a transient error, keeps polling, and recovers", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    mocked.getEval.mockRejectedValueOnce(new ApiError(503, "service unavailable", { error: "service unavailable" }));
    renderAt("/evals/eval-running");
    await waitFor(() => expect(screen.getByText("Reconnecting…")).toBeTruthy());
    expect(screen.queryByRole("heading", { name: /Issue #4810/ })).toBeNull();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000);
    });
    expect((await heading()).textContent).toContain("Issue #4810");
    expect(screen.queryByText("Reconnecting…")).toBeNull();
    expect(mocked.getEval).toHaveBeenCalledTimes(2);
  });

  it("hands a terminal eval off to the report and stops after the settled report", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt("/evals/eval-running");
    await heading();
    // The controller finishes every trial while the page watches.
    for (const [candidate, ordinal] of [["a", 1], ["b", 1], ["a", 2], ["b", 2]] as const) {
      if (candidate !== "a" || ordinal !== 1) ctl.tick("eval-running");
      ctl.finishTrialRun("eval-running", candidate, ordinal);
      ctl.finalizeUsage("eval-running", candidate, ordinal);
    }
    ctl.tick("eval-running");
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_000);
    });
    await waitFor(() => expect(screen.getByRole("button", { name: "Delete eval" })).toBeTruthy());
    expect(screen.getAllByText("Completed").length).toBeGreaterThan(0);
    const reads = mocked.getEval.mock.calls.length;
    expect(mocked.getEval.mock.calls[reads - 1]?.[1]?.aborted).toBe(true);
    expect(mocked.getEvalReport).toHaveBeenCalledWith("eval-running", expect.any(AbortSignal));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(60_000);
    });
    expect(mocked.getEval.mock.calls.length).toBe(reads);
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(1);
  });

  it("cancels after a confirmation and renders the returned view", async () => {
    renderAt("/evals/eval-running");
    await heading();
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    expect(within(dialog()).getByRole("heading", { name: "Cancel this eval?" })).toBeTruthy();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel eval" }));
    await screen.findByText("Eval cancelled.");
    // The Cancel button is gone; focus moves to the notice rather than falling to <body>.
    await waitFor(() => expect(focusedText()).toBe("Eval cancelled."));
    expect(document.activeElement?.getAttribute("tabindex")).toBe("-1");
    expect(mocked.cancelEval).toHaveBeenCalledTimes(1);
    expect(mocked.cancelEval).toHaveBeenCalledWith("eval-running");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByRole("button", { name: "Cancel eval" })).toBeNull();
    expect(screen.getByRole("button", { name: "Delete eval" })).toBeTruthy();
    expect(screen.getAllByText("Cancelled").length).toBeGreaterThan(0);
  });

  it("aborts an outstanding light read before the report handoff on cancellation", async () => {
    const running = await evalsApi.getEval("eval-running");
    let finishLightRead!: (view: EvalViewData) => void;
    mocked.getEval.mockResolvedValueOnce(running).mockImplementationOnce(() => new Promise((resolve) => {
      finishLightRead = resolve;
    }));
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt("/evals/eval-running");
    await heading();
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    expect(mocked.getEval).toHaveBeenCalledTimes(2);
    const lightSignal = mocked.getEval.mock.calls[1][1]!;
    expect(lightSignal.aborted).toBe(false);

    let lightAbortedAtReportStart = false;
    mocked.getEvalReport.mockImplementationOnce((id, signal) => {
      lightAbortedAtReportStart = lightSignal.aborted;
      return evalsApi.getEvalReport(id, signal);
    });
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel eval" }));
    await screen.findByText("Eval cancelled.");
    await screen.findByRole("columnheader", { name: "Lead grade" });
    expect(lightAbortedAtReportStart).toBe(true);

    await act(async () => finishLightRead(running));
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(1);
    expect(mocked.getEval).toHaveBeenCalledTimes(2);
    expect(screen.queryByRole("button", { name: "Cancel eval" })).toBeNull();
  });

  it("refreshes a settled report when Cancel succeeds after the polling handoff", async () => {
    const running = await evalsApi.getEval("eval-running");
    const terminal: EvalViewData = { ...running, status: "completed" };
    const report: EvalReport = {
      ...await evalsApi.getEvalReport("eval-completed"),
      id: running.id, publications: [], publication_reason: undefined,
    };
    mocked.getEval.mockResolvedValueOnce(running).mockResolvedValueOnce(terminal);
    mocked.getEvalReport.mockResolvedValueOnce(report)
      .mockResolvedValueOnce({ ...report, publication_reason: "authority_revoked" });
    let finishCancel!: (view: EvalViewData) => void;
    mocked.cancelEval.mockImplementationOnce(() => new Promise(resolve => { finishCancel = resolve; }));
    vi.useFakeTimers({ shouldAdvanceTime: true });

    renderAt("/evals/eval-running");
    await heading();
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel eval" }));
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    await screen.findByRole("columnheader", { name: "Lead grade" });
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(1);

    await act(async () => finishCancel(terminal));
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(2);
    expect(mocked.getEval).toHaveBeenCalledTimes(2);
    expect(await screen.findByText(/authority revoked/i)).toBeTruthy();
  });

  it("keeps the eval when the confirmation is dismissed", async () => {
    renderAt("/evals/eval-running");
    await heading();
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Keep the eval" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(mocked.cancelEval).not.toHaveBeenCalled();
  });

  it("explains a cancel conflict and refetches the eval's current state", async () => {
    renderAt("/evals/eval-running");
    await heading();
    // The server's rare conflict (an unknown status or exhausted claim retries): 409 eval_state_conflict.
    ctl.failNextCancelWithConflict();
    const readsBefore = mocked.getEval.mock.calls.length;
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel eval" }));
    const err = await mocked.cancelEval.mock.results[0].value.then(
      () => null,
      (e: unknown) => e,
    );
    expect((err as ApiError).status).toBe(409);
    const text = evalReasonText(err);
    expect(text.reason).toBe("eval_state_conflict");
    // The shared table's next step is page-neutral; this page says where the refetched status is.
    const line = `${text.message} Its current status is shown below.`;
    await screen.findByText(line);
    expect(line).not.toMatch(/reload/i);
    await waitFor(() => expect(focusedText()).toBe(line));
    await waitFor(() => expect(mocked.getEval.mock.calls.length).toBeGreaterThan(readsBefore));
    // The refetched eval is still running, so Cancel stays on offer.
    expect(screen.getByRole("button", { name: "Cancel eval" })).toBeTruthy();
    expect(screen.queryByText("Eval cancelled.")).toBeNull();
  });

  it("does not claim a cancel when the eval had already finished (cancel answers 200 with the current view)", async () => {
    renderAt("/evals/eval-running");
    await heading();
    // The eval finishes before the page's cancel reaches the server; the page has not polled yet.
    for (const [candidate, ordinal] of [["a", 1], ["b", 1], ["a", 2], ["b", 2]] as const) {
      if (candidate !== "a" || ordinal !== 1) ctl.tick("eval-running");
      ctl.finishTrialRun("eval-running", candidate, ordinal);
      ctl.finalizeUsage("eval-running", candidate, ordinal);
    }
    ctl.tick("eval-running");
    expect((await evalsApi.getEval("eval-running")).status).toBe("completed");
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Cancel eval" }));
    const notice = "This eval had already finished; its current status is shown below.";
    await screen.findByText(notice);
    expect(await mocked.cancelEval.mock.results[0].value).toMatchObject({ status: "completed" });
    expect(screen.queryByText("Eval cancelled.")).toBeNull();
    expect(screen.getByText(notice).getAttribute("role")).toBe("status");
    await waitFor(() => expect(focusedText()).toBe(notice));
    expect(screen.getAllByText("Completed").length).toBeGreaterThan(0);
    expect(screen.queryByRole("button", { name: "Cancel eval" })).toBeNull();
    expect(screen.getByRole("button", { name: "Delete eval" })).toBeTruthy();
  });

  it("says a settled eval's runless trials have no run, and names why an unstarted trial never started", async () => {
    renderAt("/evals/eval-cancelled");
    await heading();
    const table = within(screen.getByRole("region", { name: "Trial table" })).getByRole("table");
    const [a1, b1] = within(table).getAllByRole("row").slice(1);
    expect(within(a1).getByRole("link", { name: "Open the run for trial A1" })).toBeTruthy();
    expect(within(b1).getByText("Not started (cancelled)")).toBeTruthy();
    expect(within(b1).getByText("No run")).toBeTruthy();
    expect(within(table).queryByText("No run yet")).toBeNull();
  });

  it("says No run for a trial that failed without one", async () => {
    renderAt("/evals/eval-failed");
    await heading();
    const table = within(screen.getByRole("region", { name: "Trial table" })).getByRole("table");
    expect(within(table).getAllByText("No run")).toHaveLength(2);
    expect(within(table).getAllByText("Failed")).toHaveLength(2);
    expect(within(table).queryByText("No run yet")).toBeNull();
  });

  it("shows the frozen admission mode, reading a view without the field as sequential", async () => {
    const admission = () =>
      within(screen.getByRole("region", { name: "Limits and spend" })).getByText("Admission").nextElementSibling?.textContent;
    const running = renderAt("/evals/eval-running");
    await heading();
    expect(admission()).toBe("Sequential: one trial at a time");
    running.unmount();

    const failed = renderAt("/evals/eval-failed");
    await heading();
    expect(admission()).toBe("Paired: each round's A and B trials together");
    // The capacity notice is the server's text, paired sentence included.
    expect(screen.getByText(/A paired round can hold two run slots at once\./)).toBeTruthy();
    failed.unmount();

    // An older server sends no paired field: its evals are sequential.
    mocked.getEval.mockImplementation(async (id, signal) => {
      const view = await evalsApi.getEval(id, signal);
      const summary = { ...view.admission_summary };
      delete summary.paired;
      return { ...view, admission_summary: summary };
    });
    renderAt("/evals/eval-running");
    await heading();
    expect(admission()).toBe("Sequential: one trial at a time");
  });

  it("renders the same generic unavailable state for a foreign id and a missing id", async () => {
    const seen: string[] = [];
    for (const id of ["eval-foreign", "00000000-0000-4000-8000-00000000dead"]) {
      const { container, unmount } = renderAt(`/evals/${id}`);
      expect((await heading()).textContent).toBe("Eval unavailable");
      expect(screen.getByTestId("where").textContent).toBe(`/evals/${id}`);
      const text = container.textContent ?? "";
      expect(text).not.toMatch(/eval resource not found|eval_resource_not_found|404/i);
      seen.push(text.replace(id, "<id>"));
      unmount();
    }
    expect(mocked.getEval).toHaveBeenCalledWith("eval-foreign", expect.any(AbortSignal));
    expect(seen[0]).toBe(seen[1]);
  });

  it("treats a 400 for a malformed id as the same unavailable state", async () => {
    mocked.getEval.mockRejectedValue(new ApiError(400, "invalid eval id", { error: "invalid eval id", reason: "invalid_eval_request" }));
    const { container } = renderAt("/evals/not-a-uuid");
    expect((await heading()).textContent).toBe("Eval unavailable");
    expect(container.textContent).not.toMatch(/invalid eval id/);
  });

  it("shows a numeric spend estimate as an estimate, and a null one as No estimate, never $0", async () => {
    const first = renderAt("/evals/eval-running");
    await heading();
    expect(screen.getByText("≈ $12.40 (estimate)")).toBeTruthy();
    first.unmount();

    const { container } = renderAt("/evals/eval-cancelled");
    expect((await heading()).textContent).toContain("vtmocanu/atlas-api");
    expect(screen.getByText("No estimate")).toBeTruthy();
    expect(container.textContent).not.toMatch(/\$0(\.00)?\b/);
    expect(container.textContent).not.toMatch(/estimate\)/);
  });

  it("deletes a terminal eval and returns to the list", async () => {
    renderAt("/evals/eval-completed");
    await heading();
    expect(screen.queryByRole("button", { name: "Cancel eval" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Delete eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Delete eval" }));
    await screen.findByText("Eval list page");
    expect(screen.getByTestId("where").textContent).toBe("/evals");
    // Replace, so Back does not return to the deleted eval; the list reads the flag from state.
    expect(screen.getByTestId("nav-type").textContent).toBe("REPLACE");
    expect(screen.getByTestId("router-state").textContent).toBe(JSON.stringify({ evalDeleted: true }));
    expect(mocked.deleteEval).toHaveBeenCalledWith("eval-completed");
  });

  it("deletes a draft (offering cancel too) and returns to the list", async () => {
    const draft = await evalsApi.createEval({
      repo_id: "repo-uzi",
      issue_iid: 77,
      idempotency_key: "page-draft",
      candidates: [
        { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 1 },
        { label: "b", harness: "codex", model: "gpt-5.5", trials: 1 },
      ],
      lead_reviewer: { harness: "claude", model: "claude-opus-4-7" },
    });
    renderAt(`/evals/${draft.id}`);
    await heading();
    expect(screen.getByRole("heading", { name: "Waiting for your confirmation" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel eval" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Delete eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Delete eval" }));
    await screen.findByText("Eval list page");
    expect(mocked.deleteEval).toHaveBeenCalledWith(draft.id);
  });

  it("stays on the eval and explains a pending holdout cleanup when delete answers 409", async () => {
    ctl.setTeardownPending("eval-completed");
    renderAt("/evals/eval-completed");
    await heading();
    fireEvent.click(screen.getByRole("button", { name: "Delete eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Delete eval" }));
    const line = "Holdout cleanup is still pending. Retry deletion after cleanup finishes.";
    await screen.findByText(line);
    expect(document.body.textContent).not.toMatch(/controller|A draft being deleted/);
    await waitFor(() => expect(focusedText()).toBe(line));
    expect(screen.getByTestId("where").textContent).toBe("/evals/eval-completed");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.getByRole("button", { name: "Delete eval" })).toBeTruthy();
  });

  it("explains a delete state conflict with the same sentence as a cancel conflict", async () => {
    mocked.deleteEval.mockRejectedValueOnce(
      new ApiError(409, "eval operation conflicts with its current state", {
        error: "eval operation conflicts with its current state",
        reason: "eval_state_conflict",
      }),
    );
    renderAt("/evals/eval-completed");
    await heading();
    await screen.findByRole("heading", { name: "Publication evidence" });
    const readsBefore = mocked.getEvalReport.mock.calls.length;
    fireEvent.click(screen.getByRole("button", { name: "Delete eval" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Delete eval" }));
    const line = "The eval's state changed before this action applied. Its current status is shown below.";
    await screen.findByText(line);
    await waitFor(() => expect(focusedText()).toBe(line));
    await waitFor(() => expect(mocked.getEvalReport.mock.calls.length).toBeGreaterThan(readsBefore));
    expect(screen.getByTestId("where").textContent).toBe("/evals/eval-completed");
  });

  it("renders a grading eval (constructed view) with cancel available and the repo env notice", async () => {
    const base = await evalsApi.getEval("eval-completed");
    const grading: EvalViewData = {
      ...base,
      status: "grading",
      finished_at: undefined,
      admission_summary: { ...base.admission_summary, has_repo_env: true },
    };
    mocked.getEval.mockResolvedValue(grading);
    renderAt("/evals/eval-completed");
    await heading();
    expect(screen.getAllByText("Grading").length).toBeGreaterThan(0);
    expect(screen.getByRole("button", { name: "Cancel eval" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Delete eval" })).toBeNull();
    expect(screen.getByText("This repository has environment variables. Eval trials run without them.")).toBeTruthy();
    // Reviewer and publication summaries come from the frozen admission summary.
    expect(screen.getByText("Claude, claude-opus-4-7, high effort")).toBeTruthy();
    expect(screen.getByText("Codex, gpt-5.5, high effort")).toBeTruthy();
    expect(screen.getByText("Draft pull requests")).toBeTruthy();
  });

  it("shows the frozen iteration and plan revision limits only when the summary has them", async () => {
    const valueOf = (label: string) => screen.queryByText(label)?.nextElementSibling?.textContent;
    const first = renderAt("/evals/eval-running");
    await heading();
    const limits = within(screen.getByRole("region", { name: "Limits and spend" }));
    expect(limits.getByText("Max iterations per trial")).toBeTruthy();
    expect(valueOf("Max iterations per trial")).toBe("40");
    expect(valueOf("Max plan revisions per trial")).toBe("3");
    first.unmount();

    const base = await evalsApi.getEval("eval-running");
    const summary = { ...base.admission_summary };
    delete summary.max_iterations;
    delete summary.plan_max_revisions;
    mocked.getEval.mockResolvedValue({ ...base, admission_summary: summary });
    renderAt("/evals/eval-running");
    await heading();
    expect(screen.queryByText("Max iterations per trial")).toBeNull();
    expect(screen.queryByText("Max plan revisions per trial")).toBeNull();
  });

  it("masks the publication repository in demo mode, as the heading and frozen source are", async () => {
    setDemoMode(true);
    try {
      const { container } = renderAt("/evals/eval-running");
      expect((await heading()).textContent).toBe("Evals / demo/uzi · Issue #4810");
      const publication = within(screen.getByRole("region", { name: "Publication" }));
      expect(publication.getByText("Repository").nextElementSibling?.textContent).toBe("demo/uzi");
      expect(container.textContent).not.toContain("vtmocanu");
    } finally {
      setDemoMode(false);
    }
  });

  it("falls back to the repo UUID when the repo is not in the owner's collection", async () => {
    mocked.listRepos.mockResolvedValue({ repos: [] });
    renderAt("/evals/eval-running");
    expect((await heading()).textContent).toBe("Evals / repo-uzi · Issue #4810");
  });

  it("sends a signed-out visitor to /login without reading the eval", async () => {
    signedIn(null);
    renderAt("/evals/eval-running");
    await screen.findByText("Login page");
    expect(screen.getByTestId("where").textContent).toBe("/login");
    expect(mocked.getEval).not.toHaveBeenCalled();
  });
});

describe("terminal eval evidence", () => {
  it("shows reviewer grades without holdout placeholders when the report has no holdout", async () => {
    const report = await evalsApi.getEvalReport("eval-completed");
    mocked.getEvalReport.mockResolvedValueOnce({
      ...report,
      trials: report.trials?.map(({ holdout: _holdout, model_verdict: _model, joined_verdict: _joined, ...trial }) => trial),
    });
    renderAt("/evals/eval-completed");
    await screen.findByRole("columnheader", { name: "Lead grade" });
    const table = within(screen.getByRole("region", { name: "Trial table" }));
    expect(table.getAllByText("Pass", { exact: true }).length).toBeGreaterThan(0);
    expect(table.queryByRole("columnheader", { name: "Holdout and joined verdict" })).toBeNull();
    expect(table.queryByText("Model verdict", { exact: true })).toBeNull();
  });

  it("shows owner evidence and fetches an expired patch only on demand", async () => {
    mocked.getEvalPatch.mockRejectedValueOnce(new ApiError(404, "not found"));
    renderAt("/evals/eval-completed");
    const table = await screen.findByRole("columnheader", { name: "Cross grade" });
    expect(table).toBeTruthy();
    expect(screen.getAllByRole("rowheader")).toHaveLength(4);
    expect(screen.getByText("Reviewers disagree")).toBeTruthy();
    expect(screen.getByText("Ungradable")).toBeTruthy();
    expect(screen.getByText("Active time includes any usage-limit waits.")).toBeTruthy();
    const publication = screen.getByRole("region", { name: "Publication evidence" });
    expect(within(publication).getByText(/optional browser tests.*app 15368/, { selector: "li" }).textContent).toContain("Ungraded");
    const card = screen.getByRole("heading", { name: "Candidate A" }).closest("li")!;
    expect(within(card).getByText("1 of 1")).toBeTruthy();
    expect(within(card).queryByText("All trials passed")).toBeNull();
    expect(screen.queryByRole("link", { name: /pull request|draft/i })).toBeNull();
    expect(mocked.getEvalPatch).not.toHaveBeenCalled();

    const patch = screen.getByRole("button", { name: "Download patch for trial A1" });
    const size = within(patch.closest("td")!).getByText(/bytes recorded/);
    const trial = (await evalsApi.getEvalReport("eval-completed")).trials?.[0];
    fireEvent.click(patch);
    await screen.findByText("Patch no longer available. The recorded size is retained.");
    expect(size.isConnected).toBe(true);
    expect(mocked.getEvalPatch).toHaveBeenCalledWith("eval-completed", trial?.id, expect.any(AbortSignal));
  });

  it("clears the settled report on an owner change and drops the former owner's outstanding read", async () => {
    const path = "/evals/eval-completed";
    const oldReport = await evalsApi.getEvalReport("eval-completed");
    const page = renderAt(path);
    await screen.findByRole("columnheader", { name: "Cross grade" });
    let finishRead!: (value: EvalReport) => void;
    mocked.getEvalReport.mockImplementationOnce(() => new Promise(resolve => { finishRead = resolve; }));
    fireEvent.click(screen.getByRole("button", { name: "Refresh report" }));
    const oldSignal = mocked.getEvalReport.mock.calls[1][1]!;
    expect(oldSignal.aborted).toBe(false);

    signedIn({ id: "other-owner" });
    mocked.getEval.mockRejectedValueOnce(new ApiError(404, "not found"));
    page.rerender(evalRoute(path));
    expect(oldSignal.aborted).toBe(true);
    expect(screen.queryByRole("columnheader", { name: "Cross grade" })).toBeNull();
    await act(async () => finishRead(oldReport));
    await screen.findByRole("heading", { name: "Eval unavailable" });
    expect(screen.queryByRole("columnheader", { name: "Cross grade" })).toBeNull();
  });

  it("keeps incomplete arm counts and distinguishes metered zero from missing and provider costs", async () => {
    const report = await evalsApi.getEvalReport("eval-completed");
    mocked.getEvalReport.mockResolvedValueOnce({
      ...report,
      admission_summary: {
        ...report.admission_summary,
        candidates: report.admission_summary.candidates?.map((candidate) =>
          candidate.label === "b" ? { ...candidate, provider_id: "provider-b" } : candidate),
      },
      trials: report.trials?.map((trial) =>
        trial.ordinal === 1 ? { ...trial, cost_status: "metered", cost_usd: 0 } : trial),
      candidate_counts: [
        { label: "a", passes: 0, denominator: 1, infrastructure_failures: 0, ungraded: 1, all_trials_passed: "no" },
        { label: "b", passes: 1, denominator: 1, infrastructure_failures: 1, all_trials_passed: "yes", timing_notice: "Duration includes the selected provider's response time." },
      ],
    });
    renderAt("/evals/eval-completed");
    await screen.findByRole("columnheader", { name: "Lead grade" });
    const row = (label: string) => within(screen.getByRole("rowheader", { name: new RegExp(label + "$") }).closest("tr")!);
    expect(row("A1").getByText("Trial cost").nextElementSibling?.textContent).toContain("$0.00");
    expect(row("A2").getByText("Trial cost").nextElementSibling?.textContent).toBe("Unavailable");
    expect(row("B1").getByText("Trial cost").nextElementSibling?.textContent).toContain("Unknown");
    expect(row("B1").getByText("Trial cost").nextElementSibling?.textContent).not.toContain("$0.00");
    const arm = (label: string) => within(screen.getByRole("heading", { name: "Candidate " + label }).closest("li")!);
    expect(arm("A").getByText("Failed").nextElementSibling?.textContent).toBe("1");
    expect(arm("A").getByText("Ungraded").nextElementSibling?.textContent).toBe("1");
    expect(arm("A").queryByText("All trials passed")).toBeNull();
    expect(arm("B").getByText(/response times depend on the provider endpoint/i)).toBeTruthy();
    expect(arm("B").getByText("All counted trials passed").nextElementSibling?.textContent).toBe("Yes");
  });

  it("downloads the returned Blob using a temporary URL", async () => {
    const blob = new Blob(["patch"]);
    mocked.getEvalPatch.mockResolvedValueOnce(blob);
    const createObjectURL = vi.fn(() => "blob:eval-test");
    const revokeObjectURL = vi.fn();
    vi.stubGlobal("URL", class extends URL {
      static createObjectURL = createObjectURL;
      static revokeObjectURL = revokeObjectURL;
    });
    let filename: string | undefined;
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      filename = this.download;
    });
    try {
      renderAt("/evals/eval-completed");
      fireEvent.click(await screen.findByRole("button", { name: "Download patch for trial A1" }));
      await waitFor(() => expect(revokeObjectURL).toHaveBeenCalledWith("blob:eval-test"));
      expect(createObjectURL).toHaveBeenCalledWith(blob);
      expect(filename).toBe("trial-A1.patch");
    } finally {
      click.mockRestore();
      vi.unstubAllGlobals();
    }
  });

  it.each(["success", "refusal", "conflict"] as const)("queues a fresh report after cleanup %s", async (outcome) => {
    const original = await evalsApi.getEvalReport("eval-completed");
    const identity = original.publications?.find((p) => p.rename_cleanup)?.rename_cleanup;
    let finishRead: (report: EvalReport) => void = () => {};
    mocked.getEvalReport.mockResolvedValueOnce(original).mockImplementationOnce(() => new Promise((resolve) => {
      finishRead = resolve;
    }));
    if (outcome === "refusal") {
      mocked.verifyEvalPublicationCleanup.mockRejectedValueOnce(new ApiError(
        409, "eval publication cleanup could not be verified. Keep the forge connection and investigate the publication ID and ref with your forge administrator or support before retrying.",
      ));
      // The rename-cleanup trial has no draft CI. The fresh report can still
      // carry a newer CI snapshot for another trial while the ref stays held.
      mocked.getEvalReport.mockResolvedValueOnce({
        ...original,
        publications: original.publications?.map((publication) => {
          const ci = publication.ci_on_live_target;
          if (!ci) return publication;
          return {
            ...publication,
            ci_on_live_target: {
              ...ci,
              checks: ci.checks.map(({ check_run_id: _id, ...check }) => ({ ...check, status: "ungraded" })),
            },
          };
        }),
      });
    }
    if (outcome === "conflict") mocked.verifyEvalPublicationCleanup.mockRejectedValueOnce(new ApiError(
      409, "eval publication changed during cleanup verification. Retry verification.",
    ));

    renderAt("/evals/eval-completed");
    const verify = await screen.findByRole("button", { name: "Verify cleanup for trial A2" });
    expect(identity).toBeDefined();
    for (const value of Object.values(identity!)) expect(screen.getAllByText(value).length).toBeGreaterThan(0);
    fireEvent.click(screen.getByRole("button", { name: "Refresh report" }));
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(2);
    // Flush the cleanup response and its focus effect while the earlier report read is held.
    await act(async () => { fireEvent.click(verify); });
    const expectedNotice = {
      success: /Cleanup verified\. Publication slot released\./,
      refusal: /Cleanup could not be verified/,
      conflict: /Publication changed during verification. Review the refreshed report and retry./,
    };
    const notice = screen.getByText(expectedNotice[outcome]);
    expect(document.activeElement).toBe(notice);
    expect(mocked.verifyEvalPublicationCleanup).toHaveBeenCalledWith(identity?.publication_id, expect.any(AbortSignal));
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(2);
    const ciCheck = () => within(screen.getByRole("region", { name: "Publication evidence" }))
      .getByText(/^build \(app 15368\)/, { selector: "li" });
    if (outcome === "refusal") expect(ciCheck().textContent).toContain("Passed");

    await act(async () => finishRead(original));
    await waitFor(() => expect(mocked.getEvalReport).toHaveBeenCalledTimes(3));
    if (outcome === "success") {
      await screen.findByText("A2 · Released");
      expect(screen.queryByRole("button", { name: "Verify cleanup for trial A2" })).toBeNull();
    } else {
      expect(screen.getByRole("button", { name: "Verify cleanup for trial A2" })).toBeTruthy();
      if (outcome === "refusal") await waitFor(() => expect(ciCheck().textContent).toContain("Ungraded"));
    }
    expect(screen.getByText(expectedNotice[outcome])).toBe(notice);
    expect(document.activeElement).toBe(notice);
  });
});

it("polls explicit publication retries, in-progress stages, and published pending CI, then settles", async () => {
  const original = await evalsApi.getEvalReport("eval-completed");
  const [published, manual] = original.publications!;
  const ci = published.ci_on_live_target!;
  // Older payloads predate publication_reservation_pending; drop the key so the retry reason alone drives polling.
  const legacyRetry = (reason: string): EvalReport => {
    const report: EvalReport = { ...original, publications: [], publication_reason: reason };
    delete report.publication_reservation_pending;
    return report;
  };
  const stage = (value: string): EvalReport => ({ ...original, publications: [{ trial_id: published.trial_id, stage: value }, manual] });
  const sequence: EvalReport[] = [
    legacyRetry("repository_capacity"),
    legacyRetry("artifact_changed"),
    ...["reserved", "ref_pending", "ref_created", "draft_pending", "cleanup_pending"].map(stage),
    { ...original, publications: [{ ...published, ci_on_live_target: { ...ci, checks: [{ ...ci.checks[0], status: "pending" }] } }, manual] },
    {
      ...original,
      trials: original.trials?.map((t, i) => i === 0 ? { ...t, holdout: { verdict: "pending" } } : t),
    },
  ];
  for (const report of sequence) mocked.getEvalReport.mockResolvedValueOnce(report);
  vi.useFakeTimers();
  renderAt("/evals/eval-completed");
  await act(async () => {});
  expect(mocked.getEvalReport).toHaveBeenCalledTimes(1);
  for (let i = 1; i < sequence.length; i++) {
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(i + 1);
  }
  expect(screen.getByText("A2 · Manual cleanup")).toBeTruthy();
  const holdout = within(screen.getByRole("rowheader", { name: /A1$/ }).closest("tr")!).getByText("Holdout");
  expect(holdout.parentElement?.textContent).toContain("Unavailable");
  await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
  expect(mocked.getEvalReport).toHaveBeenCalledTimes(sequence.length);
  expect(mocked.getEval).toHaveBeenCalledTimes(1);
});

describe("report polling after the eval stops", () => {
  // Serves each report in turn on the 5s poll cadence, then proves polling stopped after the last one.
  async function expectPollsThenSettles(sequence: EvalReport[]) {
    for (const report of sequence) mocked.getEvalReport.mockResolvedValueOnce(report);
    vi.useFakeTimers();
    renderAt("/evals/eval-completed");
    await act(async () => {});
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(1);
    for (let i = 1; i < sequence.length; i++) {
      await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
      expect(mocked.getEvalReport).toHaveBeenCalledTimes(i + 1);
    }
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(mocked.getEvalReport).toHaveBeenCalledTimes(sequence.length);
  }

  async function fixture() {
    const original = await evalsApi.getEvalReport("eval-completed");
    const [published, manual] = original.publications!;
    const ci = published.ci_on_live_target!;
    const withCheck = (patch: Record<string, unknown>): EvalReport => ({
      ...original,
      publications: [{ ...published, ci_on_live_target: { ...ci, checks: [{ ...ci.checks[0], ...patch }, ci.checks[1]] } }, manual],
    });
    const withStage = (stage: string): EvalReport => ({ ...original, publications: [{ trial_id: published.trial_id, stage }, manual] });
    return { original, published, manual, withCheck, withStage };
  }

  it("keeps polling a stopped paired eval until its running peer is cancelled", async () => {
    const { original } = await fixture();
    const stopped: EvalReport = {
      ...original,
      status: "failed",
      admission_summary: { ...original.admission_summary, paired: true },
      publications: [],
      publication_reason: "authority_revoked",
    };
    const withPeer = (status: "running" | "cancelled"): EvalReport => ({
      ...stopped,
      trials: stopped.trials!.map((trial) =>
        trial.candidate === "a" && trial.ordinal === 1 ? { ...trial, status } : trial,
      ),
    });
    await expectPollsThenSettles([withPeer("running"), withPeer("cancelled")]);
    const peer = screen.getByRole("rowheader", { name: /A1$/ }).closest("tr")!;
    expect(within(peer).getByText("Cancelled")).toBeTruthy();
  });

  it("polls while a publication reservation is pending, then settles when it clears", async () => {
    const { original } = await fixture();
    await expectPollsThenSettles([
      { ...original, publications: [], publication_reservation_pending: true },
      { ...original, publications: [], publication_reservation_pending: true },
      { ...original, publications: [], publication_reservation_pending: false },
    ]);
  });

  it("keeps polling as a pending reservation becomes a reserved publication, then settles once CI is observed", async () => {
    const { original, published, manual, withStage } = await fixture();
    const reservationGone: EvalReport = { ...withStage("reserved") };
    delete reservationGone.publication_reservation_pending;
    const ci = published.ci_on_live_target!;
    const settled: EvalReport = {
      ...original,
      publications: [{ ...published, stage: "published", ci_on_live_target: { ...ci, checks: [{ ...ci.checks[0], status: "passed" }, ci.checks[1]] } }, manual],
    };
    delete settled.publication_reservation_pending;
    delete settled.publications![0].ci_on_live_target!.checks[0].awaiting_observation;
    const awaiting: EvalReport = {
      ...original,
      publications: [{ ...published, stage: "published", ci_on_live_target: { ...ci, checks: [{ ...ci.checks[0], status: "ungraded", awaiting_observation: true }, ci.checks[1]] } }, manual],
    };
    delete awaiting.publication_reservation_pending;
    await expectPollsThenSettles([
      { ...original, publications: [], publication_reservation_pending: true },
      reservationGone,
      awaiting,
      settled,
    ]);
  });

  it("polls while a published check awaits observation, then settles when it clears", async () => {
    const { original, withCheck } = await fixture();
    await expectPollsThenSettles([
      withCheck({ status: "ungraded", awaiting_observation: true }),
      withCheck({ status: "ungraded", awaiting_observation: true }),
      original,
    ]);
  });

  it("stops polling when a pending reservation resolves to a terminal report with the field absent", async () => {
    const { original } = await fixture();
    const terminal: EvalReport = { ...original, publications: [], publication_reason: "no_publishable_trials" };
    delete terminal.publication_reservation_pending;
    await expectPollsThenSettles([
      { ...original, publications: [], publication_reservation_pending: true },
      terminal,
    ]);
  });

  it("stops polling when an awaited check stays ungraded and the field disappears", async () => {
    const { original, withCheck } = await fixture();
    const later = withCheck({ status: "ungraded" });
    delete later.publications![0].ci_on_live_target!.checks[0].awaiting_observation;
    expect(original.publications![0].ci_on_live_target!.checks[0].status).toBe("passed");
    await expectPollsThenSettles([withCheck({ status: "ungraded", awaiting_observation: true }), later]);
  });

  it("keeps polling explicit retry reasons on older payloads without the reservation field", async () => {
    const { original } = await fixture();
    const legacy = (reason: string): EvalReport => {
      const report: EvalReport = { ...original, publications: [], publication_reason: reason };
      delete report.publication_reservation_pending;
      return report;
    };
    await expectPollsThenSettles([legacy("repository_capacity"), legacy("artifact_changed"), original]);
  });

  it("settles at once for a local-only report that carries neither field", async () => {
    const { original } = await fixture();
    const local: EvalReport = { ...original, publications: [], publication_reason: undefined };
    delete local.publication_reservation_pending;
    await expectPollsThenSettles([local]);
  });

  describe("authority_revoked", () => {
    const revoked = { publication_reason: "authority_revoked" };

    it("settles at once on a published pending check", async () => {
      const { withCheck } = await fixture();
      await expectPollsThenSettles([{ ...withCheck({ status: "pending" }), ...revoked }]);
    });

    it("settles at once on a stale pending reservation", async () => {
      const { original } = await fixture();
      await expectPollsThenSettles([{ ...original, publications: [], publication_reservation_pending: true, ...revoked }]);
    });

    it("settles at once on a stale awaiting-observation check", async () => {
      const { withCheck } = await fixture();
      await expectPollsThenSettles([{ ...withCheck({ status: "ungraded", awaiting_observation: true }), ...revoked }]);
    });

    it("polls a reserved row until it is released, then settles", async () => {
      const { withStage } = await fixture();
      await expectPollsThenSettles([
        { ...withStage("reserved"), ...revoked },
        { ...withStage("reserved"), ...revoked },
        { ...withStage("released"), ...revoked },
      ]);
    });

    it("polls a cleanup_pending row until its stage ends, then settles", async () => {
      const { withStage } = await fixture();
      await expectPollsThenSettles([
        { ...withStage("cleanup_pending"), ...revoked },
        { ...withStage("released"), ...revoked },
      ]);
    });
  });
});
