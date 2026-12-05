// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { SlackNotifications } from "./SlackNotifications";
import { api, ApiError, type SlackLink, type SlackNotifyPrefs } from "../lib/api";

// SlackNotifications now renders a DocLink (a react-router Link), so it must mount
// inside a Router context (PRD #57 M2).
const renderCard = () =>
  render(
    <MemoryRouter>
      <SlackNotifications />
    </MemoryRouter>,
  );

vi.mock("../lib/api", async (importActual) => {
  const actual = await importActual<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      getMySlack: vi.fn(),
      getMySlackPrefs: vi.fn(),
      setMySlackPrefs: vi.fn(),
      setMySlackNotify: vi.fn(),
      setMySlackOverride: vi.fn(),
      testMySlackDM: vi.fn(),
    },
  };
});

const mockApi = vi.mocked(api);

function link(overrides: Partial<SlackLink> = {}): SlackLink {
  return { member_id: null, notify: true, resolved_id: null, confirmed: false, state: "unlinked", workspace: "connected", ...overrides };
}

function prefs(overrides: Partial<SlackNotifyPrefs> = {}): SlackNotifyPrefs {
  return {
    outcome: "ping",
    progress: "ping",
    health: "ping",
    automation: "ping",
    quiet_start: "",
    quiet_end: "",
    decisions_respect_quiet: false,
    show_run_details: false,
    tz: "UTC",
    tz_source: "utc_fallback",
    ...overrides,
  };
}

const notifyToggle = () =>
  screen.getByLabelText("Send me Slack notifications about my runs") as HTMLInputElement;
const overrideInput = () => screen.getByLabelText("Slack member ID override") as HTMLInputElement;

beforeEach(() => {
  mockApi.getMySlack.mockResolvedValue({ slack: link() });
  mockApi.getMySlackPrefs.mockResolvedValue(prefs());
  mockApi.setMySlackPrefs.mockImplementation(async (patch) => prefs(patch));
  mockApi.setMySlackNotify.mockResolvedValue({ slack: link({ notify: false }) });
  mockApi.setMySlackOverride.mockResolvedValue({
    slack: link({ member_id: "U9", resolved_id: "U9", state: "pending" }),
  });
  mockApi.testMySlackDM.mockResolvedValue({ status: "sent" });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe("SlackNotifications — always-visible Slack guide link (PRD #57 M2)", () => {
  it("renders the Slack notifications guide link in the intro", async () => {
    renderCard();
    const docLink = await screen.findByRole("link", { name: "Slack notifications" });
    expect(docLink.getAttribute("href")).toBe("/docs/slack");
  });
});

describe("SlackNotifications (PRD #25 M3)", () => {
  it("shows the confirmed state with the resolved id", async () => {
    mockApi.getMySlack.mockResolvedValue({
      slack: link({ member_id: null, resolved_id: "U123", confirmed: true, state: "confirmed" }),
    });
    renderCard();
    expect(await screen.findByText("Linked")).toBeTruthy();
    expect(screen.getByText("U123")).toBeTruthy();
  });

  it("shows the pending state after an unconfirmed match", async () => {
    mockApi.getMySlack.mockResolvedValue({
      slack: link({ resolved_id: "U1", state: "pending" }),
    });
    renderCard();
    expect(await screen.findByText("Pending confirmation")).toBeTruthy();
  });

  it("reflects and toggles the notify switch", async () => {
    renderCard();
    await waitFor(() => expect(notifyToggle().checked).toBe(true));
    fireEvent.click(notifyToggle());
    await waitFor(() => expect(mockApi.setMySlackNotify).toHaveBeenCalledWith(false));
    await waitFor(() => expect(notifyToggle().checked).toBe(false));
  });

  it("saves a member-ID override and reports the pending confirmation", async () => {
    renderCard();
    await waitFor(() => expect(overrideInput()).toBeTruthy());
    fireEvent.change(overrideInput(), { target: { value: "U9" } });
    fireEvent.click(screen.getByText("Save override"));
    await waitFor(() => expect(mockApi.setMySlackOverride).toHaveBeenCalledWith("U9"));
    // The success notice and the pending helper both mention "confirmation DM";
    // match the notice specifically so the assertion stays unambiguous.
    expect(await screen.findByText(/Override saved/i)).toBeTruthy();
  });

  it("surfaces a 409 collision when the id is already linked", async () => {
    mockApi.setMySlackOverride.mockRejectedValue(
      new ApiError(409, "that Slack member ID is already linked to another account"),
    );
    renderCard();
    await waitFor(() => expect(overrideInput()).toBeTruthy());
    fireEvent.change(overrideInput(), { target: { value: "U9" } });
    fireEvent.click(screen.getByText("Save override"));
    expect(await screen.findByText(/already linked to another account/i)).toBeTruthy();
  });

  const testButton = () => screen.getByText("Send test DM").closest("button") as HTMLButtonElement;

  it("disables the test DM while unlinked", async () => {
    renderCard();
    await waitFor(() => expect(testButton().disabled).toBe(true));
  });

  it("sends a test DM once a Slack id resolves", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ resolved_id: "U9", state: "pending" }) });
    renderCard();
    await waitFor(() => expect(testButton().disabled).toBe(false));
    fireEvent.click(testButton());
    await waitFor(() => expect(mockApi.testMySlackDM).toHaveBeenCalled());
    expect(await screen.findByText(/Test DM sent/i)).toBeTruthy();
  });

  const saveButton = () => screen.getByText("Save override").closest("button") as HTMLButtonElement;

  // Workspace axis (PRD #56 M2). These compose over the link-state layout above.
  it("explains an unconfigured workspace and disables every control", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ workspace: "unconfigured" }) });
    const { container } = renderCard();
    await waitFor(() => expect(notifyToggle()).toBeTruthy());
    expect(container.textContent).toContain("Slack isn't connected on this uzi instance yet");
    expect(notifyToggle().disabled).toBe(true);
    expect(overrideInput().disabled).toBe(true);
    expect(saveButton().disabled).toBe(true);
    expect(testButton().disabled).toBe(true);
  });

  it("hints where test DMs come from when unlinked, with no workspace alert", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ workspace: "connected", state: "unlinked" }) });
    const { container } = renderCard();
    await waitFor(() => expect(notifyToggle()).toBeTruthy());
    expect(container.textContent).toContain("Test DMs become available once uzi resolves your Slack account");
    expect(container.querySelector('[role="status"]')).toBeNull();
  });

  it("guides the user to confirm when pending and keeps the test DM enabled", async () => {
    mockApi.getMySlack.mockResolvedValue({
      slack: link({ workspace: "connected", state: "pending", resolved_id: "U1" }),
    });
    const { container } = renderCard();
    await waitFor(() => expect(testButton().disabled).toBe(false));
    expect(container.textContent).toContain("Check Slack for a confirmation DM from uzi");
  });

  it("shows the reconnecting alert but leaves controls enabled", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ workspace: "connecting" }) });
    const { container } = renderCard();
    await waitFor(() => expect(notifyToggle()).toBeTruthy());
    expect(container.textContent).toContain("Slack is reconnecting");
    expect(notifyToggle().disabled).toBe(false);
  });

  // The test DM stays clickable outside `unconfigured`, so a resolved user on an
  // `error` workspace can still fire one and must see the backend failure. Guards
  // the PRD #56 M2 claim that the test-DM error path surfaces the 502.
  it("surfaces the 502 when a test DM fails during an error workspace (PRD #56 M2)", async () => {
    mockApi.getMySlack.mockResolvedValue({
      slack: link({ workspace: "error", resolved_id: "U9", state: "pending" }),
    });
    mockApi.testMySlackDM.mockRejectedValue(new ApiError(502, "Slack is unavailable right now (502)"));
    renderCard();
    await waitFor(() => expect(testButton().disabled).toBe(false));
    fireEvent.click(testButton());
    await waitFor(() => expect(mockApi.testMySlackDM).toHaveBeenCalled());
    expect(await screen.findByText(/502/)).toBeTruthy();
  });
});

