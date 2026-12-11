// @vitest-environment jsdom
//
// The draft's holdout panel and the confirmation gates it drives (PRD #4814 M2), against the
// in-memory eval server. Several cases hold draft reads back (holdReads) so the order in which reads
// START and LAND is under the test's control: the refresh gate is about exactly that order.
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import type { EvalHoldoutMetadata } from "../lib/apiTypes";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import {
  APPROVED_IMAGE,
  UNAPPROVED_IMAGE,
  chooseFile,
  confirmButton,
  consentAll,
  consentBoxes,
  createDraft,
  expectNoStorageWrites,
  fileInput,
  holdReads,
  manifestFile,
  renderEval,
  renderedRevision,
  storageSnapshot,
} from "./evals/evalDraft.testkit";

// A minimal React DevTools hook: react-dom calls onCommitFiberRoot after every commit's DOM writes
// and before that commit's passive effects, which no act()-wrapped assertion can observe. It must
// exist before react-dom is evaluated, hence vi.hoisted.
const commitProbe = vi.hoisted(() => {
  const probe: { onCommit: (() => void) | null } = { onCommit: null };
  (globalThis as Record<string, unknown>).__REACT_DEVTOOLS_GLOBAL_HOOK__ = {
    supportsFiber: true,
    isDisabled: false,
    renderers: new Map(),
    inject: () => 1,
    checkDCE: () => {},
    onScheduleFiberRoot: () => {},
    onCommitFiberRoot: () => probe.onCommit?.(),
    onPostCommitFiberRoot: () => {},
    onCommitFiberUnmount: () => {},
  };
  return probe;
});

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  // The admin allowlist routes stand in for an administrator acting elsewhere.
  requireAdmin: () => ({ id: "admin", is_admin: true }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: {
    getEval: vi.fn(),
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
const receipt = () => screen.getByTestId("holdout-receipt").textContent ?? "";
const verifyButton = () => screen.getByRole("button", { name: "Verify holdout" }) as HTMLButtonElement;
const confirmDisabled = () => (confirmButton() as HTMLButtonElement).disabled;
const consentCleared = () => consentBoxes().every((b) => !(b as HTMLInputElement).checked);
// The consents sit in a fieldset that is disabled while a refresh is pending: the :disabled state, not the attribute.
const consentLocked = () => consentBoxes().every((b) => b.matches(":disabled"));
const BLOCKED = "Holdouts are disabled by the administrator; this draft cannot be confirmed while a holdout is attached.";
const OFF_UNATTACHED =
  "Holdouts are turned off on this instance. You can confirm this draft without one, or ask an administrator to turn them on.";
const REUPLOAD_RECEIPT =
  "Upload the manifest again (the pinned base changed or the stored bundle expired) and verify the new revision.";
const refusal = (status: number, reason: string, error = reason) => new ApiError(status, error, { error, reason });

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("empty");
  mocked.getEval.mockImplementation(evalsApi.getEval);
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

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

async function release(held: { release: () => Promise<void> }) {
  await act(async () => {
    await held.release();
  });
}

/** Renders a draft and waits until its consent is open. */
async function openDraft(id: string) {
  renderEval(id);
  await heading();
  await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
  await waitFor(() => expect(consentLocked()).toBe(false));
}

/** Attaches a holdout from the page and waits for the gate to clear on the new revision. */
async function attachFromPage(revisionAfter: number, image = APPROVED_IMAGE) {
  chooseFile(manifestFile(image, `suite-${revisionAfter}`));
  await screen.findByText(new RegExp(`The draft is now revision ${revisionAfter}`));
  await waitFor(() => expect(renderedRevision()).toBe(revisionAfter));
  await waitFor(() => expect(consentLocked()).toBe(false));
}

async function startVerify(): Promise<EvalHoldoutMetadata> {
  fireEvent.click(verifyButton());
  await screen.findByText(/Verification started/);
  return (await mocked.verifyEvalHoldout.mock.results[mocked.verifyEvalHoldout.mock.results.length - 1]?.value) as EvalHoldoutMetadata;
}

const visible = () =>
  act(async () => {
    document.dispatchEvent(new Event("visibilitychange"));
  });

describe("a holdout response that moves the revision clears consent and refreshes on its own", () => {
  it("(a) a successful upload", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    consentAll();
    expect(confirmDisabled()).toBe(false);
    const held = holdReads(mocked.getEval as Mock);

    chooseFile(manifestFile());
    await screen.findByText(/The draft is now revision 2/);
    expect(consentCleared()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    expect(held.length).toBe(1); // the page started the refresh itself
    expect(renderedRevision()).toBe(1);
    expect(consentLocked()).toBe(true);

    await release(held[0]);
    await waitFor(() => expect(renderedRevision()).toBe(2));
    expect(confirmDisabled()).toBe(true);
    consentAll();
    expect(confirmDisabled()).toBe(false);
  });

  it("(b) a verify request that reports revision N+1", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    consentAll();
    expect(confirmDisabled()).toBe(false);
    // Another client replaces the bundle: the server is at 3, the page still shows 2.
    ctl.putHoldoutFromAnotherClient(draft.id);
    const held = holdReads(mocked.getEval as Mock);

    const meta = await startVerify();
    expect(meta.revision).toBe(3);
    expect(consentCleared()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    expect(held.length).toBe(1);
    expect(renderedRevision()).toBe(2);

    await release(held[0]);
    await waitFor(() => expect(renderedRevision()).toBe(3));
    consentAll();
    expect(confirmDisabled()).toBe(false);
  });

  it("(c) a plain metadata read that reports revision N+1", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    // The first plain read is slow: it answers only after another client has attached a bundle.
    let releasePlain: () => Promise<void> = async () => {};
    mocked.getEvalHoldout.mockImplementationOnce(
      (id, attempt, signal) =>
        new Promise((resolve, reject) => {
          releasePlain = async () => {
            await evalsApi.getEvalHoldout(id, attempt, signal).then(resolve, reject);
          };
        }),
    );
    renderEval(draft.id);
    await heading();
    await waitFor(() => expect(consentBoxes().length).toBeGreaterThan(0));
    consentAll();
    expect(confirmDisabled()).toBe(false);
    ctl.putHoldoutFromAnotherClient(draft.id);
    const held = holdReads(mocked.getEval as Mock);

    await act(async () => {
      await releasePlain();
    });
    await waitFor(() => expect(consentCleared()).toBe(true));
    expect(confirmDisabled()).toBe(true);
    expect(held.length).toBe(1);
    expect(renderedRevision()).toBe(1);

    await release(held[0]);
    await waitFor(() => expect(renderedRevision()).toBe(2));
    consentAll();
    expect(confirmDisabled()).toBe(false);
  });

  it("(d) an older read that lands after a fresh one is discarded", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    consentAll();
    const held = holdReads(mocked.getEval as Mock);
    // Read A starts at revision 1 (the owner returns to the tab).
    await visible();
    expect(held.length).toBe(1);
    // The upload moves the draft to 2 and starts read B.
    chooseFile(manifestFile());
    await screen.findByText(/The draft is now revision 2/);
    expect(held.length).toBe(2);

    await release(held[1]);
    await waitFor(() => expect(renderedRevision()).toBe(2));
    await waitFor(() => expect(consentLocked()).toBe(false));
    // A lands with revision 1 and is dropped: the page stays on 2 with the gate clear.
    await release(held[0]);
    expect(renderedRevision()).toBe(2);
    expect(screen.getAllByText("Revision 2").length).toBeGreaterThan(0);
    consentAll();
    expect(confirmDisabled()).toBe(false);
  });
});

