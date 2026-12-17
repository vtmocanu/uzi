import "../index.css";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, within } from "@testing-library/react";
import { api, type Repo } from "../lib/api";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import { renderEval } from "./evals/evalDraft.testkit";

// Issue #5142, in a real browser: the owner's extend dialog on a narrow screen (Vitest's default
// iframe is 414 px wide). jsdom has no layout engine, so it cannot tell whether the long Retry label
// wraps inside its dialog or runs out of it, or whether the near-limit warning and its button stay
// on screen. The same flow in jsdom, with every refusal and retry path, is EvalView.extend.test.tsx.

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
    cancelEval: vi.fn(),
    deleteEval: vi.fn(),
    listRepos: vi.fn(),
    getEvalHoldout: vi.fn(),
    extendEval: vi.fn(),
  },
}));

const mocked = vi.mocked(api);

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("fixtures");
  window.sessionStorage.clear();
  mocked.getEval.mockImplementation(evalsApi.getEval);
  mocked.getEvalReport.mockImplementation(evalsApi.getEvalReport);
  mocked.cancelEval.mockImplementation(evalsApi.cancelEval);
  mocked.deleteEval.mockImplementation(evalsApi.deleteEval);
  mocked.getEvalHoldout.mockImplementation(evalsApi.getEvalHoldout);
  mocked.extendEval.mockImplementation(evalsApi.extendEval);
  mocked.listRepos.mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[] });
});

afterEach(() => {
  cleanup();
  window.sessionStorage.clear();
});

const RETRY = "Retry (sends the same request; it will not extend twice)";

// Whole inside the box that is meant to hold it, with its text not cut off.
function expectContained(el: HTMLElement, box: DOMRect) {
  const r = el.getBoundingClientRect();
  expect(r.width, `${el.textContent} has a width`).toBeGreaterThan(0);
  expect(r.height, `${el.textContent} has a height`).toBeGreaterThan(0);
  expect(r.left, `${el.textContent} starts inside`).toBeGreaterThanOrEqual(box.left - 0.5);
  expect(r.right, `${el.textContent} ends inside`).toBeLessThanOrEqual(box.right + 0.5);
  expect(el.scrollWidth, `${el.textContent} is not clipped sideways`).toBeLessThanOrEqual(el.clientWidth + 1);
  expect(el.scrollHeight, `${el.textContent} is not clipped downwards`).toBeLessThanOrEqual(el.clientHeight + 1);
}

describe("the extend dialog in Chromium", () => {
  it("opens from the near-limit warning, keeps a lost answer retryable inside its box, and the warning leaves once the extension is in", async () => {
    // A1 has used 85% of its hour: the warning shows, with its own Extend button.
    ctl.setTrialWallElapsed("eval-running", "a", 1, 3060);
    // The answer to the first request is lost after the server recorded it.
    ctl.queueExtendFaults("network_after_record");
    renderEval("eval-running");
    await screen.findByRole("heading", { level: 1, name: (name) => name !== "Eval" });

    const notice = await screen.findByTestId("near-limit-notice");
    const warning = within(notice).getByRole("status");
    expect(warning.textContent).toBe("Trial A1 has used 85% of its time limit. A trial that reaches its limit stops and fails.");
    const noticeBox = notice.getBoundingClientRect();
    const openFromNotice = within(notice).getByRole("button", { name: "Extend time limit…" });
    expectContained(openFromNotice, noticeBox);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(document.documentElement.clientWidth);

    fireEvent.click(openFromNotice);
    const dialog = screen.getByRole("dialog", { name: "Extend the trial time limit" });
    const panel = dialog.firstElementChild as HTMLElement;
    const panelBox = () => panel.getBoundingClientRect();
    // The presets and the custom field fit the panel.
    for (const name of ["1 hour", "2 hours", "4 hours", "Custom"]) {
      expectContained(within(dialog).getByRole("radio", { name }), panelBox());
    }
    fireEvent.click(within(dialog).getByRole("radio", { name: "Custom" }));
    fireEvent.change(within(dialog).getByLabelText("Custom duration (minutes)"), { target: { value: "90" } });
    expect(within(dialog).getByText(/The new limit is/).textContent).toBe("The new limit is 2 hours 30 minutes per trial.");
    const send = within(dialog).getByRole("button", { name: "Extend time limit" }) as HTMLButtonElement;
    expect(send.matches(":disabled")).toBe(false);
    fireEvent.click(send);

    // No clear answer: the same request is on offer, and its long label wraps onto a second line inside the panel.
    const retry = await within(dialog).findByRole("button", { name: RETRY });
    expect(within(dialog).getByRole("alert").textContent).toBe(
      "The request did not get an answer. Check your connection. Retry sends the same request, so it will not extend twice.",
    );
    for (const button of within(dialog).getAllByRole("button")) expectContained(button, panelBox());
    expect((retry as HTMLButtonElement).matches(":disabled")).toBe(false);
    expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(document.documentElement.clientWidth);
    const firstKey = mocked.extendEval.mock.calls[0][1].idempotency_key;

    fireEvent.click(retry);
    await screen.findByText("Time limit extended by 1 hour 30 minutes. Trials now run up to 2 hours 30 minutes.");
    expect(screen.queryByRole("dialog")).toBeNull();
    // The same key both times: the server replayed it, so one extension was recorded.
    expect(mocked.extendEval.mock.calls.map(([, body]) => body)).toEqual([
      { seconds: 5400, idempotency_key: firstKey },
      { seconds: 5400, idempotency_key: firstKey },
    ]);
    expect((await evalsApi.getEval("eval-running")).wall_extensions).toHaveLength(1);
    // 3060 s of the new 9000 s limit: the warning is gone, the trial row says how much is used.
    expect(screen.queryByTestId("near-limit-notice")).toBeNull();
    expect(screen.getByText("34% of its time limit used")).toBeTruthy();
    expect(window.sessionStorage.length).toBe(0);
  });
});
