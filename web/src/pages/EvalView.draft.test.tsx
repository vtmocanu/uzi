// @vitest-environment jsdom
//
// Draft review and confirmation on /evals/:id (PRD #4814 M2) against the in-memory eval server
// (mocks/mockApi/evals.ts), which keeps the real API's revisions, refusal order and reason codes.
// The page's api methods are spies that delegate to it, so a test can drive the server through
// evalMockControls (another client, the controller, the forge) and still count the page's calls.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, renderHook, screen, waitFor, within } from "@testing-library/react";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import type { EvalView as EvalViewData } from "../lib/apiTypes";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import { useDraftReview } from "./evals/useDraftReview";
import {
  CROSS_ENDPOINT,
  LEAD_ENDPOINT,
  chooseFile,
  confirmButton,
  consentAll,
  consentBoxes,
  createDraft,
  manifestFile,
  renderEval,
  renderedRevision,
} from "./evals/evalDraft.testkit";

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: {
    getEval: vi.fn(),
    getEvalReport: vi.fn(),
    cancelEval: vi.fn(),
    deleteEval: vi.fn(),
    listRepos: vi.fn(),
    confirmEval: vi.fn(),
    getEvalHoldout: vi.fn(),
    putEvalHoldout: vi.fn(),
    verifyEvalHoldout: vi.fn(),
  },
}));

