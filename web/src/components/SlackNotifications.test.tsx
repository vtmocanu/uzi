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
      "Always posted: decisions (plan approval, questions), holds that need you, scope-capped completions, credential switches and account notices.",
    );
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
  });
});
