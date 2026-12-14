// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { Findings } from "./Findings";
import { findingsApi } from "../mocks/mockApi/findings";
import sharedGroupDraft from "../../../fixtures/finding-group-draft/response.json";
import { AppShell } from "../components/AppShell";
import { useAuth } from "../auth/AuthContext";
import {
  api,
  ApiError,
  type FindingGroupFileResult,
  type IncidentalFinding,
  type Repo,
  type IncidentalFindingBacklog,
  type TriageCounts,
} from "../lib/api";

// importOriginal is spread so the REAL isHttpsUrl (TriageStateChip's filed-link guard), ApiError and
// the DTO types run for real; only the `api` object is replaced. This inner `api:{}` is NOT spread
// from actual, so EVERY api.* the page or the AppShell chrome reaches must be listed here — the M4
// additions (getFindingsStats / dismissFindings), the issue #1723 verbs (markFindingsDone /
// undoFinding) and the AppShell nav polls.
vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    MOCK_MODE: false,
    api: {
      // Findings page
      listFindings: vi.fn(),
      getFindingsStats: vi.fn(),
      dismissFindings: vi.fn(),
      markFindingsDone: vi.fn(),
      undoFinding: vi.fn(),
      fileFinding: vi.fn(),
      dismissFinding: vi.fn(),
      findingIssueDraft: vi.fn(),
      findingGroupIssueDraft: vi.fn(),
      fileFindingGroup: vi.fn(),
      listRepos: vi.fn().mockResolvedValue({ repos: [] }),
      // AppShell chrome, for the together-mount BLK-BADGE test. Zero/empty so the nav renders with
      // no other badge in the way of the Findings badge assertions.
      getJudgeStats: vi.fn().mockResolvedValue({ total: 0, todo: 0, filed: 0, done: 0, dismissed: 0, false_positives: 0 }),
      listConnections: vi.fn().mockResolvedValue({ connections: [] }),
      listConnectionsBackground: vi.fn().mockResolvedValue({ connections: [] }),
      workerUpgradeSummary: vi.fn().mockResolvedValue({ attention: 0, target_release: "0.6.0" }),
      runsInProgressCount: vi.fn().mockResolvedValue({ count: 0 }),
      evalsInProgressCount: vi.fn().mockResolvedValue({ count: 0 }),
      listSchedules: vi.fn().mockResolvedValue([]),
      listRuns: vi.fn().mockResolvedValue({ runs: [] }),
      getMyRateLimits: vi.fn().mockResolvedValue({ status: "no_token" }),
      getMySettings: vi.fn().mockResolvedValue({
        settings: { harness_overflow_enabled: false, default_harness: null, default_model: null, default_effort: null, judge_model: null, summary_model: null, theme: null },
      }),
      version: vi.fn().mockResolvedValue({ version: "9.9.9-test" }),
    },
  };
});
vi.mock("../auth/AuthContext", () => ({ useAuth: vi.fn() }));

const mockApi = vi.mocked(api);

const user = {
  id: "u1",
  email: "admin@uzi.local",
  display_name: "Admin",
  is_admin: false,
  is_active: true,
  autopilot_enabled: false,
  judge_enabled: true,
  created_at: "2026-01-01T00:00:00Z",
  last_login: null,
};

function finding(over: Partial<IncidentalFinding> = {}): IncidentalFinding {
  return {
    disposition_id: "disp-1",
    finding_id: "find-1",
    location: "api/internal/sweeper.go#sweepLoop",
    repo_id: "repo-uzi",
    repo_path: "vtmocanu/uzi",
    status: "open",
    last_title: "Leaked ticker in sweepLoop",
    seen_in_runs: 2,
    ...over,
  };
}

function backlog(over: Partial<IncidentalFindingBacklog> = {}): IncidentalFindingBacklog {
  return {
    bucket: "to_file",
    repo: "",
    run: "",
    open_count: 3,
    findings: [finding()],
    ...over,
  };
}

function triage(over: Partial<TriageCounts> = {}): TriageCounts {
  return { total: 5, todo: 3, filed: 1, done: 1, dismissed: 0, false_positives: 0, ...over };
}

beforeEach(() => {
  vi.mocked(useAuth).mockReturnValue({ user, logout: vi.fn() } as unknown as ReturnType<typeof useAuth>);
  mockApi.listFindings.mockResolvedValue(backlog());
  mockApi.getFindingsStats.mockResolvedValue(triage());
  mockApi.listRepos.mockResolvedValue({ repos: [] });
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function renderFindings(entries: string[] = ["/findings"]) {
  return render(
    <MemoryRouter initialEntries={entries}>
      <Findings />
    </MemoryRouter>,
  );
}

function renderFindingsInShell(entries: string[] = ["/findings"]) {
  return render(
    <MemoryRouter initialEntries={entries}>
      <AppShell>
        <Findings />
      </AppShell>
    </MemoryRouter>,
  );
}

describe("Findings page — counted tabs (PRD #1183 M4)", () => {
  it("reads every tab count from the canonical stats, NOT a tally of the visible rows", async () => {
    // Canonical stats far exceed the single visible row; the tabs must show the stats, not 1.
    mockApi.getFindingsStats.mockResolvedValue(
      triage({ total: 12, todo: 7, filed: 2, done: 1, dismissed: 2, false_positives: 1 }),
    );
    mockApi.listFindings.mockResolvedValue(backlog({ findings: [finding()] }));
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());

    // Five tabs, each labelled + counted from stats.
    expect(screen.getByRole("tab", { name: /To triage/ }).textContent).toContain("7");
    expect(screen.getByRole("tab", { name: /Filed/ }).textContent).toContain("2");
    expect(screen.getByRole("tab", { name: /Done/ }).textContent).toContain("1");
    expect(screen.getByRole("tab", { name: /Dismissed/ }).textContent).toContain("2");
    expect(screen.getByRole("tab", { name: /^All/ }).textContent).toContain("12");
    // Only one row is on screen, so the To-triage tab's 7 is provably not a row tally.
    expect(screen.getAllByText("Leaked ticker in sweepLoop").length).toBe(1);
    // The old open-state word is gone everywhere.
    expect(screen.queryByRole("tab", { name: /To file/ })).toBeNull();
  });

  it("switches the fetched bucket when the Done tab is clicked", async () => {
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());
    fireEvent.click(screen.getByRole("tab", { name: /^Done/ }));
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalledWith("done", undefined, undefined));
  });

  it("keeps the bucket tabs when the stats fetch fails, so the user is not stranded", async () => {
    // The stats fetcher swallows errors to ""; a failed GET /findings/stats must not unmount the
    // tab strip (the only affordance that calls setBucket). The counts are simply absent.
    mockApi.getFindingsStats.mockRejectedValue(new ApiError(500, "boom"));
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());

    // The strip still renders even with no stats.
    expect(screen.getByRole("tab", { name: /To triage/ })).toBeTruthy();
    // And the bucket switch still works.
    fireEvent.click(screen.getByRole("tab", { name: /^Done/ }));
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalledWith("done", undefined, undefined));
  });
});

describe("Findings page — seen-in-runs", () => {
  it("renders 'seen in 3 runs' but never 'seen in 1 run'", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        repo: "repo-uzi",
        findings: [
          finding({ disposition_id: "d-a", finding_id: "f-a", last_title: "three runs", seen_in_runs: 3 }),
          finding({ disposition_id: "d-b", finding_id: "f-b", last_title: "one run", seen_in_runs: 1 }),
        ],
      }),
    );
    renderFindings(["/findings?repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("three runs")).toBeTruthy());
    expect(screen.getByText("seen in 3 runs")).toBeTruthy();
    expect(screen.queryByText(/seen in 1 run/)).toBeNull();
  });
});