describe("the refresh gate at the same revision", () => {
  it("a refused confirm at N is cleared only by a read started after the refusal, then a fresh red confirms at N", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    const attempt = await startVerify();
    expect(attempt.revision).toBe(2);
    expect(receipt()).toMatch(/Verifying/);
    consentAll();
    expect(confirmDisabled()).toBe(false);

    const held = holdReads(mocked.getEval as Mock);
    await visible(); // read P starts before the refusal
    expect(held.length).toBe(1);
    fireEvent.click(confirmButton());
    await screen.findByText(/The holdout has not been verified red against the pinned base/);
    expect(consentCleared()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    expect(held.length).toBe(2); // read F starts after it

    // P lands at the same revision: it cannot clear the gate.
    await release(held[0]);
    expect(renderedRevision()).toBe(2);
    expect(consentLocked()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    expect(screen.getByText(/Loading the latest revision of this draft/)).toBeTruthy();

    // F lands at the same revision and clears it.
    await release(held[1]);
    await waitFor(() => expect(consentLocked()).toBe(false));
    expect(renderedRevision()).toBe(2);

    // The followed attempt finishes red; consent again; confirm at the same revision.
    mocked.getEval.mockImplementation(evalsApi.getEval);
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));
    expect(mocked.getEvalHoldout).toHaveBeenCalledWith(draft.id, attempt.attempt_id, expect.any(AbortSignal));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 2 confirmed/);
    const view = await evalsApi.getEval(draft.id);
    expect(view.status).toBe("running");
    expect(view.trials?.filter((t) => t.run_id)).toHaveLength(1);
  });
});

describe("following the exact verification attempt", () => {
  it("treats an attempt 404 after another client's upload as an invalidation and shows the new version unverified", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    const attempt = await startVerify();
    consentAll();
    ctl.putHoldoutFromAnotherClient(draft.id); // revision 3, version 2; the attempt belonged to version 1

    await advance(3000);
    expect(mocked.getEvalHoldout).toHaveBeenCalledWith(draft.id, attempt.attempt_id, expect.any(AbortSignal));
    await screen.findByText(/That verification attempt is no longer current/);
    await waitFor(() => expect(renderedRevision()).toBe(3));
    expect(consentCleared()).toBe(true);
    await waitFor(() => expect(receipt()).toMatch(/Not verified yet/));
    expect(screen.queryByText(/Following verification attempt/)).toBeNull();
    // The version the panel now shows is the other client's.
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
  });

  it("hands the receipt to the plain read once another client starts a newer attempt on the same version", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    const attempt = await startVerify();
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Ready to confirm/));

    // Another client verifies the same bundle version again: its attempt is newer and still pending.
    const newer = await evalsApi.verifyEvalHoldout(draft.id);
    expect(newer).toMatchObject({ version: 1, verification: "pending" });
    expect(newer.attempt_id).not.toBe(attempt.attempt_id);
    await visible(); // the owner returns to the tab; the plain read names the newer attempt
    await waitFor(() => expect(receipt()).toMatch(/Verifying that the holdout fails on the pinned base/));
    expect(receipt()).not.toMatch(/Ready to confirm/);
    // The server agrees: the earlier red does not admit while the newer attempt is open.
    await waitFor(() => expect(consentLocked()).toBe(false));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/The holdout has not been verified red against the pinned base/);
    expect((await evalsApi.getEval(draft.id)).trials?.every((t) => !t.run_id)).toBe(true);
  });

  it("shows what the plain read reports after an upload, not the upload's own answer", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await screen.findByText("No holdout is attached to this draft.");
    // Another client replaces the bundle right after this page's upload reached the server.
    mocked.putEvalHoldout.mockImplementationOnce(async (id, file) => {
      const meta = await evalsApi.putEvalHoldout(id, file);
      ctl.putHoldoutFromAnotherClient(id);
      return meta;
    });
    // Plain reads answer only when the test releases them.
    const heldPlain: (() => Promise<void>)[] = [];
    mocked.getEvalHoldout.mockImplementation((id, attempt, signal) =>
      attempt
        ? evalsApi.getEvalHoldout(id, attempt, signal)
        : new Promise((resolve, reject) => {
            heldPlain.push(async () => {
              await evalsApi.getEvalHoldout(id, attempt, signal).then(resolve, reject);
            });
          }),
    );
    chooseFile(manifestFile());
    await screen.findByText(/Uploaded holdout version 1; refreshing. The draft is now revision 2/);
    // The upload's answer does not decide what is attached: nothing claims version 1.
    expect(screen.queryByText("Version")).toBeNull();
    expect(screen.getByText("Checking for an attached holdout…")).toBeTruthy();
    expect(heldPlain.length).toBeGreaterThan(0);

    mocked.getEvalHoldout.mockImplementation(evalsApi.getEvalHoldout);
    await act(async () => {
      for (const release of heldPlain) await release();
    });
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
    expect(receipt()).toMatch(/Not verified yet/);
    await waitFor(() => expect(renderedRevision()).toBe(3));
  });

  it("SYNTHETIC: an attempt 404 at the same revision gates confirm until a read started after it", async () => {
    // pruneAttemptSynthetic has no server equivalent (a retired attempt stays readable); it checks
    // the client's defensive handling of an exact-attempt 404 that does not move the revision.
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    const attempt = await startVerify();
    consentAll();
    const held = holdReads(mocked.getEval as Mock);
    await visible(); // an older read in flight
    ctl.pruneAttemptSynthetic(draft.id, attempt.attempt_id as string);

    await advance(3000);
    await screen.findByText(/That verification attempt is no longer current/);
    expect(consentCleared()).toBe(true);
    expect(held.length).toBe(2);
    await release(held[0]);
    expect(renderedRevision()).toBe(2);
    expect(consentLocked()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    await release(held[1]);
    await waitFor(() => expect(consentLocked()).toBe(false));
    expect(renderedRevision()).toBe(2);
  });
});