describe("SlackNotifications ping preferences (PRD #4849)", () => {
  const prefSelect = async (name: string) => (await screen.findByLabelText(name)) as HTMLSelectElement;
  const optionLabels = (select: HTMLSelectElement) => Array.from(select.options).map((o) => o.textContent);

  it("renders the saved preference for every class and what always pings", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(prefs({ progress: "card_only", automation: "off" }));
    const { container } = renderCard();
    expect((await prefSelect("Run finished")).value).toBe("ping");
    expect((await prefSelect("Progress")).value).toBe("card_only");
    expect((await prefSelect("Health")).value).toBe("ping");
    expect((await prefSelect("Automation")).value).toBe("off");
    expect(container.textContent).toContain(
      "Not affected by the choices above: decisions (plan approval, questions), holds that need you, scope-capped completions, credential switches and account notices.",
    );
    // Quiet hours can hold them back, so the paragraph must not promise they always post.
    expect(container.textContent).toContain(
      "Quiet hours can hold these until the window ends, except account notices, which always post. Decisions wait only if you let them.",
    );
    expect(container.textContent).not.toContain("Always posted");
    expect(container.textContent).toContain("Card only means the live run card keeps updating silently, with no thread reply.");
  });

  it("offers Ping me and Card only for the informational classes, Ping me and Off for Automation", async () => {
    renderCard();
    for (const name of ["Run finished", "Progress", "Health"]) {
      expect(optionLabels(await prefSelect(name))).toEqual(["Ping me", "Card only"]);
    }
    expect(optionLabels(await prefSelect("Automation"))).toEqual(["Ping me", "Off"]);
  });

  it("saves only the changed key and shows the saved value", async () => {
    renderCard();
    const progress = await prefSelect("Progress");
    fireEvent.change(progress, { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ progress: "card_only" });
    await waitFor(() => expect(progress.value).toBe("card_only"));
    expect((await prefSelect("Run finished")).value).toBe("ping");
  });

  it("saves the Automation class as off", async () => {
    renderCard();
    fireEvent.change(await prefSelect("Automation"), { target: { value: "off" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ automation: "off" }));
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
  });

  it("shows an error and restores the previous value when the save fails", async () => {
    mockApi.setMySlackPrefs.mockRejectedValue(new ApiError(500, "could not save preferences"));
    renderCard();
    const health = await prefSelect("Health");
    fireEvent.change(health, { target: { value: "card_only" } });
    expect(await screen.findByText(/could not save preferences/i)).toBeTruthy();
    await waitFor(() => expect(health.value).toBe("ping"));
    expect(health.disabled).toBe(false);
  });

  it("disables every select while a save is pending, then re-enables them", async () => {
    let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
    mockApi.setMySlackPrefs.mockImplementation(
      () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
    );
    renderCard();
    const names = ["Run finished", "Progress", "Health", "Automation"];
    const progress = await prefSelect("Progress");
    fireEvent.change(progress, { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    for (const name of names) {
      expect((await prefSelect(name)).disabled).toBe(true);
    }
    resolveSave(prefs({ progress: "card_only" }));
    await waitFor(() => expect((screen.getByLabelText("Run finished") as HTMLSelectElement).disabled).toBe(false));
    for (const name of names) {
      expect((await prefSelect(name)).disabled).toBe(false);
    }
    expect(progress.value).toBe("card_only");
  });

  it("disables the selects while the master notify switch is off", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ notify: false }) });
    const { container } = renderCard();
    for (const name of ["Run finished", "Progress", "Health", "Automation"]) {
      expect((await prefSelect(name)).disabled).toBe(true);
    }
    expect(container.textContent).toContain("Turn on Slack notifications above to change these.");
  });

  it("disables the selects when Slack is not configured on this instance", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ workspace: "unconfigured" }) });
    renderCard();
    expect((await prefSelect("Run finished")).disabled).toBe(true);
  });

  it("enables the selects when notifications are on", async () => {
    renderCard();
    expect((await prefSelect("Run finished")).disabled).toBe(false);
  });

  it("reports a failed preference load without blanking the link controls", async () => {
    mockApi.getMySlackPrefs.mockRejectedValue(new ApiError(500, "prefs unavailable"));
    renderCard();
    expect(await screen.findByText(/prefs unavailable/i)).toBeTruthy();
    expect(notifyToggle()).toBeTruthy();
    expect(screen.queryByLabelText("Run finished")).toBeNull();
    expect(screen.queryByRole("switch", { name: "Quiet hours" })).toBeNull();
  });
});

