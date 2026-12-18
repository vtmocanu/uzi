// @vitest-environment jsdom
//
// The owner's extend of a running eval's trial time limit (issue #5142) on the eval detail page,
// against the in-memory eval server (mocks/mockApi/evals.ts), which keeps the real API's refusal
// order, idempotency and view fields. The page's api methods are spies that delegate to it, so a
// test can count the requests the page sends and the idempotency key each one carried.
//
// Copy is written out here rather than read back from lib/evalReasons.ts, so a wording change has to
// be made on purpose in both places.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { EvalView } from "./EvalView";
import { ProtectedRoute } from "../components/RouteGuards";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import type { EvalView as EvalViewData } from "../lib/apiTypes";
import { useAuth, useOptionalAuth } from "../auth/AuthContext";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: {
    getEval: vi.fn(), getEvalReport: vi.fn(), getEvalPatch: vi.fn(), verifyEvalPublicationCleanup: vi.fn(),
    cancelEval: vi.fn(), deleteEval: vi.fn(), listRepos: vi.fn(), getEvalHoldout: vi.fn(), extendEval: vi.fn(),
  },
}));

vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn(), useOptionalAuth: vi.fn() }));

const mocked = vi.mocked(api);
const REPOS = [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[];
const EVAL = "eval-running";
const STORAGE_KEY = `uzi.evalExtendPending.owner.${EVAL}`;

function signedIn(user: { id: string } | null = { id: "owner" }) {
  const session = { user, loading: false, serverUnreachable: false } as ReturnType<typeof useAuth>;
  vi.mocked(useAuth).mockReturnValue(session);
  vi.mocked(useOptionalAuth).mockReturnValue(session);
}

function renderAt(path = `/evals/${EVAL}`) {
  return render(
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
    </MemoryRouter>,
  );
}

const heading = () => screen.findByRole("heading", { level: 1, name: (name) => name !== "Eval" });
const dialog = () => screen.getByRole("dialog", { name: "Extend the trial time limit" });
const extendButtons = () => screen.getAllByRole("button", { name: "Extend time limit…" });
const trialTable = () => within(screen.getByRole("region", { name: "Trial table" })).getByRole("table");
const limitsCard = () => within(screen.getByRole("region", { name: "Limits and spend" }));
const fact = (label: string) => screen.getByText(label, { selector: "dt" }).nextElementSibling?.textContent;
const stored = () => window.sessionStorage.getItem(STORAGE_KEY);
const sentBodies = () => mocked.extendEval.mock.calls.map(([, body]) => body);
const RETRY = "Retry (sends the same request; it will not extend twice)";
const RETRY_LINE = "Retry sends the same request, so it will not extend twice.";

/** Opens the dialog from the header, picks a duration and sends it. */
async function send(duration = "1 hour") {
  fireEvent.click(extendButtons()[0]);
  fireEvent.click(within(dialog()).getByRole("radio", { name: duration }));
  fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
}

const alertText = () => within(dialog()).findByRole("alert").then((el) => el.textContent);

interface Deferred {
  promise: Promise<void>;
  resolve: () => void;
  reject: (err: unknown) => void;
}

function deferred(): Deferred {
  let resolve!: () => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<void>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const ledger = async () => (await evalsApi.getEval(EVAL)).wall_extensions;

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("fixtures");
  window.sessionStorage.clear();
  signedIn();
  mocked.getEval.mockImplementation(evalsApi.getEval);
  mocked.getEvalReport.mockImplementation(evalsApi.getEvalReport);
  mocked.getEvalPatch.mockImplementation(evalsApi.getEvalPatch);
  mocked.verifyEvalPublicationCleanup.mockImplementation(evalsApi.verifyEvalPublicationCleanup);
  mocked.cancelEval.mockImplementation(evalsApi.cancelEval);
  mocked.deleteEval.mockImplementation(evalsApi.deleteEval);
  mocked.listRepos.mockResolvedValue({ repos: REPOS });
  mocked.getEvalHoldout.mockImplementation(evalsApi.getEvalHoldout);
  mocked.extendEval.mockImplementation(evalsApi.extendEval);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe("the extend action", () => {
  it("is offered while the eval runs and in no other state", async () => {
    renderAt();
    await heading();
    expect(extendButtons()).toHaveLength(1);
    cleanup();
    renderAt("/evals/eval-completed");
    await heading();
    expect(screen.getByRole("button", { name: "Delete eval" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Extend time limit…" })).toBeNull();
    cleanup();
    renderAt("/evals/eval-cancelled");
    await heading();
    expect(screen.queryByRole("button", { name: "Extend time limit…" })).toBeNull();
  });

  it("opens a labelled dialog that offers 1, 2 and 4 hours and a custom duration, with 1 hour chosen", async () => {
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    const d = dialog();
    expect(d.getAttribute("aria-modal")).toBe("true");
    expect(within(d).getAllByRole("radio").map((r) => (r as HTMLInputElement).checked)).toEqual([true, false, false, false]);
    for (const name of ["1 hour", "2 hours", "4 hours", "Custom"]) expect(within(d).getByRole("radio", { name })).toBeTruthy();
    expect(within(d).getByText("Add time to each trial")).toBeTruthy();
    expect(within(d).getByText(/Each trial's limit is now/).textContent).toBe("Each trial's limit is now 1 hour.");
    expect(within(d).getByText(/The new limit is/).textContent).toBe("The new limit is 2 hours per trial.");
    expect(within(d).getByRole("button", { name: "Extend time limit" })).toBeTruthy();
    expect(mocked.extendEval).not.toHaveBeenCalled();
    fireEvent.click(within(d).getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(mocked.extendEval).not.toHaveBeenCalled();
  });

  it("previews the new limit for each preset", async () => {
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    fireEvent.click(within(dialog()).getByRole("radio", { name: "4 hours" }));
    expect(within(dialog()).getByText(/The new limit is/).textContent).toBe("The new limit is 5 hours per trial.");
    fireEvent.click(within(dialog()).getByRole("radio", { name: "2 hours" }));
    expect(within(dialog()).getByText(/The new limit is/).textContent).toBe("The new limit is 3 hours per trial.");
  });

  it("accepts a custom duration of 1 minute or more and refuses anything else, sending nothing", async () => {
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    const input = within(dialog()).getByLabelText("Custom duration (minutes)") as HTMLInputElement;
    // The field is read-only territory until Custom is chosen.
    expect(input.disabled).toBe(true);
    fireEvent.click(within(dialog()).getByRole("radio", { name: "Custom" }));
    expect(input.disabled).toBe(false);
    const submit = () => within(dialog()).getByRole("button", { name: "Extend time limit" }) as HTMLButtonElement;
    // Nothing typed yet: no error, but nothing to send either.
    expect(submit().disabled).toBe(true);
    expect(within(dialog()).queryByText("Enter a whole number of minutes, 1 or more.")).toBeNull();
    for (const bad of ["0", "00", "1.5", "-5", "90m", "1 h", "abc", "99999999999"]) {
      fireEvent.change(input, { target: { value: bad } });
      expect(within(dialog()).getByText("Enter a whole number of minutes, 1 or more.")).toBeTruthy();
      expect(input.getAttribute("aria-invalid")).toBe("true");
      expect(submit().disabled).toBe(true);
    }
    expect(mocked.extendEval).not.toHaveBeenCalled();
    fireEvent.change(input, { target: { value: "1" } });
    expect(within(dialog()).queryByText("Enter a whole number of minutes, 1 or more.")).toBeNull();
    expect(input.getAttribute("aria-invalid")).toBeNull();
    expect(submit().disabled).toBe(false);
    expect(within(dialog()).getByText(/The new limit is/).textContent).toBe("The new limit is 1 hour 1 minute per trial.");
    fireEvent.change(input, { target: { value: " 90 " } });
    expect(within(dialog()).getByText(/The new limit is/).textContent).toBe("The new limit is 2 hours 30 minutes per trial.");
    fireEvent.click(submit());
    await screen.findByText("Time limit extended by 1 hour 30 minutes. Trials now run up to 2 hours 30 minutes.");
    expect(sentBodies()).toEqual([{ seconds: 5400, idempotency_key: expect.any(String) }]);
  });

  it("sends the chosen preset once, applies the answer at once and clears the stored request", async () => {
    renderAt();
    await heading();
    await send("2 hours");
    await screen.findByText("Time limit extended by 2 hours. Trials now run up to 3 hours.");
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
    expect(mocked.extendEval).toHaveBeenCalledWith(EVAL, { seconds: 7200, idempotency_key: expect.any(String) });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(stored()).toBeNull();
    // The response is on screen without waiting for the next poll: one read at load, none since.
    expect(mocked.getEval).toHaveBeenCalledTimes(1);
    expect(within(trialTable()).getByText("Limit 3 hours")).toBeTruthy();
    expect(within(trialTable()).getByText("Extension sent. Waiting for the worker to confirm it.")).toBeTruthy();
    expect(fact("Trial wall time")).toBe("1 hour");
    expect(fact("Current trial wall time")).toBe("3 hours");
    expect(fact("Extensions")).toContain("Added 2 hours, limit then 3 hours");
    expect(limitsCard().getByText(/Waiting for the workers to confirm it\./)).toBeTruthy();
  });

  it("lists every extension, oldest first, and extends again from the new limit", async () => {
    renderAt();
    await heading();
    await send("1 hour");
    await screen.findByText("Time limit extended by 1 hour. Trials now run up to 2 hours.");
    await send("4 hours");
    await screen.findByText("Time limit extended by 4 hours. Trials now run up to 6 hours.");
    const items = within(screen.getByRole("region", { name: "Limits and spend" })).getAllByRole("listitem");
    expect(items.map((li) => li.querySelector("span")?.textContent)).toEqual([
      "Added 1 hour, limit then 2 hours",
      "Added 4 hours, limit then 6 hours",
    ]);
    // A new request each time: two keys.
    const keys = sentBodies().map((b) => b.idempotency_key);
    expect(new Set(keys).size).toBe(2);
    expect(fact("Current trial wall time")).toBe("6 hours");
  });
});

describe("time used and delivery", () => {
  it("shows how much of its time limit a running trial has used, and only a running trial", async () => {
    renderAt();
    await heading();
    const table = trialTable();
    expect(within(table).getByText("33% of its time limit used")).toBeTruthy();
    expect(within(table).getByText("Limit 1 hour")).toBeTruthy();
    expect(within(table).queryByText("Near limit")).toBeNull();
    // Three trials have not started and say nothing about a limit.
    expect(within(table).getAllByText(/time limit used/)).toHaveLength(1);
    // No extension was asked for, so no delivery text and no ledger.
    expect(within(table).queryByText(/Extension/)).toBeNull();
    expect(screen.queryByText("Extensions", { selector: "dt" })).toBeNull();
    expect(screen.queryByText("Current trial wall time", { selector: "dt" })).toBeNull();
  });

  it("follows the delivery of an extension from pending to applied on the poll", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    await send();
    await screen.findByText("Extension sent. Waiting for the worker to confirm it.");
    ctl.settleExtensionDeliveries(EVAL, "applied");
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    await within(trialTable()).findByText("Extension applied by the worker.");
    expect(within(trialTable()).queryByText("Extension sent. Waiting for the worker to confirm it.")).toBeNull();
    expect(limitsCard().getByText(/Applied\./)).toBeTruthy();
    // 1200 s of the new 7200 s limit.
    expect(within(trialTable()).getByText("16% of its time limit used")).toBeTruthy();
    expect(within(trialTable()).getByText("Limit 2 hours")).toBeTruthy();
  });

  it("says plainly when a worker did not apply an extension", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    await send();
    await screen.findByText("Extension sent. Waiting for the worker to confirm it.");
    ctl.settleExtensionDeliveries(EVAL, "failed");
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    await within(trialTable()).findByText("The worker did not apply the extension. This trial may stop at its earlier limit.");
    // The ledger only knows the extension was not confirmed: the server also marks it failed when a
    // delivery can no longer be acknowledged, so it must not say a worker refused it.
    expect(limitsCard().getByText(/Not confirmed by every worker\./)).toBeTruthy();
    expect(limitsCard().queryByText(/Not applied by every worker/)).toBeNull();
  });

  it("shows a delivery state it does not know as itself, never as nothing, and tolerates a server without the fields", async () => {
    const base = structuredClone(await evalsApi.getEval(EVAL));
    const odd = structuredClone(base);
    (odd.trials![0].time_limit as unknown as Record<string, unknown>).extension_delivery = "queued";
    odd.wall_extensions = [
      { id: "x1", seconds: 3600, created_at: "2026-07-01T10:00:00Z", wall_seconds_after: 7200, delivery: "queued" as never },
    ];
    mocked.getEval.mockResolvedValue(odd);
    renderAt();
    await heading();
    expect(within(trialTable()).getByText("Extension queued.")).toBeTruthy();
    expect(limitsCard().getByText(/Delivery queued\./)).toBeTruthy();
    cleanup();

    const old = structuredClone(base) as Partial<EvalViewData>;
    delete old.effective_trial_wall_seconds;
    delete old.near_limit_percent;
    old.wall_extensions = null;
    mocked.getEval.mockResolvedValue(old as EvalViewData);
    renderAt();
    await heading();
    expect(fact("Trial wall time")).toBe("1 hour");
    expect(screen.queryByText("Extensions", { selector: "dt" })).toBeNull();
    expect(screen.queryByTestId("near-limit-notice")).toBeNull();
  });
});

describe("the near-limit notice", () => {
  it("is absent below the threshold, appears once the trial is near its limit and offers Extend beside it", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    expect(screen.queryByTestId("near-limit-notice")).toBeNull();
    ctl.setTrialWallElapsed(EVAL, "a", 1, 3060);
    await act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
    const notice = await screen.findByTestId("near-limit-notice");
    const status = within(notice).getByRole("status");
    expect(status.textContent).toBe("Trial A1 has used 85% of its time limit. A trial that reaches its limit stops and fails.");
    expect(status.getAttribute("aria-live")).toBe("polite");
    expect(within(trialTable()).getByText("85% of its time limit used")).toBeTruthy();
    expect(within(trialTable()).getByText("Near limit")).toBeTruthy();
    // The warning's own button opens the same dialog as the header's.
    expect(extendButtons()).toHaveLength(2);
    fireEvent.click(within(notice).getByRole("button", { name: "Extend time limit…" }));
    expect(dialog()).toBeTruthy();
  });

  it("goes away once the limit is extended past the warning", async () => {
    ctl.setTrialWallElapsed(EVAL, "a", 1, 3060);
    renderAt();
    await heading();
    const notice = await screen.findByTestId("near-limit-notice");
    fireEvent.click(within(notice).getByRole("button", { name: "Extend time limit…" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
    await screen.findByText("Time limit extended by 1 hour. Trials now run up to 2 hours.");
    expect(screen.queryByTestId("near-limit-notice")).toBeNull();
    expect(within(trialTable()).getByText("42% of its time limit used")).toBeTruthy();
    expect(within(trialTable()).queryByText("Near limit")).toBeNull();
  });

  it("is never shown while the server's threshold is 0, however much of the limit is used", async () => {
    ctl.setNearLimitPercent(0);
    ctl.setTrialWallElapsed(EVAL, "a", 1, 3500);
    renderAt();
    await heading();
    expect(within(trialTable()).getByText("97% of its time limit used")).toBeTruthy();
    expect(screen.queryByTestId("near-limit-notice")).toBeNull();
    expect(within(trialTable()).queryByText("Near limit")).toBeNull();
    expect(screen.queryByText(/stops and fails/)).toBeNull();
  });

  it("names every trial that is near its limit when a paired round runs", async () => {
    const view = structuredClone(await evalsApi.getEval(EVAL));
    const [a1, b1] = [view.trials![0], view.trials![1]];
    Object.assign(b1, { status: "running", run_id: a1.run_id, time_limit: { ...a1.time_limit! } });
    for (const t of [a1, b1]) Object.assign(t.time_limit!, { used_percent: 90, near_limit: true });
    a1.time_limit!.used_percent = 95;
    mocked.getEval.mockResolvedValue(view);
    renderAt();
    await heading();
    const status = within(await screen.findByTestId("near-limit-notice")).getByRole("status");
    expect(status.textContent).toBe(
      "Trials A1 and B1 are near their time limit; the highest has used 95%. A trial that reaches its limit stops and fails.",
    );
  });
});

describe("a refused extend", () => {
  // The server's refusal order and fields are the mock's; each row sets the world that draws it and
  // names the copy the owner reads, including the limit and the room the server reports.
  const cases: [string, () => void, string][] = [
    [
      "eval_extend_disabled",
      () => ctl.setWallExtendEnabled(false),
      "Extending a trial's time limit is turned off on this instance. Ask an administrator to turn it on, or let the trials finish within their current limit.",
    ],
    [
      "eval_extend_wall_exceeded",
      () => ctl.failTrialAtWall(EVAL, "a", 1),
      "A trial already failed at its time limit, so the limit can no longer be extended. Let the eval finish or cancel it. A new eval can start with a longer trial time limit.",
    ],
    [
      "eval_extend_deadline_passed",
      () => ctl.setTrialWallElapsed(EVAL, "a", 1, 3600),
      "A running trial is already past its time limit, so the limit can no longer be extended. The trial stops on its own. A new eval can start with a longer trial time limit.",
    ],
    [
      "eval_extend_worker_unsupported",
      () => ctl.setExtendWorkersSupported(false),
      "A worker running a trial cannot extend its time limit. Wait for the trial to finish on a worker that can, or cancel the eval.",
    ],
    [
      "eval_extend_cap_disabled",
      () => ctl.setExtendCapSeconds(0),
      "Extending a trial's time limit is turned off: one extension may add no time. Ask an administrator to raise the extension limit above zero.",
    ],
    [
      "eval_extend_over_cap",
      () => ctl.setExtendCapSeconds(1800),
      "That is more than one extension may add, 30 minutes. Choose 30 minutes or less.",
    ],
    [
      "eval_extend_over_ceiling (room left)",
      () => ctl.setWallCeilingSeconds(5400),
      "That would take the time limit over the instance's maximum of 1 hour 30 minutes. At most 30 minutes more fits.",
    ],
    [
      "eval_extend_over_ceiling (no room)",
      () => ctl.setWallCeilingSeconds(3600),
      "That would take the time limit over the instance's maximum of 1 hour. The limit is already at the maximum.",
    ],
    [
      "eval_extend_over_timer_limit",
      () => {
        ctl.setExtendCapSeconds(3_000_000);
        ctl.setWallCeilingSeconds(3_000_000);
      },
      "That would take the time limit over the longest a worker can time, 576 hours. At most 575 hours more fits.",
    ],
  ];

  it.each(cases)("says why for %s, keeps the dialog open and remembers nothing", async (reason, arrange, copy) => {
    arrange();
    renderAt();
    await heading();
    const timer = reason === "eval_extend_over_timer_limit";
    fireEvent.click(extendButtons()[0]);
    if (timer) {
      fireEvent.click(within(dialog()).getByRole("radio", { name: "Custom" }));
      fireEvent.change(within(dialog()).getByLabelText("Custom duration (minutes)"), { target: { value: "35000" } });
    }
    fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
    expect(await alertText()).toBe(copy);
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
    expect(stored()).toBeNull();
    // A definite answer: the picker is back (no retry on offer), ready for another duration.
    expect(within(dialog()).queryByRole("button", { name: RETRY })).toBeNull();
    expect((within(dialog()).getByRole("button", { name: "Extend time limit" }) as HTMLButtonElement).disabled).toBe(false);
    expect(await ledger()).toEqual([]);
  });

  it("closes the dialog and shows the eval's status when it is no longer running", async () => {
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    // Another client cancels while the dialog is open.
    await evalsApi.cancelEval(EVAL);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
    await screen.findByText("The eval is no longer running, so its trials cannot be extended. Its current status is shown below.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(stored()).toBeNull();
    await waitFor(() => expect(screen.getAllByText("Cancelled").length).toBeGreaterThan(0));
    expect(screen.queryByRole("button", { name: "Extend time limit…" })).toBeNull();
  });

  it("reads a reused idempotency key as already used for another duration, and forgets the request", async () => {
    mocked.extendEval.mockRejectedValueOnce(
      new ApiError(409, "idempotency key was already used for a different request", {
        error: "idempotency key was already used for a different request",
        reason: "eval_idempotency_conflict",
      }),
    );
    renderAt();
    await heading();
    await send();
    expect(await alertText()).toBe("That request was already used for a different duration. Choose a duration and start a new extend.");
    expect(stored()).toBeNull();
  });

  it("reads a request the server found malformed as an answer: says so and forgets the request", async () => {
    const detail = "invalid_eval_request: seconds must be from 60 to 2147483647";
    mocked.extendEval.mockRejectedValueOnce(new ApiError(400, detail, { error: detail, reason: "invalid_eval_request" }));
    renderAt();
    await heading();
    await send();
    expect(await alertText()).toBe(
      "The eval request was not accepted: seconds must be from 60 to 2147483647. Review the form, then try again.",
    );
    // Definite: nothing is remembered, no retry is on offer, and another duration can be sent.
    expect(stored()).toBeNull();
    expect(within(dialog()).queryByRole("button", { name: RETRY })).toBeNull();
    expect((within(dialog()).getByRole("button", { name: "Extend time limit" }) as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
  });

  it("opens again without the refusal an earlier opening drew", async () => {
    ctl.setWallExtendEnabled(false);
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
    expect(await alertText()).toContain("Extending a trial's time limit is turned off on this instance.");
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    // Nothing has been sent since, so nothing is refused.
    fireEvent.click(extendButtons()[0]);
    expect(within(dialog()).queryByRole("alert")).toBeNull();
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
  });

  it("treats a 404 as an answer: nothing is left to retry", async () => {
    mocked.extendEval.mockRejectedValueOnce(
      new ApiError(404, "eval not found", { error: "eval not found", reason: "eval_resource_not_found" }),
    );
    renderAt();
    await heading();
    await send();
    await screen.findByText("This eval is not available. Check the link, or go back to the eval list.");
    expect(stored()).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});

describe("a request that got no clear answer", () => {
  it("keeps the request, retries it with the same key through every ambiguous failure and never extends twice", async () => {
    // The first answer is lost after the server recorded the request; the retry then finds the eval
    // busy, then the session gone; the last retry replays it.
    ctl.queueExtendFaults("network_after_record", "contended", "unauthorized");
    renderAt();
    await heading();
    await send("1 hour");
    expect(await alertText()).toBe(`The request did not get an answer. Check your connection. ${RETRY_LINE}`);
    const key = mocked.extendEval.mock.calls[0][1].idempotency_key;
    expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });
    expect(await ledger()).toHaveLength(1);
    expect(within(dialog()).getByText(/did not get a clear answer/).textContent).toContain("1 hour");
    // While the eval runs, the paragraph that explains Retry once it has stopped is not rendered, so Retry
    // describes itself with nothing: an aria-describedby here would name an element that does not exist.
    expect(within(dialog()).getByRole("button", { name: RETRY }).getAttribute("aria-describedby")).toBeNull();

    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await waitFor(() =>
      expect(within(dialog()).getByRole("alert").textContent).toBe(
        `The eval is busy, so the server could not tell whether this request was recorded. ${RETRY_LINE}`,
      ),
    );
    expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });

    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await waitFor(() =>
      expect(within(dialog()).getByRole("alert").textContent).toBe(
        `Your session ended before the request got an answer. Sign in again. ${RETRY_LINE}`,
      ),
    );
    expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });

    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await screen.findByText("Time limit extended by 1 hour. Trials now run up to 2 hours.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(stored()).toBeNull();
    // Four requests, one key, one extension on the server.
    expect(sentBodies()).toEqual(Array(4).fill({ seconds: 3600, idempotency_key: key }));
    expect(await ledger()).toHaveLength(1);
    expect(fact("Extensions")).toContain("Added 1 hour, limit then 2 hours");
  });

  it("offers the same retry after the dialog is closed and after a reload", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    await send();
    await alertText();
    const key = mocked.extendEval.mock.calls[0][1].idempotency_key;
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    const notice = screen.getByTestId("pending-extend-notice");
    expect(within(notice).getByRole("status").textContent).toBe(
      "A request to extend the time limit by 1 hour did not get a clear answer. It may have been recorded.",
    );

    // A reload: a new page reads the request back from sessionStorage.
    cleanup();
    renderAt();
    await heading();
    fireEvent.click(within(screen.getByTestId("pending-extend-notice")).getByRole("button", { name: "Review the request" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await screen.findByText("Time limit extended by 1 hour. Trials now run up to 2 hours.");
    expect(mocked.extendEval).toHaveBeenCalledTimes(2);
    expect(sentBodies()).toEqual([
      { seconds: 3600, idempotency_key: key },
      { seconds: 3600, idempotency_key: key },
    ]);
    expect(await ledger()).toHaveLength(1);
    expect(stored()).toBeNull();
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
  });

  it.each([
    ["a success", (first: Deferred) => first.resolve()],
    ["a definite refusal", (first: Deferred) =>
      first.reject(new ApiError(409, "text", { error: "text", reason: "eval_extend_over_cap" }))],
  ])("is not erased by %s that arrives late for an earlier request", async (_name, answerFirst) => {
    // Request A goes out and its page is left before the answer.
    const first = deferred();
    mocked.extendEval.mockImplementationOnce(async (id, body) => {
      await first.promise;
      return evalsApi.extendEval(id, body);
    });
    renderAt();
    await heading();
    await send();
    await waitFor(() => expect(mocked.extendEval).toHaveBeenCalledTimes(1));
    cleanup();
    // Back on the page, A's retry succeeds, and then request B loses its answer.
    renderAt();
    await heading();
    fireEvent.click(screen.getByRole("button", { name: "Review the request" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await waitFor(() => expect(stored()).toBeNull());
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    mocked.extendEval.mockRejectedValueOnce(new TypeError("Failed to fetch"));
    await send("2 hours");
    await alertText();
    const keyB = sentBodies()[2].idempotency_key;
    expect(keyB).not.toBe(sentBodies()[0].idempotency_key);
    // A's first answer lands last: B is still the request to retry.
    await act(async () => {
      answerFirst(first);
      await first.promise.catch(() => undefined);
      await new Promise((resolve) => setTimeout(resolve, 0));
    });
    expect(JSON.parse(stored() ?? "null")).toEqual({ key: keyB, seconds: 7200 });
  });

  it("is kept per signed-in user and per eval", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    await send();
    await alertText();
    expect(window.sessionStorage.length).toBe(1);
    expect(Object.keys(window.sessionStorage)).toEqual([STORAGE_KEY]);
    cleanup();
    signedIn({ id: "someone-else" });
    renderAt();
    await heading();
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    expect(stored()).not.toBeNull();
  });

  it("stays the same request when storage refuses the write: held in memory across a remount, gone on a reload", async () => {
    const proto = Object.getPrototypeOf(window.sessionStorage) as Storage;
    const refuse = vi.spyOn(proto, "setItem").mockImplementation(() => {
      throw new DOMException("quota exceeded", "QuotaExceededError");
    });
    try {
      ctl.queueExtendFaults("network_after_record");
      renderAt();
      await heading();
      await send();
      await alertText();
      const key = mocked.extendEval.mock.calls[0][1].idempotency_key;
      expect(stored()).toBeNull();
      cleanup();
      renderAt();
      await heading();
      fireEvent.click(within(screen.getByTestId("pending-extend-notice")).getByRole("button", { name: "Review the request" }));
      fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
      await screen.findByText("Time limit extended by 1 hour. Trials now run up to 2 hours.");
      expect(sentBodies()).toEqual([
        { seconds: 3600, idempotency_key: key },
        { seconds: 3600, idempotency_key: key },
      ]);
      expect(await ledger()).toHaveLength(1);
      // Answered: a later mount finds nothing in memory either.
      cleanup();
      renderAt();
      await heading();
      expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    } finally {
      refuse.mockRestore();
    }
  });

  it("clears the request when the retry is refused for good", async () => {
    // The first request never reached the server; by the retry the instance turned extending off.
    ctl.queueExtendFaults("network");
    renderAt();
    await heading();
    await send();
    await alertText();
    expect(stored()).not.toBeNull();
    ctl.setWallExtendEnabled(false);
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await waitFor(() =>
      expect(within(dialog()).getByRole("alert").textContent).toContain("Extending a trial's time limit is turned off on this instance."),
    );
    expect(stored()).toBeNull();
    expect(within(dialog()).queryByRole("button", { name: RETRY })).toBeNull();
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    expect(await ledger()).toEqual([]);
  });

  it("clears the request on a definite 409 and says the eval is not running when it was cancelled meanwhile", async () => {
    ctl.queueExtendFaults("network");
    renderAt();
    await heading();
    await send();
    await alertText();
    await evalsApi.cancelEval(EVAL);
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await screen.findByText("The eval is no longer running, so its trials cannot be extended. Its current status is shown below.");
    expect(stored()).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(await ledger()).toEqual([]);
  });

  it("asks for a second confirmation before a different duration, which can add time twice", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    await send("1 hour");
    await alertText();
    const firstKey = mocked.extendEval.mock.calls[0][1].idempotency_key;

    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard and start a new extend" }));
    expect(within(dialog()).getByText(/may\s+already have been recorded/)).toBeTruthy();
    expect(within(dialog()).getByRole("status").textContent).toBe(
      "A new extend is a separate request, so both can add time. Check Extensions under Limits and spend before you start one.",
    );
    // Backing out keeps the request.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Keep the earlier request" }));
    expect(within(dialog()).getByRole("button", { name: RETRY })).toBeTruthy();
    expect(stored()).not.toBeNull();

    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard and start a new extend" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard the earlier request" }));
    expect(stored()).toBeNull();
    fireEvent.click(within(dialog()).getByRole("radio", { name: "2 hours" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
    await screen.findByText("Time limit extended by 2 hours. Trials now run up to 4 hours.");
    const secondKey = mocked.extendEval.mock.calls[1][1].idempotency_key;
    expect(secondKey).not.toBe(firstKey);
    // The earlier request had been recorded, so both extensions are in the ledger.
    expect((await ledger())?.map((x) => x.seconds)).toEqual([3600, 7200]);
  });

  it("sends nothing when Discard the earlier request is activated twice", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    await send("1 hour");
    await alertText();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard and start a new extend" }));
    const discard = within(dialog()).getByRole("button", { name: "Discard the earlier request" });
    // A double click: the second activation reaches the button the first one used.
    fireEvent.click(discard);
    fireEvent.click(discard);
    // A request leaves a tick after the click that starts it, so give one the tick.
    await act(async () => {});
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
    // The picker is back and idle: the owner has chosen nothing yet.
    expect((within(dialog()).getByRole("button", { name: "Extend time limit" }) as HTMLButtonElement).disabled).toBe(false);
    expect(stored()).toBeNull();
    expect(await ledger()).toHaveLength(1);
  });

  it("keeps focus inside the dialog when it moves between its views", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    // Opening is the dialog shell's: it takes focus, and the picker shown on open does not.
    expect(document.activeElement).toBe(dialog());

    // The picker gives way to the earlier request, which has the retry.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Extend time limit" }));
    await alertText();
    expect(document.activeElement).toBe(within(dialog()).getByRole("button", { name: RETRY }));

    // To the discard warning, whose safe way out takes focus.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard and start a new extend" }));
    expect(document.activeElement).toBe(within(dialog()).getByRole("button", { name: "Keep the earlier request" }));

    // Back to the earlier request.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Keep the earlier request" }));
    expect(document.activeElement).toBe(within(dialog()).getByRole("button", { name: RETRY }));

    // Through the warning to the picker: its chosen duration, never a button that would send.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard and start a new extend" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard the earlier request" }));
    const chosen = within(dialog()).getByRole("radio", { name: "1 hour" });
    expect((chosen as HTMLInputElement).checked).toBe(true);
    expect(document.activeElement).toBe(chosen);
  });

  it("gives focus back to the control that opened it when it closes", async () => {
    renderAt();
    await heading();
    const opener = extendButtons()[0];
    opener.focus();
    fireEvent.click(opener);
    expect(document.activeElement).toBe(dialog());
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(opener);
  });

  it("opens again on the earlier request without the answer that was shown with it", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    await send();
    await alertText();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    fireEvent.click(within(screen.getByTestId("pending-extend-notice")).getByRole("button", { name: "Review the request" }));
    // The request is still on offer to retry; what the last try answered is not repeated as if it were new.
    expect(within(dialog()).getByRole("button", { name: RETRY })).toBeTruthy();
    expect(within(dialog()).queryByRole("alert")).toBeNull();
  });

  it("keeps a request once the eval is no longer running: only an answer or a discard forgets it", async () => {
    ctl.queueExtendFaults("network_after_record");
    renderAt();
    await heading();
    await send();
    await alertText();
    const key = mocked.extendEval.mock.calls[0][1].idempotency_key;
    fireEvent.click(within(dialog()).getByRole("button", { name: "Close" }));
    expect(stored()).not.toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Cancel eval" }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel eval" }));
    await screen.findByText("Eval cancelled.");
    await waitFor(() => expect(screen.getAllByText("Cancelled").length).toBeGreaterThan(0));
    // The server recorded it before the eval stopped, so the request is still the one to resolve.
    expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });
    expect(within(screen.getByTestId("pending-extend-notice")).getByRole("button", { name: "Review the request" })).toBeTruthy();
  });

  it("does not let a second click send while one request is out", async () => {
    let finish!: (view: EvalViewData) => void;
    mocked.extendEval.mockImplementationOnce(() => new Promise<EvalViewData>((resolve) => { finish = resolve; }));
    renderAt();
    await heading();
    await send();
    const busy = await within(dialog()).findByRole("button", { name: "Extending…" });
    expect((busy as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(busy);
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
    // Neither Close nor Escape leaves a request in flight behind a dismissed dialog.
    fireEvent.keyDown(dialog(), { key: "Escape" });
    expect(screen.queryByRole("dialog")).not.toBeNull();
    await act(async () => { finish(await evalsApi.extendEval(EVAL, { seconds: 3600, idempotency_key: "direct" })); });
    await screen.findByText("Time limit extended by 1 hour. Trials now run up to 2 hours.");
  });
});

describe("a request that got no clear answer, once the eval is no longer running", () => {
  // The in-memory server has no control that moves a running eval to grading, so what it answers is
  // rewritten here: reads show the eval grading, and a request it recorded still replays with a 200
  // that carries the grading eval (extend.go checks the replay before the eval's state).
  function startGrading() {
    const grading = (view: EvalViewData): EvalViewData => ({ ...view, status: "grading" });
    mocked.getEval.mockImplementation(async (id, signal) => grading(await evalsApi.getEval(id, signal)));
    mocked.extendEval.mockImplementation(async (id, body) => grading(await evalsApi.extendEval(id, body)));
  }

  const poll = () => act(async () => { await vi.advanceTimersByTimeAsync(5_000); });
  const review = () => fireEvent.click(within(screen.getByTestId("pending-extend-notice")).getByRole("button", { name: "Review the request" }));
  const closeButton = () => within(dialog()).getByRole("button", { name: "Close" });
  /** What a screen reader reads after a button's name: the text of the element its aria-describedby names. */
  const describedText = (button: HTMLElement) => document.getElementById(button.getAttribute("aria-describedby") ?? "")?.textContent;
  const closeDescription = () => describedText(closeButton());
  const NOT_RUNNING = "The eval is no longer running, so its trials cannot be extended.";
  const RETRY_NOT_RUNNING =
    "The eval is no longer running, so no new extend can start. Retry sends the same request: one the server already recorded is not added a second time, and one it did not record is refused. To forget this request, discard it.";

  /** Sends a request whose answer is lost, then closes the dialog. Returns the key the request carried. */
  async function sendWithoutAnswer(fault: "network" | "network_after_record"): Promise<string> {
    ctl.queueExtendFaults(fault);
    await send("1 hour");
    await alertText();
    fireEvent.click(closeButton());
    return mocked.extendEval.mock.calls[0][1].idempotency_key;
  }

  /** The header has no Extend button once the eval left running, and the dialog offers no duration. */
  function expectNothingNewToStart() {
    expect(screen.queryByRole("button", { name: "Extend time limit…" })).toBeNull();
    if (screen.queryByRole("dialog") === null) return;
    expect(within(dialog()).queryAllByRole("radio")).toHaveLength(0);
    expect(within(dialog()).queryByRole("button", { name: "Extend time limit" })).toBeNull();
    expect(within(dialog()).queryByLabelText("Custom duration (minutes)")).toBeNull();
  }

  it("is kept through a poll that shows the eval grading, and its retry is answered by the replay", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    const key = await sendWithoutAnswer("network_after_record");
    startGrading();
    await poll();
    await waitFor(() => expect(screen.getAllByText("Grading").length).toBeGreaterThan(0));
    expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });
    expectNothingNewToStart();

    // The review entry is still there, and the dialog offers the one thing that can resolve the request.
    review();
    expectNothingNewToStart();
    expect(within(dialog()).getByText(/did not get a clear answer/).textContent).toContain("1 hour");
    expect(within(dialog()).getByText(/The eval is no longer running, so no new extend can start/)).toBeTruthy();
    expect(within(dialog()).getByRole("button", { name: "Discard the earlier request…" })).toBeTruthy();
    // Retry's name does not say that no new extend can start or that an unrecorded request is refused,
    // so the explanation is its description.
    expect(describedText(within(dialog()).getByRole("button", { name: RETRY }))).toBe(RETRY_NOT_RUNNING);
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));

    // The server recorded it, so the replay answers 200 and the extension is on screen.
    await screen.findByText("Time limit extended by 1 hour. The request had been recorded before the eval stopped running.");
    expect(sentBodies()).toEqual(Array(2).fill({ seconds: 3600, idempotency_key: key }));
    expect(await ledger()).toHaveLength(1);
    expect(fact("Extensions")).toContain("Added 1 hour, limit then 2 hours");
    expect(stored()).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
  });

  it("is cleared by a definite 409, and the server's message is shown, when the request was never recorded", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    const key = await sendWithoutAnswer("network");
    startGrading();
    await poll();
    await waitFor(() => expect(screen.getAllByText("Grading").length).toBeGreaterThan(0));
    expect(stored()).not.toBeNull();

    review();
    // Nothing recorded the request, so the real server would refuse it: eval_state_conflict.
    mocked.extendEval.mockRejectedValueOnce(
      new ApiError(409, "eval operation conflicts with its current state", {
        error: "eval operation conflicts with its current state",
        reason: "eval_state_conflict",
      }),
    );
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await screen.findByText("The eval is no longer running, so its trials cannot be extended. Its current status is shown below.");
    expect(sentBodies()).toEqual(Array(2).fill({ seconds: 3600, idempotency_key: key }));
    expect(stored()).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    expect(await ledger()).toEqual([]);
  });

  it.each([
    [
      "network_after_record",
      "Time limit extended by 1 hour. The request had been recorded before the eval stopped running.",
      1,
    ],
    [
      "network",
      "The eval is no longer running, so its trials cannot be extended. Its current status is shown below.",
      0,
    ],
  ] as const)(
    "is resolved by its retry on a cancelled eval too, when the first answer was lost (%s)",
    async (fault, answer, recorded) => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      renderAt();
      await heading();
      const key = await sendWithoutAnswer(fault);
      await evalsApi.cancelEval(EVAL);
      await poll();
      await waitFor(() => expect(screen.getAllByText("Cancelled").length).toBeGreaterThan(0));
      expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });
      expectNothingNewToStart();

      review();
      expectNothingNewToStart();
      fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
      await screen.findByText(answer);
      expect(sentBodies()).toEqual(Array(2).fill({ seconds: 3600, idempotency_key: key }));
      expect(await ledger()).toHaveLength(recorded);
      expect(stored()).toBeNull();
      expect(screen.queryByRole("dialog")).toBeNull();
      expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    },
  );

  it("is offered again after a reload when the eval is already grading", async () => {
    renderAt();
    await heading();
    const key = await sendWithoutAnswer("network_after_record");
    // A reload: a new page reads the request back from sessionStorage and the eval from the server.
    cleanup();
    startGrading();
    renderAt();
    await heading();
    await waitFor(() => expect(screen.getAllByText("Grading").length).toBeGreaterThan(0));
    expect(JSON.parse(stored() ?? "null")).toEqual({ key, seconds: 3600 });
    expectNothingNewToStart();
    review();
    expectNothingNewToStart();
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await screen.findByText("Time limit extended by 1 hour. The request had been recorded before the eval stopped running.");
    expect(sentBodies()).toEqual(Array(2).fill({ seconds: 3600, idempotency_key: key }));
    expect(await ledger()).toHaveLength(1);
    expect(stored()).toBeNull();
  });

  it("shows a definite refusal other than a state conflict in the dialog, with no duration to choose", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    await sendWithoutAnswer("network");
    startGrading();
    await poll();
    await waitFor(() => expect(screen.getAllByText("Grading").length).toBeGreaterThan(0));
    // By the retry the instance turned extending off, which the server answers before it looks at the state.
    ctl.setWallExtendEnabled(false);
    review();
    fireEvent.click(within(dialog()).getByRole("button", { name: RETRY }));
    await waitFor(() =>
      expect(within(dialog()).getByRole("alert").textContent).toContain("Extending a trial's time limit is turned off on this instance."),
    );
    expect(stored()).toBeNull();
    expectNothingNewToStart();
    expect(within(dialog()).queryByRole("button", { name: RETRY })).toBeNull();
    expect(await ledger()).toEqual([]);
  });

  it("asks for the same second confirmation before it discards the request, and offers no new extend afterwards", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    await sendWithoutAnswer("network_after_record");
    startGrading();
    await poll();
    await waitFor(() => expect(screen.getAllByText("Grading").length).toBeGreaterThan(0));

    review();
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard the earlier request…" }));
    expect(within(dialog()).getByText(/may\s+already have been recorded/)).toBeTruthy();
    // No new extend can start now, so the warning does not speak of one: it says what discarding does.
    expect(within(dialog()).getByRole("status").textContent).toBe(
      "Discarding only forgets the request here; it does not undo it. Keep the request and Retry to learn whether the server recorded it.",
    );
    // Backing out keeps the request.
    fireEvent.click(within(dialog()).getByRole("button", { name: "Keep the earlier request" }));
    expect(document.activeElement).toBe(within(dialog()).getByRole("button", { name: RETRY }));
    // Focus lands on Retry with no announcement of why nothing new can start, so Retry carries it.
    expect(describedText(within(dialog()).getByRole("button", { name: RETRY }))).toBe(RETRY_NOT_RUNNING);
    expect(stored()).not.toBeNull();

    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard the earlier request…" }));
    fireEvent.click(within(dialog()).getByRole("button", { name: "Discard the earlier request" }));
    expect(stored()).toBeNull();
    // Nothing is left to retry and nothing new can start: the dialog says so and keeps focus inside.
    expect(within(dialog()).getByText(NOT_RUNNING)).toBeTruthy();
    expectNothingNewToStart();
    expect(within(dialog()).queryByRole("button", { name: RETRY })).toBeNull();
    expect(document.activeElement).toBe(closeButton());
    expect(closeDescription()).toBe(NOT_RUNNING);
    await act(async () => {});
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);

    // The control that opened the dialog went with the request, so focus goes to the page heading, not <body>.
    fireEvent.click(closeButton());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(await heading());
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
  });

  it("takes the duration picker away when the eval stops while the dialog is open", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderAt();
    await heading();
    fireEvent.click(extendButtons()[0]);
    expect(within(dialog()).getAllByRole("radio")).toHaveLength(4);
    startGrading();
    await poll();
    await waitFor(() => expect(within(dialog()).queryAllByRole("radio")).toHaveLength(0));
    expectNothingNewToStart();
    expect(within(dialog()).getByText(NOT_RUNNING)).toBeTruthy();
    expect(document.activeElement).toBe(closeButton());
    // Focus moved here with no announcement of why the picker went, so Close carries the reason.
    expect(closeDescription()).toBe(NOT_RUNNING);
    fireEvent.click(closeButton());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(mocked.extendEval).not.toHaveBeenCalled();
    expect(document.activeElement).toBe(await heading());
  });

  it("keeps the duration picker while a first request is out, though a poll shows the eval grading", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let finish!: (view: EvalViewData) => void;
    mocked.extendEval.mockImplementationOnce(() => new Promise<EvalViewData>((resolve) => { finish = resolve; }));
    renderAt();
    await heading();
    await send();
    // A request leaves a tick after the click that starts it, so give it the tick.
    await act(async () => {});
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);
    const key = mocked.extendEval.mock.calls[0][1].idempotency_key;
    expect(within(dialog()).getAllByRole("radio")).toHaveLength(4);

    startGrading();
    await poll();
    await waitFor(() => expect(screen.getAllByText("Grading").length).toBeGreaterThan(0));
    // The view does not change under a request that is still pending: the picker stays, busy, and the
    // stopped view's explanation does not replace it.
    expect(within(dialog()).getByText("Add time to each trial")).toBeTruthy();
    expect(within(dialog()).getAllByRole("radio")).toHaveLength(4);
    expect((within(dialog()).getByRole("button", { name: "Extending…" }) as HTMLButtonElement).disabled).toBe(true);
    expect(within(dialog()).queryByText(NOT_RUNNING)).toBeNull();
    expect(mocked.extendEval).toHaveBeenCalledTimes(1);

    // The server had recorded it before the eval stopped running, so its answer is a 200 for a grading eval.
    await act(async () => { finish({ ...(await evalsApi.extendEval(EVAL, { seconds: 3600, idempotency_key: key })), status: "grading" }); });
    await screen.findByText("Time limit extended by 1 hour. The request had been recorded before the eval stopped running.");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(stored()).toBeNull();
    expect(screen.queryByTestId("pending-extend-notice")).toBeNull();
    expect(sentBodies()).toEqual([{ seconds: 3600, idempotency_key: key }]);
    expect(await ledger()).toHaveLength(1);
  });
});