describe("holdouts disabled (the instance default)", () => {
  it("confirms an unattached draft normally, and shows holdouts_disabled only on the controls", async () => {
    const draft = await createDraft();
    await openDraft(draft.id);
    await screen.findByText("No holdout is attached to this draft.");
    chooseFile(manifestFile());
    // Nothing is attached, so nothing is blocked: a warning that says what the owner can do, not an error.
    const notice = await screen.findByText(OFF_UNATTACHED);
    expect(notice.getAttribute("role")).toBe("status");
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByText(/attached cannot be confirmed/)).toBeNull();
    expect(screen.queryByText(BLOCKED)).toBeNull();
    consentAll();
    expect(confirmDisabled()).toBe(false);
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 1 confirmed/);
  });

  it("blocks an attached draft after a refusal, keeps the block through other refusals, and lets an accepted verify clear it", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    await startVerify();
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));

    // The administrator turns holdouts off. The page cannot know until an operation answers.
    ctl.setHoldoutsEnabled(false);
    expect(screen.queryByText(BLOCKED)).toBeNull();
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(BLOCKED);
    await waitFor(() => expect(consentLocked()).toBe(false));
    consentAll();
    expect(confirmDisabled()).toBe(true);
    expect(screen.getByText("Confirm is unavailable while holdouts are disabled for this attached draft.")).toBeTruthy();
    expect(receipt()).toMatch(/no longer counts under the current holdout policy/);

    // A refusal that says nothing about the policy keeps the block.
    ctl.setHostingEnabled(false);
    fireEvent.click(verifyButton());
    await screen.findByText(/Holdout verification is unavailable/);
    expect(screen.getByText(BLOCKED)).toBeTruthy();
    ctl.setHostingEnabled(true);

    // Holdouts are back. An accepted verify clears the block; its pending attempt is not a receipt.
    ctl.setHoldoutsEnabled(true);
    await startVerify();
    expect(screen.queryByText(BLOCKED)).toBeNull();
    consentAll();
    expect(confirmDisabled()).toBe(false);
    fireEvent.click(confirmButton());
    await screen.findByText(/The holdout has not been verified red against the pinned base/);

    // A fresh red succeeds.
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red: the holdout fails on the pinned base\. Ready to confirm\./));
    await waitFor(() => expect(consentLocked()).toBe(false));
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/Revision 2 confirmed/);
  });

  it("keeps the block through an earlier-stage confirm refusal that lands after a verify set it", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    consentAll();
    // The confirm is in flight while the owner presses Verify.
    let refuseConfirm: () => void = () => {};
    mocked.confirmEval.mockImplementationOnce(
      () =>
        new Promise((_, reject) => {
          refuseConfirm = () => reject(refusal(409, "eval_revision_conflict", "eval revision no longer matches"));
        }),
    );
    fireEvent.click(confirmButton());
    expect(confirmButton().textContent).toBe("Confirming…");
    ctl.setHoldoutsEnabled(false);
    fireEvent.click(verifyButton());
    await screen.findByText(BLOCKED);

    // The confirm is refused before the server reached the holdout policy: that says nothing about it.
    await act(async () => {
      refuseConfirm();
    });
    await screen.findByText(/The draft changed since you loaded it/);
    expect(screen.getByText(BLOCKED)).toBeTruthy();
    await waitFor(() => expect(consentLocked()).toBe(false));
    consentAll();
    expect(confirmDisabled()).toBe(true);
    expect(screen.getByText("Confirm is unavailable while holdouts are disabled for this attached draft.")).toBeTruthy();
  });

  it("blocks on a confirm's holdouts_disabled even before the plain holdout read has loaded", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    ctl.putHoldoutFromAnotherClient(draft.id);
    ctl.setHoldoutsEnabled(false);
    // The plain holdout read never answers: the page does not know a holdout is attached.
    mocked.getEvalHoldout.mockImplementation(() => new Promise(() => {}));
    await openDraft(draft.id);
    expect(screen.getByText("Checking for an attached holdout…")).toBeTruthy();
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(BLOCKED);
    await waitFor(() => expect(consentLocked()).toBe(false));
    consentAll();
    expect(confirmDisabled()).toBe(true);
  });

  it("clears the block with a successful upload once holdouts are back", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    ctl.setHoldoutsEnabled(false);
    fireEvent.click(verifyButton());
    await screen.findByText(BLOCKED);

    ctl.setHoldoutsEnabled(true);
    await attachFromPage(3);
    expect(screen.queryByText(BLOCKED)).toBeNull();
  });

  it("clears the block with a verify refused for the image, and the old receipt is then refused at confirm", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    await startVerify();
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));
    ctl.setHoldoutsEnabled(false);
    fireEvent.click(verifyButton());
    await screen.findByText(BLOCKED);

    // Holdouts come back, but the bundle's image is no longer approved.
    ctl.setHoldoutsEnabled(true);
    await evalsApi.adminDeleteHoldoutImage(APPROVED_IMAGE);
    fireEvent.click(verifyButton());
    await screen.findByText(
      "The holdout image is not approved. Choose an approved image, then upload and verify the replacement bundle.",
    );
    expect(screen.queryByText(BLOCKED)).toBeNull();

    // The image is approved again (a new image generation): the red receipt from before does not count.
    await evalsApi.adminPutHoldoutImage(APPROVED_IMAGE);
    consentAll();
    fireEvent.click(confirmButton());
    await screen.findByText(/The holdout has not been verified red against the pinned base/);
    expect((await evalsApi.getEval(draft.id)).status).toBe("draft");
  });
});

describe("a re-upload the server asks for", () => {
  it("applies only to the version it was raised for: another client's new version re-enables Verify", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    // The stored bundle expired (or the base changed): the server refuses the verify.
    mocked.verifyEvalHoldout.mockRejectedValueOnce(refusal(409, "holdout_reupload_required", "upload the holdout manifest again"));
    fireEvent.click(verifyButton());
    await screen.findByText("The holdout bundle must be uploaded again. Upload the manifest again and verify the new revision.");
    await waitFor(() => expect(receipt()).toBe(REUPLOAD_RECEIPT));
    expect(receipt()).not.toMatch(/base moved/);
    expect(verifyButton().disabled).toBe(true);

    // Another client uploads a new version on the same base; the owner returns to the tab.
    ctl.putHoldoutFromAnotherClient(draft.id);
    await visible();
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
    await waitFor(() => expect(receipt()).toMatch(/Not verified yet/));
    expect(screen.queryByText(REUPLOAD_RECEIPT)).toBeNull();
    expect(verifyButton().disabled).toBe(false);
  });
});

describe("revisions only a draft read reports", () => {
  it("a dropped older read with a higher revision still closes Confirm, and re-reads the plain holdout metadata", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await screen.findByText("No holdout is attached to this draft.");
    consentAll();
    expect(confirmDisabled()).toBe(false);
    // Draft reads the server answers only when the test releases them, as if each request reached
    // the server late: an older read can then report a newer revision than a later one.
    const late: (() => Promise<void>)[] = [];
    mocked.getEval.mockImplementation(
      (id: string) =>
        new Promise((resolve, reject) => {
          late.push(async () => {
            await evalsApi.getEval(id).then(resolve, reject);
          });
        }),
    );
    await visible(); // read A
    await visible(); // read B
    expect(late.length).toBe(2);
    await act(async () => {
      await late[1](); // B answers revision 1 and is rendered
    });
    expect(renderedRevision()).toBe(1);

    ctl.putHoldoutFromAnotherClient(draft.id); // the server moves to revision 2
    const plainBefore = mocked.getEvalHoldout.mock.calls.length;
    await act(async () => {
      await late[0](); // A answers revision 2 but is older than B, so it is not rendered
    });
    expect(renderedRevision()).toBe(1);
    // Its revision still raises the floor: the consent for revision 1 is gone and Confirm waits.
    expect(consentCleared()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    expect(screen.getByText(/Loading the latest revision of this draft/)).toBeTruthy();
    // The raise re-reads the plain holdout metadata, which now shows the other client's bundle.
    const plainAfter = mocked.getEvalHoldout.mock.calls.slice(plainBefore);
    expect(plainAfter.some(([, attempt]) => attempt === undefined)).toBe(true);
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("1"));
    // A fresh read started after the raise renders revision 2 and reopens consent.
    expect(late.length).toBe(3);
    await act(async () => {
      await late[2]();
    });
    await waitFor(() => expect(renderedRevision()).toBe(2));
    await waitFor(() => expect(consentLocked()).toBe(false));
    consentAll();
    expect(confirmDisabled()).toBe(false);
  });
});