describe("SlackNotifications quiet hours (PRD #4850)", () => {
  const quietSwitch = async () => (await screen.findByRole("switch", { name: "Quiet hours" })) as HTMLButtonElement;
  const startInput = () => screen.getByLabelText("Start") as HTMLInputElement;
  const endInput = () => screen.getByLabelText("End") as HTMLInputElement;
  const saveQuiet = () => screen.getByRole("button", { name: "Save quiet hours" }) as HTMLButtonElement;
  // Save stays focusable while it has nothing to do: inert through aria-disabled, not the
  // native attribute (that one is kept for a locked section).
  const expectSaveInert = () => {
    expect(saveQuiet().getAttribute("aria-disabled")).toBe("true");
    expect(saveQuiet().disabled).toBe(false);
  };
  const decisions = () => screen.getByLabelText("Let decisions wait too") as HTMLInputElement;
  const savedWindow = (overrides: Partial<SlackNotifyPrefs> = {}) =>
    prefs({ quiet_start: "22:00", quiet_end: "08:00", ...overrides });

  it("says the times use the member's Slack time zone", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow({ tz: "Europe/Bucharest", tz_source: "slack" }));
    const { container } = renderCard();
    expect((await quietSwitch()).getAttribute("aria-checked")).toBe("true");
    expect(container.textContent).toContain("Times use your Slack time zone: Europe/Bucharest.");
    expect(container.textContent).not.toContain("Slack did not report a time zone");
  });

  it("says the times are UTC when Slack reported no zone", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow({ tz: "UTC", tz_source: "utc_fallback" }));
    const { container } = renderCard();
    await quietSwitch();
    expect(container.textContent).toContain("using UTC: Slack did not report a time zone");
    expect(container.textContent).not.toContain("Times use your Slack time zone");
  });

  it("shows the saved window and what it means", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    const { container } = renderCard();
    await quietSwitch();
    expect(startInput().value).toBe("22:00");
    expect(endInput().value).toBe("08:00");
    expect(container.textContent).toContain("Quiet for 10 h a day, ending the next day.");
    expect(container.textContent).toContain("“While you were away” summary");
    // The hint names what waits and what never does.
    expect(container.textContent).toContain(
      "Pings for run outcomes, progress, health, holds that need you (including scope-capped completions and credential switches) and automation set to Ping me wait until the window ends",
    );
    expect(container.textContent).toContain("Account notices still post, and the live run card keeps updating.");
    // Nothing to save until the draft changes.
    expectSaveInert();
  });

  it("turning quiet hours on and saving sends exactly both times", async () => {
    renderCard();
    const toggle = await quietSwitch();
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(screen.queryByLabelText("Start")).toBeNull();
    fireEvent.click(toggle);
    // Turning the switch on only opens the draft, at the example night.
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
    expect(startInput().value).toBe("22:00");
    expect(endInput().value).toBe("08:00");
    expect(screen.getByText("Not saved yet")).toBeTruthy();
    fireEvent.change(startInput(), { target: { value: "13:00" } });
    fireEvent.change(endInput(), { target: { value: "15:30" } });
    expect(screen.getByText("Quiet for 2 h 30 min a day.")).toBeTruthy();
    fireEvent.change(startInput(), { target: { value: "21:30" } });
    fireEvent.change(endInput(), { target: { value: "07:15" } });
    expect(screen.getByText("Quiet for 9 h 45 min a day, ending the next day.")).toBeTruthy();
    fireEvent.click(saveQuiet());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ quiet_start: "21:30", quiet_end: "07:15" });
    expect(await screen.findByText("Saved")).toBeTruthy();
    expectSaveInert();
    expect(startInput().value).toBe("21:30");
    expect(endInput().value).toBe("07:15");
  });

  it("blocks equal or missing times before they reach the server", async () => {
    renderCard();
    fireEvent.click(await quietSwitch());
    // The message's live region is on the page before any message, so its arrival is announced.
    const live = document.getElementById("slack-quiet-invalid") as HTMLElement;
    expect(live.getAttribute("aria-live")).toBe("polite");
    expect(live.textContent).toBe("");
    fireEvent.change(endInput(), { target: { value: "22:00" } });
    expect(screen.getByText("Start and end must be different times.")).toBe(live);
    expect(endInput().getAttribute("aria-invalid")).toBe("true");
    expect(endInput().getAttribute("aria-describedby")).toBe("slack-quiet-invalid slack-quiet-zone");
    expectSaveInert();
    fireEvent.click(saveQuiet());
    fireEvent.change(endInput(), { target: { value: "" } });
    expect(screen.getByText("Set both a start and an end time.")).toBe(live);
    expectSaveInert();
    fireEvent.click(saveQuiet());
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
  });

  it("turning quiet hours off sends both times empty", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    fireEvent.click(await quietSwitch());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ quiet_start: "", quiet_end: "" });
    await waitFor(() => expect(screen.queryByLabelText("Start")).toBeNull());
    expect((await quietSwitch()).getAttribute("aria-checked")).toBe("false");
    // Turning it back on offers the last window again, as a draft.
    fireEvent.click(await quietSwitch());
    expect(startInput().value).toBe("22:00");
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
  });

  it("closes a draft that was never saved without a request", async () => {
    renderCard();
    const toggle = await quietSwitch();
    fireEvent.click(toggle);
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
  });

  it("keeps the draft after a server refusal, still unsaved, and says what failed", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    mockApi.setMySlackPrefs.mockRejectedValueOnce(new ApiError(400, "quiet_end must be a time as HH:MM, from 00:00 to 23:59"));
    renderCard();
    await quietSwitch();
    fireEvent.change(endInput(), { target: { value: "07:00" } });
    fireEvent.click(saveQuiet());
    expect(
      await screen.findByText("Couldn't save quiet hours: quiet_end must be a time as HH:MM, from 00:00 to 23:59"),
    ).toBeTruthy();
    // The edit stays on screen, marked unsaved, and can be saved again.
    expect(endInput().value).toBe("07:00");
    expect(startInput().value).toBe("22:00");
    expect(screen.getByText("Not saved yet")).toBeTruthy();
    expect(saveQuiet().getAttribute("aria-disabled")).toBeNull();
    expect((await quietSwitch()).getAttribute("aria-disabled")).toBeNull();
    fireEvent.click(saveQuiet());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(2));
    expect(mockApi.setMySlackPrefs).toHaveBeenLastCalledWith({ quiet_start: "22:00", quiet_end: "07:00" });
    expect(await screen.findByText("Saved")).toBeTruthy();
    expect(screen.queryByText(/Couldn't save quiet hours/)).toBeNull();
  });

  it("names the failed save when the request never reached the server", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    mockApi.setMySlackPrefs.mockRejectedValue(new TypeError("Failed to fetch"));
    renderCard();
    await quietSwitch();
    fireEvent.change(endInput(), { target: { value: "07:00" } });
    fireEvent.click(saveQuiet());
    expect(await screen.findByText("Couldn't save quiet hours. Try again.")).toBeTruthy();
    expect(endInput().value).toBe("07:00");
  });

  it("keeps Save focused through its own save, with Saving… beside it", async () => {
    let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
    mockApi.setMySlackPrefs.mockImplementation(
      () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
    );
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    await quietSwitch();
    fireEvent.change(endInput(), { target: { value: "07:00" } });
    // Enter on a focused button activates it as a click.
    saveQuiet().focus();
    fireEvent.click(saveQuiet());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    // A natively disabled button would be blurred by the browser; this one stays focusable.
    expectSaveInert();
    expect(document.activeElement).toBe(saveQuiet());
    expect(saveQuiet().parentElement?.textContent).toContain("Saving…");
    expect(screen.getAllByText("Saving…")).toHaveLength(1);
    fireEvent.click(saveQuiet());
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
    resolveSave(savedWindow({ quiet_end: "07:00" }));
    expect(await screen.findByText("Saved")).toBeTruthy();
    expect(document.activeElement).toBe(saveQuiet());
    expectSaveInert();
  });

  it("offers the last saved window, not an invalid draft, when switched off and on again", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    await quietSwitch();
    fireEvent.change(endInput(), { target: { value: "22:00" } });
    expect(screen.getByText("Start and end must be different times.")).toBeTruthy();
    fireEvent.click(await quietSwitch());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ quiet_start: "", quiet_end: "" }));
    await waitFor(async () => expect((await quietSwitch()).getAttribute("aria-checked")).toBe("false"));
    fireEvent.click(await quietSwitch());
    expect(startInput().value).toBe("22:00");
    expect(endInput().value).toBe("08:00");
    expect(screen.queryByText("Start and end must be different times.")).toBeNull();
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
  });

  it("offers the example night, not an invalid unsaved draft, when switched off and on again", async () => {
    renderCard();
    fireEvent.click(await quietSwitch());
    fireEvent.change(startInput(), { target: { value: "" } });
    expect(screen.getByText("Set both a start and an end time.")).toBeTruthy();
    fireEvent.click(await quietSwitch());
    fireEvent.click(await quietSwitch());
    expect(startInput().value).toBe("22:00");
    expect(endInput().value).toBe("08:00");
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
  });

  it("shows a conflict when turning off and puts the switch back on", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    mockApi.setMySlackPrefs.mockRejectedValue(
      new ApiError(409, "your Slack notification settings changed while saving; reload and try again"),
    );
    renderCard();
    fireEvent.click(await quietSwitch());
    expect(await screen.findByText(/changed while saving; reload and try again/)).toBeTruthy();
    await waitFor(async () => expect((await quietSwitch()).getAttribute("aria-checked")).toBe("true"));
    expect(startInput().value).toBe("22:00");
    expect(endInput().value).toBe("08:00");
  });

  it("saves the decision opt-in at once, and only while quiet hours are on", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    await quietSwitch();
    expect(decisions().disabled).toBe(false);
    expect(decisions().checked).toBe(false);
    fireEvent.click(decisions());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ decisions_respect_quiet: true });
    await waitFor(() => expect(decisions().checked).toBe(true));
  });

  it("disables the decision opt-in while quiet hours are off", async () => {
    const { container } = renderCard();
    expect((await quietSwitch()).getAttribute("aria-checked")).toBe("false");
    expect(decisions().disabled).toBe(true);
    expect(container.textContent).toContain(
      "Plan approvals and questions wait too, and post to their run's thread when the window ends.",
    );
    expect(container.textContent).toContain("Save a quiet-hours window to choose this.");
    fireEvent.click(decisions());
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
  });

  it("keeps the decision opt-in disabled until the drafted window is saved", async () => {
    const { container } = renderCard();
    fireEvent.click(await quietSwitch());
    // The switch is on, but nothing is saved yet: no window holds anything back.
    expect(decisions().disabled).toBe(true);
    expect(container.textContent).toContain("Save a quiet-hours window to choose this.");
    fireEvent.click(saveQuiet());
    await waitFor(() => expect(decisions().disabled).toBe(false));
    expect(container.textContent).not.toContain("Save a quiet-hours window to choose this.");
  });

  it("shows the zone line while quiet hours are off", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(prefs({ tz: "Europe/Bucharest", tz_source: "slack" }));
    const { container } = renderCard();
    expect((await quietSwitch()).getAttribute("aria-checked")).toBe("false");
    expect(container.textContent).toContain("Times use your Slack time zone: Europe/Bucharest.");
  });

  it("restores the decision opt-in when its save fails", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    mockApi.setMySlackPrefs.mockRejectedValue(new ApiError(500, "could not save preferences"));
    renderCard();
    await quietSwitch();
    fireEvent.click(decisions());
    expect(await screen.findByText(/could not save preferences/i)).toBeTruthy();
    await waitFor(() => expect(decisions().checked).toBe(false));
  });

  it("disables every quiet-hours control while Slack notifications are off", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ notify: false }) });
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    expect((await quietSwitch()).disabled).toBe(true);
    expect(startInput().disabled).toBe(true);
    expect(endInput().disabled).toBe(true);
    expect(saveQuiet().disabled).toBe(true);
    expect(decisions().disabled).toBe(true);
    // Disabled reads as disabled: the time inputs carry the disabled style and the day bar dims.
    for (const input of [startInput(), endInput()]) {
      expect(input.className).toContain("disabled:opacity-50");
      expect(input.className).toContain("disabled:cursor-not-allowed");
    }
    expect(screen.getByText("Quiet for 10 h a day, ending the next day.").parentElement?.className).toContain(
      "opacity-50",
    );
  });

  it("leaves the day bar undimmed while quiet hours can be edited", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    await quietSwitch();
    expect(screen.getByText("Quiet for 10 h a day, ending the next day.").parentElement?.className).not.toContain(
      "opacity-50",
    );
  });

  it("disables the quiet-hours controls when Slack is not configured on this instance", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ workspace: "unconfigured" }) });
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    expect((await quietSwitch()).disabled).toBe(true);
    expect(startInput().disabled).toBe(true);
    expect(decisions().disabled).toBe(true);
  });

  it("holds every preference control while a quiet-hours save is pending", async () => {
    let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
    mockApi.setMySlackPrefs.mockImplementation(
      () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
    );
    mockApi.getMySlackPrefs.mockResolvedValue(savedWindow());
    renderCard();
    await quietSwitch();
    fireEvent.change(startInput(), { target: { value: "23:00" } });
    fireEvent.click(saveQuiet());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect((screen.getByLabelText("Run finished") as HTMLSelectElement).disabled).toBe(true);
    expect(startInput().disabled).toBe(true);
    // The switch and the opt-in stay focusable but inert while the save is in flight.
    const toggle = await quietSwitch();
    expect(toggle.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(toggle);
    expect(decisions().getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(decisions());
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
    resolveSave(savedWindow({ quiet_start: "23:00" }));
    await waitFor(() => expect((screen.getByLabelText("Run finished") as HTMLSelectElement).disabled).toBe(false));
    expect(startInput().value).toBe("23:00");
    expect(toggle.getAttribute("aria-disabled")).toBeNull();
  });
});