const mocked = vi.mocked(api);
const REPOS = [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[];

const heading = () => screen.findByRole("heading", { level: 1, name: (name) => name !== "Eval" });
const statement = (text: string | RegExp) => screen.getByRole("checkbox", { name: text });
const receipt = () => screen.getByTestId("holdout-receipt").textContent ?? "";

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("empty");
  mocked.getEval.mockImplementation(evalsApi.getEval);
  mocked.getEvalReport.mockImplementation(evalsApi.getEvalReport);
  mocked.cancelEval.mockImplementation(evalsApi.cancelEval);
  mocked.deleteEval.mockImplementation(evalsApi.deleteEval);
  mocked.confirmEval.mockImplementation(evalsApi.confirmEval);
  mocked.getEvalHoldout.mockImplementation(evalsApi.getEvalHoldout);
  mocked.putEvalHoldout.mockImplementation(evalsApi.putEvalHoldout);
  mocked.verifyEvalHoldout.mockImplementation(evalsApi.verifyEvalHoldout);
  mocked.listRepos.mockResolvedValue({ repos: REPOS });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

/** Lets the page's attempt poll (every 3 s) and the running eval's view poll (every 5 s) fire. */
async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

async function attachAndVerifyRed(id: string) {
  chooseFile(manifestFile());
  await screen.findByText(/Uploaded holdout version 1; refreshing/);
  await waitFor(() => expect(renderedRevision()).toBe(2));
  fireEvent.click(screen.getByRole("button", { name: "Verify holdout" }));
  await screen.findByText(/Verification started/);
  const attemptId = (await mocked.verifyEvalHoldout.mock.results[mocked.verifyEvalHoldout.mock.results.length - 1]?.value)?.attempt_id as string;
  ctl.completeVerification(id, "red");
  await advance(3000);
  await waitFor(() => expect(receipt()).toMatch(/Verified red/));
  return attemptId;
}

describe("draft review: exposure and consent", () => {
  it("binds a consent event to the revision of the disclosure that emitted it", async () => {
    const draft = await createDraft();
    const { result, rerender } = renderHook(
      (revision) => useDraftReview({
        evalId: draft.id, view: { ...draft, revision }, renderedSeq: revision,
        refresh: () => 3, applyView: () => 3, onConfirmed: vi.fn(),
      }),
      { initialProps: 1 },
    );
    const setConsent: (flag: "grading", checked: boolean, revision: number) => void = result.current.setConsent;
    rerender(2);
    act(() => setConsent("grading", true, 1));
    expect(result.current.status.consent.grading).toBe(false);
    act(() => setConsent("grading", true, 2));
    expect(result.current.status.consent.grading).toBe(true);
  });

  it("never fetches a terminal report while the draft is displayed", async () => {
    const draft = await createDraft();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderEval(draft.id);
    await heading();
    await advance(60_000);
    expect(screen.getByRole("heading", { name: "Waiting for your confirmation" })).toBeTruthy();
    expect(mocked.getEvalReport).not.toHaveBeenCalled();
  });

  it("states a lead-only exposure in the CLI's words and enables Confirm once it is ticked", async () => {
    const draft = await createDraft();
    // The mock always discloses pairwise runs; a lead-only draft without them is a constructed view.
    const leadOnly: EvalViewData = {
      ...draft,
      admission_summary: {
        ...draft.admission_summary,
        grading: { ...draft.admission_summary.grading!, max_pairwise_runs: 0 },
      },
    };
    mocked.getEval.mockResolvedValue(leadOnly);
    renderEval(draft.id);
    await heading();
    expect(screen.getByRole("heading", { name: "Waiting for your confirmation" })).toBeTruthy();
    await waitFor(() => expect(consentBoxes()).toHaveLength(1));
    const text = `Revision 1 allows up to 2 grading runs and sends trial diffs to ${LEAD_ENDPOINT}.`;
    expect(statement(text)).toBeTruthy();
    expect(screen.queryByRole("checkbox", { name: /pairwise/ })).toBeNull();
    expect(confirmButton().textContent).toBe("Confirm revision 1");
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText("Tick every statement above to confirm revision 1.")).toBeTruthy();
    fireEvent.click(statement(text));
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(false);
  });

  it("focuses the draft's heading on arrival from the create form, and only then", async () => {
    const draft = await createDraft();
    const first = renderEval(draft.id, [], { evalCreated: true });
    const h1 = await heading();
    await waitFor(() => expect(document.activeElement).toBe(h1));
    // The one-shot flag is cleared from history, so a reload or Back does not refocus.
    await waitFor(() => expect(screen.getByTestId("where").getAttribute("data-state")).toBe("null"));
    // Clearing the flag must not remount the page or drop focus.
    expect(document.activeElement).toBe(h1);
    expect(h1.isConnected).toBe(true);
    first.unmount();

    renderEval(draft.id);
    const plain = await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    expect(document.activeElement).not.toBe(plain);
  });

  it("names both endpoints with a cross reviewer, and asks for the cross and pairwise consents separately", async () => {
    const draft = await createDraft({ cross: true, trials: [2, 2] });
    renderEval(draft.id);
    await heading();
    const endpoints = `${LEAD_ENDPOINT} (lead) and ${CROSS_ENDPOINT} (cross)`;
    const g = draft.admission_summary.grading!;
    await waitFor(() => expect(consentBoxes()).toHaveLength(3));
    const grading = statement(`Revision 1 allows up to ${g.max_runs} grading runs and sends trial diffs to ${endpoints}.`);
    const cross = statement(`Revision 1 also sends trial diffs to the cross reviewer at ${CROSS_ENDPOINT}.`);
    const pairwise = statement(
      `Revision 1 also allows up to ${g.max_pairwise_runs} pairwise grading runs sending both paired diffs to ${endpoints}.`,
    );
    fireEvent.click(grading);
    fireEvent.click(pairwise);
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(cross);
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(false);
    // The admission notice is shown in full beside the consents, as text.
    const panel = screen.getByRole("region", { name: "Consent and confirm" });
    expect(within(panel).getByText(g.admission_notice)).toBeTruthy();
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 1 confirmed/);
    expect(mocked.confirmEval).toHaveBeenCalledWith(draft.id, {
      revision: 1,
      confirm_grading: true,
      confirm_cross_grading: true,
      confirm_pairwise_grading: true,
    });
  });

  it("does not carry consent between two drafts at the same revision", async () => {
    const one = await createDraft({ issue_iid: 11 });
    const two = await createDraft({ issue_iid: 12 });
    expect(one.revision).toBe(two.revision);
    renderEval(one.id, [two.id]);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(false);

    fireEvent.click(screen.getByRole("link", { name: `go ${two.id}` }));
    await screen.findByRole("heading", { level: 1, name: /Issue #12/ });
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    expect(consentBoxes().every((b) => !(b as HTMLInputElement).checked)).toBe(true);
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(screen.getByRole("link", { name: `go ${one.id}` }));
    await screen.findByRole("heading", { level: 1, name: /Issue #11/ });
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    expect(consentBoxes().every((b) => !(b as HTMLInputElement).checked)).toBe(true);
  });

  it("does not promise a start before confirming, and says no trial started when the confirm admitted none", async () => {
    // A zero spend threshold is already reached at confirm: the server confirms but admits no trial.
    const draft = await createDraft({ issue_iid: 51, spend_threshold_usd: 0 });
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    const status = screen.getByText(/^Once confirmed, trials are admitted one at a time\./);
    expect(status.textContent).toMatch(/None starts if the spend threshold is already reached\./);
    expect(screen.queryByText(/starts the first trial now/)).toBeNull();
    fireEvent.click(confirmButton());
    await screen.findByText("Revision 1 confirmed, but no trial started: the spend threshold was already reached.");
    expect(screen.queryByText(/The first trial has started/)).toBeNull();
    const table = within(screen.getByRole("region", { name: "Trial table" }));
    expect(table.queryAllByRole("link", { name: /Open the run for trial/ })).toHaveLength(0);
    const confirmed = (await mocked.confirmEval.mock.results[0].value) as EvalViewData;
    expect(confirmed.trials?.every((t) => !t.run_id && t.failure_reason === "spend_threshold")).toBe(true);
  });

  it("says no trial has started when a confirmed view carries no run and no reason", async () => {
    const draft = await createDraft({ issue_iid: 52 });
    mocked.confirmEval.mockImplementationOnce(async (id, body) => {
      const next = await evalsApi.confirmEval(id, body);
      return { ...next, trials: next.trials?.map((t) => ({ ...t, run_id: undefined, status: "not_started" as const })) };
    });
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText("Revision 1 confirmed. No trial has started yet; the trial table shows when one does.");
    expect(screen.queryByText(/The first trial has started/)).toBeNull();
  });

  it("ignores a late confirm answer for the eval the page has left", async () => {
    const one = await createDraft({ issue_iid: 21 });
    const two = await createDraft({ issue_iid: 22 });
    let release: () => void = () => {};
    mocked.confirmEval.mockImplementationOnce(
      (id, body) =>
        new Promise((resolve, reject) => {
          release = () => void evalsApi.confirmEval(id, body).then(resolve, reject);
        }),
    );
    renderEval(one.id, [two.id]);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    fireEvent.click(confirmButton());
    expect(confirmButton().textContent).toBe("Confirming…");

    fireEvent.click(screen.getByRole("link", { name: `go ${two.id}` }));
    await screen.findByRole("heading", { level: 1, name: /Issue #22/ });
    await act(async () => {
      release();
      await Promise.resolve();
    });
    // The server did confirm the first eval, but this page shows the second, still a draft.
    await waitFor(async () => expect((await evalsApi.getEval(one.id)).status).toBe("running"));
    expect(screen.getByTestId("where").textContent).toBe(`/evals/${two.id}`);
    expect(screen.queryByText(/confirmed/)).toBeNull();
    expect(screen.getByRole("heading", { name: "Waiting for your confirmation" })).toBeTruthy();
    expect(renderedRevision()).toBe(1);
  });
});

describe("draft review: the draft changes under the owner", () => {
  it("answers eval_revision_conflict with a fresh read of revision N+1 and asks for consent again", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    // Another client attaches a holdout: the draft moves to revision 2 without this page knowing.
    ctl.putHoldoutFromAnotherClient(draft.id);
    const reads = mocked.getEval.mock.calls.length;
    fireEvent.click(confirmButton());
    await screen.findByText(/The draft changed since you loaded it/);
    expect(mocked.getEval.mock.calls.length).toBeGreaterThan(reads);
    await waitFor(() => expect(renderedRevision()).toBe(2));
    expect(consentBoxes().every((b) => !(b as HTMLInputElement).checked)).toBe(true);
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(true);
    expect(statement(/^Revision 2 allows up to/)).toBeTruthy();
    // The holdout metadata was read again: the other client's bundle shows.
    await waitFor(() => expect(screen.getByText("Version")).toBeTruthy());
    expect(receipt()).toMatch(/Not verified yet/);
  });

  it("applies a refreshed-draft 409 after a retarget, needs a re-upload and a fresh red receipt before confirming", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft({ publish: "draft-pr" });
    renderEval(draft.id);
    await heading();
    await screen.findByText("No holdout is attached to this draft.");
    await attachAndVerifyRed(draft.id);

    // The repository now publishes to another target branch: the next confirm refreshes the draft,
    // and its implicit base moves to that branch's head.
    const moved = "f".repeat(40);
    ctl.changeDraftPrTarget(draft.id, { targetRef: "refs/heads/release", headSha: moved });
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/The draft was refreshed to revision 3 because its publication admission changed/);
    await waitFor(() => expect(renderedRevision()).toBe(3));
    expect(screen.getAllByText(moved).length).toBeGreaterThan(0);
    await waitFor(() => expect(receipt()).toMatch(/The pinned base moved, so this bundle must be uploaded again/));
    expect((screen.getByRole("button", { name: "Verify holdout" }) as HTMLButtonElement).disabled).toBe(true);
    expect(consentBoxes().every((b) => !(b as HTMLInputElement).checked)).toBe(true);

    // Confirming without the re-upload is refused by the server.
    await waitFor(() => expect(consentBoxes().every((b) => !b.matches(":disabled"))).toBe(true));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/The holdout bundle must be uploaded again/);
    await waitFor(() => expect(consentBoxes().every((b) => !b.matches(":disabled"))).toBe(true));

    // Re-upload, verify red again, consent to the new revision, confirm.
    chooseFile(manifestFile(undefined, "suite-2"));
    await screen.findByText(/Uploaded holdout version 2; refreshing. The draft is now revision 4/);
    await waitFor(() => expect(renderedRevision()).toBe(4));
    fireEvent.click(screen.getByRole("button", { name: "Verify holdout" }));
    await screen.findByText(/Verification started/);
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 4 confirmed/);
    expect((await evalsApi.getEval(draft.id)).status).toBe("running");
  });

  it("confirms normally when only the target branch's head advanced: no refresh, no base move", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft({ publish: "draft-pr" });
    renderEval(draft.id);
    await heading();
    await screen.findByText("No holdout is attached to this draft.");
    await attachAndVerifyRed(draft.id);

    ctl.changeDraftPrTarget(draft.id, { headSha: "f".repeat(40) });
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 2 confirmed/);
    expect(screen.queryByText(/The draft was refreshed/)).toBeNull();
    const view = await evalsApi.getEval(draft.id);
    expect(view).toMatchObject({ status: "running", revision: 2 });
    expect(view.admission_summary.base_sha).toBe(draft.admission_summary.base_sha);
    expect(screen.queryByText("f".repeat(40))).toBeNull();
  });
});