describe("a refreshed-draft confirm 409", () => {
  it("renders the refreshed draft at once but keeps consent closed until a read started after the refusal", async () => {
    const draft = await createDraft({ publish: "draft-pr" });
    await openDraft(draft.id);
    ctl.changeDraftPrTarget(draft.id, { targetRef: "refs/heads/release", headSha: "f".repeat(40) });
    consentAll();
    const held = holdReads(mocked.getEval as Mock);
    fireEvent.click(confirmButton());
    await screen.findByText(/The draft was refreshed to revision 2 because its publication admission changed/);
    expect(renderedRevision()).toBe(2);
    expect(held.length).toBe(1);
    expect(consentLocked()).toBe(true);
    expect(confirmDisabled()).toBe(true);
    expect(screen.getByText(/Loading the latest revision of this draft/)).toBeTruthy();

    await release(held[0]);
    await waitFor(() => expect(consentLocked()).toBe(false));
    expect(renderedRevision()).toBe(2);
    consentAll();
    expect(confirmDisabled()).toBe(false);
  });
});

// A server refusal carries only its reason: no version, no attempt. The hook infers what the server
// judged from the plain read it starts after the refusal, so each case below holds the refusal back
// while the world moves, then lets it land.
describe("draft-review timing races (#5083)", () => {
  const STALE_RECEIPT = /no longer counts under the current holdout policy/;

  type HeldPlain = { settle: (err?: unknown) => Promise<void> };
  /** Plain (no attempt) holdout reads answer only when the test settles them. */
  function holdPlainReads(): HeldPlain[] {
    const held: HeldPlain[] = [];
    mocked.getEvalHoldout.mockImplementation((id, attempt, signal) =>
      attempt
        ? evalsApi.getEvalHoldout(id, attempt, signal)
        : new Promise((resolve, reject) => {
            held.push({
              settle: async (err) => {
                if (err !== undefined) reject(err);
                else await evalsApi.getEvalHoldout(id, attempt, signal).then(resolve, reject);
              },
            });
          }),
    );
    return held;
  }
  async function settlePlain(held: HeldPlain[], err?: unknown) {
    await act(async () => {
      for (const h of held.splice(0)) await h.settle(err);
      mocked.getEvalHoldout.mockImplementation(evalsApi.getEvalHoldout);
    });
  }
  /** What the newest plain read named. */
  async function lastPlain(): Promise<EvalHoldoutMetadata | undefined> {
    const calls = mocked.getEvalHoldout.mock.calls;
    for (let i = calls.length - 1; i >= 0; i--) {
      if (calls[i][1] === undefined) return (await mocked.getEvalHoldout.mock.results[i].value) as EvalHoldoutMetadata;
    }
    return undefined;
  }
  /** Holds the next confirm; the returned function refuses it with a 409 reason. */
  function holdConfirm(): (reason: string) => Promise<void> {
    let reject: (err: unknown) => void = () => {};
    mocked.confirmEval.mockImplementationOnce(
      () =>
        new Promise((_, rej) => {
          reject = rej;
        }),
    );
    return (reason) =>
      act(async () => {
        reject(refusal(409, reason, "refused while in flight"));
      });
  }
  async function attachRed(draftId: string) {
    await attachFromPage(2);
    await startVerify();
    ctl.completeVerification(draftId, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));
  }

  describe("a re-upload refusal is about the version that was sent", () => {
    it("a verify refused for v1 does not flag v2 that another client uploaded meanwhile", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      let refuseVerify: () => void = () => {};
      mocked.verifyEvalHoldout.mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            refuseVerify = () => reject(refusal(409, "holdout_reupload_required", "upload the holdout manifest again"));
          }),
      );
      fireEvent.click(verifyButton());
      ctl.putHoldoutFromAnotherClient(draft.id); // v2
      await visible();
      await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));

      await act(async () => {
        refuseVerify();
      });
      await screen.findByText("The holdout bundle must be uploaded again. Upload the manifest again and verify the new revision.");
      await waitFor(() => expect(verifyButton().disabled).toBe(false));
      expect(receipt()).toMatch(/Not verified yet/);
      expect(receipt()).not.toBe(REUPLOAD_RECEIPT);
    });

    it("PRESERVATION: a confirm refused for the version still shown flags it once the post-refusal read lands", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      consentAll();
      mocked.confirmEval.mockRejectedValueOnce(refusal(409, "holdout_reupload_required", "upload the holdout manifest again"));
      fireEvent.click(confirmButton());
      await screen.findByText("The holdout bundle must be uploaded again. Upload the manifest again and verify the new revision.");
      await waitFor(() => expect(receipt()).toBe(REUPLOAD_RECEIPT));
      expect(verifyButton().disabled).toBe(true);
    });

    it("keeps a pending re-upload candidate when a confirm was sent without a visible version", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      ctl.putHoldoutFromAnotherClient(draft.id);
      const initialRead = holdPlainReads();
      await openDraft(draft.id);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      expect(screen.queryByRole("button", { name: "Verify holdout" })).toBeNull();

      await settlePlain(initialRead);
      const held = holdPlainReads();
      mocked.verifyEvalHoldout.mockRejectedValueOnce(refusal(409, "holdout_reupload_required", "upload again"));
      fireEvent.click(await screen.findByRole("button", { name: "Verify holdout" }));
      await screen.findByText(/The holdout bundle must be uploaded again\./);
      expect(held).toHaveLength(1);
      expect(receipt()).not.toBe(REUPLOAD_RECEIPT);

      await refuseConfirm("holdout_reupload_required");
      expect(held).toHaveLength(2);
      await settlePlain(held);
      expect(receipt()).toBe(REUPLOAD_RECEIPT);
      expect(verifyButton().disabled).toBe(true);
    });
  });

  describe("a policy refusal and the operations that landed after it was sent", () => {
    it("a confirm's late holdouts_disabled does not re-block after an accepted verify cleared the policy", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      // The verify is sent after the confirm and accepted: holdouts were on when it was judged.
      await startVerify();

      await refuseConfirm("holdouts_disabled");
      await screen.findByText(/Holdouts are turned off on this instance\./);
      await waitFor(() => expect(consentLocked()).toBe(false));
      expect(screen.queryByText(BLOCKED)).toBeNull();
      consentAll();
      expect(confirmDisabled()).toBe(false);
    });

    it("a confirm's late holdouts_disabled does not re-block after a verify refused for the image cleared the policy", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      // A verify sent after the confirm is refused for the image: holdouts were on when it was judged.
      await evalsApi.adminDeleteHoldoutImage(APPROVED_IMAGE);
      fireEvent.click(verifyButton());
      await screen.findByText(
        "The holdout image is not approved. Choose an approved image, then upload and verify the replacement bundle.",
      );

      await refuseConfirm("holdouts_disabled");
      await screen.findByText(/Holdouts are turned off on this instance\./);
      expect(screen.queryByText(BLOCKED)).toBeNull();
    });

    it("N3: a confirm's late holdouts_disabled does not block after an upload accepted since it was sent", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      // A second upload is accepted and the read shows the new version attached.
      chooseFile(manifestFile(APPROVED_IMAGE, "suite-3"));
      await screen.findByText(/The draft is now revision 3/);
      await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));

      await refuseConfirm("holdouts_disabled");
      await screen.findByText(/Holdouts are turned off on this instance\./);
      await waitFor(() => expect(consentLocked()).toBe(false));
      expect(screen.queryByText(BLOCKED)).toBeNull();
      consentAll();
      expect(confirmDisabled()).toBe(false);
    });

    it("B1: a confirm's late holdouts_disabled does not discard a newer upload refusal still waiting on the read", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      // An upload is accepted; the holdout goes back to loading and its reads are held.
      const held = holdPlainReads();
      chooseFile(manifestFile(APPROVED_IMAGE, "suite-3"));
      await screen.findByText(/The draft is now revision 3/);
      // Holdouts are turned off; a second upload is refused while the read is still loading.
      ctl.setHoldoutsEnabled(false);
      chooseFile(manifestFile());
      await screen.findByText(/A draft with a holdout attached cannot be confirmed until/);
      expect(screen.queryByText(BLOCKED)).toBeNull();

      await refuseConfirm("holdouts_disabled");
      await settlePlain(held);
      await screen.findByText(BLOCKED);
    });
  });

  describe("a holdouts_disabled upload refusal that lands while the holdout is still loading", () => {
    const attachedNotice = /A draft with a holdout attached cannot be confirmed until/;

    it("N1: an upload accepted after the refusal drops it, so the attached draft is not blocked", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      ctl.putHoldoutFromAnotherClient(draft.id);
      ctl.setHoldoutsEnabled(false);
      const held = holdPlainReads();
      await openDraft(draft.id);
      chooseFile(manifestFile());
      await screen.findByText(attachedNotice);

      ctl.setHoldoutsEnabled(true);
      chooseFile(manifestFile(APPROVED_IMAGE, "suite-again"));
      await screen.findByText(/Uploaded holdout version/);
      await settlePlain(held);
      await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
      await waitFor(() => expect(consentLocked()).toBe(false));
      expect(screen.queryByText(BLOCKED)).toBeNull();
      consentAll();
      expect(confirmDisabled()).toBe(false);
    });

    it("N4: a newer notice that replaced the refusal is kept when the read finds nothing attached", async () => {
      const draft = await createDraft();
      const held = holdPlainReads();
      await openDraft(draft.id);
      chooseFile(manifestFile());
      await screen.findByText(attachedNotice);
      // Another upload fails for an unrelated reason and replaces the notice; the refusal stays pending.
      mocked.putEvalHoldout.mockRejectedValueOnce(new ApiError(500, "boom", { error: "boom" }));
      chooseFile(manifestFile());
      await waitFor(() => expect(screen.queryByText(attachedNotice)).toBeNull());
      expect(screen.getByRole("alert")).toBeTruthy();

      await settlePlain(held);
      await waitFor(() => expect(screen.getByText("No holdout is attached to this draft.")).toBeTruthy());
      expect(screen.queryByText(OFF_UNATTACHED)).toBeNull();
      expect(screen.getByRole("alert")).toBeTruthy();
    });

    it("blocks the draft the read then shows as attached, and leaves its red receipt standing", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      ctl.putHoldoutFromAnotherClient(draft.id);
      await evalsApi.verifyEvalHoldout(draft.id);
      ctl.completeVerification(draft.id, "red");
      ctl.setHoldoutsEnabled(false);
      const held = holdPlainReads();
      await openDraft(draft.id);
      expect(screen.getByText("Checking for an attached holdout…")).toBeTruthy();

      chooseFile(manifestFile());
      await screen.findByText(attachedNotice);
      expect(screen.queryByText(BLOCKED)).toBeNull();
      await settlePlain(held);
      await screen.findByText(BLOCKED);
      // The refusal is not a verdict on the receipt: only an operation on the receipt makes it stale.
      expect(receipt()).toMatch(/Verified red/);
      expect(receipt()).not.toMatch(STALE_RECEIPT);
    });

    it("replaces the error notice with the unattached warning when the read finds nothing attached", async () => {
      const draft = await createDraft();
      const held = holdPlainReads();
      await openDraft(draft.id);
      chooseFile(manifestFile());
      await screen.findByText(attachedNotice);
      expect(screen.getByRole("alert")).toBeTruthy();
      // Nothing is attached on the server: the read answers 404.

      await settlePlain(held);
      await screen.findByText(OFF_UNATTACHED);
      expect(screen.queryByRole("alert")).toBeNull();
      expect(screen.queryByText(BLOCKED)).toBeNull();
    });

    it("PRESERVATION: a read that errors discards the refusal, so a later read of an attached draft does not block", async () => {
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      ctl.putHoldoutFromAnotherClient(draft.id);
      ctl.setHoldoutsEnabled(false);
      const held = holdPlainReads();
      await openDraft(draft.id);
      chooseFile(manifestFile());
      await screen.findByText(attachedNotice);

      await settlePlain(held, new ApiError(500, "boom", { error: "boom" }));
      await screen.findByText(/The holdout status could not be read/);
      await visible();
      await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("1"));
      await waitFor(() => expect(consentLocked()).toBe(false));
      expect(screen.queryByText(BLOCKED)).toBeNull();
      consentAll();
      expect(confirmDisabled()).toBe(false);
    });
  });

  describe("a verification_required confirm refusal marks the receipt that was sent, not the one on screen later", () => {
    it("N2: a holdouts_disabled confirm that newly blocks marks the red that was sent, not a newer one", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachRed(draft.id);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      const newer = await evalsApi.verifyEvalHoldout(draft.id);
      ctl.completeVerification(draft.id, "red");
      await visible();
      await waitFor(async () => expect((await lastPlain())?.attempt_id).toBe(newer.attempt_id));
      await advance(10);

      await refuseConfirm("holdouts_disabled");
      await screen.findByText(BLOCKED);
      await advance(10);
      expect(receipt()).toMatch(/Verified red/);
      expect(receipt()).not.toMatch(STALE_RECEIPT);
    });

    it("a newer red attempt that appeared while the confirm was in flight is not marked stale", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachRed(draft.id);
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      // Another client verifies again and finishes red on the same version.
      const newer = await evalsApi.verifyEvalHoldout(draft.id);
      ctl.completeVerification(draft.id, "red");
      await visible();
      await waitFor(async () => expect((await lastPlain())?.attempt_id).toBe(newer.attempt_id));
      await advance(10);

      await refuseConfirm("holdout_verification_required");
      await screen.findByText(/The holdout has not been verified red against the pinned base/);
      await waitFor(() => expect(consentLocked()).toBe(false));
      await advance(10);
      expect(receipt()).toMatch(/Verified red/);
      expect(receipt()).not.toMatch(STALE_RECEIPT);
    });

    it("a receipt that was still pending when the confirm was sent is not marked stale when it turns red", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachFromPage(2);
      await startVerify();
      consentAll();
      const refuseConfirm = holdConfirm();
      fireEvent.click(confirmButton());
      expect(confirmButton().textContent).toBe("Confirming…");
      ctl.completeVerification(draft.id, "red");
      await advance(3000);
      await waitFor(() => expect(receipt()).toMatch(/Verified red/));

      await refuseConfirm("holdout_verification_required");
      await screen.findByText(/The holdout has not been verified red against the pinned base/);
      await waitFor(() => expect(consentLocked()).toBe(false));
      await advance(10);
      expect(receipt()).toMatch(/Verified red/);
      expect(receipt()).not.toMatch(STALE_RECEIPT);
    });

    it("PRESERVATION: an unchanged red receipt the server refuses is marked stale once the post-refusal read lands", async () => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
      ctl.setHoldoutsEnabled(true);
      const draft = await createDraft();
      await openDraft(draft.id);
      await attachRed(draft.id);
      // The policy flips off and on: the old receipt predates the new instance generation.
      ctl.setHoldoutsEnabled(false);
      ctl.setHoldoutsEnabled(true);
      consentAll();
      fireEvent.click(confirmButton());
      await screen.findByText(/The holdout has not been verified red against the pinned base/);
      await waitFor(() => expect(receipt()).toMatch(STALE_RECEIPT));
    });
  });
});

