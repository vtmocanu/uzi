import "../index.css";
import { afterEach, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { api, type SlackLink, type SlackNotifyPrefs } from "../lib/api";
import { ApiError } from "../lib/apiError";
import { SlackNotifications } from "./SlackNotifications";

// The daily digest row (#4850 M2) in a real Chromium: the native time input, the native
// disabled Digest only option, the refusal and the zone line, at phone widths in both themes.

vi.mock("../lib/api", () => ({
  api: {
    getMySlack: vi.fn(),
    getMySlackPrefs: vi.fn(),
    setMySlackPrefs: vi.fn(),
    setMySlackNotify: vi.fn(),
    setMySlackOverride: vi.fn(),
    testMySlackDM: vi.fn(),
  },
}));

const originalTheme = document.documentElement.getAttribute("data-theme");
afterEach(() => {
  cleanup();
  vi.resetAllMocks();
  if (originalTheme === null) document.documentElement.removeAttribute("data-theme");
  else document.documentElement.setAttribute("data-theme", originalTheme);
});

const link: SlackLink = {
  member_id: null, notify: true, resolved_id: "U1", confirmed: true, state: "confirmed", workspace: "connected",
};

// A server that knows the digest, keeping what was saved and enforcing the pairing rule.
function serve(initial: Partial<SlackNotifyPrefs>) {
  let stored: SlackNotifyPrefs = {
    outcome: "ping", progress: "ping", health: "ping", automation: "ping",
    quiet_start: "", quiet_end: "", decisions_respect_quiet: false,
    digest_at: null, show_run_details: false, tz: "Europe/Bucharest", tz_source: "slack", ...initial,
  };
  vi.mocked(api.getMySlack).mockResolvedValue({ slack: link });
  vi.mocked(api.getMySlackPrefs).mockImplementation(async () => stored);
  vi.mocked(api.setMySlackPrefs).mockImplementation(async (patch) => {
    const next = { ...stored, ...patch };
    if (next.automation === "digest_only" && !next.digest_at) {
      throw new ApiError(400, patch.automation === "digest_only"
        ? "Set a daily digest time before choosing Digest only for automation"
        : "Choose Ping me or Off for automation first");
    }
    stored = { ...next, digest_at: next.digest_at || null };
    return stored;
  });
}

const renderCard = () => render(<MemoryRouter><div className="p-3"><SlackNotifications /></div></MemoryRouter>);
const digestSwitch = () => screen.findByRole("switch", { name: "Daily digest" });
const digestOnly = () =>
  Array.from((screen.getByLabelText("Automation") as HTMLSelectElement).options).find((o) => o.value === "digest_only")!;

it.each([
  ["ember", 320], ["ember", 390], ["dawn", 320], ["dawn", 390],
] as const)("sets the digest time from the keyboard in %s at %ipx without overflow", async (theme, width) => {
  await page.viewport(width, 900);
  document.documentElement.setAttribute("data-theme", theme);
  serve({});
  const { container } = renderCard();
  const toggle = await digestSwitch();
  toggle.focus();
  await userEvent.keyboard("{Enter}");
  const input = screen.getByLabelText("Send at") as HTMLInputElement;
  expect(input.type).toBe("time");
  expect(input.value).toBe("08:30");
  await userEvent.fill(input, "09:15");
  expect(input.value).toBe("09:15");
  // Keyboard flow: the time input, then its Save. Tab first walks the input's own hour, minute
  // (and, in a 12-hour locale, AM/PM) fields, so step until focus leaves it, at most 4 times.
  input.focus();
  for (let i = 0; i < 4 && document.activeElement === input; i++) await userEvent.tab();
  const save = screen.getByRole("button", { name: "Save digest time" });
  expect(document.activeElement).toBe(save);
  await userEvent.keyboard("{Enter}");
  await waitFor(() => expect(api.setMySlackPrefs).toHaveBeenCalledExactlyOnceWith({ digest_at: "09:15" }));
  await waitFor(() => expect(save.parentElement?.textContent).toContain("Saved"));
  // Save still has focus once its save has finished: the saved, unchanged draft marks it
  // aria-disabled, never natively disabled, so the browser does not blur it.
  expect(document.activeElement).toBe(save);
  const zone = document.getElementById("slack-digest-zone")!;
  expect(zone.textContent).toBe("The digest time uses your Slack time zone: Europe/Bucharest.");
  expect(zone.getBoundingClientRect().height).toBeGreaterThan(0);
  for (const el of container.querySelectorAll("input, select, button")) {
    expect(el.getBoundingClientRect().right).toBeLessThanOrEqual(width);
  }
  expect(document.documentElement.scrollWidth).toBeLessThanOrEqual(width);
});

it("keeps Digest only a disabled native option until a digest time is saved", async () => {
  await page.viewport(390, 900);
  serve({});
  renderCard();
  await digestSwitch();
  const select = screen.getByLabelText("Automation") as HTMLSelectElement;
  expect(digestOnly().textContent).toBe("Digest only");
  expect(digestOnly().disabled).toBe(true);
  expect(digestOnly().matches(":disabled")).toBe(true);
  expect(document.getElementById(select.getAttribute("aria-describedby")!)?.textContent).toContain(
    "Save a daily digest time below to choose Digest only.",
  );
  await userEvent.click(await digestSwitch());
  await userEvent.click(screen.getByRole("button", { name: "Save digest time" }));
  await waitFor(() => expect(digestOnly().disabled).toBe(false));
  await userEvent.selectOptions(select, "digest_only");
  await waitFor(() => expect(api.setMySlackPrefs).toHaveBeenLastCalledWith({ automation: "digest_only" }));
  await waitFor(() => expect(select.value).toBe("digest_only"));
});

it("shows the refusal when the digest is turned off while Automation is Digest only", async () => {
  await page.viewport(390, 900);
  serve({ digest_at: "08:30", automation: "digest_only" });
  renderCard();
  const toggle = await digestSwitch();
  // Said before the click, beside the switch, and part of its description.
  const note = document.getElementById("slack-digest-locked")!;
  expect(note.textContent).toBe("Automation is set to Digest only, so the digest stays on until you change Automation.");
  expect(note.getBoundingClientRect().height).toBeGreaterThan(0);
  expect(note.getBoundingClientRect().right).toBeLessThanOrEqual(390);
  expect(toggle.getAttribute("aria-describedby")).toBe("slack-digest-hint slack-digest-locked");
  toggle.focus();
  await userEvent.keyboard("{Enter}");
  const alert = await screen.findByRole("alert");
  expect(alert.textContent).toBe("Couldn't turn the daily digest off: Choose Ping me or Off for automation first");
  expect(alert.getBoundingClientRect().right).toBeLessThanOrEqual(390);
  expect(api.setMySlackPrefs).not.toHaveBeenCalled();
  expect(toggle.getAttribute("aria-checked")).toBe("true");
  expect(document.activeElement).toBe(toggle);
  expect((screen.getByLabelText("Send at") as HTMLInputElement).value).toBe("08:30");
});

it("says the digest time is UTC beside the digest row while quiet hours are off", async () => {
  await page.viewport(390, 900);
  serve({ tz: "UTC", tz_source: "utc_fallback" });
  renderCard();
  expect((await screen.findByRole("switch", { name: "Quiet hours" })).getAttribute("aria-checked")).toBe("false");
  await digestSwitch();
  const zone = document.getElementById("slack-digest-zone")!;
  expect(zone.textContent).toBe("The digest time uses UTC: Slack did not report a time zone.");
  const rect = zone.getBoundingClientRect();
  expect(rect.height).toBeGreaterThan(0);
  expect(rect.right).toBeLessThanOrEqual(390);
});