describe("SlackNotifications against a server from before quiet hours (PRD #4850)", () => {
  // What such a server answers: the four classes only, no quiet fields and no zone.
  const olderPrefs = () => {
    const { outcome, progress, health, automation } = prefs();
    return { outcome, progress, health, automation } as SlackNotifyPrefs;
  };

  it("hides quiet hours when the response carries no zone", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(olderPrefs());
    mockApi.setMySlackPrefs.mockImplementation(async (patch) => ({ ...olderPrefs(), ...patch }) as SlackNotifyPrefs);
    const { container } = renderCard();
    const progress = (await screen.findByLabelText("Progress")) as HTMLSelectElement;
    expect(screen.queryByRole("switch", { name: "Quiet hours" })).toBeNull();
    expect(screen.queryByLabelText("Let decisions wait too")).toBeNull();
    expect(screen.queryByLabelText("Show run details")).toBeNull();
    expect(container.textContent).not.toContain("Quiet hours");
    expect(container.textContent).not.toContain("Times are using UTC");
    expect(container.textContent).toContain("Not affected by the choices above:");
    // The class choices still save, and a reply without quiet fields does not reveal them.
    fireEvent.change(progress, { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ progress: "card_only" }));
    await waitFor(() => expect(progress.value).toBe("card_only"));
    expect(screen.queryByRole("switch", { name: "Quiet hours" })).toBeNull();
    expect(screen.queryByText("Start and end must be different times.")).toBeNull();
  });

  it("reads missing quiet fields as quiet hours off", async () => {
    const partial: Partial<SlackNotifyPrefs> = prefs();
    delete partial.quiet_start;
    delete partial.quiet_end;
    delete partial.decisions_respect_quiet;
    mockApi.getMySlackPrefs.mockResolvedValue(partial as SlackNotifyPrefs);
    renderCard();
    const toggle = (await screen.findByRole("switch", { name: "Quiet hours" })) as HTMLButtonElement;
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(screen.queryByLabelText("Start")).toBeNull();
    expect(screen.queryByText("Start and end must be different times.")).toBeNull();
    expect((screen.getByLabelText("Let decisions wait too") as HTMLInputElement).checked).toBe(false);
    // Turning the switch off and on never sends a body an older server would refuse.
    fireEvent.click(toggle);
    fireEvent.click(toggle);
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
  });
});