describe("draft review: ineligible between create and confirm", () => {
  it("explains a closed issue and keeps the draft", async () => {
    const draft = await createDraft({ issue_iid: 31 });
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    ctl.setIssueClosed("repo-uzi", 31);
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText("The issue is no longer open. Choose an open issue, then create a new draft.");
    expect((await evalsApi.getEval(draft.id)).status).toBe("draft");
    // A 409 is an invalidation: the consent is gone until the fresh read is shown.
    await waitFor(() => expect(consentBoxes().every((b) => !(b as HTMLInputElement).checked)).toBe(true));
  });

  it("explains an admission change and refetches the draft", async () => {
    const draft = await createDraft();
    mocked.confirmEval.mockRejectedValueOnce(
      new ApiError(409, "admission changed", { error: "admission changed", reason: "eval_admission_changed" }),
    );
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    const reads = mocked.getEval.mock.calls.length;
    fireEvent.click(confirmButton());
    await screen.findByText(
      "The draft's admission changed. Reload the draft and review the refreshed summary before confirming.",
    );
    await waitFor(() => expect(mocked.getEval.mock.calls.length).toBeGreaterThan(reads));
    expect(consentBoxes().every((b) => !(b as HTMLInputElement).checked)).toBe(true);
  });

  it("explains a repository that went away (confirm 404) without calling the eval unavailable", async () => {
    const draft = await createDraft();
    mocked.confirmEval.mockRejectedValueOnce(
      new ApiError(404, "eval resource not found", { error: "eval resource not found", reason: "eval_resource_not_found" }),
    );
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/The repository, issue or provider this draft needs is no longer available to you/);
    expect(screen.queryByText("Eval unavailable")).toBeNull();
    expect(screen.getByTestId("where").textContent).toBe(`/evals/${draft.id}`);
  });

  it("keeps the consent when the server only says a consent is missing (400, not an invalidation)", async () => {
    const draft = await createDraft();
    mocked.confirmEval.mockRejectedValueOnce(
      new ApiError(400, "invalid_eval_request: confirm_grading is required for this revision", {
        error: "invalid_eval_request: confirm_grading is required for this revision",
        reason: "invalid_eval_request",
      }),
    );
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    const reads = mocked.getEval.mock.calls.length;
    fireEvent.click(confirmButton());
    await screen.findByText(/The eval request was not accepted: confirm_grading is required for this revision/);
    expect(mocked.getEval.mock.calls.length).toBe(reads);
    expect(consentBoxes().every((b) => (b as HTMLInputElement).checked)).toBe(true);
    expect((confirmButton() as HTMLButtonElement).disabled).toBe(false);
  });
});

