import "../index.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, screen } from "@testing-library/react";
import { api, type Repo } from "../lib/api";
import type { EvalHoldoutMetadata } from "../lib/apiTypes";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import { chooseFile, createDraft, manifestFile, renderEval } from "./evals/evalDraft.testkit";

// PRD #4814 / #5083 item 6, in a real browser: while another client's verification attempt is
// pending, the draft's "Verify holdout" button is genuinely disabled (not merely carrying the
// attribute in a stand-in DOM), and it is enabled again once the page has followed that attempt to
// its result. Only setTimeout and clearTimeout are faked, and only advanced explicitly: Testing
// Library's waitFor would wait on the faked setTimeout, so the fake-timer part polls with
// expect.poll instead.

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "browser-owner" }),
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
  mocked.listRepos.mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[] });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const verifyButton = () => screen.getByRole("button", { name: "Verify holdout" }) as HTMLButtonElement;
const receipt = () => screen.getByTestId("holdout-receipt").textContent ?? "";

async function advance(ms: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

describe("draft holdout verification in Chromium", () => {
  it("keeps Verify disabled while another client's attempt is pending, and enables it once that attempt is followed to its result", async () => {
    ctl.setHoldoutsEnabled(true);
    const draft = await createDraft();
    renderEval(draft.id);
    await screen.findByRole("heading", { level: 1, name: (name) => name !== "Eval" });
    chooseFile(manifestFile());
    await screen.findByText(/The draft is now revision 2/);
    await screen.findByText("Version");

    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    await act(async () => {
      fireEvent.click(verifyButton());
    });
    await expect.poll(() => screen.queryByText(/Verification started/) !== null).toBe(true);
    expect(verifyButton().matches(":disabled")).toBe(true);

    // Local attempt A finishes; before the page reads that, another client starts B.
    ctl.completeVerification(draft.id, "red");
    const b = await evalsApi.verifyEvalHoldout(draft.id);
    await advance(3000); // A's terminal answer; the plain read it starts names B pending
    await expect.poll(() => receipt()).toMatch(/Verifying that the holdout fails on the pinned base/);
    const verify = verifyButton();
    expect(verify.matches(":disabled")).toBe(true);
    expect(verify.getBoundingClientRect().height).toBeGreaterThan(0);

    // Hold B's exact poll answer, so B's terminal result reaches the page only when released.
    let heldB: Promise<EvalHoldoutMetadata> | null = null;
    let releaseB: () => void = () => {};
    mocked.getEvalHoldout.mockImplementation((id, attempt, signal) => {
      if (attempt !== b.attempt_id) return evalsApi.getEvalHoldout(id, attempt, signal);
      heldB = new Promise<void>((resolve) => {
        releaseB = resolve;
      }).then(() => evalsApi.getEvalHoldout(id, attempt, signal));
      return heldB;
    });
    await advance(3000); // B's poll fires and is pending
    await expect.poll(() => heldB !== null).toBe(true);
    expect(verifyButton().matches(":disabled")).toBe(true);

    ctl.completeVerification(draft.id, "red"); // B resolves on the server
    await act(async () => {
      releaseB();
    });
    // No further timer advance: the held answer's terminal metadata alone re-enables Verify.
    await expect.poll(() => receipt()).toMatch(/Verified red/);
    await expect.poll(() => verifyButton().matches(":disabled")).toBe(false);
    expect(mocked.verifyEvalHoldout).toHaveBeenCalledTimes(1);
  });
});