describe("item 6: the attempt the panel shows is the one polled (#5083)", () => {
  const verifyBtn = () =>
    screen.getByRole("button", { name: /^(Verify holdout|Starting verification…)$/ }) as HTMLButtonElement;
  const exactCalls = (attemptId: string) => mocked.getEvalHoldout.mock.calls.filter((c) => c[1] === attemptId);
  const exactCallCount = () => mocked.getEvalHoldout.mock.calls.filter((c) => c[1] !== undefined).length;

  /** The next verify POST creates its attempt on the server at once but answers only when released. */
  function holdNextVerifyReply(): () => Promise<void> {
    let release: () => void = () => {};
    mocked.verifyEvalHoldout.mockImplementationOnce(async (id) => {
      const meta = await evalsApi.verifyEvalHoldout(id);
      return new Promise<EvalHoldoutMetadata>((resolve) => {
        release = () => resolve(meta);
      });
    });
    return () =>
      act(async () => {
        release();
      });
  }
  /** The first exact-attempt read from now on is answered with what the server said when it was sent, once released. */
  function holdFirstExactRead(): (err?: unknown) => Promise<void> {
    let taken = false;
    let release: (err?: unknown) => void = () => {};
    mocked.getEvalHoldout.mockImplementation((id, attempt, signal) => {
      if (attempt && !taken) {
        taken = true;
        const snapshot = evalsApi.getEvalHoldout(id, attempt, signal);
        return new Promise((resolve, reject) => {
          release = (err) => (err === undefined ? snapshot.then(resolve, reject) : reject(err));
        });
      }
      return evalsApi.getEvalHoldout(id, attempt, signal);
    });
    return (err) =>
      act(async () => {
        release(err);
      });
  }
  async function clickVerify() {
    await act(async () => {
      fireEvent.click(verifyBtn());
    });
  }
  async function attached() {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    await attachFromPage(2);
    return draft;
  }

  it("follows a pending attempt another client started after the local attempt finished, to its result", async () => {
    const draft = await attached();
    const a = await startVerify();
    ctl.completeVerification(draft.id, "red");
    const b = await evalsApi.verifyEvalHoldout(draft.id); // another client, after A completed
    expect(b.attempt_id).not.toBe(a.attempt_id);

    await advance(3000); // A's terminal answer; the plain read it starts shows B pending
    await waitFor(() => expect(receipt()).toMatch(/Verifying that the holdout fails on the pinned base/));
    await advance(3000);
    expect(mocked.getEvalHoldout).toHaveBeenCalledWith(draft.id, b.attempt_id, expect.any(AbortSignal));

    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));
    expect(mocked.verifyEvalHoldout).toHaveBeenCalledTimes(1); // the page never started a second verify
  });

  it("disables Verify on the first frame that shows another client's pending attempt, and polls that attempt", async () => {
    const draft = await attached();
    const a = await startVerify();
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));
    expect(verifyBtn().disabled).toBe(false);

    const b = await evalsApi.verifyEvalHoldout(draft.id);
    // act() flushes passive effects before it returns, and a MutationObserver callback runs only
    // after that, so neither can see the first committed frame. The React commit hook (installed
    // before react-dom loads, see commitProbe) runs right after each commit's DOM writes and before
    // its passive effects, so each sample is exactly one committed frame. Every frame that shows B's
    // pending receipt must show Verify disabled.
    const samples: { receipt: string; disabled: boolean }[] = [];
    commitProbe.onCommit = () => {
      const panel = screen.queryByTestId("holdout-receipt");
      const btn = screen.queryByRole("button", { name: /^(Verify holdout|Starting verification…)$/ });
      if (panel && btn) samples.push({ receipt: panel.textContent ?? "", disabled: (btn as HTMLButtonElement).disabled });
    };
    try {
      await visible();
    } finally {
      commitProbe.onCommit = null;
    }
    const showsB = samples.filter((s) => /Verifying/.test(s.receipt));
    expect(showsB.length).toBeGreaterThan(0);
    expect(showsB.filter((s) => !s.disabled)).toEqual([]);
    expect(receipt()).toMatch(/Verifying/);
    expect(verifyBtn().disabled).toBe(true);
    await advance(3000);
    expect(exactCalls(b.attempt_id as string).length).toBeGreaterThan(0);
    expect(exactCalls(a.attempt_id as string).length).toBe(1);
  });

  it("GUARD: a delayed verify reply for A does not take the poll back from B, which a plain read adopted", async () => {
    // Mutant: drop (i)/(ii) of the verify reply rule.
    const draft = await attached();
    const releaseReply = holdNextVerifyReply();
    await clickVerify(); // A exists on the server; its reply is held
    ctl.completeVerification(draft.id, "red");
    const b = await evalsApi.verifyEvalHoldout(draft.id);
    await visible(); // adopts B
    await waitFor(() => expect(receipt()).toMatch(/Verifying/));

    await releaseReply();
    await screen.findByText(/this page follows the attempt now in progress/);
    await advance(3000);
    expect(exactCalls(b.attempt_id as string).length).toBeGreaterThan(0);
    // Only B is ever polled by id.
    expect(new Set(mocked.getEvalHoldout.mock.calls.filter((c) => c[1]).map((c) => c[1]))).toEqual(
      new Set([b.attempt_id]),
    );
  });

  it("GUARD: a delayed verify reply for A does not take the poll back from a pending B an older-started read adopted", async () => {
    // Mutant: remove rule (iv) of the verify reply rule (rules (i)/(ii) need a seq above the send).
    const draft = await attached();
    let releaseRead: () => void = () => {};
    mocked.getEvalHoldout.mockImplementationOnce(
      (id, attempt, signal) =>
        new Promise((resolve, reject) => {
          releaseRead = () => evalsApi.getEvalHoldout(id, attempt, signal).then(resolve, reject);
        }),
    );
    await visible(); // a visibility read starts before the verify is sent, and is held
    const releaseReply = holdNextVerifyReply();
    await clickVerify(); // A is created by the POST; its reply is held
    ctl.completeVerification(draft.id, "red"); // another client finishes A ...
    const b = await evalsApi.verifyEvalHoldout(draft.id); // ... and starts B
    await act(async () => {
      releaseRead();
    });
    await waitFor(() => expect(receipt()).toMatch(/Verifying/)); // the older read shows B pending and adopts it

    await releaseReply();
    expect(screen.queryByText(/Verification started. This page follows that attempt/)).toBeNull();
    await advance(3000);
    expect(exactCalls(b.attempt_id as string).length).toBeGreaterThan(0);
    const polled = mocked.getEvalHoldout.mock.calls.filter((c) => c[1]).map((c) => c[1]);
    expect(new Set(polled)).toEqual(new Set([b.attempt_id]));
    expect(receipt()).toMatch(/Verifying/);
  });

  it("a delayed verify reply for version 1 while version 2 is shown does not announce following it", async () => {
    // Mutant: remove the older-version branch of the verify reply handler.
    const draft = await attached();
    const releaseReply = holdNextVerifyReply();
    await clickVerify(); // version 1's attempt exists on the server; its reply is held
    ctl.putHoldoutFromAnotherClient(draft.id); // version 2
    await visible();
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
    await waitFor(() => expect(receipt()).toMatch(/Not verified yet/));

    await releaseReply();
    const a = (await mocked.verifyEvalHoldout.mock.results[0]?.value) as EvalHoldoutMetadata;
    expect(screen.queryByText(/follows that attempt until it finishes/)).toBeNull();
    expect(screen.getByText(/That verification was for an older holdout version; the latest version is shown below\./)).toBeTruthy();
    await waitFor(() => expect(verifyBtn().disabled).toBe(false));
    await advance(6000);
    expect(exactCalls(a.attempt_id as string)).toEqual([]);
    expect(receipt()).toMatch(/Not verified yet/);
  });

  it("GUARD: a delayed verify reply for A after B is terminal leaves B's result and does not show Verifying", async () => {
    // Mutant: drop (i)/(ii) of the verify reply rule.
    const draft = await attached();
    const releaseReply = holdNextVerifyReply();
    await clickVerify();
    ctl.completeVerification(draft.id, "red");
    await evalsApi.verifyEvalHoldout(draft.id); // B
    await visible();
    await waitFor(() => expect(receipt()).toMatch(/Verifying/));
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));

    await releaseReply();
    expect(receipt()).toMatch(/Verified red/);
    expect(receipt()).not.toMatch(/Verifying/);
    await advance(6000);
    expect(receipt()).toMatch(/Verified red/);
    expect(receipt()).not.toMatch(/Verifying/);
  });

  it("keeps terminal B from a read started before the delayed Verify POST for A", async () => {
    // Mutant: remove the check for an attempt that first became visible after the send.
    const draft = await attached();
    let releaseRead!: () => void;
    mocked.getEvalHoldout.mockImplementationOnce((id, attempt, signal) =>
      new Promise((resolve, reject) => {
        releaseRead = () => evalsApi.getEvalHoldout(id, attempt, signal).then(resolve, reject);
      }),
    );
    await visible(); // starts the plain read before Verify is sent
    const releaseReply = holdNextVerifyReply();
    await clickVerify();
    ctl.completeVerification(draft.id, "red");
    await evalsApi.verifyEvalHoldout(draft.id); // B replaces A
    ctl.completeVerification(draft.id, "green");
    await act(async () => releaseRead());
    await waitFor(() => expect(receipt()).toMatch(/passes on the pinned base/));

    const readsBeforeReply = mocked.getEvalHoldout.mock.calls.length;
    await releaseReply();
    expect(receipt()).toMatch(/passes on the pinned base/);
    expect(screen.getByText(/That reply was for a different verification attempt/)).toBeTruthy();
    expect(verifyBtn().disabled).toBe(false);
    expect(mocked.getEvalHoldout.mock.calls.length).toBeGreaterThan(readsBeforeReply);
    await advance(3000);
    expect(exactCallCount()).toBe(0);
  });

  it("GUARD: a delayed verify reply for an attempt the page already shows finished changes nothing", async () => {
    // Mutants: drop (c'); drop (iii) of the verify reply rule.
    const draft = await attached();
    const releaseReply = holdNextVerifyReply();
    await clickVerify(); // A, reply held
    await visible(); // the plain read shows A pending: adopted
    await waitFor(() => expect(receipt()).toMatch(/Verifying/));
    ctl.completeVerification(draft.id, "red");
    await visible(); // the plain read shows A finished
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));

    await releaseReply();
    expect(screen.queryByText(/Verification started/)).toBeNull();
    expect(screen.getByText(/already finished; its result is shown below/)).toBeTruthy();
    expect(receipt()).toMatch(/Verified red/);
    expect(receipt()).not.toMatch(/Verifying/);
    await waitFor(() => expect(verifyBtn().disabled).toBe(false));
    await advance(6000);
    expect(exactCallCount()).toBe(0);
    expect(receipt()).toMatch(/Verified red/);
  });

  it("GUARD: an old poll's answer does not disturb the run that replaced it", async () => {
    // Mutant: remove the generation check. The answer would reset the newer run's timer.
    await attached();
    const releaseReply = holdNextVerifyReply();
    await clickVerify(); // A, reply held
    await visible(); // adopts A pending
    await waitFor(() => expect(receipt()).toMatch(/Verifying/));
    const releasePoll = holdFirstExactRead();
    await advance(3000); // poll 1 is sent and held
    expect(exactCallCount()).toBe(1);

    await releaseReply(); // reinstalls A: the poll effect restarts its timer
    await advance(1500);
    await releasePoll(); // poll 1 answers pending, late
    expect(exactCallCount()).toBe(1);
    await advance(1500); // 3000 since the reinstall: poll 2
    expect(exactCallCount()).toBe(2);
  });

  it("PRESERVATION: a held exact answer that lands after a terminal plain read does not reopen the attempt", async () => {
    const draft = await attached();
    const a = await startVerify();
    const releasePoll = holdFirstExactRead();
    await advance(3000); // poll for A sent, held pending
    expect(exactCallCount()).toBe(1);
    ctl.completeVerification(draft.id, "red");
    await visible();
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));

    await releasePoll();
    expect(receipt()).toMatch(/Verified red/);
    expect(receipt()).not.toMatch(/Verifying/);
    await advance(9000);
    expect(exactCalls(a.attempt_id as string).length).toBe(1);
    expect(verifyBtn().disabled).toBe(false);
  });

  it("PRESERVATION: a verify after a red on the same version follows the new attempt at once", async () => {
    // Mutant: drop the sendSeq bound in (i)/(ii).
    const draft = await attached();
    const a = await startVerify();
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));

    fireEvent.click(verifyBtn());
    await screen.findByText(/Verification started. This page follows that attempt until it finishes./);
    expect(receipt()).toMatch(/Verifying/);
    expect(verifyBtn().disabled).toBe(true);
    await advance(3000);
    const polled = exactCalls(a.attempt_id as string).length;
    expect(polled).toBe(1); // A's own terminal poll, nothing since
    expect(exactCallCount()).toBeGreaterThan(1);
  });

  it("follows a new Verify attempt when a read after the send still shows the previous receipt", async () => {
    const draft = await attached();
    const previous = await startVerify();
    ctl.completeVerification(draft.id, "red");
    await advance(3000);
    await waitFor(() => expect(receipt()).toMatch(/Verified red/));

    let acceptVerify!: () => Promise<void>;
    mocked.verifyEvalHoldout.mockImplementationOnce((id) =>
      new Promise((resolve, reject) => {
        acceptVerify = () => evalsApi.verifyEvalHoldout(id).then(resolve, reject);
      }),
    );
    await clickVerify();
    await visible(); // This GET sees the old receipt before the Verify POST commits.
    expect(mocked.getEvalHoldout).toHaveBeenLastCalledWith(draft.id, undefined, expect.any(AbortSignal));
    const holdoutReads = mocked.getEvalHoldout.mock.results;
    expect(await holdoutReads[holdoutReads.length - 1]?.value).toMatchObject({ attempt_id: previous.attempt_id });
    expect(receipt()).toMatch(/Verified red/);

    const readsBeforeReply = mocked.getEvalHoldout.mock.calls.length;
    await act(async () => acceptVerify());
    expect(receipt()).toMatch(/Verifying/);
    expect(verifyBtn().disabled).toBe(true);
    expect(mocked.getEvalHoldout).toHaveBeenCalledTimes(readsBeforeReply);
    const verifyResults = mocked.verifyEvalHoldout.mock.results;
    const next = (await verifyResults[verifyResults.length - 1]?.value) as EvalHoldoutMetadata;
    expect(next.attempt_id).not.toBe(previous.attempt_id);
    await advance(3000);
    expect(mocked.getEvalHoldout).toHaveBeenLastCalledWith(draft.id, next.attempt_id, expect.any(AbortSignal));
  });

  it("PRESERVATION: a verify that answers for version 2 while version 1 is shown is followed", async () => {
    const draft = await attached();
    ctl.putHoldoutFromAnotherClient(draft.id); // the server is at version 2; the page shows version 1
    const meta = await startVerify();
    expect(meta.version).toBe(2);
    await advance(3000);
    expect(mocked.getEvalHoldout).toHaveBeenCalledWith(draft.id, meta.attempt_id, expect.any(AbortSignal));
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
    expect(receipt()).toMatch(/Verifying/);
  });

  it("PRESERVATION: a late answer for an attempt a bundle replacement retired raises no notice and no read", async () => {
    const draft = await attached();
    await startVerify();
    const releasePoll = holdFirstExactRead();
    await advance(3000); // the poll for the version-1 attempt is held
    ctl.putHoldoutFromAnotherClient(draft.id); // version 2
    await visible();
    await waitFor(() => expect(screen.getByText("Version").nextElementSibling?.textContent).toBe("2"));
    await waitFor(() => expect(receipt()).toMatch(/Not verified yet/));
    const draftReads = mocked.getEval.mock.calls.length;

    await releasePoll(new ApiError(404, "not found", { error: "not found" }));
    expect(screen.queryByText(/no longer current/)).toBeNull();
    expect(mocked.getEval.mock.calls.length).toBe(draftReads);
    expect(receipt()).toMatch(/Not verified yet/);
  });

  it("PRESERVATION: a plain read from before a 404 does not bring the dropped attempt back", async () => {
    // Mutants: remove the droppedAtPlainSeq guard; remove verifyWait's second branch.
    const draft = await attached();
    const a = await startVerify();
    await visible(); // the plain read names A pending
    await waitFor(() => expect(receipt()).toMatch(/Verifying/));
    const held = (() => {
      const reads: (() => Promise<void>)[] = [];
      mocked.getEvalHoldout.mockImplementation((id, attempt, signal) =>
        attempt
          ? evalsApi.getEvalHoldout(id, attempt, signal)
          : new Promise((resolve, reject) => {
              reads.push(() => evalsApi.getEvalHoldout(id, attempt, signal).then(resolve, reject));
            }),
      );
      return reads;
    })();
    ctl.pruneAttemptSynthetic(draft.id, a.attempt_id as string);

    await advance(3000); // the exact read answers 404
    await screen.findByText(/no longer current/);
    expect(held.length).toBe(1); // the read the 404 started is held
    await advance(9000);
    expect(exactCalls(a.attempt_id as string).length).toBe(1);
    expect(verifyBtn().disabled).toBe(true);

    await act(async () => {
      for (const read of held.splice(0)) await read();
    });
    await waitFor(() => expect(verifyBtn().disabled).toBe(false));
    expect(exactCalls(a.attempt_id as string).length).toBe(1);
  });
});