describe("draft review: the trial time limit", () => {
  it.each([
    [undefined, "Trial time limit: 2 hours"],
    [18000, "Trial time limit: 5 hours"],
    [1801, "Trial time limit: 30 minutes 1 second"],
    [7199, "Trial time limit: 1 hour 59 minutes 59 seconds"],
  ])("shows the frozen wall %s exactly", async (wall, text) => {
    const draft = await evalsApi.createEval({
      repo_id: "repo-uzi",
      issue_iid: 70 + (wall ?? 0) % 97,
      idempotency_key: `wall-${wall ?? "default"}`,
      candidates: [
        { label: "a", harness: "claude", model: "opus", trials: 1 },
        { label: "b", harness: "codex", model: "gpt-5.5", trials: 1 },
      ],
      lead_reviewer: { harness: "claude", model: "sonnet" },
      ...(wall === undefined ? {} : { trial_wall_seconds: wall }),
    });
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(screen.getByTestId("confirm-trial-wall")).toBeTruthy());
    expect(screen.getByTestId("confirm-trial-wall").textContent).toBe(text);
    // The Limits and spend card shows the same exact value, never a rounded one.
    const limitsCard = within(screen.getByRole("region", { name: "Limits and spend" }));
    expect(limitsCard.getByText("Trial wall time").nextElementSibling?.textContent).toBe(text.replace("Trial time limit: ", ""));
  });
});