describe("SlackNotifications daily digest (#4850 M2)", () => {
  const digestSwitch = async () => (await screen.findByRole("switch", { name: "Daily digest" })) as HTMLButtonElement;
  const digestInput = () => screen.getByLabelText("Send at") as HTMLInputElement;
  const saveDigest = () => screen.getByRole("button", { name: "Save digest time" }) as HTMLButtonElement;
  const automation = async () => (await screen.findByLabelText("Automation")) as HTMLSelectElement;
  const digestOnlyOption = async () =>
    Array.from((await automation()).options).find((o) => o.value === "digest_only") as HTMLOptionElement | undefined;
  const automationHint = () => document.getElementById("slack-pref-automation-hint") as HTMLElement;
  const expectDigestSaveInert = () => {
    expect(saveDigest().getAttribute("aria-disabled")).toBe("true");
    expect(saveDigest().disabled).toBe(false);
  };

  // A server that knows the digest: it keeps what was saved, and enforces the pairing rule on
  // the row a save would leave, with the handler's two messages.
  function serve(initial: Partial<SlackNotifyPrefs>) {
    let stored = prefs({ digest_at: null, ...initial });
    mockApi.getMySlackPrefs.mockImplementation(async () => stored);
    mockApi.setMySlackPrefs.mockImplementation(async (patch) => {
      const next = { ...stored, ...patch };
      if (next.automation === "digest_only" && !next.digest_at) {
        throw new ApiError(
          400,
          patch.automation === "digest_only"
            ? "Set a daily digest time before choosing Digest only for automation"
            : "Choose Ping me or Off for automation first",
        );
      }
      stored = { ...next, digest_at: next.digest_at || null };
      return stored;
    });
  }

  it("enables the digest from the default off state and sends only digest_at", async () => {
    serve({});
    renderCard();
    const toggle = await digestSwitch();
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect(screen.queryByLabelText("Send at")).toBeNull();
    fireEvent.click(toggle);
    // Turning the switch on only opens a draft, at the example morning.
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
    expect(digestInput().value).toBe("08:30");
    expect(saveDigest().parentElement?.textContent).toContain("Not saved yet");
    fireEvent.change(digestInput(), { target: { value: "09:15" } });
    fireEvent.click(saveDigest());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ digest_at: "09:15" });
    await waitFor(() => expect(saveDigest().parentElement?.textContent).toContain("Saved"));
    expectDigestSaveInert();
    expect((await digestSwitch()).getAttribute("aria-checked")).toBe("true");
    expect(digestInput().value).toBe("09:15");
  });

  it("shows the saved digest time, switched on", async () => {
    serve({ digest_at: "07:45" });
    renderCard();
    expect((await digestSwitch()).getAttribute("aria-checked")).toBe("true");
    expect(digestInput().value).toBe("07:45");
    expectDigestSaveInert();
  });

  it("hides the digest row and Digest only when the response has no digest_at", async () => {
    // prefs() carries the zone but no digest_at key: a server from before the digest.
    const { container } = renderCard();
    expect((await automation()).value).toBe("ping");
    await screen.findByRole("switch", { name: "Quiet hours" });
    expect(screen.queryByRole("switch", { name: "Daily digest" })).toBeNull();
    expect(Array.from((await automation()).options).map((o) => o.textContent)).toEqual(["Ping me", "Off"]);
    expect(container.textContent).not.toContain("Digest only");
    expect(container.textContent).not.toContain("Daily digest");
  });

  it("shows the digest row when digest_at is present but null", async () => {
    serve({ digest_at: null });
    const { container } = renderCard();
    expect((await digestSwitch()).getAttribute("aria-checked")).toBe("false");
    expect(container.textContent).toContain(
      "One DM a day: what waits on you, what finished, the latest schedule fires and your usage over the last 7 days.",
    );
  });

  it("disables Digest only while the digest is off, with a hint, and enables it once a time is saved", async () => {
    serve({});
    renderCard();
    expect(Array.from((await automation()).options).map((o) => o.textContent)).toEqual([
      "Ping me",
      "Digest only",
      "Off",
    ]);
    expect((await digestOnlyOption())?.disabled).toBe(true);
    // The hint is part of the select's description, so a screen reader hears why.
    expect((await automation()).getAttribute("aria-describedby")).toBe("slack-pref-automation-hint");
    expect(automationHint().textContent).toContain("Save a daily digest time below to choose Digest only.");
    // A drafted, unsaved time does not unlock it.
    fireEvent.click(await digestSwitch());
    expect((await digestOnlyOption())?.disabled).toBe(true);
    fireEvent.click(saveDigest());
    await waitFor(async () => expect((await digestOnlyOption())?.disabled).toBe(false));
    expect(automationHint().textContent).not.toContain("Save a daily digest time");
  });

  it("selecting Digest only sends digest_only", async () => {
    serve({ digest_at: "08:30" });
    renderCard();
    const select = await automation();
    await waitFor(async () => expect((await digestOnlyOption())?.disabled).toBe(false));
    fireEvent.change(select, { target: { value: "digest_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ automation: "digest_only" });
    await waitFor(() => expect(select.value).toBe("digest_only"));
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("refuses turning the digest off while Automation is Digest only, with the server's wording and no request", async () => {
    serve({ digest_at: "08:30", automation: "digest_only" });
    renderCard();
    const toggle = await digestSwitch();
    fireEvent.click(toggle);
    expect(
      await screen.findByText("Couldn't turn the daily digest off: Choose Ping me or Off for automation first"),
    ).toBeTruthy();
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
    expect(toggle.getAttribute("aria-checked")).toBe("true");
    expect(digestInput().value).toBe("08:30");
    // Choosing Ping me first makes the same switch work.
    fireEvent.change(await automation(), { target: { value: "ping" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ automation: "ping" }));
    await waitFor(() => expect(screen.queryByText(/Choose Ping me or Off/)).toBeNull());
    fireEvent.click(await digestSwitch());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenLastCalledWith({ digest_at: null }));
    await waitFor(async () => expect((await digestSwitch()).getAttribute("aria-checked")).toBe("false"));
  });

  it("says before the click that Digest only keeps the digest on, only while the stored Automation is Digest only", async () => {
    const locked = "Automation is set to Digest only, so the digest stays on until you change Automation.";
    serve({ digest_at: "08:30", automation: "digest_only" });
    renderCard();
    const toggle = await digestSwitch();
    const note = document.getElementById("slack-digest-locked") as HTMLElement;
    expect(note.textContent).toBe(locked);
    // The switch's description carries it, so a screen reader hears it before toggling.
    expect(toggle.getAttribute("aria-describedby")).toBe("slack-digest-hint slack-digest-locked");
    // Once Automation is saved as Ping me, the note goes and the switch describes only the hint.
    fireEvent.change(await automation(), { target: { value: "ping" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ automation: "ping" }));
    await waitFor(() => expect(document.getElementById("slack-digest-locked")).toBeNull());
    expect((await digestSwitch()).getAttribute("aria-describedby")).toBe("slack-digest-hint");
    expect(screen.queryByText(locked)).toBeNull();
  });

  it("does not show the Digest only note while Automation is Ping me or Off", async () => {
    for (const value of ["ping", "off"] as const) {
      serve({ digest_at: "08:30", automation: value });
      const { unmount } = renderCard();
      expect((await digestSwitch()).getAttribute("aria-describedby")).toBe("slack-digest-hint");
      expect(document.getElementById("slack-digest-locked")).toBeNull();
      unmount();
    }
  });

  it("surfaces the server's refusal when turning the digest off, and keeps it on", async () => {
    // The page still shows Ping me, but another tab chose Digest only meanwhile.
    serve({ digest_at: "08:30" });
    mockApi.setMySlackPrefs.mockRejectedValueOnce(new ApiError(400, "Choose Ping me or Off for automation first"));
    renderCard();
    fireEvent.click(await digestSwitch());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ digest_at: null }));
    expect(
      await screen.findByText("Couldn't turn the daily digest off: Choose Ping me or Off for automation first"),
    ).toBeTruthy();
    await waitFor(async () => expect((await digestSwitch()).getAttribute("aria-checked")).toBe("true"));
    expect(digestInput().value).toBe("08:30");
  });

  it("turning the digest off sends digest_at null and disables Digest only again", async () => {
    serve({ digest_at: "08:30" });
    renderCard();
    await waitFor(async () => expect((await digestOnlyOption())?.disabled).toBe(false));
    fireEvent.click(await digestSwitch());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ digest_at: null });
    await waitFor(() => expect(screen.queryByLabelText("Send at")).toBeNull());
    expect((await digestOnlyOption())?.disabled).toBe(true);
    // Turning it back on offers the last saved time as a draft.
    fireEvent.click(await digestSwitch());
    expect(digestInput().value).toBe("08:30");
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
  });

  it("blocks an empty digest time before it reaches the server", async () => {
    serve({ digest_at: "08:30" });
    renderCard();
    await digestSwitch();
    const live = document.getElementById("slack-digest-invalid") as HTMLElement;
    expect(live.getAttribute("aria-live")).toBe("polite");
    expect(live.textContent).toBe("");
    fireEvent.change(digestInput(), { target: { value: "" } });
    expect(screen.getByText("Set a time for the digest.")).toBe(live);
    expect(digestInput().getAttribute("aria-invalid")).toBe("true");
    expect(digestInput().getAttribute("aria-describedby")).toBe("slack-digest-invalid slack-digest-zone");
    expectDigestSaveInert();
    fireEvent.click(saveDigest());
    expect(mockApi.setMySlackPrefs).not.toHaveBeenCalled();
    fireEvent.change(digestInput(), { target: { value: "06:00" } });
    expect(live.textContent).toBe("");
    expect(digestInput().getAttribute("aria-invalid")).toBeNull();
  });

  it("keeps the drafted time after a refused save, still unsaved", async () => {
    serve({ digest_at: "08:30" });
    mockApi.setMySlackPrefs.mockRejectedValueOnce(
      new ApiError(400, "digest_at must be a time as HH:MM, from 00:00 to 23:59, or null to turn the daily digest off"),
    );
    renderCard();
    await digestSwitch();
    fireEvent.change(digestInput(), { target: { value: "10:00" } });
    fireEvent.click(saveDigest());
    expect(
      await screen.findByText(
        "Couldn't save the daily digest: digest_at must be a time as HH:MM, from 00:00 to 23:59, or null to turn the daily digest off",
      ),
    ).toBeTruthy();
    expect(digestInput().value).toBe("10:00");
    expect(saveDigest().parentElement?.textContent).toContain("Not saved yet");
    expect(saveDigest().getAttribute("aria-disabled")).toBeNull();
  });

  it("shows the Slack zone beside the digest row while quiet hours are off", async () => {
    serve({ tz: "Europe/Bucharest", tz_source: "slack" });
    const { container } = renderCard();
    expect((await screen.findByRole("switch", { name: "Quiet hours" })).getAttribute("aria-checked")).toBe("false");
    await digestSwitch();
    expect(document.getElementById("slack-digest-zone")?.textContent).toBe(
      "The digest time uses your Slack time zone: Europe/Bucharest.",
    );
    expect(container.textContent).not.toContain("The digest time uses UTC");
  });

  it("says the digest time is UTC when Slack reported no zone, with quiet hours off", async () => {
    serve({ tz: "UTC", tz_source: "utc_fallback" });
    renderCard();
    expect((await screen.findByRole("switch", { name: "Quiet hours" })).getAttribute("aria-checked")).toBe("false");
    fireEvent.click(await digestSwitch());
    const zone = document.getElementById("slack-digest-zone") as HTMLElement;
    expect(zone.textContent).toBe("The digest time uses UTC: Slack did not report a time zone.");
    expect(digestInput().getAttribute("aria-describedby")).toBe("slack-digest-zone");
  });

  it("disables the digest controls while Slack notifications are off, styled disabled", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ notify: false }) });
    serve({ digest_at: "08:30" });
    renderCard();
    expect((await digestSwitch()).disabled).toBe(true);
    expect(digestInput().disabled).toBe(true);
    expect(saveDigest().disabled).toBe(true);
    expect(digestInput().className).toContain("disabled:opacity-50");
    expect(digestInput().className).toContain("disabled:cursor-not-allowed");
  });

  it("holds the digest controls while another preference save is pending", async () => {
    let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
    serve({ digest_at: "08:30" });
    mockApi.setMySlackPrefs.mockImplementationOnce(
      () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
    );
    renderCard();
    fireEvent.change(await screen.findByLabelText("Progress"), { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    const toggle = await digestSwitch();
    expect(toggle.getAttribute("aria-disabled")).toBe("true");
    expect(digestInput().disabled).toBe(true);
    fireEvent.click(toggle);
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
    resolveSave(prefs({ digest_at: "08:30", progress: "card_only" }));
    await waitFor(() => expect(digestInput().disabled).toBe(false));
    expect(toggle.getAttribute("aria-disabled")).toBeNull();
  });

  it("follows a digest time another tab saved when an unrelated save returns it", async () => {
    serve({});
    // Another tab turned the digest on at 07:45; this tab's Progress save returns that row.
    mockApi.setMySlackPrefs.mockImplementationOnce(async (patch) => prefs({ ...patch, digest_at: "07:45" }));
    renderCard();
    expect((await digestSwitch()).getAttribute("aria-checked")).toBe("false");
    expect((await digestOnlyOption())?.disabled).toBe(true);
    fireEvent.change(await screen.findByLabelText("Progress"), { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ progress: "card_only" }));
    // The switch, the time and Digest only agree with the stored row.
    await waitFor(async () => expect((await digestSwitch()).getAttribute("aria-checked")).toBe("true"));
    expect(digestInput().value).toBe("07:45");
    expectDigestSaveInert();
    expect((await digestOnlyOption())?.disabled).toBe(false);
    expect(automationHint().textContent).not.toContain("Save a daily digest time");
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
  });

  it("keeps an unsaved digest draft when an unrelated save returns another tab's time", async () => {
    serve({});
    mockApi.setMySlackPrefs.mockImplementationOnce(async (patch) => prefs({ ...patch, digest_at: "07:45" }));
    renderCard();
    fireEvent.click(await digestSwitch());
    fireEvent.change(digestInput(), { target: { value: "10:00" } });
    fireEvent.change(await screen.findByLabelText("Progress"), { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ progress: "card_only" }));
    await waitFor(async () => expect((await digestOnlyOption())?.disabled).toBe(false));
    // The draft stays, still unsaved against the stored 07:45.
    expect((await digestSwitch()).getAttribute("aria-checked")).toBe("true");
    expect(digestInput().value).toBe("10:00");
    expect(saveDigest().parentElement?.textContent).toContain("Not saved yet");
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
    // The remembered last saved time moved: turning the digest off (now a stored time, so a
    // request) and on again offers 07:45, not the example morning.
    fireEvent.click(await digestSwitch());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenLastCalledWith({ digest_at: null }));
    await waitFor(() => expect(screen.queryByLabelText("Send at")).toBeNull());
    fireEvent.click(await digestSwitch());
    expect(digestInput().value).toBe("07:45");
  });
});

