import "../index.css";
import { afterEach, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { api, type SlackNotifyPrefs } from "../lib/api";
import { SlackNotifications } from "./SlackNotifications";

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: { getMySlack: vi.fn(), getMySlackPrefs: vi.fn(), setMySlackPrefs: vi.fn() },
}));

afterEach(() => {
  cleanup();
  vi.resetAllMocks();
});

const prefs = (overrides: Partial<SlackNotifyPrefs> = {}): SlackNotifyPrefs => ({
  outcome: "ping", progress: "ping", health: "ping", automation: "ping",
  quiet_start: "", quiet_end: "", decisions_respect_quiet: false, show_run_details: false,
  tz: "UTC", tz_source: "utc_fallback",
  ...overrides,
});

it("saves Show run details from the keyboard, keeping focus on the box while the save is pending", async () => {
  await page.viewport(390, 900);
  vi.mocked(api.getMySlack).mockResolvedValue({
    slack: { member_id: null, notify: true, resolved_id: "U1", confirmed: true, state: "confirmed", workspace: "connected" },
  });
  vi.mocked(api.getMySlackPrefs).mockResolvedValue(prefs());
  let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
  vi.mocked(api.setMySlackPrefs).mockImplementation(
    () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
  );
  render(<MemoryRouter><SlackNotifications /></MemoryRouter>);

  const box = (await screen.findByLabelText("Show run details")) as HTMLInputElement;
  await waitFor(() => expect(box.disabled).toBe(false));
  expect(box.offsetHeight).toBeGreaterThan(0);
  expect(box.checked).toBe(false);

  box.focus();
  await userEvent.keyboard(" ");
  await waitFor(() => expect(api.setMySlackPrefs).toHaveBeenCalledTimes(1));
  expect(api.setMySlackPrefs).toHaveBeenCalledExactlyOnceWith({ show_run_details: true });
  // Pending: inert but still focusable, so keyboard focus is not thrown back to the page.
  expect(box.getAttribute("aria-disabled")).toBe("true");
  expect(box.disabled).toBe(false);
  expect(document.activeElement).toBe(box);
  await userEvent.keyboard(" ");
  expect(api.setMySlackPrefs).toHaveBeenCalledTimes(1);

  resolveSave(prefs({ show_run_details: true }));
  await waitFor(() => expect(box.getAttribute("aria-disabled")).toBeNull());
  expect(box.checked).toBe(true);
  expect(document.activeElement).toBe(box);
});