describe("draft review: the admission mode", () => {
  const limits = () => within(screen.getByRole("region", { name: "Limits and spend" }));
  const admissionFact = () => limits().getByText("Admission").nextElementSibling?.textContent;

  it("shows a sequential draft's mode and keeps the one-at-a-time copy before and after confirming", async () => {
    const draft = await createDraft({ issue_iid: 61 });
    expect(draft.admission_summary.paired).toBe(false);
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    expect(screen.getByTestId("confirm-admission").textContent).toBe("Admission: sequential (one trial at a time)");
    expect(admissionFact()).toBe("Sequential: one trial at a time");
    consentAll();
    expect(screen.getByText(/^Once confirmed, trials are admitted one at a time\./)).toBeTruthy();
    expect(screen.queryByText(/admitted together/)).toBeNull();
    fireEvent.click(confirmButton());
    await screen.findByText("Revision 1 confirmed. The first trial has started; the others follow one at a time.");
    expect(screen.queryByText(/first round's trials/)).toBeNull();
    expect((await evalsApi.getEval(draft.id)).trials?.filter((t) => t.run_id)).toHaveLength(1);
  });

  it("shows a paired draft's mode, says rounds start together, and starts round one's A and B on confirm", async () => {
    const draft = await createDraft({ issue_iid: 62, trials: [2, 1], paired: true });
    expect(draft.admission_summary.paired).toBe(true);
    expect(draft.admission_summary.capacity_notice).toMatch(/ A paired round can hold two run slots at once\.$/);
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    expect(screen.getByTestId("confirm-admission").textContent).toBe("Admission: paired (A and B together)");
    expect(admissionFact()).toBe("Paired: each round's A and B trials together");
    // The server's capacity notice renders as sent, paired sentence included.
    expect(limits().getByText(/A paired round can hold two run slots at once\./)).toBeTruthy();
    consentAll();
    const status = screen.getByText(/^Once confirmed, each round's A and B trials are admitted together/);
    expect(status.textContent).toMatch(/a round opens only after the previous round's runs finish\./);
    expect(status.textContent).toMatch(/None starts if the spend threshold is already reached\./);
    expect(screen.queryByText(/^Once confirmed, trials are admitted one at a time\./)).toBeNull();

    fireEvent.click(confirmButton());
    await screen.findByText(
      "Revision 1 confirmed. The first round's trials were admitted together; later rounds follow once each round finishes.",
    );
    expect(screen.queryByText(/the others follow one at a time/)).toBeNull();
    const started = async () =>
      ((await evalsApi.getEval(draft.id)).trials ?? []).filter((t) => t.run_id).map((t) => `${t.candidate}${t.ordinal}`);
    expect(await started()).toEqual(["a1", "b1"]);

    // Round two waits for every round-one run to settle, then holds only A's second trial.
    ctl.finishTrialRun(draft.id, "a", 1);
    ctl.finalizeUsage(draft.id, "a", 1);
    ctl.tick(draft.id);
    expect(await started()).toEqual(["a1", "b1"]);
    ctl.finishTrialRun(draft.id, "b", 1);
    ctl.finalizeUsage(draft.id, "b", 1);
    ctl.tick(draft.id);
    expect(await started()).toEqual(["a1", "b1", "a2"]);
  });
});

describe("example 1: create 2x2, attach and verify a holdout, confirm", () => {
  it("starts exactly one trial on confirm, admits the rest one at a time, and a stale confirm starts none", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft({ issue_iid: 42, trials: [2, 2] });
    renderEval(draft.id);
    await heading();
    const table = () => within(screen.getByRole("region", { name: "Trial table" })).getByRole("table");
    expect(within(table()).getAllByRole("rowheader").map((th) => th.textContent)).toEqual(["AA1", "BB1", "AA2", "BB2"]);
    expect(within(table()).getAllByText("No run yet")).toHaveLength(4);

    // Attach: the revision advances; the exact attempt is followed until it reads red.
    await screen.findByText("No holdout is attached to this draft.");
    const attemptId = await attachAndVerifyRed(draft.id);
    expect(mocked.getEvalHoldout).toHaveBeenCalledWith(draft.id, attemptId, expect.any(AbortSignal));
    expect(renderedRevision()).toBe(2);

    // Consent to the refreshed revision, then confirm.
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 2 confirmed/);
    const running = () => within(table()).queryAllByRole("link", { name: /Open the run for trial/ });
    expect(running()).toHaveLength(1);
    expect((await evalsApi.getEval(draft.id)).trials?.filter((t) => t.run_id)).toHaveLength(1);

    // A stale confirmation (the revision the owner first saw) starts nothing.
    await expect(
      evalsApi.confirmEval(draft.id, { revision: 1, confirm_grading: true, confirm_cross_grading: false, confirm_pairwise_grading: true }),
    ).rejects.toMatchObject({ status: 409 });
    expect((await evalsApi.getEval(draft.id)).trials?.filter((t) => t.run_id)).toHaveLength(1);

    // Controller passes while the running trial is unsettled admit nothing.
    ctl.tick(draft.id);
    ctl.finishTrialRun(draft.id, "a", 1);
    ctl.tick(draft.id);
    await advance(5000);
    expect(running()).toHaveLength(1);

    // Settling each trial lets the next one start; every row eventually has a run.
    const order = [["a", 1], ["b", 1], ["a", 2], ["b", 2]] as const;
    for (let i = 0; i < order.length; i++) {
      const [candidate, ordinal] = order[i];
      if (i > 0) ctl.finishTrialRun(draft.id, candidate, ordinal);
      ctl.finalizeUsage(draft.id, candidate, ordinal);
      ctl.tick(draft.id);
    }
    await advance(5000);
    await waitFor(() => expect(running()).toHaveLength(4));
    expect((await evalsApi.getEval(draft.id)).status).toBe("completed");
  });
});