describe("Findings page — state chips (PRD #1183 vocabulary)", () => {
  it("shows the To triage chip on an open row (not 'To file')", async () => {
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());
    // "To triage" is now both the open-bucket tab and the row's chip — at least one, never "To file".
    expect(screen.getAllByText("To triage").length).toBeGreaterThan(0);
    expect(screen.queryByText("To file")).toBeNull();
  });

  it("shows the reasoned Dismissed chip", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        bucket: "dismissed",
        repo: "repo-uzi",
        findings: [
          finding({ disposition_id: "d-x", finding_id: "f-x", status: "dismissed", dismiss_reason: "wont_do", last_title: "parked" }),
        ],
      }),
    );
    renderFindings(["/findings?bucket=dismissed&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("parked")).toBeTruthy());
    expect(screen.getByText("Dismissed · Won't do")).toBeTruthy();
  });

  it("shows the Done via #N chip on an issue-closed row", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        bucket: "done",
        repo: "repo-uzi",
        findings: [
          finding({
            disposition_id: "d-done",
            finding_id: "f-done",
            status: "done",
            set_via: "issue_close",
            filed_issue_iid: 344,
            filed_issue_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/344",
            last_title: "auto-done",
          }),
        ],
      }),
    );
    renderFindings(["/findings?bucket=done&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("auto-done")).toBeTruthy());
    expect(screen.getByText(/Done via #344/)).toBeTruthy();
  });

  it("shows the plain ✓ Done chip on a human-done row, even one that keeps its issue link", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        bucket: "done",
        repo: "repo-uzi",
        findings: [
          finding({
            disposition_id: "d-hdone",
            finding_id: "f-hdone",
            status: "done",
            filed_issue_iid: 12,
            filed_issue_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/12",
            last_title: "hand-done",
          }),
        ],
      }),
    );
    renderFindings(["/findings?bucket=done&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("hand-done")).toBeTruthy());
    const row = screen.getByText("hand-done").closest("li") as HTMLElement;
    expect(within(row).getByText("Done")).toBeTruthy();
    expect(within(row).queryByText(/Done via/)).toBeNull();
  });
});

describe("Findings page — File issue via the shared draft card", () => {
  it.each([false, true])("posts the row draft with send_to_uzi=%s", async (sendToUzi) => {
    mockApi.findingIssueDraft.mockResolvedValue({
      title: "File race in sweepLoop",
      description: "The ticker leaks on early return.",
      location: "api/internal/sweeper.go#sweepLoop",
      labels: ["bug"],
      provenance: "from the coder worker",
    });
    mockApi.fileFinding.mockResolvedValue({
      issue: { iid: 512, web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/512", title: "File race" },
    });
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "File issue" }));
    await screen.findByText("Draft issue");
    await screen.findByRole("button", { name: "Create issue" });
    expect(mockApi.findingIssueDraft).toHaveBeenCalledWith("find-1");
    // Fixed-repo mode — the draft card carries NO repo selector (only the page's repo filter, one
    // level up, is a combobox). Scope the assertion to the draft card, and confirm the fixed repo
    // shows read-only.
    const draft = screen.getByText("Draft issue").closest("div.rounded-xl") as HTMLElement;
    expect(within(draft).queryByRole("combobox")).toBeNull();
    expect(within(draft).getByText("vtmocanu/uzi")).toBeTruthy();

    fireEvent.change(screen.getByDisplayValue(/File race in sweepLoop/), { target: { value: "edited title" } });
    if (sendToUzi) fireEvent.click(screen.getByRole("checkbox", { name: "Send to uzi" }));
    fireEvent.click(screen.getByRole("button", { name: "Create issue" }));

    await waitFor(() =>
      expect(mockApi.fileFinding).toHaveBeenCalledWith("find-1", {
        title: "edited title",
        description: "The ticker leaks on early return.",
        labels: ["bug"],
        ...(sendToUzi ? { send_to_uzi: true } : {}),
      }),
    );
    // Filed state is the shared "Filed #N" link chip.
    const link = await screen.findByRole("link", { name: /Filed #512/ });
    expect(link.getAttribute("href")).toBe("https://gitlab.example.com/vtmocanu/uzi/-/issues/512");
    expect(!!screen.queryByText("Queued for uzi: starts on the next sync if autopilot is on")).toBe(sendToUzi);
    if (sendToUzi) expect(screen.getByText("Starts automatically when autopilot is enabled in Settings and the forge identity matches; otherwise this only labels the issue for uzi.")).toBeTruthy();
  });
});