describe("SlackNotifications run details (issue #4952)", () => {
  const details = async () => (await screen.findByLabelText("Show run details")) as HTMLInputElement;

  it("renders the choice off by default, with what each state shows", async () => {
    const { container } = renderCard();
    const box = await details();
    expect(box.checked).toBe(false);
    expect(box.disabled).toBe(false);
    expect(box.getAttribute("aria-describedby")).toBe("slack-run-details-hint");
    expect(container.textContent).toContain("Live run card");
    expect(container.textContent).toContain("On: it also shows the Now note, the last activity");
    expect(container.textContent).toContain("Finished-run cards don't change.");
  });

  it("renders a saved choice as on", async () => {
    mockApi.getMySlackPrefs.mockResolvedValue(prefs({ show_run_details: true }));
    renderCard();
    expect((await details()).checked).toBe(true);
  });

  it("saves exactly the details choice, on and back off", async () => {
    renderCard();
    fireEvent.click(await details());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ show_run_details: true });
    await waitFor(async () => expect((await details()).checked).toBe(true));
    fireEvent.click(await details());
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(2));
    expect(mockApi.setMySlackPrefs).toHaveBeenLastCalledWith({ show_run_details: false });
    await waitFor(async () => expect((await details()).checked).toBe(false));
  });

  it("keeps the previous choice and says what failed when the save fails", async () => {
    mockApi.setMySlackPrefs.mockRejectedValue(new ApiError(500, "could not save preferences"));
    renderCard();
    fireEvent.click(await details());
    expect(await screen.findByText("Couldn't save the run card setting: could not save preferences")).toBeTruthy();
    await waitFor(async () => expect((await details()).checked).toBe(false));
    expect((await details()).getAttribute("aria-disabled")).toBeNull();
  });

  it("stays focusable but inert while any save is pending, then re-enables", async () => {
    let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
    mockApi.setMySlackPrefs.mockImplementation(
      () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
    );
    renderCard();
    const box = await details();
    box.focus();
    fireEvent.click(box);
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(box.getAttribute("aria-disabled")).toBe("true");
    expect(box.disabled).toBe(false);
    expect(document.activeElement).toBe(box);
    expect(box.parentElement?.textContent).toContain("Saving…");
    // Every other preference control is held too, and a second click sends nothing.
    expect((screen.getByLabelText("Run finished") as HTMLSelectElement).disabled).toBe(true);
    fireEvent.click(box);
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
    resolveSave(prefs({ show_run_details: true }));
    await waitFor(() => expect(box.getAttribute("aria-disabled")).toBeNull());
    expect(box.checked).toBe(true);
    expect(screen.queryByText("Saving…")).toBeNull();
  });

  it("is held while another preference save is pending", async () => {
    let resolveSave: (value: SlackNotifyPrefs) => void = () => {};
    mockApi.setMySlackPrefs.mockImplementation(
      () => new Promise<SlackNotifyPrefs>((resolve) => { resolveSave = resolve; }),
    );
    renderCard();
    const box = await details();
    fireEvent.change(screen.getByLabelText("Progress"), { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1));
    expect(box.getAttribute("aria-disabled")).toBe("true");
    fireEvent.click(box);
    expect(mockApi.setMySlackPrefs).toHaveBeenCalledTimes(1);
    resolveSave(prefs({ progress: "card_only" }));
    await waitFor(() => expect(box.getAttribute("aria-disabled")).toBeNull());
    expect(box.checked).toBe(false);
  });

  it("is disabled while Slack notifications are off", async () => {
    mockApi.getMySlack.mockResolvedValue({ slack: link({ notify: false }) });
    renderCard();
    expect((await details()).disabled).toBe(true);
  });

  it("is hidden when the server's response carries no show_run_details", async () => {
    const partial: Partial<SlackNotifyPrefs> = prefs();
    delete partial.show_run_details;
    mockApi.getMySlackPrefs.mockResolvedValue(partial as SlackNotifyPrefs);
    mockApi.setMySlackPrefs.mockImplementation(async (patch) => {
      const reply: Partial<SlackNotifyPrefs> = prefs(patch);
      delete reply.show_run_details;
      return reply as SlackNotifyPrefs;
    });
    const { container } = renderCard();
    const progress = (await screen.findByLabelText("Progress")) as HTMLSelectElement;
    // Quiet hours are still offered: this server knows them, just not the details choice.
    expect(await screen.findByRole("switch", { name: "Quiet hours" })).toBeTruthy();
    expect(screen.queryByLabelText("Show run details")).toBeNull();
    expect(container.textContent).not.toContain("Live run card");
    fireEvent.change(progress, { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ progress: "card_only" }));
    await waitFor(() => expect(progress.value).toBe("card_only"));
    expect(screen.queryByLabelText("Show run details")).toBeNull();
  });

  it("hides the choice when a save's response carries no show_run_details (server rolled back)", async () => {
    // The load came from a server that knows the choice; the save is answered by an older one.
    mockApi.setMySlackPrefs.mockImplementation(async (patch) => {
      const reply: Partial<SlackNotifyPrefs> = prefs(patch);
      delete reply.show_run_details;
      return reply as SlackNotifyPrefs;
    });
    renderCard();
    await details();
    const progress = screen.getByLabelText("Progress") as HTMLSelectElement;
    fireEvent.change(progress, { target: { value: "card_only" } });
    await waitFor(() => expect(mockApi.setMySlackPrefs).toHaveBeenCalledWith({ progress: "card_only" }));
    await waitFor(() => expect(screen.queryByLabelText("Show run details")).toBeNull());
    expect(progress.value).toBe("card_only");
    // That server still knows quiet hours (its reply carries the zone), so they stay.
    expect(screen.getByRole("switch", { name: "Quiet hours" })).toBeTruthy();
  });
});