describe("holdouts enabled", () => {
  it("describes a holdout result as evidence about the fix, not proof that the issue is fixed", async () => {
    const draft = await createDraft();
    await openDraft(draft.id);
    const panel = screen.getByRole("region", { name: "Holdout" });
    const text = panel.textContent ?? "";
    expect(text).toMatch(/verification must show it fails on the pinned base/);
    expect(text).toMatch(/reports whether the suite passes on that trial's patch/);
    expect(text).toMatch(/evidence about the fix, not proof that the issue is fixed/);
    expect(text).not.toMatch(/only by fixing the issue/);
  });

  it("names an unapproved image and its next step", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    await openDraft(draft.id);
    chooseFile(manifestFile(UNAPPROVED_IMAGE));
    await screen.findByText(
      "The holdout image is not approved. Choose an approved image, then upload and verify the replacement bundle.",
    );
    expect(screen.getByText("No holdout is attached to this draft.")).toBeTruthy();
    expect(renderedRevision()).toBe(1);
  });

  it("clears the file input after an upload and never writes the bundle to browser storage", async () => {
    ctl.setHoldoutsEnabled(true);
    const spies = [vi.spyOn(globalThis.localStorage, "setItem"), vi.spyOn(globalThis.sessionStorage, "setItem")];
    const before = storageSnapshot();
    const draft = await createDraft();
    await openDraft(draft.id);
    const input = fileInput();
    const bundle = manifestFile(APPROVED_IMAGE, "secret-suite-body");
    chooseFile(bundle);
    await screen.findByText(/The draft is now revision 2/);
    await waitFor(() => expect(fileInput()).not.toBe(input));
    expect(fileInput().value).toBe("");
    expect(fileInput().files?.length ?? 0).toBe(0);
    // Only the upload carried the file; every read went out without it.
    expect(mocked.putEvalHoldout).toHaveBeenCalledWith(draft.id, bundle);
    for (const call of mocked.getEvalHoldout.mock.calls) expect(call.some((arg) => arg instanceof File)).toBe(false);
    expectNoStorageWrites(spies as unknown as Mock[], before, ["secret-suite-body"]);
  });
});