describe("Findings page — Dismiss ▾ menu", () => {
  it("dismisses a single row through the BULK endpoint keyed on disposition_id", async () => {
    mockApi.dismissFindings.mockResolvedValue({
      updated: 1,
      findings: [
        finding({ disposition_id: "disp-1", status: "dismissed", dismiss_reason: "wont_do", last_title: "Leaked ticker in sweepLoop" }),
      ],
    });
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Dismiss ▾" }));
    const menu = screen.getByRole("menu");
    expect(within(menu).getByText("False positive, the worker got it wrong")).toBeTruthy();
    fireEvent.click(within(menu).getByText("Won't do"));

    // Single-row dismiss routes through the bulk endpoint on disposition_id (undo stays symmetric).
    await waitFor(() => expect(mockApi.dismissFindings).toHaveBeenCalledWith(["disp-1"], "wont_do"));
    expect(mockApi.dismissFinding).not.toHaveBeenCalled();
    // The row re-renders at its new rollup with the reasoned chip.
    expect(await screen.findByText("Dismissed · Won't do")).toBeTruthy();
  });

  it("closes the menu on Escape and on an outside click", async () => {
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Dismiss ▾" }));
    expect(screen.getByRole("menu")).toBeTruthy();
    fireEvent.keyDown(document.body, { key: "Escape" });
    expect(screen.queryByRole("menu")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Dismiss ▾" }));
    expect(screen.getByRole("menu")).toBeTruthy();
    fireEvent.pointerDown(document.body);
    expect(screen.queryByRole("menu")).toBeNull();
  });
});

describe("Findings page — select-all, bulk dismiss + bounded Undo", () => {
  it("select-all dismisses every open row, and Undo reopens each at a bounded concurrency", async () => {
    const rows = Array.from({ length: 8 }, (_, i) =>
      finding({ disposition_id: `disp-${i + 1}`, finding_id: `find-${i + 1}`, last_title: `bug ${i + 1}`, location: `f${i + 1}.go#x` }),
    );
    mockApi.listFindings.mockResolvedValue(backlog({ repo: "repo-uzi", findings: rows, open_count: 8 }));
    mockApi.getFindingsStats.mockResolvedValue(triage({ total: 8, todo: 8, filed: 0, done: 0, dismissed: 0 }));
    mockApi.dismissFindings.mockResolvedValue({
      updated: 8,
      findings: rows.map((r) => ({ ...r, status: "dismissed", dismiss_reason: "wont_do" as const })),
    });

    // Gate every undo DELETE so the in-flight count can be measured against the pool bound.
    let inFlight = 0;
    let maxInFlight = 0;
    const releases: Array<() => void> = [];
    mockApi.undoFinding.mockImplementation((id: string) => {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      return new Promise<IncidentalFinding>((resolve) => {
        releases.push(() => {
          inFlight -= 1;
          resolve(finding({ disposition_id: id, status: "open" }));
        });
      });
    });

    renderFindings(["/findings?repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("bug 1")).toBeTruthy());

    // Select every open row via the header checkbox, then bulk-dismiss from the sticky bar.
    fireEvent.click(screen.getByRole("checkbox", { name: /Select all 8 shown/ }));
    const barLabel = await screen.findByText(/8 findings selected/);
    const bar = barLabel.parentElement as HTMLElement;
    fireEvent.click(within(bar).getByRole("button", { name: "Dismiss ▾" }));
    fireEvent.click(within(screen.getByRole("menu")).getByText("Won't do"));

    await waitFor(() => expect(mockApi.dismissFindings).toHaveBeenCalledTimes(1));
    expect(mockApi.dismissFindings.mock.calls[0][0]).toHaveLength(8);
    expect(mockApi.dismissFindings.mock.calls[0][1]).toBe("wont_do");

    // The toast offers Undo over all 8 settled ids.
    const undoBtn = await screen.findByRole("button", { name: "Undo" });
    fireEvent.click(undoBtn);

    // BOUNDED: exactly UNDO_CONCURRENCY (6) DELETEs are in flight before any resolves, never all 8.
    await waitFor(() => expect(mockApi.undoFinding).toHaveBeenCalledTimes(6));
    expect(maxInFlight).toBe(6);

    // Drain the gate; the remaining two fire as workers free up, reaching 8 total.
    await act(async () => {
      for (let i = 0; i < 30 && releases.length; i++) {
        releases.shift()?.();
        await Promise.resolve();
      }
    });
    await waitFor(() => expect(mockApi.undoFinding).toHaveBeenCalledTimes(8));
    expect(maxInFlight).toBe(6);
  });

  it("reports a partial undo honestly", async () => {
    const rows = Array.from({ length: 3 }, (_, i) =>
      finding({ disposition_id: `disp-${i + 1}`, finding_id: `find-${i + 1}`, last_title: `bug ${i + 1}`, location: `f${i + 1}.go#x` }),
    );
    mockApi.listFindings.mockResolvedValue(backlog({ repo: "repo-uzi", findings: rows, open_count: 3 }));
    mockApi.getFindingsStats.mockResolvedValue(triage({ total: 3, todo: 3, filed: 0, done: 0, dismissed: 0 }));
    mockApi.dismissFindings.mockResolvedValue({
      updated: 3,
      findings: rows.map((r) => ({ ...r, status: "dismissed", dismiss_reason: "wont_do" as const })),
    });
    // One of the three reopens fails.
    mockApi.undoFinding.mockImplementation(async (id: string) => {
      if (id === "disp-2") throw new ApiError(500, "boom");
      return finding({ disposition_id: id, status: "open" });
    });

    renderFindings(["/findings?repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("bug 1")).toBeTruthy());
    fireEvent.click(screen.getByRole("checkbox", { name: /Select all 3 shown/ }));
    const bar = (await screen.findByText(/3 findings selected/)).parentElement as HTMLElement;
    fireEvent.click(within(bar).getByRole("button", { name: "Dismiss ▾" }));
    fireEvent.click(within(screen.getByRole("menu")).getByText("Won't do"));
    fireEvent.click(await screen.findByRole("button", { name: "Undo" }));

    expect(await screen.findByText(/Partly undone: 2 of 3 undone, 1 failed/)).toBeTruthy();
  });
});

// Issue #1723: the human Mark done. Mark done eligibility is split from File/Dismiss eligibility:
// open rows with evidence get all three; filed/dismissed rows and rows without evidence get Mark
// done only; done rows get none. Single and bulk both go through markFindingsDone(disposition ids).
describe("Findings page — Mark done (issue #1723)", () => {
  // One row per state, in the All bucket of a single repo (flat list).
  const mixed = [
    finding({ disposition_id: "d-open", finding_id: "f-open", last_title: "open row", location: "a.go#1" }),
    finding({
      disposition_id: "d-filed",
      finding_id: "f-filed",
      status: "filed",
      filed_issue_iid: 71,
      filed_issue_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/71",
      last_title: "filed row",
      location: "a.go#2",
    }),
    finding({ disposition_id: "d-dis", finding_id: "f-dis", status: "dismissed", dismiss_reason: "wont_do", last_title: "dismissed row", location: "a.go#3" }),
    finding({ disposition_id: "d-done", finding_id: "f-done", status: "done", last_title: "done row", location: "a.go#4" }),
    finding({ disposition_id: "d-noev", finding_id: undefined, last_title: "no evidence row", location: "a.go#5" }),
  ];

  function rowOf(title: string): HTMLElement {
    return screen.getByText(title).closest("li") as HTMLElement;
  }

  function buttonNames(row: HTMLElement): string[] {
    return within(row)
      .queryAllByRole("button")
      .map((b) => b.textContent ?? "")
      .filter((t) => ["File issue", "Mark done", "Dismiss ▾"].includes(t));
  }

  async function renderMixed() {
    mockApi.listFindings.mockResolvedValue(backlog({ bucket: "all", repo: "repo-uzi", findings: mixed }));
    renderFindings(["/findings?bucket=all&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("open row")).toBeTruthy());
  }

  it("splits eligibility: open rows get File · Mark done · Dismiss, filed/dismissed/no-evidence rows Mark done only, done rows nothing", async () => {
    await renderMixed();
    expect(buttonNames(rowOf("open row"))).toEqual(["File issue", "Mark done", "Dismiss ▾"]);
    expect(buttonNames(rowOf("filed row"))).toEqual(["Mark done"]);
    expect(buttonNames(rowOf("dismissed row"))).toEqual(["Mark done"]);
    expect(buttonNames(rowOf("no evidence row"))).toEqual(["Mark done"]);
    // The done row still renders (positive first), but offers no action and no checkbox.
    const done = rowOf("done row");
    expect(within(done).getByText("Done")).toBeTruthy();
    expect(buttonNames(done)).toEqual([]);
    expect(within(done).queryByRole("checkbox")).toBeNull();
  });

  it("select-all counts only the Mark-done-eligible rows on screen", async () => {
    await renderMixed();
    // open + filed + dismissed + no-evidence = 4 of the 5 rows; the done row is not selectable.
    expect(screen.getByRole("checkbox", { name: "Select all 4 shown" })).toBeTruthy();
    expect(within(rowOf("filed row")).getByRole("checkbox")).toBeTruthy();
    expect(within(rowOf("no evidence row")).getByRole("checkbox")).toBeTruthy();
  });

  it("a single-row Mark done goes through the bulk endpoint, patches the chip, reloads stats and toasts", async () => {
    mockApi.markFindingsDone.mockResolvedValue({
      updated: 1,
      findings: [finding({ disposition_id: "disp-1", status: "done", last_title: "Leaked ticker in sweepLoop" })],
    });
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());
    const statsCalls = mockApi.getFindingsStats.mock.calls.length;

    fireEvent.click(screen.getByRole("button", { name: "Mark done" }));

    await waitFor(() => expect(mockApi.markFindingsDone).toHaveBeenCalledWith(["disp-1"]));
    // A human done reads the plain chip, never the sync's "Done via".
    const row = rowOf("Leaked ticker in sweepLoop");
    expect(await within(row).findByText("Done")).toBeTruthy();
    expect(within(row).queryByText(/Done via/)).toBeNull();
    expect(await screen.findByText("1 finding marked done.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Undo" })).toBeTruthy();
    await waitFor(() => expect(mockApi.getFindingsStats.mock.calls.length).toBeGreaterThan(statsCalls));
  });

  it("bulk Mark done toasts only the applied rows, and Undo restores Filed vs To triage from the returned rows", async () => {
    await renderMixed();
    // Server applies open + filed, skips the no-evidence one (say it went mid-filing meanwhile).
    mockApi.markFindingsDone.mockResolvedValue({
      updated: 2,
      findings: [
        { ...mixed[0], status: "done" },
        { ...mixed[1], status: "done" },
      ],
    });
    mockApi.undoFinding.mockImplementation(async (id: string) =>
      id === "d-filed" ? { ...mixed[1], status: "filed" } : { ...mixed[0], status: "open" },
    );

    fireEvent.click(within(rowOf("open row")).getByRole("checkbox"));
    fireEvent.click(within(rowOf("filed row")).getByRole("checkbox"));
    fireEvent.click(within(rowOf("no evidence row")).getByRole("checkbox"));
    const bar = (await screen.findByText(/3 findings selected/)).parentElement as HTMLElement;
    fireEvent.click(within(bar).getByRole("button", { name: "Mark done" }));

    await waitFor(() => expect(mockApi.markFindingsDone).toHaveBeenCalledTimes(1));
    expect(new Set(mockApi.markFindingsDone.mock.calls[0][0])).toEqual(new Set(["d-open", "d-filed", "d-noev"]));
    // The message counts what the server applied, not what was sent.
    expect(await screen.findByText("2 findings marked done.")).toBeTruthy();
    expect(within(rowOf("filed row")).getByText("Done")).toBeTruthy();
    // The selection cleared.
    expect(screen.queryByText(/findings selected/)).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Undo" }));
    await waitFor(() => expect(mockApi.undoFinding).toHaveBeenCalledTimes(2));
    expect(new Set(mockApi.undoFinding.mock.calls.map((c) => c[0]))).toEqual(new Set(["d-open", "d-filed"]));
    // The done that still carried an issue link lands back on "Filed #71"; the other on To triage.
    expect(await within(rowOf("filed row")).findByRole("link", { name: /Filed #71/ })).toBeTruthy();
    expect(within(rowOf("open row")).getByText("To triage")).toBeTruthy();
  });

  it("a Mark done the server applies to nothing says so neutrally, with no Undo", async () => {
    mockApi.markFindingsDone.mockResolvedValue({ updated: 0, findings: [] });
    renderFindings();
    await waitFor(() => expect(screen.getByText("Leaked ticker in sweepLoop")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "Mark done" }));

    expect(await screen.findByText(/^Nothing to update/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Undo" })).toBeNull();
  });

  it("bulk Dismiss over a mixed selection reports and undoes only the rows actually dismissed", async () => {
    await renderMixed();
    // The server dismisses the open row only; the filed and dismissed ones are skipped. `updated`
    // deliberately disagrees with the one returned row: the toast count must come from the rows the
    // server re-read (what actually moved), never from res.updated.
    mockApi.dismissFindings.mockResolvedValue({
      updated: 3,
      findings: [{ ...mixed[0], status: "dismissed", dismiss_reason: "not_an_issue" }],
    });
    mockApi.undoFinding.mockResolvedValue({ ...mixed[0], status: "open" });

    fireEvent.click(within(rowOf("open row")).getByRole("checkbox"));
    fireEvent.click(within(rowOf("filed row")).getByRole("checkbox"));
    fireEvent.click(within(rowOf("dismissed row")).getByRole("checkbox"));
    const bar = (await screen.findByText(/3 findings selected/)).parentElement as HTMLElement;
    fireEvent.click(within(bar).getByRole("button", { name: "Dismiss ▾" }));
    fireEvent.click(within(screen.getByRole("menu")).getByText("Not an issue"));

    expect(await screen.findByText("1 finding dismissed.")).toBeTruthy();
    // The filed row did not move.
    expect(within(rowOf("filed row")).getByRole("link", { name: /Filed #71/ })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Undo" }));
    await waitFor(() => expect(mockApi.undoFinding).toHaveBeenCalledTimes(1));
    expect(mockApi.undoFinding).toHaveBeenCalledWith("d-open");
  });

  it("a 409'd File whose reload returns the row filed offers Mark done again, agreeing with its checkbox", async () => {
    // The row reads open, the File 409s (filed from elsewhere), and the reload brings it back filed.
    // resolvedIds survives the reload, so the stale suppression must key on the row still reading
    // open: the reconciled filed row gets its Mark done button back, alongside its checkbox.
    const openRow = mixed[0];
    const filedNow = {
      ...openRow,
      status: "filed" as const,
      filed_issue_iid: 88,
      filed_issue_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/88",
    };
    mockApi.listFindings
      .mockResolvedValueOnce(backlog({ bucket: "all", repo: "repo-uzi", findings: [openRow] }))
      .mockResolvedValue(backlog({ bucket: "all", repo: "repo-uzi", findings: [filedNow] }));
    mockApi.findingIssueDraft.mockResolvedValue({
      title: "t",
      description: "d",
      location: openRow.location,
      labels: [],
      provenance: "",
    });
    mockApi.fileFinding.mockRejectedValue(new ApiError(409, "already resolved"));
    renderFindings(["/findings?bucket=all&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("open row")).toBeTruthy());

    fireEvent.click(screen.getByRole("button", { name: "File issue" }));
    fireEvent.click(await screen.findByRole("button", { name: "Create issue" }));

    await waitFor(() => expect(mockApi.fileFinding).toHaveBeenCalledTimes(1));
    expect(await within(rowOf("open row")).findByRole("link", { name: /Filed #88/ })).toBeTruthy();
    const row = rowOf("open row");
    expect(within(row).getByRole("checkbox")).toBeTruthy();
    expect(buttonNames(row)).toEqual(["Mark done"]);
  });

  // Shared setup for the stale-open cases: an open row and a filed row, the File on the open row
  // 409s, and EVERY reload (the 409 handler's included) returns the open row still reading open.
  async function fileThen409StillOpen() {
    const rows = [mixed[0], mixed[1]];
    mockApi.listFindings.mockResolvedValue(backlog({ bucket: "all", repo: "repo-uzi", findings: rows }));
    mockApi.findingIssueDraft.mockResolvedValue({
      title: "t",
      description: "d",
      location: mixed[0].location,
      labels: [],
      provenance: "",
    });
    mockApi.fileFinding.mockRejectedValue(new ApiError(409, "already resolved"));
    renderFindings(["/findings?bucket=all&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("open row")).toBeTruthy());
    expect(screen.getByRole("checkbox", { name: "Select all 2 shown" })).toBeTruthy();
  }

  async function fileOpenRowAnd409() {
    const loads = mockApi.listFindings.mock.calls.length;
    fireEvent.click(within(rowOf("open row")).getByRole("button", { name: "File issue" }));
    fireEvent.click(await screen.findByRole("button", { name: "Create issue" }));
    await waitFor(() => expect(mockApi.fileFinding).toHaveBeenCalledTimes(1));
    // The 409 handler reloads; wait for that reload AND for the row to settle as stale.
    await waitFor(() => expect(mockApi.listFindings.mock.calls.length).toBeGreaterThan(loads));
    expect(await within(rowOf("open row")).findByText("already resolved")).toBeTruthy();
  }

  it("a 409'd File whose reload returns the row still open offers no checkbox, no Mark done, and drops out of select-all", async () => {
    await fileThen409StillOpen();
    await fileOpenRowAnd409();

    const row = rowOf("open row");
    expect(within(row).queryByRole("checkbox")).toBeNull();
    expect(buttonNames(row)).toEqual([]);
    // Only the filed row is still selectable.
    expect(screen.getByRole("checkbox", { name: "Select all 1 shown" })).toBeTruthy();
    expect(screen.queryByRole("checkbox", { name: "Select all 2 shown" })).toBeNull();
    expect(within(rowOf("filed row")).getByRole("checkbox")).toBeTruthy();
  });

  it("a ticked row that goes stale drops out of the bar count and is never sent by a bulk action", async () => {
    await fileThen409StillOpen();
    mockApi.markFindingsDone.mockResolvedValue({ updated: 1, findings: [{ ...mixed[1], status: "done" }] });

    fireEvent.click(within(rowOf("open row")).getByRole("checkbox"));
    fireEvent.click(within(rowOf("filed row")).getByRole("checkbox"));
    expect(await screen.findByText(/2 findings selected/)).toBeTruthy();

    await fileOpenRowAnd409();

    // The stale row's checkbox is gone, so it no longer counts: the bar reads 1, and select-all over
    // the one remaining selectable row reads fully checked.
    const bar = (await screen.findByText(/1 finding selected/)).parentElement as HTMLElement;
    expect(screen.queryByText(/2 findings selected/)).toBeNull();
    expect((screen.getByRole("checkbox", { name: "Select all 1 shown" }) as HTMLInputElement).checked).toBe(true);

    fireEvent.click(within(bar).getByRole("button", { name: "Mark done" }));
    await waitFor(() => expect(mockApi.markFindingsDone).toHaveBeenCalledTimes(1));
    expect(mockApi.markFindingsDone).toHaveBeenCalledWith(["d-filed"]);
  });
});

describe("Findings page — evidence expander (PRD #1183 M3/M4)", () => {
  it("shows evidence_preview and one link per occurrence, with run_title stripped in the title attribute", async () => {
    // \u202E RIGHT-TO-LEFT OVERRIDE, built from an escape (never pasted raw), in the agent-authored
    // run_title / last_title.
    mockApi.listFindings.mockResolvedValue(
      backlog({
        repo: "repo-uzi",
        findings: [
          finding({
            disposition_id: "disp-1",
            finding_id: "find-1",
            last_title: "Leak\u202Ey ticker",
            evidence_preview: "The ticker leaks on early return.",
            occurrences: [
              { run_id: "run-live", run_title: "Wire\u202E the store", reported_at: "2026-09-08T11:30:00Z", confidence: "high" },
              { run_id: "run-done", run_title: "Sweeper refactor", reported_at: "2026-09-08T02:00:00Z", confidence: "medium" },
            ],
          }),
        ],
      }),
    );
    renderFindings(["/findings?repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("Leaky ticker")).toBeTruthy());

    // The row checkbox's aria-label carries last_title — stripped on the ATTRIBUTE.
    const checkbox = screen.getByRole("checkbox", { name: /Select Leak/ });
    expect(checkbox.getAttribute("aria-label")).not.toMatch(/[\p{Cf}]/u);

    // Collapsed by default.
    expect(screen.queryByText("The ticker leaks on early return.")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Expand evidence" }));

    expect(screen.getByText("The ticker leaks on early return.")).toBeTruthy();
    // One run link per occurrence, to /runs/{run_id}, with run_title stripped in the title attribute.
    const link = screen.getByRole("link", { name: /Wire the store/ });
    expect(link.getAttribute("href")).toBe("/runs/run-live");
    expect(link.getAttribute("title")).not.toMatch(/[\p{Cf}]/u);
    expect(link.getAttribute("title")).toBe("Wire the store");
    expect(screen.getByRole("link", { name: /Sweeper refactor/ }).getAttribute("href")).toBe("/runs/run-done");
  });
});

describe("Findings page — repo grouping (PRD #333 M7, D3)", () => {
  it("groups rows under a repo_path header in the All-repos view", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        findings: [
          finding({ disposition_id: "d-a", finding_id: "f-a", repo_id: "repo-uzi", repo_path: "vtmocanu/uzi", last_title: "uzi bug" }),
          finding({ disposition_id: "d-b", finding_id: "f-b", repo_id: "repo-atlas", repo_path: "vtmocanu/atlas-api", last_title: "atlas bug" }),
        ],
      }),
    );
    renderFindings();
    await waitFor(() => expect(screen.getByText("uzi bug")).toBeTruthy());
    expect(screen.getByRole("heading", { name: "vtmocanu/uzi" })).toBeTruthy();
    expect(screen.getByRole("heading", { name: "vtmocanu/atlas-api" })).toBeTruthy();
    expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, undefined);
  });

  it("renders a null finding_id row with Mark done only (no File/Dismiss), and selectable", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        bucket: "filed",
        repo: "repo-uzi",
        findings: [
          finding({ disposition_id: "d-orphan", finding_id: undefined, status: "filed", filed_issue_iid: 488, last_title: "orphaned filed" }),
        ],
      }),
    );
    renderFindings(["/findings?bucket=filed&repo=repo-uzi"]);
    await waitFor(() => expect(screen.getByText("orphaned filed")).toBeTruthy());
    // Mark done keys on the disposition, so a coordinate without evidence still offers it.
    expect(screen.getByRole("button", { name: "Mark done" })).toBeTruthy();
    expect(screen.getByRole("checkbox", { name: /Select orphaned filed/ })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "File issue" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Dismiss ▾" })).toBeNull();
  });
});

// The BLK-BADGE regression, adapted to Findings (PRD #1183 M4): mounting the page INSIDE the real
// AppShell is the only configuration in which the nav badge's PROPAGATION is observable — apart,
// the badge and the page are always both correct. After a dismiss (no navigation), the page
// publishes the fresh stats.todo through FindingsOpenContext and the nav badge must move.
describe("Findings nav badge moves after a dismiss without navigation (PRD #1183 M4)", () => {
  function navBadgeText() {
    return screen.getByRole("link", { name: /^Findings/ }).textContent ?? "";
  }

  it("agrees on load, then follows a dismiss with no navigation", async () => {
    let todo = 3;
    mockApi.getFindingsStats.mockImplementation(async () => triage({ total: 5, todo, filed: 1, done: 1, dismissed: 5 - todo - 2 }));
    mockApi.listFindings.mockResolvedValue(backlog({ open_count: 3, findings: [finding()] }));
    mockApi.dismissFindings.mockImplementation(async () => {
      todo = 2; // the dismiss took one open coordinate out
      return {
        updated: 1,
        findings: [finding({ disposition_id: "disp-1", status: "dismissed", dismiss_reason: "wont_do", last_title: "Leaked ticker in sweepLoop" })],
      };
    });

    renderFindingsInShell();
    // The badge reads the canonical open count.
    await waitFor(() => expect(navBadgeText()).toContain("3"));
    expect(screen.getByRole("tab", { name: /To triage/ }).textContent).toContain("3");

    // Dismiss the one open row — no route change.
    fireEvent.click(screen.getByRole("button", { name: "Dismiss ▾" }));
    fireEvent.click(within(screen.getByRole("menu")).getByText("Won't do"));

    // The badge follows the fresh stats.todo, published through the context (no navigation).
    await waitFor(() => expect(navBadgeText()).toContain("2"));
    expect(navBadgeText()).not.toContain("3");
  });
});

describe("Findings page - File as one issue (issue #1724)", () => {
  const rows = [
    finding({ disposition_id: "d1", finding_id: "f1", last_title: "Alpha bug" }),
    finding({ disposition_id: "d2", finding_id: "f2", last_title: "Beta bug" }),
    finding({ disposition_id: "d3", finding_id: "f3", last_title: "Gamma bug", repo_id: "repo-atlas", repo_path: "vtmocanu/atlas" }),
    finding({ disposition_id: "d4", finding_id: undefined, last_title: "Orphan bug" }),
    finding({ disposition_id: "d5", finding_id: "f5", last_title: "Filed bug", status: "filed" }),
  ];

  async function renderAll() {
    mockApi.listFindings.mockResolvedValue(backlog({ bucket: "all", findings: rows }));
    renderFindings(["/findings?bucket=all"]);
    await screen.findByText("Alpha bug");
  }
  const tick = (title: string) => fireEvent.click(screen.getByRole("checkbox", { name: `Select ${title}` }));
  const groupButton = () => screen.getByRole("button", { name: "File as one issue" }) as HTMLButtonElement;

  it("is disabled with a visible reason for 1 row, a non-open row and an evidence-less row", async () => {
    await renderAll();
    tick("Alpha bug");
    expect(groupButton().disabled).toBe(true);
    expect(groupButton().title).toBe("Select at least 2 findings to file as one issue.");
    expect(screen.getByText(/Select at least 2 findings to file as one issue\./)).toBeTruthy();

    tick("Orphan bug");
    expect(groupButton().disabled).toBe(true);
    expect(groupButton().title).toMatch(/no evidence/);
    tick("Orphan bug");

    tick("Filed bug");
    expect(groupButton().disabled).toBe(true);
    expect(groupButton().title).toMatch(/Only open/);
    tick("Filed bug");

    // Two open, evidence-bearing rows of one repo is the one enabled shape.
    tick("Beta bug");
    expect(groupButton().disabled).toBe(false);
    expect(groupButton().title).toBe("");
  });

  it("is disabled beyond 50 selected rows", async () => {
    const many = Array.from({ length: 51 }, (_, i) =>
      finding({ disposition_id: `m${i}`, finding_id: `mf${i}`, last_title: `Many ${i}` }),
    );
    mockApi.listFindings.mockResolvedValue(backlog({ findings: many }));
    renderFindings();
    await screen.findByText("Many 0");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 51 shown" }));
    expect(groupButton().disabled).toBe(true);
    expect(groupButton().title).toBe("Select at most 50 findings to file as one issue.");
  });

  function openDraft() {
    mockApi.findingGroupIssueDraft.mockResolvedValue(sharedGroupDraft);
  }

  it("shows the completed mock run's two open findings as a selectable group", async () => {
    mockApi.listFindings.mockImplementation(findingsApi.listFindings);
    renderFindings(["/findings?run=run-done"]);
    const first = await screen.findByRole("checkbox", { name: "Select Leaked ticker in sweepLoop never stopped on shutdown" });
    const second = screen.getByRole("checkbox", { name: "Select Retry loop can never succeed — it retries a non-idempotent POST" });
    expect(screen.getByText("Filtered to one run's findings.")).toBeTruthy();
    expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "run-done");
    fireEvent.click(first);
    fireEvent.click(second);
    expect(groupButton().disabled).toBe(false);
    expect(screen.queryByText("Boot key-check skips the JWT audience claim")).toBeNull();
  });

  it("uses the run filter with the existing grouped filing flow", async () => {
    mockApi.listFindings.mockResolvedValue(backlog({
      run: "r/1 &", open_count: 40, findings: rows.slice(0, 2),
    }));
    openDraft();
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-filtered", disposition_ids: ["d1", "d2"], phase: "settled",
      issue: { iid: 81, web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/81", title: "Grouped" },
    });
    renderFindings(["/findings?run=r%2F1%20%26"]);
    expect(await screen.findByText("Alpha bug")).toBeTruthy();
    expect(screen.getByText("Filtered to one run's findings.")).toBeTruthy();
    expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "r/1 &");
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    fireEvent.click(await screen.findByRole("button", { name: "Create issue" }));
    await waitFor(() => expect(mockApi.fileFindingGroup).toHaveBeenCalledWith({
      ids: ["d1", "d2"], title: "Findings (2): Alpha bug",
      description: "1. Alpha\n2. Beta", labels: ["uzi"],
    }));
    expect(await screen.findByText(/Filed 2 findings as issue #81/)).toBeTruthy();
  });

  it("names the filed issue by its key on a repo linked to an issue tracker (PRD 4173 M6)", async () => {
    mockApi.listFindings.mockResolvedValue(backlog({ open_count: 40, findings: rows.slice(0, 2) }));
    openDraft();
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-keyed", disposition_ids: ["d1", "d2"], phase: "settled",
      issue: { iid: 81, issue_key: "ABC-81", web_url: "https://youtrack.example.com/issue/ABC-81", title: "Grouped" },
    });
    renderFindings();
    expect(await screen.findByText("Alpha bug")).toBeTruthy();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    fireEvent.click(await screen.findByRole("button", { name: "Create issue" }));
    expect(await screen.findByText("Filed 2 findings as issue ABC-81.")).toBeTruthy();
    expect(screen.queryByText(/issue #81/)).toBeNull();
  });

  it("happy path: loads the draft, posts ids and edits, reloads, and shows the warning", async () => {
    openDraft();
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-1",
      disposition_ids: ["d1", "d2"],
      phase: "settled",
      issue: { iid: 77, web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/77", title: "edited" },
      warning: "Issue created but two rows failed to settle.",
    });
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    expect(mockApi.findingGroupIssueDraft).toHaveBeenCalledWith(sharedGroupDraft.disposition_ids);
    expect(screen.getByDisplayValue(sharedGroupDraft.title)).toBeTruthy();
    expect(screen.getByText("Description").parentElement?.querySelector("textarea")?.value).toBe(sharedGroupDraft.description);
    expect(screen.getByText("vtmocanu/uzi", { selector: "span, p, div, code" })).toBeTruthy();

    fireEvent.change(screen.getByDisplayValue("Findings (2): Alpha bug"), { target: { value: "edited" } });
    const listCalls = mockApi.listFindings.mock.calls.length;
    fireEvent.click(screen.getByRole("checkbox", { name: "Send to uzi" }));
    fireEvent.click(screen.getByRole("button", { name: "Create issue" }));

    await waitFor(() =>
      expect(mockApi.fileFindingGroup).toHaveBeenCalledWith({
        ids: ["d1", "d2"],
        title: "edited",
        description: "1. Alpha\n2. Beta",
        labels: ["uzi"],
        send_to_uzi: true,
      }),
    );
    await screen.findByText(/Filed 2 findings as issue #77\. Issue created but two rows failed to settle\./);
    await waitFor(() => expect(mockApi.listFindings.mock.calls.length).toBeGreaterThan(listCalls));
    expect(screen.queryByRole("button", { name: "Create issue" })).toBeNull();
    expect(screen.getByText("Queued for uzi: starts on the next sync if autopilot is on")).toBeTruthy();
    expect(screen.getByText("Starts automatically when autopilot is enabled in Settings and the forge identity matches; otherwise this only labels the issue for uzi.")).toBeTruthy();
    expect(screen.getByRole("link", { name: /Filed #77/ }).getAttribute("href")).toBe("https://gitlab.example.com/vtmocanu/uzi/-/issues/77");
    // Selection cleared, so the bar is gone.
    expect(screen.queryByRole("button", { name: "File as one issue" })).toBeNull();
  });

  it("202 closes the card and shows the warning with the operation id", async () => {
    openDraft();
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-202",
      disposition_ids: ["d1", "d2"],
      phase: "returned_uncertain",
      warning: "Outcome unknown, inspect the forge before retrying.",
    });
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    fireEvent.click(screen.getByRole("checkbox", { name: "Send to uzi" }));
    fireEvent.click(screen.getByRole("button", { name: "Create issue" }));
    await screen.findByText(/Outcome unknown, inspect the forge before retrying\. Operation op-202 \(returned_uncertain\)\./);
    expect(screen.getByText(/uzi findings release op-202 --confirm-no-issue/)).toBeTruthy();
    expect(screen.getByText(/deadline has passed/)).toBeTruthy();
    expect(screen.getByText(/Check the forge/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Create issue" })).toBeNull();
    expect(screen.queryByText(/Queued for uzi/)).toBeNull();
  });

  it("409 closes the card, reloads and explains the rows were already filed", async () => {
    openDraft();
    mockApi.fileFindingGroup.mockRejectedValue(new ApiError(409, "finding not fileable"));
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    const listCalls = mockApi.listFindings.mock.calls.length;
    await screen.findByRole("button", { name: "Create issue" });
    fireEvent.click(screen.getByRole("checkbox", { name: "Send to uzi" }));
    fireEvent.click(screen.getByRole("button", { name: "Create issue" }));
    await screen.findByText(/already filed or are being filed/);
    // The selection clears on a 409, so the bar is gone.
    expect(screen.queryByRole("button", { name: "File as one issue" })).toBeNull();
    await waitFor(() => expect(mockApi.listFindings.mock.calls.length).toBeGreaterThan(listCalls));
    expect(screen.queryByRole("button", { name: "Create issue" })).toBeNull();
    expect(screen.queryByText(/Queued for uzi/)).toBeNull();
  });

  it("201 with a warning keeps the operation id and phase and shows NO release hint (issue_recorded)", async () => {
    openDraft();
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-w",
      disposition_ids: ["d1", "d2"],
      phase: "issue_recorded",
      issue: { iid: 78, web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/78", title: "t" },
      warning: "Issue created but rows did not settle.",
    });
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    fireEvent.click(await screen.findByRole("button", { name: "Create issue" }));
    await screen.findByText(
      /Filed 2 findings as issue #78\. Issue created but rows did not settle\. Operation op-w \(issue_recorded\)\./,
    );
    expect(screen.queryByText(/uzi findings release/)).toBeNull();
  });

  it("201 in_flight with an issue shows the op id and no release hint", async () => {
    openDraft();
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-f",
      disposition_ids: ["d1", "d2"],
      phase: "in_flight",
      issue: { iid: 80, web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/80", title: "t" },
      warning: "Issue created; settling continues.",
    });
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    fireEvent.click(await screen.findByRole("button", { name: "Create issue" }));
    await screen.findByText(/Operation op-f \(in_flight\)/);
    expect(screen.queryByText(/uzi findings release/)).toBeNull();
    expect(screen.queryByText(/confirm-no-issue/)).toBeNull();
  });

  it("a finding claimed by a group filing has no checkbox; a stray group_operation_id is still ineligible", async () => {
    mockApi.listFindings.mockResolvedValue(
      backlog({
        findings: [
          finding({ disposition_id: "g0", finding_id: "gf0", last_title: "Filing bug", status: "filing", group_operation_id: "op-y" }),
          finding({ disposition_id: "g1", finding_id: "gf1", last_title: "Claimed bug", group_operation_id: "op-x" }),
          finding({ disposition_id: "g2", finding_id: "gf2", last_title: "Free bug" }),
        ],
      }),
    );
    renderFindings();
    await screen.findByText("Claimed bug");
    // A claimed ("filing") row is not selectable at all, so the group_operation_id check is defence
    // in depth for a row that somehow carries it while still open.
    expect(screen.queryByRole("checkbox", { name: "Select Filing bug" })).toBeNull();
    tick("Claimed bug");
    tick("Free bug");
    expect(groupButton().disabled).toBe(true);
    expect(groupButton().title).toMatch(/already being filed as a group/);
    expect(screen.getByText(/already being filed as a group\. Dismiss applies to open findings only\./)).toBeTruthy();
  });

  it("keeps the draft edits across a list reload (a row File that 409s reloads the list)", async () => {
    openDraft();
    mockApi.findingIssueDraft.mockResolvedValue({
      title: "row t",
      description: "row d",
      location: "x",
      labels: [],
      provenance: "",
    });
    mockApi.fileFinding.mockRejectedValue(new ApiError(409, "already resolved"));
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    fireEvent.change(screen.getByDisplayValue("Findings (2): Alpha bug"), { target: { value: "my edit" } });

    fireEvent.click(within(screen.getByText("Gamma bug").closest("li") as HTMLElement).getByRole("button", { name: "File issue" }));
    await screen.findByDisplayValue("row t");
    // The 409 handler reloads; hold that reload open so the list skeleton is showing.
    let resolveReload: (v: ReturnType<typeof backlog>) => void = () => {};
    mockApi.listFindings.mockImplementation(() => new Promise((r) => (resolveReload = r)));
    const buttons = screen.getAllByRole("button", { name: "Create issue" });
    fireEvent.click(buttons[buttons.length - 1]);
    await waitFor(() => expect(mockApi.fileFinding).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.queryByText("Alpha bug")).toBeNull());
    expect(screen.getByDisplayValue("my edit")).toBeTruthy();
    resolveReload(backlog({ bucket: "all", findings: rows }));
    await screen.findByText("Alpha bug");
    expect(screen.getByDisplayValue("my edit")).toBeTruthy();
  });

  it("closes the open group card when the bucket tab changes", async () => {
    openDraft();
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    fireEvent.click(screen.getByRole("tab", { name: /^To triage/ }));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Create issue" })).toBeNull());
  });

  it("closes the open group card when the repo filter changes", async () => {
    openDraft();
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" } as Repo],
    });
    await renderAll();
    await screen.findByRole("option", { name: "vtmocanu/uzi" });
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    fireEvent.change(screen.getByLabelText(/repo/i), { target: { value: "repo-uzi" } });
    await waitFor(() => expect(screen.queryByRole("button", { name: "Create issue" })).toBeNull());
  });

  it("ticking another row while the card is open cannot post ids under the old draft", async () => {
    mockApi.findingGroupIssueDraft.mockResolvedValue({
      repo_id: "repo-uzi",
      disposition_ids: ["d1", "d2"],
      title: "Draft for two",
      description: "two",
      labels: ["uzi"],
    });
    mockApi.fileFindingGroup.mockResolvedValue({
      operation_id: "op-2",
      disposition_ids: ["d1", "d2"],
      phase: "settled",
      issue: { iid: 79, web_url: "https://gitlab.example.com/vtmocanu/uzi/-/issues/79", title: "Draft for two" },
    });
    const more = [...rows, finding({ disposition_id: "d6", finding_id: "f6", last_title: "Delta bug" })];
    mockApi.listFindings.mockResolvedValue(backlog({ bucket: "all", findings: more }));
    renderFindings(["/findings?bucket=all"]);
    await screen.findByText("Alpha bug");
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    tick("Delta bug");
    // The button is disabled while the card is open, so no second load and no mismatched post.
    expect(groupButton().disabled).toBe(true);
    fireEvent.click(groupButton());
    expect(mockApi.findingGroupIssueDraft).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole("button", { name: "Create issue" }));
    await waitFor(() => expect(mockApi.fileFindingGroup).toHaveBeenCalledTimes(1));
    expect(mockApi.fileFindingGroup.mock.calls[0][0].ids).toEqual(["d1", "d2"]);
    expect(mockApi.findingGroupIssueDraft.mock.calls[0][0]).toEqual(["d1", "d2"]);
  });

  it("keeps the card and the user's edits when the forge rejects (502)", async () => {
    openDraft();
    mockApi.fileFindingGroup.mockRejectedValue(new ApiError(502, "forge rejected the request"));
    await renderAll();
    tick("Alpha bug");
    tick("Beta bug");
    fireEvent.click(groupButton());
    await screen.findByRole("button", { name: "Create issue" });
    fireEvent.change(screen.getByDisplayValue("Findings (2): Alpha bug"), { target: { value: "kept edit" } });
    fireEvent.click(screen.getByRole("checkbox", { name: "Send to uzi" }));
    fireEvent.click(screen.getByRole("button", { name: "Create issue" }));
    await screen.findByText(/forge rejected the request/);
    expect(screen.getByDisplayValue("kept edit")).toBeTruthy();
    expect((screen.getByRole("checkbox", { name: "Send to uzi" }) as HTMLInputElement).checked).toBe(true);
    expect(screen.queryByText(/Queued for uzi/)).toBeNull();
  });
});

describe("Findings page - file one issue per repo (issue #3410)", () => {
  const atlas = { repo_id: "repo-atlas", repo_path: "vtmocanu/atlas" };
  const zeta = { repo_id: "repo-zeta", repo_path: "vtmocanu/zeta" };
  const rows = [
    finding({ disposition_id: "d1", finding_id: "f1", last_title: "Alpha bug" }),
    finding({ disposition_id: "d2", finding_id: "f2", last_title: "Beta bug" }),
    finding({ disposition_id: "d3", finding_id: "f3", last_title: "Gamma bug", ...atlas }),
    finding({ disposition_id: "d7", finding_id: "f7", last_title: "Zeta bug", ...zeta }),
  ];

  async function renderAll(findings = rows) {
    mockApi.listFindings.mockResolvedValue(backlog({ bucket: "all", findings }));
    renderFindings(["/findings?bucket=all"]);
    await screen.findByText(findings[0].last_title);
  }
  const tick = (title: string) => fireEvent.click(screen.getByRole("checkbox", { name: `Select ${title}` }));
  const perRepoButton = (n: number) =>
    screen.getByRole("button", { name: `File ${n} issues, one per repo` }) as HTMLButtonElement;
  // The draft card for one repo, found by its repo-scoped header.
  const card = (header: RegExp) => screen.getByText(header).parentElement as HTMLElement;
  // Each repo's draft is titled after its own ids, so a test can tell the cards apart.
  function draftsById() {
    mockApi.findingGroupIssueDraft.mockImplementation(async (ids: string[]) => ({
      repo_id: "r",
      disposition_ids: ids,
      title: `Draft ${ids.join("+")}`,
      description: `desc ${ids.join("+")}`,
      labels: ["uzi"],
    }));
  }
  const issue = (iid: number) => ({ iid, web_url: `https://gitlab.example.com/x/-/issues/${iid}`, title: "t" });

  it("offers one issue per repo for a mixed selection, even two singleton repos", async () => {
    await renderAll();
    tick("Alpha bug");
    tick("Gamma bug");
    expect(perRepoButton(2).disabled).toBe(false);
    expect(perRepoButton(2).title).toBe("");
    tick("Zeta bug");
    expect(perRepoButton(3).disabled).toBe(false);
    // Back to one repo: the original single-issue action.
    tick("Gamma bug");
    tick("Zeta bug");
    tick("Beta bug");
    expect((screen.getByRole("button", { name: "File as one issue" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("select-all across repos opens one draft per repo with that repo's ids", async () => {
    draftsById();
    await renderAll();
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 4 shown" }));
    fireEvent.click(perRepoButton(3));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Create issue" })).toHaveLength(3));
    expect(mockApi.findingGroupIssueDraft.mock.calls.map((c) => c[0])).toEqual([["d1", "d2"], ["d3"], ["d7"]]);
    expect(screen.getByText("File 2 findings in vtmocanu/uzi as one issue")).toBeTruthy();
    expect(screen.getByText("File 1 finding in vtmocanu/atlas as one issue")).toBeTruthy();
    expect(screen.getByDisplayValue("Draft d1+d2")).toBeTruthy();
    // The button stays disabled while the review is open.
    expect(perRepoButton(3).disabled).toBe(true);
    expect(perRepoButton(3).title).toMatch(/Close the open draft/);
  });

  it("caps each repo at 50, not the whole selection", async () => {
    const uzi = (n: number) =>
      Array.from({ length: n }, (_, i) => finding({ disposition_id: `u${i}`, finding_id: `uf${i}`, last_title: `Uzi ${i}` }));
    const two = [
      finding({ disposition_id: "a0", finding_id: "af0", last_title: "Atlas 0", ...atlas }),
      finding({ disposition_id: "a1", finding_id: "af1", last_title: "Atlas 1", ...atlas }),
    ];
    await renderAll([...uzi(50), ...two]);
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 52 shown" }));
    expect(perRepoButton(2).disabled).toBe(false);
    cleanup();

    await renderAll([...uzi(51), ...two]);
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 53 shown" }));
    expect(perRepoButton(2).disabled).toBe(true);
    expect(perRepoButton(2).title).toBe("Select at most 50 findings per repo to file one issue per repo.");
  });

  it("keeps each card's outcome on its own card: unsettled issue, 202, 409, and a draft left untouched", async () => {
    draftsById();
    mockApi.fileFindingGroup.mockImplementation(async (body): Promise<FindingGroupFileResult> => {
      const ids = body.ids ?? [];
      if (ids[0] === "d1") {
        return {
          operation_id: "op-u", disposition_ids: ids, phase: "issue_recorded", issue: issue(91),
          warning: "Issue created but rows did not settle.",
        };
      }
      if (ids[0] === "d3") return { operation_id: "op-202", disposition_ids: ids, phase: "returned_uncertain" };
      throw new ApiError(409, "finding not fileable");
    });
    await renderAll([...rows, finding({ disposition_id: "d8", finding_id: "f8", last_title: "Omega bug", repo_id: "repo-omega", repo_path: "vtmocanu/omega" })]);
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 5 shown" }));
    fireEvent.click(perRepoButton(4));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Create issue" })).toHaveLength(4));
    const omega = card(/in vtmocanu\/omega as one issue/);
    fireEvent.change(within(omega).getByDisplayValue("Draft d8"), { target: { value: "omega edit" } });

    fireEvent.click(within(card(/in vtmocanu\/uzi as one issue/)).getByRole("button", { name: "Create issue" }));
    await within(card(/in vtmocanu\/uzi as one issue/)).findByText(
      /Filed 2 findings as issue #91\. Issue created but rows did not settle\. Operation op-u \(issue_recorded\)\./,
    );
    expect(within(card(/in vtmocanu\/uzi as one issue/)).getByRole("link", { name: /Filed #91/ })).toBeTruthy();
    // Only that card's rows left the selection.
    expect(screen.getByText("3 findings selected")).toBeTruthy();

    fireEvent.click(within(card(/in vtmocanu\/atlas as one issue/)).getByRole("button", { name: "Create issue" }));
    const atlasCard = card(/in vtmocanu\/atlas as one issue/);
    await within(atlasCard).findByText(/Operation op-202 \(returned_uncertain\)\./);
    expect(within(atlasCard).getByText(/uzi findings release op-202 --confirm-no-issue/)).toBeTruthy();
    expect(within(atlasCard).queryByRole("button", { name: "Create issue" })).toBeNull();

    fireEvent.click(within(card(/in vtmocanu\/zeta as one issue/)).getByRole("button", { name: "Create issue" }));
    await within(card(/in vtmocanu\/zeta as one issue/)).findByText(/already filed or are being filed/);

    // Every earlier receipt survives the later outcomes, and the untouched draft keeps its edit.
    expect(within(card(/in vtmocanu\/uzi as one issue/)).getByText(/issue #91/)).toBeTruthy();
    expect(within(card(/in vtmocanu\/atlas as one issue/)).getByText(/op-202/)).toBeTruthy();
    expect(within(card(/in vtmocanu\/omega as one issue/)).getByDisplayValue("omega edit")).toBeTruthy();
    expect(screen.getByText("1 finding selected")).toBeTruthy();
    // No page-wide notice: a sibling's outcome must not overwrite a receipt.
    expect(screen.queryAllByText(/issue #91/)).toHaveLength(1);
  });

  it("names each card's fields by label within its repo region", async () => {
    draftsById();
    await renderAll(rows.slice(0, 3));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 3 shown" }));
    fireEvent.click(perRepoButton(2));
    const atlasRegion = await screen.findByRole("region", { name: "Issue for vtmocanu/atlas" });
    expect(((await within(atlasRegion).findByLabelText("Title")) as HTMLInputElement).value).toBe("Draft d3");
    expect((within(atlasRegion).getByLabelText("Description") as HTMLTextAreaElement).value).toBe("desc d3");
    const uziRegion = screen.getByRole("region", { name: "Issue for vtmocanu/uzi" });
    expect((within(uziRegion).getByLabelText("Title") as HTMLInputElement).value).toBe("Draft d1+d2");
  });

  it("two filings completing out of order each keep their receipt and drop only their own rows", async () => {
    draftsById();
    const pending = new Map<string, (v: FindingGroupFileResult) => void>();
    mockApi.fileFindingGroup.mockImplementation(
      (body) => new Promise<FindingGroupFileResult>((r) => pending.set((body.ids ?? [])[0], r)),
    );
    await renderAll();
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 4 shown" }));
    fireEvent.click(perRepoButton(3));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Create issue" })).toHaveLength(3));
    const region = (repo: string) => screen.getByRole("region", { name: `Issue for vtmocanu/${repo}` });
    fireEvent.change(within(region("zeta")).getByLabelText("Title"), { target: { value: "zeta edit" } });

    const listCalls = mockApi.listFindings.mock.calls.length;
    fireEvent.click(within(region("uzi")).getByRole("button", { name: "Create issue" }));
    fireEvent.click(within(region("atlas")).getByRole("button", { name: "Create issue" }));
    expect(mockApi.fileFindingGroup).toHaveBeenCalledTimes(2);

    // Resolve in reverse order of the clicks.
    await act(async () => pending.get("d3")!({ operation_id: "op-a", disposition_ids: ["d3"], phase: "settled", issue: issue(95) }));
    await act(async () =>
      pending.get("d1")!({ operation_id: "op-u", disposition_ids: ["d1", "d2"], phase: "settled", issue: issue(96) }),
    );
    await within(region("uzi")).findByText("Filed 2 findings as issue #96.");
    expect(within(region("atlas")).getByText("Filed 1 finding as issue #95.")).toBeTruthy();
    await waitFor(() => expect(mockApi.listFindings.mock.calls.length).toBeGreaterThan(listCalls));
    await screen.findByText("Alpha bug");
    expect(screen.getByText("1 finding selected")).toBeTruthy();
    expect((within(region("zeta")).getByLabelText("Title") as HTMLInputElement).value).toBe("zeta edit");
  });

  it("a definite failure keeps that card's edits for retry and leaves a sibling's receipt", async () => {
    draftsById();
    mockApi.fileFindingGroup.mockImplementation(async (body): Promise<FindingGroupFileResult> => {
      const ids = body.ids ?? [];
      if (ids[0] === "d3") return { operation_id: "op-ok", disposition_ids: ids, phase: "settled", issue: issue(92) };
      throw new ApiError(502, "forge rejected the request");
    });
    await renderAll(rows.slice(0, 3));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 3 shown" }));
    fireEvent.click(perRepoButton(2));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Create issue" })).toHaveLength(2));
    fireEvent.click(within(card(/in vtmocanu\/atlas as one issue/)).getByRole("button", { name: "Create issue" }));
    await within(card(/in vtmocanu\/atlas as one issue/)).findByText("Filed 1 finding as issue #92.");

    const uzi = card(/in vtmocanu\/uzi as one issue/);
    fireEvent.change(within(uzi).getByDisplayValue("Draft d1+d2"), { target: { value: "kept edit" } });
    fireEvent.click(within(uzi).getByRole("button", { name: "Create issue" }));
    await within(uzi).findByText(/forge rejected the request/);
    expect(within(uzi).getByDisplayValue("kept edit")).toBeTruthy();
    expect(within(card(/in vtmocanu\/atlas as one issue/)).getByText("Filed 1 finding as issue #92.")).toBeTruthy();
    expect(screen.getByText("2 findings selected")).toBeTruthy();
  });

  it("a double click on a card's Create posts once", async () => {
    draftsById();
    let resolve: (v: unknown) => void = () => {};
    mockApi.fileFindingGroup.mockImplementation(() => new Promise((r) => (resolve = r)) as never);
    await renderAll(rows.slice(0, 3));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 3 shown" }));
    fireEvent.click(perRepoButton(2));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Create issue" })).toHaveLength(2));
    const create = within(card(/in vtmocanu\/atlas as one issue/)).getByRole("button", { name: "Create issue" });
    fireEvent.click(create);
    fireEvent.click(create);
    expect(mockApi.fileFindingGroup).toHaveBeenCalledTimes(1);
    await act(async () => resolve({ operation_id: "op", disposition_ids: ["d3"], phase: "settled", issue: issue(93) }));
    await within(card(/in vtmocanu\/atlas as one issue/)).findByText("Filed 1 finding as issue #93.");
  });

  it("Cancel and Close remove a card, and the review ends with the last one", async () => {
    draftsById();
    mockApi.fileFindingGroup.mockResolvedValue({ operation_id: "op", disposition_ids: ["d3"], phase: "settled", issue: issue(94) });
    await renderAll(rows.slice(0, 3));
    fireEvent.click(screen.getByRole("checkbox", { name: "Select all 3 shown" }));
    fireEvent.click(perRepoButton(2));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Create issue" })).toHaveLength(2));
    fireEvent.click(within(card(/in vtmocanu\/uzi as one issue/)).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByText(/in vtmocanu\/uzi as one issue/)).toBeNull();
    fireEvent.click(within(card(/in vtmocanu\/atlas as one issue/)).getByRole("button", { name: "Create issue" }));
    await within(card(/in vtmocanu\/atlas as one issue/)).findByText("Filed 1 finding as issue #94.");
    fireEvent.click(within(card(/in vtmocanu\/atlas as one issue/)).getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("region", { name: "Issues to file, one per repo" })).toBeNull();
    // The cancelled repo's rows are still selected and can be filed on their own.
    expect((screen.getByRole("button", { name: "File as one issue" }) as HTMLButtonElement).disabled).toBe(false);
  });
});
