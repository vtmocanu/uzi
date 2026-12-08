// @vitest-environment jsdom
import { MilestoneRows } from "../components/RunMilestoneRows";
import { RunProgressCard } from "../components/RunProgressCard";
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { createMemoryRouter, MemoryRouter, RouterProvider } from "react-router-dom";
import {
  PlanPanel,
  SeededPlanPanel,
  AgentRosterSummary,
  JudgePanel,
  JUDGE_POLL_MAX_TRIES,
  CompletionStatePanel,
  CompletionDecisionPanel,
  RunHeading,
  RunCompletedLine,
  RunFailureReason,
  RunStopReason,
  HealthFlag,
  LimitWaitPanel,
  RecoveryWaitPanel,
  MrReworkPanel,
  CiAutofixPanel,
  PausedPanel,
  ReserveExemptLine,
  pauseRequestedLabel,
  RunView,
  RunSummary,
  derivePlanRevision,
} from "./RunView";
import { useRunStream } from "../lib/useRunStream";
import { useMaintenance } from "../lib/useMaintenance";
import { useAuth } from "../auth/AuthContext";
// ?raw rather than node:fs — the web tsconfig has no node types, and this repo
// already makes the same choice for the same reason in WorkerUpgradeBadge.test.tsx
// and workerSizes.test.ts. Vite inlines it at build time, so the assertion runs
// against the real file under both tsc and vitest.
import runViewSource from "./RunView.tsx?raw";
import questionPanelSource from "../components/QuestionPanel.tsx?raw";
import {
  api,
  ApiError,
  type IssueDraft,
  type Repo,
  type RepoAgent,
  type Run,
  type RunMessage,
  type RunReview,
  type Worker,
} from "../lib/api";

// The picker no longer fetches the template list (PRD #37 M4-fix — it reads the
// run's own_agents instead). listAgentTemplates is mocked only so a test can assert
// it is NEVER called. getRunReview/rerunJudge back the PRD #46 M4 judge panel.
vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      listAgentTemplates: vi.fn(),
      listFindings: vi.fn().mockResolvedValue({ findings: [], bucket: "to_file", repo: "", run: "", open_count: 0 }),
      markFindingDone: vi.fn(),
      undoFinding: vi.fn(),
      getRunReview: vi.fn(),
      rerunJudge: vi.fn(),
      // PRD #68 M4: the file-issue draft/write + the picker's repo list. Defaulted to an
      // empty picker so the panel's best-effort repos fetch resolves cleanly.
      listRepos: vi.fn().mockResolvedValue({ repos: [] }),
      getIssueDraft: vi.fn(),
      fileIssue: vi.fn(),
      // PRD #94 M3: triage mutations. Defaulted to resolve so a click + refetch settles.
      setDisposition: vi.fn().mockResolvedValue(null),
      deleteDisposition: vi.fn().mockResolvedValue(null),
      // PRD #320 M6: the Expedite/undo mutation. Defaulted to resolve so a click +
      // refreshRun settles; the priority cases assert the call args.
      expediteRun: vi.fn().mockResolvedValue({ run: null }),
      // PRD #841: the per-run MR-rework toggle reads the owner's default from
      // getMySettings and writes via setRunMrRework. Defaulted so a full-page render of
      // an owner's issue+open-MR run settles (getMySettings resolves the default-ON
      // null; setRunMrRework echoes an updated run).
      getMySettings: vi.fn().mockResolvedValue({ settings: { mr_rework_enabled: null } }),
      setRunMrRework: vi.fn().mockResolvedValue({ run: null }),
      // PRD #1202: the on-demand "Rework now" action. Defaulted to resolve with a new
      // mr_rework run so a click settles; the cases that assert its args/link override it.
      startRunRework: vi.fn().mockResolvedValue({ run: null }),
      // Issue #4617: the per-run CI-autofix toggle; the panel tests set the response.
      setRunCiAutofix: vi.fn().mockResolvedValue({ run: null, ci_autofix_governing_run_id: null, ci_autofix_inflight_fix_run_ids: [] }),

      // PRD #1190: pause/resume mutations. Defaulted to resolve so a click + refreshRun
      // settles; the paused cases assert the call args.
      resumeRun: vi.fn().mockResolvedValue({ run: null }),
      pauseRun: vi.fn().mockResolvedValue({ server_side: false }),
      cancelPause: vi.fn().mockResolvedValue({ server_side: false }),
      // PRD #1227 M4: the owner completion decisions. Defaulted to resolve so a submit +
      // refreshRun settles; the decision cases assert the call args or reject to surface a 409/400.
      continueCompletionDecision: vi.fn().mockResolvedValue({ run: null }),
      partialCompletionDecision: vi.fn().mockResolvedValue({ run: null }),
      acceptCompletionDecision: vi.fn().mockResolvedValue({ run: null }),
      // Issue #2545: the failed-run held-work panel fetches its own list; empty renders nothing.
      getRunHeldPublications: vi.fn().mockResolvedValue({ publications: [] }),
      // PRD #1296 M5: the run page's Recovery archives section fetches its own summary.
      // Defaulted to a supported-but-empty aggregate so a full-page render settles and the
      // section renders nothing (no archive, no open hold) on these non-recovery fixtures.
      getRunArchives: vi.fn().mockResolvedValue({
        supported: false,
        legacy: true,
        has_open_hold: false,
        counts: {
          preparing: 0,
          uploading: 0,
          available: 0,
          needs_action: 0,
          expired: 0,
          discarded: 0,
        },
        archives: [],
      }),
    },
  };
});
const mockApi = vi.mocked(api);

// issue #279: the report-only surfaces (hero chip + Findings panel) live inline in the
// RunView PAGE, not in an exported sub-component, so those cases render the whole page.
// useRunStream is the page's only data source; mock it so a test can hand it a run
// directly (the real hook opens a websocket). useRunStream is used ONLY by RunView, so
// this mock does not touch the sub-component tests above.
vi.mock("../lib/useRunStream", () => ({ useRunStream: vi.fn() }));
// PRD #3454: the shared maintenance state, defaulting to "no provider" (status null) so every
// existing case renders as before; the maintenance HealthFlag cases set a reason.
vi.mock("../lib/useMaintenance", () => ({
  useMaintenance: vi.fn(() => ({ status: null, reload: () => {} })),
}));
const mockUseRunStream = vi.mocked(useRunStream);

// Issue #1766: the vault_locked park body reads the VIEWER's vault state off useAuth (the
// same signal VaultLockedBanner reads). These renders mount no AuthProvider, so the hook is
// mocked; only the vault_locked cases below call it, and each sets the state it needs.
vi.mock("../auth/AuthContext", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../auth/AuthContext")>();
  return { ...actual, useAuth: vi.fn() };
});
const mockUseAuth = vi.mocked(useAuth);
function viewerVault(unlocked: boolean) {
  mockUseAuth.mockReturnValue({ vaultUnlocked: unlocked } as unknown as ReturnType<typeof useAuth>);
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

function agent(name: string): RepoAgent {
  return { name, description: `desc ${name}` };
}

function run(over: Partial<Run>): Run {
  return {
    harness_decision: null,
    id: "r1",
    repo_id: "repo1",
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    kind: "issue",
    issue_iid: 87,
    issue_title: "Add rate limiting",
    issue_description: "d",
    harness: "claude", // PRD #1429 M1: harness joined RunDTO.
    title: null,
    resume_of_run_id: null,
    status: "awaiting_approval",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    auto_approve_blocked_reasons: [],
    issue_input_reason: null,
    plan_cross_check_required: false,
    worker_id: "w1",
    branch: null,
    model: null,
    override_subagent_model: false,
    mr_iid: null,
    mr_state: null,
    failure_reason: null,
    stop_kind: null,
    stop_reason: null,
    health: "ok",
    health_reason: null,
    health_since: null,
    pipeline_ref: null,
    pipeline_web_url: null,
    fix_verdict: null,
    plan_md: "# Plan\n- step one",
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
    // PRD #122: a non-milestone run by default, so every existing case exercises the
    // null-fallback path (no checklist, no M badge, iteration badge unchanged).
    milestones: null,
    milestones_completed: null,
    milestones_in_progress: null,
    milestones_candidate: null,
    budget_max_iterations: null,
    budget_wall_seconds: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_select_reason: null,
    anthropic_headroom_pct: null,
    wait_on_limit: false,
    limit_resets_at: null,
    retry_not_before: null,
    limit_wait_count: 0,
    rate_limit_type: null,
    recovery_wait_cause: null,
    codex_account_action: null,
    codex_secret_id: null,
    codex_secret_label: null,
    codex_select_reason: null,
    recovery_retry_not_before: null,
    forge_park_count: 0,
    provider_park_count: 0,
    provider_park_streak_started_at: null,
    can_stop_at_provider_hold: false,
    forge_park_max: 0,
    claimed_at: null,
    started_at: null,
    finished_at: null,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

describe("RunView Full plan M1", () => {
  const finalParagraph = "Final verification preserves every acceptance criterion, including recovery after reconnect, the exact deployment sequence, and the operator handoff. This distinctive final paragraph belongs only to the full authoritative plan and must remain available after approval and completion.";
  const fullPlan = "# Authoritative execution plan\n\n" + "Detailed implementation steps. ".repeat(15) + "\n\n" + finalParagraph;
  const extra = mockApi as unknown as Record<string, unknown>;

  beforeEach(() => {
    extra.listWorkers = vi.fn().mockResolvedValue({ workers: [] });
    extra.listSecrets = vi.fn().mockResolvedValue({ secrets: [] });
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
  });
  afterEach(() => {
    delete extra.listWorkers;
    delete extra.listSecrets;
  });

  function stream(over: Partial<Run>, messages: RunMessage[] = []) {
    const controls = { submit: vi.fn(), refreshRun: vi.fn() };
    mockUseRunStream.mockReturnValue({
      run: run({ status: "running", plan_md: fullPlan, summary_plan: "A short implementation summary.", ...over }),
      messages, connected: true, error: "", inputs: [], canSteer: true, ...controls,
    } as unknown as ReturnType<typeof useRunStream>);
    return controls;
  }
  function page() {
    return <MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>;
  }
  function disclosure(title = "Full plan") {
    const summary = screen.getByText(title, { selector: "summary", exact: true });
    expect(summary.textContent).toBe(title);
    return summary.parentElement as HTMLDetailsElement;
  }
  async function toggle(details: HTMLDetailsElement, open: boolean) {
    await act(async () => {
      details.open = open;
      fireEvent(details, new Event("toggle"));
    });
  }

  it("retains the full plan after approval and completion behind a lazy native disclosure", async () => {
    stream({ status: "awaiting_approval" });
    const view = render(page());
    expect(await screen.findByRole("button", { name: /Approve plan/ })).toBeTruthy();
    expect(screen.queryByText("Full plan", { selector: "summary" })).toBeNull();
    expect(screen.getByText(finalParagraph)).toBeTruthy();
    for (const status of ["running", "completed"] as const) {
      stream({ status });
      view.rerender(page());
      const details = disclosure();
      expect(details.tagName).toBe("DETAILS");
      expect(details.open).toBe(false);
      expect(details.querySelector(".docs-prose")).toBeNull();
      expect(screen.queryByText(finalParagraph)).toBeNull();
      await toggle(details, true);
      expect(within(details).getByRole("heading", { name: "Authoritative execution plan" })).toBeTruthy();
      expect(within(details).getByText(finalParagraph).textContent).toBe(finalParagraph);
      expect(details.textContent).toContain("Detailed implementation steps. ".repeat(15).trim());
      await toggle(details, false);
      expect(details.querySelector(".docs-prose")).toBeNull();
      expect(screen.queryByText(finalParagraph)).toBeNull();
    }
  });
});

describe("RunView Full plan M1 edge cases", () => {
  const extra = mockApi as unknown as Record<string, unknown>;
  const authoritative = "# Full authoritative body\n\nThe final instruction is present.";
  let submit: ReturnType<typeof vi.fn>;
  let refreshRun: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    extra.listWorkers = vi.fn().mockResolvedValue({ workers: [] });
    extra.listSecrets = vi.fn().mockResolvedValue({ secrets: [] });
    extra.getRunMessages = vi.fn().mockResolvedValue({ messages: [] });
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    submit = vi.fn();
    refreshRun = vi.fn();
  });
  afterEach(() => {
    delete extra.listWorkers;
    delete extra.listSecrets;
    delete extra.getRunMessages;
  });
  function stream(over: Partial<Run> = {}, messages: RunMessage[] = []) {
    mockUseRunStream.mockReturnValue({
      run: run({ status: "completed", plan_source: "agent", plan_md: authoritative, ...over }),
      messages, connected: true, error: "", inputs: [], canSteer: true, submit, refreshRun,
    } as unknown as ReturnType<typeof useRunStream>);
  }
  function page() {
    return <MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>;
  }
  function details(title = "Full plan") {
    return screen.getByText(title, { selector: "summary", exact: true }).parentElement as HTMLDetailsElement;
  }
  async function toggle(node: HTMLDetailsElement, open: boolean) {
    await act(async () => {
      node.open = open;
      fireEvent(node, new Event("toggle"));
    });
  }

  it.each(["running", "completed", "failed", "cancelled"] as const)("shows the authoritative plan on a %s reload with no messages", async (status) => {
    stream({ status });
    render(page());
    const node = details();
    expect(node.open).toBe(false);
    expect(node.querySelector(".docs-prose")).toBeNull();
    expect(screen.queryByText("Earlier submitted versions")).toBeNull();
    // Native summary activation opens the element; its toggle event mounts Markdown.
    fireEvent.click(node.querySelector("summary")!);
    await waitFor(() => expect(within(node).getByRole("heading", { name: "Full authoritative body" })).toBeTruthy());
    expect(node.open).toBe(true);
    expect(node.querySelector(".max-h-96.overflow-auto")).toBeTruthy();
  });

  it.each([null, "", " \n\t ", 42, false, {}, ["unexpected"]])("hides an invalid authoritative plan (%j) even with loaded plans", (plan_md) => {
    stream({ plan_md: plan_md as unknown as Run["plan_md"] }, [
      planMsg(1, "plan", { plan_md: "old body" }),
      planMsg(2, "plan", { plan_md: "latest body" }),
    ]);
    render(page());
    expect(screen.queryByText("Full plan", { selector: "summary" })).toBeNull();
    expect(screen.queryByText("Earlier submitted versions", { selector: "summary" })).toBeNull();
  });

  it("preserves leading Markdown indentation and trailing code whitespace", async () => {
    stream({ plan_md: "    indented code  \n" });
    render(page());
    const node = details();
    await toggle(node, true);
    expect(node.querySelector("pre code")?.textContent).toBe("indented code  \n");
  });

  it("resets both disclosures when the run id changes and on a fresh mount", async () => {
    const messages = [planMsg(1, "plan", { plan_md: "Earlier body" }), planMsg(2, "plan", { plan_md: authoritative })];
    stream({}, messages);
    const view = render(page());
    await toggle(details(), true);
    await toggle(details("Earlier submitted versions"), true);
    expect(screen.getByText("Earlier body")).toBeTruthy();
    stream({ id: "r2" }, messages);
    view.rerender(page());
    expect(details().open).toBe(false);
    expect(details().querySelector(".docs-prose")).toBeNull();
    await toggle(details(), true);
    expect(details("Earlier submitted versions").open).toBe(false);
    view.unmount();
    render(page());
    expect(details().open).toBe(false);
  });

  it("sorts a copy of partial loaded history, keeps duplicates, and excludes the newest plan before validation", async () => {
    const messages = [
      planMsg(80, "plan", { plan_md: "Later loaded body" }),
      planMsg(20, "plan", { plan_md: "Duplicate loaded body" }),
      planMsg(100, "plan", null),
      planMsg(30, "plan", { plan_md: "Duplicate loaded body" }),
      planMsg(15, "plan", null),
      planMsg(16, "plan", 12),
      planMsg(17, "plan", "not an object"),
      planMsg(18, "plan", []),
      planMsg(40, "plan", { plan_md: {} }),
      planMsg(41, "plan", { plan_md: ["bad"] }),
      planMsg(42, "plan", { plan_md: " \n " }),
      planMsg(90, "assistant", { plan_md: "Not a submitted plan" }),
    ];
    const original = [...messages];
    stream({}, messages);
    render(page());
    await toggle(details(), true);
    const history = details("Earlier submitted versions");
    expect(history.open).toBe(false);
    expect(history.querySelector(".docs-prose")).toBeNull();
    expect(screen.queryByText("Later loaded body")).toBeNull();
    await toggle(history, true);
    expect(Array.from(history.querySelectorAll(".docs-prose")).map((node) => node.textContent)).toEqual([
      "Duplicate loaded body", "Duplicate loaded body", "Later loaded body",
    ]);
    expect(history.textContent).not.toMatch(/Plan v\d|complete history|Not a submitted plan/);
    expect(messages).toEqual(original);
    await toggle(history, false);
    expect(history.querySelector(".docs-prose")).toBeNull();
  });

  it("does not relabel a lone loaded plan as an earlier version", async () => {
    stream({}, [planMsg(500, "plan", { plan_md: "Lone loaded submission" })]);
    render(page());
    await toggle(details(), true);
    expect(screen.queryByText("Earlier submitted versions", { selector: "summary" })).toBeNull();
    expect(screen.queryByText("Lone loaded submission")).toBeNull();
  });

  it("keeps the seeded surface without a second full-plan section", () => {
    stream({ plan_source: "seeded" });
    render(page());
    expect(screen.getByText("Seeded plan", { selector: "summary", exact: false })).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Full authoritative body" })).toBeTruthy();
    expect(screen.queryByText("Full plan", { selector: "summary" })).toBeNull();
  });

  it("retains the gate actions, revision, and history without a second full-plan section", async () => {
    stream({ status: "awaiting_approval", gate_revision: 2 }, [
      planMsg(1, "plan", { plan_md: "First gate body" }),
      planMsg(2, "plan_feedback", { feedback: "Please revise" }),
      planMsg(3, "plan", { plan_md: authoritative }),
    ]);
    const view = render(page());
    expect(await screen.findByRole("button", { name: /Approve plan/ })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Request changes" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Reject" })).toBeTruthy();
    expect(view.container.textContent).toContain("revision 1 of 3");
    expect(screen.getByText("Plan v1 · superseded", { selector: "summary" })).toBeTruthy();
    expect(screen.queryByText("Full plan", { selector: "summary" })).toBeNull();
    expect(screen.queryByText("Earlier submitted versions", { selector: "summary" })).toBeNull();
  });

  it("makes no API, stream write, or refresh calls when either disclosure is toggled", async () => {
    stream({}, [planMsg(1, "plan", { plan_md: "Earlier body" }), planMsg(2, "plan", { plan_md: authoritative })]);
    render(page());
    await act(async () => {});
    const apiCounts = () => Object.entries(mockApi).filter(([, value]) => vi.isMockFunction(value))
      .map(([name, value]) => [name, vi.mocked(value as ReturnType<typeof vi.fn>).mock.calls.length]);
    const before = apiCounts();
    await toggle(details(), true);
    await toggle(details("Earlier submitted versions"), true);
    expect(screen.getByText("Earlier body")).toBeTruthy();
    await toggle(details("Earlier submitted versions"), false);
    await toggle(details(), false);
    expect(apiCounts()).toEqual(before);
    expect(mockApi.getRunMessages).not.toHaveBeenCalled();
    expect(submit).not.toHaveBeenCalled();
    expect(refreshRun).not.toHaveBeenCalled();
  });
});

describe("RunView issue-input creation history", () => {
  const extra = mockApi as unknown as Record<string, unknown>;
  const disabledCopy = "Scheduled automatic approval was disabled.";
  const missingCopy = "Required repo access was missing for some issue input.";
  const unknownCopy = "Repo access couldn't be checked for some issue input.";

  beforeEach(() => {
    extra.listWorkers = vi.fn().mockResolvedValue({ workers: [] });
    extra.listSecrets = vi.fn().mockResolvedValue({ secrets: [] });
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
  });
  afterEach(() => {
    delete extra.listWorkers;
    delete extra.listSecrets;
  });

  function stream(over: Partial<Run>, submit = vi.fn().mockResolvedValue(undefined), canSteer = true) {
    mockUseRunStream.mockReturnValue({
      run: run({ trigger_source: "schedule", gate_revision: 2, ...over }),
      messages: [],
      connected: true,
      error: "",
      submit,
      refreshRun: vi.fn(),
      inputs: [],
      canSteer,
    } as unknown as ReturnType<typeof useRunStream>);
    return submit;
  }
  function page() {
    return <MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>;
  }

  it.each([
    ["author_not_eligible", missingCopy],
    ["permission_unknown", unknownCopy],
  ])("explains %s with fixed copy", (reason, copy) => {
    stream({ auto_approve_blocked_reasons: [reason] });
    render(page());
    expect(screen.getByText(disabledCopy)).toBeTruthy();
    expect(screen.getByText(copy)).toBeTruthy();
    expect(screen.queryByText(reason)).toBeNull();
  });

  it("shows both recorded reasons", () => {
    stream({ auto_approve_blocked_reasons: ["author_not_eligible", "permission_unknown"] });
    render(page());
    expect(screen.getByText(missingCopy)).toBeTruthy();
    expect(screen.getByText(unknownCopy)).toBeTruthy();
  });

  it.each([
    ["empty", [], null],
    ["omitted", undefined, undefined],
  ] as const)("adds no notice for %s fields", (_name, reasons, issueReason) => {
    stream({ auto_approve_blocked_reasons: reasons ? [...reasons] : undefined, issue_input_reason: issueReason });
    render(page());
    expect(screen.queryByText(disabledCopy)).toBeNull();
    expect(screen.queryByRole("region", { name: "Issue input at run creation" })).toBeNull();
    expect(screen.getByRole("button", { name: /Approve plan/ })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Request changes" })).toBeTruthy();
  });

  it.each([
    ["author_not_eligible", "At run creation, the issue author's repo access was below the required threshold."],
    ["permission_unknown", "At run creation, the issue author's repo access couldn't be checked."],
  ])("uses the dedicated issue-input reason %s without an auto-approval block", (reason, copy) => {
    stream({ trigger_source: "manual", issue_input_reason: reason });
    render(page());
    expect(screen.getByText(copy)).toBeTruthy();
    expect(screen.queryByText(disabledCopy)).toBeNull();
  });

  it("keeps the creation history from queued through the gate and after approval", () => {
    const history = {
      auto_approve_blocked_reasons: ["author_not_eligible", "permission_unknown"],
      issue_input_reason: "permission_unknown",
    };
    stream({ ...history, status: "queued", plan_md: null });
    const view = render(page());
    expect(screen.getByText(disabledCopy)).toBeTruthy();
    for (const status of ["awaiting_approval", "running", "completed"] as const) {
      stream({ ...history, status });
      view.rerender(page());
      expect(screen.getByText(disabledCopy)).toBeTruthy();
      expect(screen.getByText(missingCopy)).toBeTruthy();
      expect(screen.getByText(unknownCopy)).toBeTruthy();
      expect(screen.getByText("At run creation, the issue author's repo access couldn't be checked.")).toBeTruthy();
    }
  });

  it("renders future reasons generically without exposing raw codes", () => {
    stream({ auto_approve_blocked_reasons: ["future-private-code"], issue_input_reason: "future-input-code" });
    const view = render(page());
    expect(screen.getByText(disabledCopy)).toBeTruthy();
    expect(screen.getByText("Some issue input could not be verified for automatic approval.")).toBeTruthy();
    expect(screen.getByText("At run creation, the issue author's repo access could not be verified.")).toBeTruthy();
    expect(view.container.innerHTML).not.toContain("future-private-code");
    expect(view.container.innerHTML).not.toContain("future-input-code");
  });

  it("preserves manual approval with recorded reasons", async () => {
    const submit = stream({ auto_approve_blocked_reasons: ["author_not_eligible", "permission_unknown"] });
    render(page());
    await act(async () => fireEvent.click(await screen.findByRole("button", { name: /Approve plan/ })));
    await waitFor(() => expect(submit).toHaveBeenCalledTimes(1));
    expect(submit.mock.calls[0][0]).toBe("approve_plan");
    expect(submit.mock.calls[0][5]).toBe(2);
  });

  it("preserves manual revision with recorded reasons", async () => {
    const submit = stream({ auto_approve_blocked_reasons: ["permission_unknown"], issue_input_reason: "permission_unknown" });
    render(page());
    fireEvent.click(await screen.findByRole("button", { name: "Request changes" }));
    fireEvent.change(screen.getByPlaceholderText(/sent to the planning session/), { target: { value: "Split the work" } });
    await act(async () => fireEvent.click(screen.getByRole("button", { name: /Send & revise/ })));
    await waitFor(() => expect(submit).toHaveBeenCalledWith("revise_plan", "Split the work", undefined, undefined, undefined, 2));
  });

  it("keeps approval controls unavailable to a viewer who cannot steer", () => {
    stream({ auto_approve_blocked_reasons: ["permission_unknown"] }, undefined, false);
    render(page());
    expect(screen.getByText(disabledCopy)).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Approve plan/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Request changes" })).toBeNull();
  });
});

describe("PlanPanel agent picker (PRD #37 M4)", () => {
  it("State A: repo detected → approve button labels the repo-agent default", async () => {
    const onApprove = vi.fn();
    render(
      <PlanPanel
        run={run({
          repo_agents: [agent("coder"), agent("reviewer")],
          own_agents: [agent("coder")],
        })}
        busy={false}
        onApprove={onApprove}
        onReject={() => {}}
      />,
    );
    // The button label reflects the default repo selection.
    const approve = await screen.findByRole("button", {
      name: /Approve plan · 2 repo agents/,
    });
    fireEvent.click(approve);
    expect(onApprove).toHaveBeenCalledWith({ source: "repo", exclusions: [] });
  });

  it("excluding a repo agent updates the approve label and the submitted selection", async () => {
    const onApprove = vi.fn();
    render(
      <PlanPanel
        run={run({
          repo_agents: [agent("coder"), agent("reviewer"), agent("tester")],
        })}
        busy={false}
        onApprove={onApprove}
        onReject={() => {}}
      />,
    );
    await screen.findByRole("button", { name: /Approve plan · 3 repo agents/ });
    fireEvent.click(screen.getByRole("button", { name: /^●?\s*tester/i }));
    const approve = screen.getByRole("button", {
      name: /Approve plan · 2 repo agents/,
    });
    fireEvent.click(approve);
    expect(onApprove).toHaveBeenCalledWith({
      source: "repo",
      exclusions: ["tester"],
    });
  });

  it("State B: no repo agents → own templates from run.own_agents (lead already stripped server-side)", async () => {
    const onApprove = vi.fn();
    render(
      <PlanPanel
        run={run({
          repo_agents: [],
          own_agents: [agent("coder"), agent("reviewer")],
        })}
        busy={false}
        onApprove={onApprove}
        onReject={() => {}}
      />,
    );
    // Own is default: label counts the 2 own agents the server delivered.
    await screen.findByRole("button", {
      name: /Approve plan · 2 of your templates/,
    });
    // The own chips are the two the run carries — the lead never appears (the server
    // strips it before own_agents), and there was no global fetch.
    expect(screen.getByRole("button", { name: /^●?\s*coder/i })).toBeTruthy();
    expect(
      screen.getByRole("button", { name: /^●?\s*reviewer/i }),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: /^●?\s*lead/i })).toBeNull();
    fireEvent.click(
      screen.getByRole("button", {
        name: /Approve plan · 2 of your templates/,
      }),
    );
    expect(onApprove).toHaveBeenCalledWith({ source: "own", exclusions: [] });
    // M4-fix: the picker must NOT reach for the global template list anymore.
    expect(mockApi.listAgentTemplates).not.toHaveBeenCalled();
  });

  it("empty own roster (lead-only owner) still approves as a lead-only run", async () => {
    const onApprove = vi.fn();
    render(
      <PlanPanel
        run={run({ repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={onApprove}
        onReject={() => {}}
      />,
    );
    // No selectable agents on either source → the button drops the count suffix.
    const approve = await screen.findByRole("button", {
      name: /^Approve plan$/,
    });
    fireEvent.click(approve);
    expect(onApprove).toHaveBeenCalledWith({ source: "own", exclusions: [] });
  });

  it("the plan markdown still renders", async () => {
    render(
      <PlanPanel
        run={run({ repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText("step one")).toBeTruthy();
  });
});

// PRD #84 M4 4d: the plan-gate readiness summary — the run's inferred requirements checked
// against its ASSIGNED worker's capabilities, plus the false-positive "run without it"
// override. Rendered inside the awaiting_approval PlanPanel, so these drive the panel
// directly with the workers prop (the whole page needs a live stream + a dozen mocks).
describe("PlanPanel readiness summary (PRD #84 M4 4d)", () => {
  // The readiness code reads only w.id + w.capabilities; a cast keeps the fixture terse
  // without filling the whole Worker shape (the test file already casts elsewhere).
  function worker(id: string, capabilities: string[]): Worker {
    return { id, capabilities } as unknown as Worker;
  }

  it("marks a required capability UNMET when the assigned worker lacks it, with remediation", async () => {
    render(
      <PlanPanel
        run={run({ worker_id: "w1", required_capabilities: ["docker"], repo_agents: [], own_agents: [] })}
        workers={[worker("w1", [])]}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText("Run requirements")).toBeTruthy();
    // The unmet badge is identified by its title (the warn-toned "does not advertise" copy).
    expect(screen.getByTitle(/does not advertise "docker"/)).toBeTruthy();
    // The remediation line names the missing cap and the escape hatch.
    expect(screen.getByText(/Provision or start a worker with/i)).toBeTruthy();
  });

  it("marks a required capability MET (ok-toned) and offers NO override when the worker advertises it", async () => {
    render(
      <PlanPanel
        run={run({ worker_id: "w1", required_capabilities: ["docker"], repo_agents: [], own_agents: [] })}
        workers={[worker("w1", ["docker"])]}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByTitle(/advertises "docker"/)).toBeTruthy();
    // Nothing unmet → no remediation, no override button.
    expect(screen.queryByText(/Provision or start a worker with/i)).toBeNull();
    expect(screen.queryByRole("button", { name: /Run without/i })).toBeNull();
  });

  it("marks docker MET via the docker_enabled fold even when capabilities[] omits it", async () => {
    // A provision-time docker worker whose self-report has not landed: docker=true but
    // capabilities=[]. The server folds docker_enabled into effective caps, so the panel must
    // too — otherwise it shows a false UNMET for a plan the approve gate accepts (no 409).
    const w = { id: "w1", capabilities: [], docker: true } as unknown as Worker;
    render(
      <PlanPanel
        run={run({ worker_id: "w1", required_capabilities: ["docker"], repo_agents: [], own_agents: [] })}
        workers={[w]}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByTitle(/advertises "docker"/)).toBeTruthy();
    expect(screen.queryByTitle(/does not advertise "docker"/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Run without/i })).toBeNull();
  });

  it("renders required_tools ('will be provisioned') and the size_class label", async () => {
    render(
      <PlanPanel
        run={run({
          worker_id: "w1",
          required_capabilities: [],
          required_tools: ["node", "go"],
          size_class: "m",
          repo_agents: [],
          own_agents: [],
        })}
        workers={[worker("w1", [])]}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText("Run requirements")).toBeTruthy();
    expect(screen.getByText("node")).toBeTruthy();
    expect(screen.getByText("go")).toBeTruthy();
    expect(screen.getByText("will be provisioned")).toBeTruthy();
    expect(screen.getByText("size: m")).toBeTruthy();
    // Tools never block, so even with no capability check there is no override affordance.
    expect(screen.queryByRole("button", { name: /Run without/i })).toBeNull();
  });

  it("renders NO requirements block when nothing was inferred (all three empty)", async () => {
    render(
      <PlanPanel
        run={run({ required_capabilities: [], required_tools: [], size_class: "", repo_agents: [], own_agents: [] })}
        workers={[worker("w1", [])]}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    // Positive anchor first so the absence check is not vacuous.
    expect(await screen.findByText("step one")).toBeTruthy();
    expect(screen.queryByText("Run requirements")).toBeNull();
  });

  // Review fix: size_class alone must NOT open the panel. detectToolchain ALWAYS emits a
  // non-empty size_class (s/m/l), so with the old `sizeClass !== ""` term the panel rendered
  // for EVERY plan gate. size is advisory-only: with no capability and no tool the panel — and
  // the "size:" label with it — is suppressed entirely.
  it("does NOT render the panel when only size_class is set (no capability, no tool)", async () => {
    render(
      <PlanPanel
        run={run({ required_capabilities: [], required_tools: [], size_class: "l", repo_agents: [], own_agents: [] })}
        workers={[worker("w1", [])]}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    // Positive anchor first so the absence checks are not vacuous.
    expect(await screen.findByText("step one")).toBeTruthy();
    expect(screen.queryByText("Run requirements")).toBeNull();
    expect(screen.queryByText("size: l")).toBeNull();
  });

  it("the override button approves with overrideCapabilities=true (the false-positive correction)", async () => {
    const onApprove = vi.fn();
    render(
      <PlanPanel
        run={run({ worker_id: "w1", required_capabilities: ["docker"], repo_agents: [], own_agents: [] })}
        workers={[worker("w1", [])]}
        busy={false}
        onApprove={onApprove}
        onReject={() => {}}
      />,
    );
    const override = await screen.findByRole("button", { name: /Run without docker/i });
    fireEvent.click(override);
    // Default selection for a lead-only run (no repo/own agents) is source "own", no exclusions,
    // and the override flag rides as the second arg.
    expect(onApprove).toHaveBeenCalledWith({ source: "own", exclusions: [] }, true);
  });

  it("hides the override from a NON-OWNER (canSteer=false) even when a cap is unmet", async () => {
    render(
      <PlanPanel
        run={run({ worker_id: "w1", required_capabilities: ["docker"], repo_agents: [], own_agents: [] })}
        workers={[worker("w1", [])]}
        busy={false}
        canSteer={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    // The unmet state still renders (read-only), but the action does not.
    expect(await screen.findByTitle(/does not advertise "docker"/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Run without/i })).toBeNull();
  });
});

describe("PlanPanel — files changed during planning (PRD #212)", () => {
  it("renders the section and each porcelain line when the list is non-empty", async () => {
    render(
      <PlanPanel
        run={run({ plan_changed_files: [" M src/app.ts", "?? notes.md"], repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText("Files changed during planning")).toBeTruthy();
    // Each porcelain line is rendered verbatim, INCLUDING its leading XY status prefix
    // (" M " = modified-in-worktree, "?? " = untracked) — the renderer must not parse or
    // strip the status code. Assert on textContent, not getByText's string matcher, whose
    // default normalizer TRIMS the leading space and so cannot see it (the space is
    // meaningful; M1 preserves it server-side too).
    expect(screen.getByText(/src\/app\.ts/).textContent).toBe(" M src/app.ts");
    expect(screen.getByText(/notes\.md/).textContent).toBe("?? notes.md");
  });

  it("renders a synthetic '… (+K more)' truncation marker verbatim (Decision 5)", async () => {
    // The server caps the list and appends a NON-porcelain marker line that has no XY
    // status code. A renderer that keyed on the status code would choke on it; this locks
    // that lines are printed verbatim, not parsed.
    render(
      <PlanPanel
        run={run({ plan_changed_files: [" M src/app.ts", "… (+42 more)"], repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText("Files changed during planning")).toBeTruthy();
    expect(screen.getByText("… (+42 more)")).toBeTruthy();
  });

  it("renders NOTHING when the list is empty", async () => {
    render(
      <PlanPanel
        run={run({ plan_changed_files: [], repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    // The plan body still renders, so the panel mounted; the section must not.
    expect(await screen.findByText(/step one/)).toBeTruthy();
    expect(screen.queryByText("Files changed during planning")).toBeNull();
  });

  it("renders NOTHING when the field is absent (a pre-#212 run)", async () => {
    // The default run() fixture omits plan_changed_files entirely.
    render(
      <PlanPanel
        run={run({ repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText(/step one/)).toBeTruthy();
    expect(screen.queryByText("Files changed during planning")).toBeNull();
  });

  it("sanitizes untrusted paths for display (strips a U+202E RTL override)", async () => {
    // Written as a \u escape, never a raw byte: a raw format rune trips the lint ratchet
    // AND would reorder this source line as a human reads it. The escape still produces
    // the real U+202E rune at runtime, so this exercises stripUnsafeChars for real — a
    // vacuous form (a literal "&#x202E;" string) would strip nothing. Matches the
    // safeText.test.ts / existing RunView #124 convention.
    const RLO = "\u202E"; // RIGHT-TO-LEFT OVERRIDE
    render(
      <PlanPanel
        run={run({ plan_changed_files: [` M src/a${RLO}b.ts`], repo_agents: [], own_agents: [] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    const heading = await screen.findByText("Files changed during planning");
    const container = heading.parentElement as HTMLElement;
    // stripUnsafeChars ran: the rendered text keeps the path but drops the raw override rune.
    expect(container.textContent).toContain("src/ab.ts");
    expect(container.textContent).not.toContain(RLO);
  });
});

// PRD #362 M4: the run-summary cards (intent / proposed-approved plan / deltas) and their
// per-run collapse. Rendered directly (RunView needs a live stream + a dozen mocks); a
// Map-backed localStorage stub backs the collapse pref, since this jsdom build ships none.
describe("RunSummary (PRD #362 M4)", () => {
  function makeStorage(): Storage {
    const m = new Map<string, string>();
    return {
      getItem: (k: string) => (m.has(k) ? m.get(k)! : null),
      setItem: (k: string, v: string) => void m.set(k, String(v)),
      removeItem: (k: string) => void m.delete(k),
      clear: () => m.clear(),
      key: (i: number) => [...m.keys()][i] ?? null,
      get length() {
        return m.size;
      },
    } as Storage;
  }
  beforeEach(() => {
    Object.defineProperty(window, "localStorage", { configurable: true, value: makeStorage() });
  });

  it("renders nothing when the run carries no summary (issue-title header stands)", () => {
    const { container } = render(<RunSummary run={run({})} />);
    expect(container.innerHTML).toBe("");
  });

  it("shows the intent card when summary_intent is present", () => {
    render(<RunSummary run={run({ status: "running", summary_intent: "Add a token-bucket rate limiter to the API." })} />);
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    expect(screen.getByText("What this run will implement")).toBeTruthy();
    expect(screen.getByText("Add a token-bucket rate limiter to the API.")).toBeTruthy();
  });

  it("labels the plan 'Proposed plan' while awaiting_approval", () => {
    render(
      <RunSummary
        run={run({ status: "awaiting_approval", summary_plan: "Introduce middleware and a store.", summary_deltas: [] })}
      />,
    );
    expect(screen.getByText("Proposed plan")).toBeTruthy();
    expect(screen.queryByText("Approved plan")).toBeNull();
  });

  it("labels the plan 'Approved plan' once past the gate (e.g. running/completed)", () => {
    render(<RunSummary run={run({ status: "running", summary_plan: "Introduce middleware and a store." })} />);
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    expect(screen.getByText("Approved plan")).toBeTruthy();
    expect(screen.queryByText("Proposed plan")).toBeNull();
  });

  it("renders deltas tagged by kind", () => {
    render(
      <RunSummary
        run={run({
          status: "awaiting_approval",
          summary_plan: "A plan.",
          summary_deltas: [
            { kind: "added", text: "Add a metrics endpoint." },
            { kind: "changed", text: "Use Redis instead of in-memory." },
            { kind: "dropped", text: "Skip the admin dashboard." },
          ],
        })}
      />,
    );
    expect(screen.getByText("added")).toBeTruthy();
    expect(screen.getByText("changed")).toBeTruthy();
    expect(screen.getByText("dropped")).toBeTruthy();
    expect(screen.getByText("Add a metrics endpoint.")).toBeTruthy();
    expect(screen.getByText("Use Redis instead of in-memory.")).toBeTruthy();
    expect(screen.getByText("Skip the admin dashboard.")).toBeTruthy();
  });

  it("shows the no-deviations line for an empty deltas array", () => {
    render(<RunSummary run={run({ status: "awaiting_approval", summary_plan: "A plan.", summary_deltas: [] })} />);
    expect(screen.getByText("No deviations — the plan matches the original ask")).toBeTruthy();
  });

  it("shows the no-deviations line for null deltas", () => {
    render(<RunSummary run={run({ status: "running", summary_plan: "A plan.", summary_deltas: null })} />);
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    expect(screen.getByText("No deviations — the plan matches the original ask")).toBeTruthy();
  });

  it("tolerates a non-array summary_deltas without crashing (renders no-deviations)", () => {
    // Server coerces malformed jsonb to null (M1); this is the defensive second line for a
    // value that somehow reaches the renderer as a non-array.
    const bad = { kind: "added", text: "not a list" } as unknown as Run["summary_deltas"];
    render(<RunSummary run={run({ status: "running", summary_plan: "A plan.", summary_deltas: bad })} />);
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    expect(screen.getByText("No deviations — the plan matches the original ask")).toBeTruthy();
  });

  it("renders intent markdown as elements while keeping raw HTML inert and stripping bidi (issue #423)", () => {
    // Intent/plan now render through the shared hardened <Markdown> (issue #423, revising the
    // "rendered as text (web)" clause of Decision 10): markdown syntax becomes real elements,
    // but raw HTML stays INERT text (the pipeline carries NO rehype-raw) and bidi/format chars
    // are still stripped BEFORE the parse. RLO is written as an escape sequence, never a raw byte.
    const RLO = String.fromCodePoint(0x202e);
    const { container } = render(
      <RunSummary
        run={run({ status: "running", summary_intent: `Call \`fireSweep\` with **max_issues** <script>alert(1)</script> ${RLO}rate limiting` })}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    // Markdown parsed to real elements.
    expect(container.querySelector("code")?.textContent).toBe("fireSweep");
    expect(container.querySelector("strong")?.textContent).toBe("max_issues");
    // Raw HTML did NOT become a live node (no rehype-raw)…
    expect(container.querySelector("script")).toBeNull();
    // …but survives as inert text on the page.
    expect(container.textContent ?? "").toContain("<script>alert(1)</script>");
    // Bidi/format characters are still stripped.
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
  });

  it("collapses on toggle and remembers the choice per run across a remount", () => {
    const r = run({
      id: "run-collapse", status: "running", summary_intent: "Some intent.", summary_plan: "Body plan.",
      summary_deltas: [{ kind: "added", text: "Body delta." }],
    });
    const { unmount } = render(<RunSummary run={r} />);
    expect(screen.getByText("Some intent.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    expect(screen.getByText("What this run will implement")).toBeTruthy();
    expect(screen.getByText("Some intent.")).toBeTruthy();
    expect(screen.getByText("Body plan.")).toBeTruthy();
    expect(screen.getByText("Body delta.")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Collapse" }));
    expect(screen.getByText("Some intent.")).toBeTruthy(); // Plain intent excerpt remains.
    expect(screen.queryByText("What this run will implement")).toBeNull();
    expect(screen.queryByText("Body plan.")).toBeNull();
    expect(screen.queryByText("Body delta.")).toBeNull();
    unmount();
    // The saved choice overrides even the gate default (expanded), proving persistence.
    render(<RunSummary run={{ ...r, status: "awaiting_approval" }} />);
    expect(screen.getByText("Some intent.")).toBeTruthy();
    expect(screen.queryByText("What this run will implement")).toBeNull();
    expect(screen.queryByText("Body plan.")).toBeNull();
    expect(screen.queryByText("Body delta.")).toBeNull();
    expect(screen.getByRole("button", { name: "Expand" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Expand" }));
    expect(screen.getByText("What this run will implement")).toBeTruthy();
    expect(screen.getByText("Some intent.")).toBeTruthy();
    expect(screen.getByText("Body plan.")).toBeTruthy();
    expect(screen.getByText("Body delta.")).toBeTruthy();
  });
});

// PRD #209 M5. A seeded run supplies its plan at create time and never enters
// awaiting_approval, so PlanPanel (the approval UI) never renders for it and run.plan_md
// would be unreachable on the run page. SeededPlanPanel is the read-only surface that
// makes it reachable in any state. It must NOT carry the gate's actions — an Approve/Reject
// on a run that has no approval gate would be a lie — which is what keeps the
// awaiting_approval PlanPanel the ONLY approval surface (Success Criterion 2).
describe("SeededPlanPanel (PRD #209 M5)", () => {
  it("renders the seeded plan body in a read-only collapsible", () => {
    const { container } = render(
      <SeededPlanPanel run={run({ status: "running", plan_md: "# Plan\n- seeded step" })} />,
    );
    // The plan markdown reaches the page…
    expect(screen.getByText("seeded step")).toBeTruthy();
    // …inside a native <details> collapsible whose summary names it "Seeded plan".
    expect(container.querySelector("details")).toBeTruthy();
    expect(container.querySelector("summary")?.textContent).toContain("Seeded plan");
  });

  it("carries NONE of the gate's actions — it is not the approval UI", () => {
    render(<SeededPlanPanel run={run({ status: "running", plan_md: "# Plan\n- seeded step" })} />);
    // Positive anchor first, so the absence checks below are not vacuous: a component that
    // rendered nothing would fail here.
    expect(screen.getByText("seeded step")).toBeTruthy();
    // No approve/reject/revise controls. These strings DO render on the awaiting_approval
    // PlanPanel (asserted in the PlanPanel block above), so a regression that copied the
    // gate's actions onto this surface would redden these lines — they are not vacuous.
    expect(screen.queryByRole("button", { name: /Approve plan/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /^Reject$/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /Request changes/i })).toBeNull();
  });

  it("renders nothing when the run carries no plan body", () => {
    const { container } = render(
      <SeededPlanPanel run={run({ status: "running", plan_md: null })} />,
    );
    expect(container.textContent).toBe("");
  });
});

describe("AgentRosterSummary (read-only, post-approval)", () => {
  it("a repo-source run states the internal review was repo-authored, inertly", () => {
    const { container } = render(
      <AgentRosterSummary
        run={run({
          status: "running",
          agent_source: "repo",
          agent_exclusions: ["tester"],
          repo_agents: [
            { name: "coder", description: "See http://evil.example — click" },
            { name: "reviewer", description: "rev" },
            { name: "tester", description: "t" },
          ],
        })}
      />,
    );
    expect(screen.getByText(/repository's own agents/i)).toBeTruthy();
    // Included = roster minus exclusions; the excluded one is listed separately.
    expect(screen.getByText("coder")).toBeTruthy();
    expect(screen.getByText("reviewer")).toBeTruthy();
    expect(screen.getByText(/Excluded: tester/)).toBeTruthy();
    // No linkification of any repo-supplied text.
    expect(container.querySelector("a")).toBeNull();
  });

  it("an own-source run says so and lists the actual own agent names (M4-fix)", () => {
    render(
      <AgentRosterSummary
        run={run({
          status: "completed",
          agent_source: "own",
          agent_exclusions: ["reviewer"],
          own_agents: [agent("coder"), agent("reviewer"), agent("tester")],
        })}
      />,
    );
    expect(screen.getByText(/your uzi agent templates/i)).toBeTruthy();
    expect(screen.queryByText(/repository's own agents/i)).toBeNull();
    // Own names now render (they were carried on the run row); the excluded one is
    // pulled out into the "Excluded" line.
    expect(screen.getByText("coder")).toBeTruthy();
    expect(screen.getByText("tester")).toBeTruthy();
    expect(screen.getByText(/Excluded: reviewer/)).toBeTruthy();
  });

  // PRD #209 M5. A seeded run carries agent_source="repo" from creation but has no
  // repo_agents until the worker's post-checkout report. The card used to render the
  // definitive "internal review was performed by repo-authored agents" claim over an
  // EMPTY chip list — asserting a roster it does not have. The pending state states the
  // source without the roster claim.
  it("a seeded repo-source run with no roster yet shows a pending state, not an asserted empty roster (PRD #209 M5)", () => {
    render(
      <AgentRosterSummary
        run={run({
          status: "running",
          plan_source: "seeded",
          agent_source: "repo",
          repo_agents: null,
        })}
      />,
    );
    // Positive: the pending copy names the source (repo agents) and explains the gap.
    expect(screen.getByText(/roster appears here once the worker checks out/i)).toBeTruthy();
    // Not yet reported, so neither folder is claimed: both are named.
    expect(screen.getByText(".claude/agents/")).toBeTruthy();
    expect(screen.getByText(".codex/agents/")).toBeTruthy();
    // Non-vacuous negative: the past-tense "internal review was performed by" claim —
    // the misleading assertion this fix removes — must NOT render here. It CAN render
    // (the adjacent "repo-source run" test above asserts it does for a populated roster),
    // so reverting the fix reddens this line. Measured: with the fix reverted this run
    // renders "its internal review was performed by repo-authored agents" and this fails.
    expect(screen.queryByText(/internal review was performed by/i)).toBeNull();
    // The past-tense "used the repository's own agents" wording is likewise gone.
    expect(screen.queryByText(/used the repository's own agents/i)).toBeNull();
    // And no chip is rendered claiming a specific agent.
    expect(screen.queryByText(/^●?\s*coder/i)).toBeNull();
  });
});

describe("AgentRosterSummary — roster revision (issue #3913)", () => {
  it("shows the default-branch revision the repo agents were read at", () => {
    const commit = "0123456789abcdef0123456789abcdef01234567";
    render(
      <AgentRosterSummary
        run={run({
          status: "running",
          agent_source: "repo",
          repo_agents: [{ name: "reviewer", description: "rev" }],
          repo_agent_source_commit: commit,
        })}
      />,
    );
    expect(screen.getByText(/read at default-branch revision/i)).toBeTruthy();
    expect(screen.getByText("0123456789ab").getAttribute("title")).toBe(commit);
  });

  it("shows no revision line when none was recorded", () => {
    render(<AgentRosterSummary run={run({ status: "running", agent_source: "repo", repo_agents: [] })} />);
    expect(screen.getByText(/This run used the repository's own agents/i)).toBeTruthy();
    expect(screen.queryByText(/read at default-branch revision/i)).toBeNull();
  });
});

describe("AgentRosterSummary — requested agent source (PRD #3914)", () => {
  it.each([
    ["own", "own", "own", "repo_default", "Planned with: my templates (repo default) · Implemented with: my templates (as requested)"],
    ["repo", "repo", "own", "explicit", "Planned with: repo agents (this run) · Implemented with: my templates (changed at approval)"],
    ["repo", "repo", "repo", "repo_default", "Planned with: repo agents (repo default) · Implemented with: repo agents (as requested)"],
    ["repo", "own", "own", "repo_default", "Requested: repo agents (repo default) · Planned with: my templates · Implemented with: my templates (changed at approval)"],
    ["repo", null, "repo", "explicit", "Requested: repo agents (this run) · Planned with: — · Implemented with: repo agents (as requested)"],
  ] as const)("requested %s, planned %s, implemented %s (%s)", (requested, planned, implemented, basis, line) => {
    render(
      <AgentRosterSummary
        run={run({
          status: "running",
          agent_source: implemented,
          agent_source_requested: requested,
          agent_source_requested_basis: basis,
          plan_agent_source: planned,
          own_agents: [agent("coder")],
          repo_agents: [{ name: "site-plan-check", description: "d" }],
        })}
      />,
    );
    expect(screen.getByText(line)).toBeTruthy();
  });

  it("an unset run shows no requested line", () => {
    render(<AgentRosterSummary run={run({ status: "running", agent_source: "repo", plan_agent_source: "own", repo_agents: [agent("coder")] })} />);
    expect(screen.queryByText(/Requested:/)).toBeNull();
    expect(screen.queryByText(/Planned with:/)).toBeNull();
    expect(screen.queryByText(/Implemented with:/)).toBeNull();
  });
});

describe("AgentRosterSummary — repo agent folder", () => {
  it("names .codex/agents/ for a repo-source run whose roster was read from it", () => {
    render(
      <AgentRosterSummary
        run={run({
          status: "completed",
          agent_source: "repo",
          repo_agents: [{ name: "coder", description: "Codes.", folder: ".codex/agents" }],
        })}
      />,
    );
    expect(screen.getByText(/used the repository's own agents/i)).toBeTruthy();
    expect(screen.getByText(".codex/agents/")).toBeTruthy();
    expect(screen.queryByText(".claude/agents/")).toBeNull();
  });

  it("names .claude/agents/ when the roster carries no folder", () => {
    render(
      <AgentRosterSummary
        run={run({
          status: "completed",
          agent_source: "repo",
          repo_agents: [{ name: "coder", description: "Codes." }],
        })}
      />,
    );
    expect(screen.getByText(/used the repository's own agents/i)).toBeTruthy();
    expect(screen.getByText(".claude/agents/")).toBeTruthy();
    expect(screen.queryByText(".codex/agents/")).toBeNull();
  });
});

// Issue #124 / item 7. The run page's own heading renders the forge issue title, and it
// was the one render site in this batch that no test reached — dropping its strip left the
// whole file green, which is why RunHeading is now extracted the way the panels beside it
// already are.
// Issue #124, the TEXT channel for the two fields 96ed275a fixed on the ATTRIBUTE channel.
// Both are asserted SEPARATELY and each is mutated on its own, because they render in
// DIFFERENT branches of RunView and no single fixture reaches both — a case planting a Cf in
// `failure_reason` passes with `health_reason` still raw, which is exactly the shape that let
// three earlier defects through. Each fixture gives its field a real non-empty value rather
// than relying on a default, since `RunView.test.tsx` setting both to `null` is why nothing
// caught these.
describe("RunFailureReason — the worker-supplied failure reason (#124, text channel)", () => {
  it("strips bidi/zero-width characters out of the rendered reason", () => {
    const { container } = render(
      <RunFailureReason
        run={run({ failure_reason: "the repo \u202Eapproved\u200B this" })}
      />,
    );
    // The rendered TEXT is the assertion — a `title` check here would be measuring what
    // 96ed275a already fixed, on a surface that carries no title at all.
    //
    // The POSITIVE assertion below is load-bearing, not belt-and-braces. Both renders sit
    // behind a truthiness guard, so a fixture that regressed to `null` would mount nothing
    // and leave `not.toMatch` matching an empty string — green, and proving nothing. Same
    // shape as this batch's first finding: `!fs.existsSync(...)` passing because the thing
    // it tested for was absent. Measured: nulling this fixture reds with
    // `expected '' to be 'the repo approved this'`.
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(container.textContent).toBe("the repo approved this");
  });

  it("renders nothing when there is no reason", () => {
    const { container } = render(
      <RunFailureReason run={run({ failure_reason: null })} />,
    );
    expect(container.textContent).toBe("");
  });
});

// Issue #525: the operator's free-text cancel reason. It rides the owner-scoped run DTO
// and is rendered in the stopped/failed hero beside failure_reason — the live-poller cancel
// path leaves failure_reason the generic "run cancelled", so this is the line that says WHY.
// Untrusted free text, same channel as failure_reason, so it must go through stripUnsafeChars.
describe("RunStopReason — the operator's cancel reason (#525, text channel)", () => {
  it.each(["ci_fix", "mr_rework"] as const)(
    "branch advance shows exact diagnostics on the neutral full RunView page for %s",
    async (kind) => {
      const stopReason = "superseded by a concurrent branch advance; further publication stopped. cause=remote_branch_advanced; superseding_tip=0123456789abcdef0123456789abcdef01234567";
      mockUseRunStream.mockReturnValue({
        run: {
          ...run({
            kind,
            status: "cancelled",
            stop_kind: "branch_moved",
            stop_reason: stopReason,
            failure_reason: null,
          }),
          fail_origin: null,
        },
        messages: [],
        connected: true,
        error: "",
        submit: vi.fn(),
        refreshRun: vi.fn(),
        inputs: [],
        canSteer: false,
      } as unknown as ReturnType<typeof useRunStream>);
      mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
      const { container } = render(
        <MemoryRouter initialEntries={["/runs/r1"]}>
          <RunView />
        </MemoryRouter>,
      );
      await screen.findByText("Add rate limiting");
      const reason = screen.getByText(`Reason: ${stopReason}`);
      expect(reason.textContent).toBe(`Reason: ${stopReason}`);
      expect(reason.classList.contains("text-muted")).toBe(true);
      const stopped = screen.getByText("Run stopped");
      expect(stopped.classList.contains("text-fg")).toBe(true);
      const hero = stopped.closest(".rounded-xl");
      expect(hero).not.toBeNull();
      expect(hero?.classList.contains("border-edge")).toBe(true);
      expect(hero?.classList.contains("bg-raised/50")).toBe(true);
      expect(hero?.classList.contains("border-danger/40")).toBe(false);
      expect(hero?.classList.contains("bg-danger/10")).toBe(false);
      const badge = screen.getByText("stopped");
      for (const neutralClass of ["border-neutral-border", "bg-neutral-surface", "text-neutral-fg"]) {
        expect(badge.classList.contains(neutralClass)).toBe(true);
      }
      expect(screen.queryByText("Run failed")).toBeNull();
      expect(container.querySelector('[class*="text-danger"], [class*="border-danger"], [class*="bg-danger"]')).toBeNull();
    },
  );

  it("renders the reason (bidi/zero-width stripped) for a stopped run that carries one", () => {
    const { container } = render(
      <RunStopReason
        run={run({
          status: "cancelled",
          stop_kind: "cancelled",
          stop_reason: "wrong \u202Ebranch\u200B, restarting",
        })}
      />,
    );
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(container.textContent).toBe("Reason: wrong branch, restarting");
  });

  it("renders nothing when there is no stop reason", () => {
    const { container } = render(
      <RunStopReason run={run({ status: "cancelled", stop_kind: "cancelled", stop_reason: null })} />,
    );
    expect(container.textContent).toBe("");
  });

  // The page-level wiring: <RunStopReason run={run} /> lives in the stopped/failed hero
  // panel (RunView.tsx, gated on terminal && status !== "completed"), which the direct
  // component tests above never reach — removing that page render would keep them green.
  // This renders the WHOLE RunView page for a cancelled run carrying bidi/zero-width runes
  // and asserts the sanitized "Reason: ..." line surfaces there, with the same Cf check.
  it("surfaces the sanitized cancel reason on the full RunView page for a cancelled run", async () => {
    mockUseRunStream.mockReturnValue({
      run: run({
        status: "cancelled",
        stop_kind: "cancelled",
        stop_reason: "wrong \u202Ebranch\u200B, restarting",
      }),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const { container } = render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    // Settle the page (the issue title renders in the heading).
    await screen.findByText("Add rate limiting");
    expect(container.textContent ?? "").toContain("Reason: wrong branch, restarting");
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
  });
});

it("HealthFlag renders manual attribution as escaped single-cell text", () => {
  const { container, rerender } = render(<HealthFlag run={run({
    status: "queued", health: "waiting_worker",
    health_reason: "waiting for workers cordoned (manual): Ada (uuid) 2026-10-21T12:00:00Z\n\t\u001b[31m<b>disk</b>\u001b[0m\u001b]0;hidden\u001b\\\u202e 🚀",
  })} />);
  expect(container.textContent).toContain(
    "waiting for workers cordoned (manual): Ada (uuid) 2026-10-21T12:00:00Z<b>disk</b> 🚀",
  );
  expect(container.textContent).not.toMatch(/[\p{Cc}\p{Cf}]/u);
  expect(container.querySelector("b")).toBeNull();
  rerender(<HealthFlag run={run({ status: "queued", health: "waiting_worker", health_reason: {} as string })} />);
  expect(container.textContent).not.toContain("[object Object]");
});

describe("HealthFlag — publication withheld (issue #4257)", () => {
  const reason = "checkpoint publication is withheld by a secret-scan restriction; new work stays on the worker until it is resolved";
  const hint = "an eligible finding reaches the lead at its next work-turn boundary, subject to the existing safety checks and the shared attempt cap; the done-point fallback remains subject to its safety checks and the same cap; `uzi run follow-up` can give the agent owner guidance";
  const withheld = { status: "running" as const, health: "publication_withheld" as const, health_reason: reason, health_since: "2026-11-14T09:10:00Z" };

  it("shows the label, reason and fixed hint, and nothing else", () => {
    const { container } = render(<HealthFlag run={run(withheld)} />);
    const pill = container.querySelector(".text-warn")!;
    expect(pill.textContent).toContain("⚠ publication withheld");
    expect(pill.textContent).toContain(` — ${reason}`);
    expect(container.querySelector("[data-health-hint]")!.textContent).toBe(hint);
    // Only the fixed strings render: no path, rule or SHA can arrive through this flag.
    const rest = (container.textContent ?? "").replace(reason, "").replace(hint, "")
      .replace(/stuck for (\d+h )?\d+[smh]/, "").replace(/publication withheld/g, "").replace(/[\s—·⚠]/g, "");
    expect(rest).toBe("");
  });
  it.each(["ok", "stalled", "looping", "slow", "approval_idle"] as const)("renders no hint for %s", (health) => {
    const { container } = render(<HealthFlag run={run({ status: "running", health, health_reason: null })} />);
    expect(container.querySelector("[data-health-hint]")).toBeNull();
    expect(container.textContent).not.toContain("follow-up");
  });
});

describe("HealthFlag — maintenance queue reason (PRD #3454)", () => {
  const held = { status: "queued" as const, queue_reason: "maintenance" as const, health: "waiting_worker" as const,
    health_since: "2026-10-25T12:00:00Z", health_reason: "waiting for a worker to pick up this run" };

  it("replaces the waiting-for-worker flag with the maintenance line", () => {
    const { container } = render(<HealthFlag run={run(held)} />);
    const pill = container.querySelector('[data-queue-reason="maintenance"]')!;
    expect(pill.textContent).toBe("waiting: uzi is in maintenance mode");
    expect(container.textContent).not.toContain("waiting for worker");
    expect(container.textContent).not.toContain("stuck for");
    expect(container.querySelector('[role="status"]')!.textContent).toBe("waiting: uzi is in maintenance mode");
  });

  it("appends the maintenance reason from the shared state", () => {
    vi.mocked(useMaintenance).mockReturnValue({
      status: { active: true, since: null, reason: "Node pool upgrade\u202e" },
      reload: () => {},
    });
    try {
      const { container } = render(<HealthFlag run={run(held)} />);
      expect(container.querySelector('[data-queue-reason="maintenance"]')!.textContent).toBe(
        "waiting: uzi is in maintenance mode (Node pool upgrade)",
      );
    } finally {
      vi.mocked(useMaintenance).mockReturnValue({ status: null, reload: () => {} });
    }
  });

  it("leaves a plain queued run's waiting-for-worker flag alone", () => {
    const { container } = render(<HealthFlag run={run({ ...held, queue_reason: null })} />);
    expect(container.querySelector('[data-queue-reason="maintenance"]')).toBeNull();
    expect(container.textContent).toContain("waiting for worker");
  });
});

describe("HealthFlag — the health reason (#124, text channel)", () => {
  it("strips bidi/zero-width characters out of the rendered reason", () => {
    const { container } = render(
      <HealthFlag
        run={run({
          status: "running",
          health: "stalled",
          health_reason: "no output for \u202E20m\u200B",
        })}
      />,
    );
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    // Sharper here than in the sibling case: the pill DOES mount without a reason (it
    // renders `⚠ stalled`), so `not.toMatch` passes on a null fixture and only this line
    // catches it. Measured: `expected '⚠ stalled' to contain 'no output for 20m'`.
    expect(container.textContent).toContain("no output for 20m");
  });
});

// PRD #1170: the near-timeout flag ("slow") counts DOWN to run.deadline_at (`· 1h 5m
// left`) instead of the since-flagged "stuck for Xm" every other flag keeps, falling
// back to "stuck for Xm" when deadline_at is absent (rollout skew). HealthFlag ticks off
// useNow(Date.now()), so these seed deadline_at / health_since relative to Date.now().
describe("HealthFlag — near timeout countdown (PRD #1170)", () => {
  it("a `slow` run with a future deadline_at shows the countdown, not since-flagged", () => {
    const { container } = render(
      <HealthFlag
        run={run({
          status: "running",
          health: "slow",
          // 42m in the past: a since-flagged fallback (which must NOT fire here) would read
          // a different, larger number than the 1h 5m countdown, so this can't mask it.
          health_since: new Date(Date.now() - 42 * 60_000).toISOString(),
          // 1h 5m ahead (+30s buffer so the countdown stays "1h 5m" across the render).
          deadline_at: new Date(Date.now() + 65 * 60_000 + 30_000).toISOString(),
        })}
      />,
    );
    const text = container.textContent ?? "";
    expect(text).toContain("near timeout");
    expect(text).toContain("1h 5m left");
    // The since-flagged "stuck for" clause must NOT appear for near timeout.
    expect(text).not.toContain("stuck for");
  });

  it("a `slow` run with NO deadline_at falls back to `· stuck for Xm` (rollout skew)", () => {
    const { container } = render(
      <HealthFlag
        run={run({
          status: "running",
          health: "slow",
          health_since: new Date(Date.now() - 5 * 60_000).toISOString(),
          // deadline_at absent — an older api pod that predates PRD #1170.
        })}
      />,
    );
    const text = container.textContent ?? "";
    expect(text).toContain("near timeout");
    expect(text).toContain("stuck for 5m");
    expect(text).not.toContain("left");
  });
});

// Issue #185: the live region must be ALWAYS MOUNTED and the visible pill must NOT be a
// live region. A region created in the same tick as its first message is silent (assistive
// tech announces CHANGES to a region that already existed — Board.tsx S5), so role="status"
// on the pill itself never announced the flag despite the comment claiming it did.
describe("HealthFlag live region (#185)", () => {
  it("keeps the sr-only status region mounted and EMPTY for a healthy run", () => {
    const { container } = render(<HealthFlag run={run({ status: "running", health: "ok" })} />);
    // No visible pill for a healthy run…
    const pill = [...container.querySelectorAll("span")].find((s) => (s.textContent ?? "").includes("⚠"));
    expect(pill).toBeUndefined();
    // …but the live region exists so a flag arriving later is an announced content change,
    // not a silent mount-with-first-message.
    const live = container.querySelector('span.sr-only[role="status"]') as HTMLElement;
    expect(live).toBeTruthy();
    expect(live.getAttribute("aria-live")).toBe("polite");
    expect(live.textContent).toBe("");
  });

  it("announces via the sr-only region, and the visible pill is NOT a live region", () => {
    const { container } = render(
      <HealthFlag run={run({ status: "running", health: "stalled", health_reason: "no output" })} />,
    );
    // The sr-only region carries the flag label — the thing a screen reader hears.
    const live = container.querySelector('span.sr-only[role="status"]') as HTMLElement;
    expect(live).toBeTruthy();
    expect(live.getAttribute("aria-live")).toBe("polite");
    expect(live.textContent?.trim()).not.toBe("");
    // The visible pill exists but carries NO role="status"/aria-live — that was the bug.
    const pill = [...container.querySelectorAll("span")].find((s) => (s.textContent ?? "").includes("⚠"))!;
    expect(pill).toBeTruthy();
    expect(pill.getAttribute("role")).toBeNull();
    expect(pill.hasAttribute("aria-live")).toBe(false);
    // Exactly ONE status region on the whole flag — the sr-only one.
    expect(container.querySelectorAll('[role="status"]').length).toBe(1);
  });
});

// Issue #124: `run.branch` is WORKER-supplied and ingest stores it as
// `stripNULParam(req.Branch)` — NUL only, no Cc/Cf. Extracted to be assertable at all;
// before that, dropping the strip left the whole file green.
describe("RunCompletedLine — the worker-supplied branch carries no format characters (#124)", () => {
  it("strips bidi/zero-width characters out of run.branch", () => {
    const { container } = render(
      <RunCompletedLine
        run={run({ branch: "agent/issue-\u202E7\u200B", mr_iid: null })}
        duration="2m"
      />,
    );
    // Anchored on the duration, which the mutation cannot move.
    expect(container.textContent).toContain("Ran for 2m");
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(screen.getByText("agent/issue-7")).toBeTruthy();
  });
});

describe("RunCompletedLine — report-only deliverable (issue #279)", () => {
  it("names the report-only deliverable and points to findings when report_md is present", () => {
    const { container } = render(
      <RunCompletedLine
        run={run({ report_only: true, branch: null, mr_iid: null, report_md: "All checks passed." })}
        duration="3m"
      />,
    );
    expect(container.textContent).toContain("Ran for 3m");
    expect(container.textContent).toContain("Report only — no merge request; findings below.");
  });

  it("does not promise findings below when report_md is empty (no dangling pointer)", () => {
    const { container } = render(
      <RunCompletedLine run={run({ report_only: true, branch: null, mr_iid: null })} duration="3m" />,
    );
    expect(container.textContent).toContain("Report only — no merge request.");
    expect(container.textContent).not.toContain("findings below");
  });

  it("suppresses the branch clause on a report-only run (mutually exclusive)", () => {
    // Defensive: a report_only completion pushes no branch, but the clause must not render a
    // contradictory "Branch … Report only" line even if a branch value somehow rode along.
    const { container } = render(
      <RunCompletedLine run={run({ report_only: true, branch: "agent/issue-9", mr_iid: null })} duration="3m" />,
    );
    expect(container.textContent).toContain("Report only — no merge request");
    expect(container.textContent).not.toContain("Branch");
  });

  it("does not name a report-only deliverable for a normal completion", () => {
    const { container } = render(
      <RunCompletedLine run={run({ branch: "agent/issue-87", mr_iid: 42 })} duration="3m" mrState="merged" />,
    );
    expect(container.textContent).not.toContain("Report only");
  });
});

describe("RunCompletedLine — the declared PRD-completion move (issue #150)", () => {
  it("names the path prd_done_path was set to on a completed run", () => {
    const { container } = render(
      <RunCompletedLine
        run={run({ branch: "agent/issue-72", mr_iid: 5, prd_done_path: "prds/done/72-x.md" })}
        duration="4m"
        mrState="opened"
      />,
    );
    expect(container.textContent).toContain("PRD moved to");
    expect(screen.getByText("prds/done/72-x.md")).toBeTruthy();
  });

  it("omits the PRD clause when prd_done_path is absent", () => {
    const { container } = render(
      <RunCompletedLine run={run({ branch: "agent/issue-72", mr_iid: 5 })} duration="4m" mrState="opened" />,
    );
    expect(container.textContent).toContain("Branch");
    expect(container.textContent).not.toContain("PRD moved to");
  });

  it("strips bidi/control characters out of a hostile prd_done_path", () => {
    const { container } = render(
      <RunCompletedLine
        run={run({ branch: "agent/issue-72", mr_iid: null, prd_done_path: "prds/done/‮72-x​.md" })}
        duration="4m"
      />,
    );
    expect(container.textContent).toContain("PRD moved to");
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(screen.getByText("prds/done/72-x.md")).toBeTruthy();
  });
});

// PRD #300 / PRD #3244: the lead chip (the schedule-frozen model, now rules 2 and 3 of the lead
// display) sits in the STATUS-INDEPENDENT header metadata row, not in the completed-hero line —
// a wrong/typo'd model must be visible on a FAILED or stopped run too (Risks / SC6). These render
// the whole page (useRunStream mocked) so the header chip is exercised where it actually lives.
describe("RunView header — the lead chip (PRD #3244 rules 2 and 3; PRD #300 schedule model)", () => {
  const FOOTER = "This is the lead agent; subagents with their own pin may differ.";
  const NO_ROWS = { applicable: true, claim_generation: 0, current: true, phases: [] };

  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  // Rule 2: queued with a schedule pin.
  it("shows the schedule-pinned model on a QUEUED run, labelled 'fixed by schedule'", async () => {
    const { container } = renderPage({ status: "queued", harness: "codex", model: "gpt-6-astra", lead_config: NO_ROWS });
    const chip = await screen.findByText("lead: gpt-6-astra · effort resolves at claim");
    expect(chip.getAttribute("title")).toBe(`gpt-6-astra: fixed by schedule\n${FOOTER}`);
    expect(chip.getAttribute("aria-label")).toContain("lead: gpt-6-astra · effort resolves at claim");
    expect(chip.getAttribute("aria-label")).toContain("gpt-6-astra: fixed by schedule");
    expect(chip.getAttribute("tabindex")).toBe("0");
    // The old completed-hero "Model <code>…</code>." clause is gone — no double render.
    expect(container.textContent).not.toContain("Model gpt-6-astra");
  });

  // The pre-claim chip is muted; a claimed run's chip carries the normal foreground.
  it("mutes the lead chip while queued and not once claimed", async () => {
    const queued = renderPage({ status: "queued", model: "gpt-6-astra", lead_config: NO_ROWS });
    const preChip = await screen.findByText("lead: gpt-6-astra · effort resolves at claim");
    expect(preChip.classList.contains("text-faint")).toBe(true);
    expect(preChip.classList.contains("text-neutral-fg")).toBe(false);
    queued.unmount();

    renderPage({ status: "failed", model: "gpt-6-astra", failure_reason: "boom", lead_config: NO_ROWS });
    const claimedChip = await screen.findByText("lead: not recorded");
    expect(claimedChip.classList.contains("text-neutral-fg")).toBe(true);
    expect(claimedChip.classList.contains("text-faint")).toBe(false);
  });

  // Rule 3: claimed, lead lane, no rows — still shows the create-time value (PRD #300 SC6).
  it("shows 'lead: not recorded' plus the create-time model on a FAILED claimed run (SC6)", async () => {
    const { container } = renderPage({
      status: "failed",
      harness: "codex",
      model: "gpt-6-astra",
      failure_reason: "boom",
      lead_config: NO_ROWS,
    });
    const chip = await screen.findByText("lead: not recorded");
    expect(chip.getAttribute("title")).toContain("gpt-6-astra: fixed by schedule");
    expect(chip.getAttribute("title")).toContain("the worker did not record it");
    expect(container.textContent).not.toContain("gpt-6-astra · ");
  });

  it("strips format characters from the model value, like the other header metadata", async () => {
    const injected = `cl${String.fromCodePoint(0x202e)}aude`;
    const { container } = renderPage({ status: "queued", model: injected, lead_config: NO_ROWS });
    const chip = await screen.findByText("lead: claude · effort resolves at claim");
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(chip.getAttribute("title") ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(chip.getAttribute("aria-label") ?? "").not.toMatch(/[\p{Cf}]/u);
  });

  it("shows the unresolved form on a queued run that inherited (model null)", async () => {
    renderPage({ status: "queued", model: null, lead_config: NO_ROWS });
    expect(await screen.findByText("lead: model and effort resolve at claim")).toBeTruthy();
  });

  // Rule 1: no lead_config (not a lead-lane run) — no chip, header unchanged.
  it("shows no chip for a run without lead_config", async () => {
    const { container } = renderPage({ status: "failed", model: "fable", lead_config: undefined });
    await screen.findByText("Add rate limiting");
    expect(container.textContent).not.toContain("lead:");
  });

  // Bug-shaped regression (PRD #3244): a default-model Claude run has run.model = null, so the
  // old badge (keyed off run.model) rendered nothing even though the claim fixed opus / medium.
  it("regression: a claimed default-model Claude run shows the 'lead: opus · medium' chip", async () => {
    renderPage({
      status: "running",
      harness: "claude",
      model: null,
      lead_config: {
        applicable: true,
        claim_generation: 1,
        current: true,
        phases: [
          {
            phase: "implement",
            phase_entry: 1,
            seq: 1,
            harness: "claude",
            requested_model: "opus",
            requested_model_source: "user_default",
            requested_model_fixed_at: "claim",
            requested_effort: "medium",
            requested_effort_mode: "explicit",
            requested_effort_source: "builtin",
            requested_effort_fixed_at: "claim",
            observed_model: null,
            observed_model_evidence: null,
            observed_effort: null,
            observed_effort_evidence: null,
            truncated: false,
            reported_at: "2026-10-29T10:00:00Z",
          },
        ],
      },
    });
    const chip = await screen.findByText("lead: opus · medium");
    expect(chip.getAttribute("title")).toContain("opus: your Claude default");
    expect(chip.getAttribute("title")).toContain("medium: built-in");
  });

  function phase(over: Record<string, unknown>) {
    return {
      phase: "implement",
      phase_entry: 1,
      seq: 1,
      harness: "codex",
      requested_model: null,
      requested_model_source: "builtin",
      requested_model_fixed_at: "claim",
      requested_effort: null,
      requested_effort_mode: "explicit",
      requested_effort_source: "builtin",
      requested_effort_fixed_at: "claim",
      observed_model: null,
      observed_model_evidence: null,
      observed_effort: null,
      observed_effort_evidence: null,
      truncated: false,
      reported_at: "2026-10-29T10:00:00Z",
      ...over,
    };
  }

  it("claimed schedule-pinned Codex run: chip 'lead: gpt-6-astra · high' with schedule and user effort sources", async () => {
    renderPage({
      status: "running",
      harness: "codex",
      model: "gpt-6-astra",
      lead_config: {
        applicable: true,
        claim_generation: 1,
        current: true,
        phases: [
          phase({
            requested_model: "gpt-6-astra",
            requested_model_source: "schedule_pin",
            requested_effort: "high",
            requested_effort_source: "user_default",
          }),
        ],
      },
    } as Partial<Run>);
    const chip = await screen.findByText("lead: gpt-6-astra · high");
    expect(chip.getAttribute("title")).toContain("gpt-6-astra: fixed by schedule");
    expect(chip.getAttribute("title")).toContain("high: your Codex effort");
  });

  it("claimed template-fallback Claude run: tooltip says 'opus: lead template'", async () => {
    renderPage({
      status: "running",
      harness: "claude",
      model: null,
      lead_config: {
        applicable: true,
        claim_generation: 1,
        current: true,
        phases: [
          phase({
            harness: "claude",
            requested_model: "opus",
            requested_model_source: "template",
            requested_effort: "medium",
            requested_effort_source: "builtin",
          }),
        ],
      },
    } as Partial<Run>);
    const chip = await screen.findByText("lead: opus · medium");
    expect(chip.getAttribute("title")).toContain("opus: lead template");
  });

  // PRD #3244 M2: the runtime reported a level that differs from the request.
  it("claimed run whose runtime reported 'high' against a requested 'xhigh': chip 'high (requested xhigh)'", async () => {
    renderPage({
      status: "running",
      harness: "claude",
      model: null,
      lead_config: {
        applicable: true,
        claim_generation: 1,
        current: true,
        phases: [
          phase({
            harness: "claude",
            requested_model: "opus",
            requested_model_source: "user_default",
            requested_effort: "xhigh",
            requested_effort_source: "user_default",
            observed_model: "claude-opus-5",
            observed_model_evidence: "claude_init",
            observed_effort: "high",
            observed_effort_evidence: "claude_init",
          }),
        ],
      },
    } as Partial<Run>);
    const chip = await screen.findByText("lead: opus · high (requested xhigh)");
    expect(chip.getAttribute("title")).toContain("runtime: claude-opus-5 (Claude SDK init)");
    expect(chip.getAttribute("title")).toContain("effort: high (Claude SDK init)");
    expect(chip.classList.contains("text-neutral-fg")).toBe(true);
  });

  // PRD #305: the frozen "apply model also to agents" flag, shown on every status.
  const OVERRIDE_BADGE_TITLE =
    "This run's model was applied to every subagent, overriding their own model pins";

  it("shows the override-subagent-model badge when the run applied its model fleet-wide", async () => {
    const { container } = renderPage({
      status: "completed",
      model: "fable",
      override_subagent_model: true,
    });
    expect(await screen.findByTitle(OVERRIDE_BADGE_TITLE)).toBeTruthy();
    expect(container.textContent).toContain("model on all agents");
  });

  it("shows no override-subagent-model badge when the flag is off (today's default)", async () => {
    renderPage({ status: "failed", model: "fable", override_subagent_model: false });
    await screen.findByText("Add rate limiting");
    expect(screen.queryByTitle(OVERRIDE_BADGE_TITLE)).toBeNull();
  });

  // PRD #1429 M4a / PRD #1653 D-W5: the run's actual harness, in the same header
  // cluster, as the round provider chip on every run.
  it("shows the Codex chip for a codex-harness run", async () => {
    renderPage({ status: "completed", harness: "codex" });
    const chip = await screen.findByRole("img", { name: "Codex" });
    expect(chip.getAttribute("title")).toBe("Runs on Codex");
    expect(screen.queryByRole("img", { name: "Claude" })).toBeNull();
    // The retired "Codex" text badge is gone.
    expect(screen.queryByText("Codex")).toBeNull();
  });

  it("shows the Claude chip for a claude-harness run (no longer unmarked)", async () => {
    renderPage({ status: "completed", harness: "claude" });
    const chip = await screen.findByRole("img", { name: "Claude" });
    expect(chip.getAttribute("title")).toBe("Runs on Claude");
    expect(screen.queryByRole("img", { name: "Codex" })).toBeNull();
  });
});

// PRD #320 M6: the queue-priority pill + the owner's Expedite/undo action in the run
// header. These render the whole page (useRunStream mocked) so the control is exercised
// where it lives — gated on run.status === "queued" and, for the action, on canSteer.
describe("RunView — queue priority pill + Expedite action (PRD #320 M6)", () => {
  function renderPage(over: Partial<Run>, canSteer: boolean) {
    const refreshRun = vi.fn();
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun,
      inputs: [],
      canSteer,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const utils = render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    return { ...utils, refreshRun };
  }

  it("shows the Deprioritized pill and an Expedite button for an owner's queued demoted run", async () => {
    renderPage({ status: "queued", priority: "background" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getByText("Deprioritized")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Expedite" })).toBeTruthy();
  });

  it("clicking Expedite calls api.expediteRun(id, true) then refreshRun", async () => {
    mockApi.expediteRun.mockResolvedValue({ run: run({ status: "queued", priority: "expedited" }) });
    const { refreshRun } = renderPage({ status: "queued", priority: "background" }, true);
    await screen.findByText("Add rate limiting");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Expedite" }));
    });
    await waitFor(() => expect(mockApi.expediteRun).toHaveBeenCalledWith("r1", true));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("an expedited run offers Undo expedite, which calls api.expediteRun(id, false)", async () => {
    mockApi.expediteRun.mockResolvedValue({ run: run({ status: "queued", priority: "normal" }) });
    renderPage({ status: "queued", priority: "expedited" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getByText("Expedited")).toBeTruthy();
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Undo expedite" }));
    });
    await waitFor(() => expect(mockApi.expediteRun).toHaveBeenCalledWith("r1", false));
  });

  it("a NON-OWNER (canSteer=false) sees the pill and inert text, never a button", async () => {
    renderPage({ status: "queued", priority: "background" }, false);
    await screen.findByText("Add rate limiting");
    // The pill is not owner-gated…
    expect(screen.getByText("Deprioritized")).toBeTruthy();
    // …but the action is inert text, not a button that would 404 (LimitWaitPanel's rule).
    expect(screen.getByText(/only the run's owner can expedite it/i)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Expedite" })).toBeNull();
  });

  it("renders no pill and no action on a non-queued run carrying a stale priority", async () => {
    renderPage({ status: "running", priority: "expedited" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.queryByText("Expedited")).toBeNull();
    expect(screen.queryByRole("button", { name: "Expedite" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Undo expedite" })).toBeNull();
  });
});

// PRD #1190: the paused header — the conditional Resume action (D14, modelled on Expedite)
// and the pending-pause chip. Rendered whole-page (useRunStream mocked) so the controls are
// exercised where they live.
describe("RunView — paused header: Resume + pending-pause chip (PRD #1190)", () => {
  function renderPage(over: Partial<Run>, canSteer: boolean) {
    const refreshRun = vi.fn();
    const submit = vi.fn();
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit,
      refreshRun,
      inputs: [],
      canSteer,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const utils = render(
      <RouterProvider router={createMemoryRouter(
        [{ path: "/runs/:id", element: <RunView /> }],
        { initialEntries: ["/runs/r1"] },
      )} />,
    );
    return { ...utils, refreshRun, submit };
  }

  const PAUSED: Partial<Run> = {
    status: "paused",
    started_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T03:42:00Z",
    branch: "agent/issue-33",
    checkpoint_tip_at: "2026-01-01T01:00:00Z",
  };

  it("shows a Resume button for the owner of a paused run, and the '· clock stopped' elapsed", async () => {
    renderPage(PAUSED, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getAllByRole("button", { name: /resume/i }).length).toBeGreaterThan(0);
    expect(screen.getByText(/clock stopped/i)).toBeTruthy();
  });

  // A completion hold sits in `paused` too, but recovers via the continue-decision path
  // (uzi run decide --continue), NOT a plain resume — a plain resume would wrongly promote
  // it to queued while leaving a stale hold_reason. So the owner-pause Resume controls
  // (header + PausedPanel) must self-hide for hold_reason === "completion_blocked"; the
  // CompletionStatePanel + the "Completion blocked" StatusPill cover it instead.
  it("hides every Resume control on a completion-blocked run, even for the owner", async () => {
    renderPage({ ...PAUSED, hold_reason: "completion_blocked" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
  });

  it("a repo-agent source hold offers owner Resume and Cancel without claiming a checkpoint", async () => {
    const { refreshRun, submit } = renderPage({ ...PAUSED, hold_reason: "repo_agent_source_unavailable",
      checkpoint_tip_at: null, checkpoint_contains_latest: false, repo_agent_source_commit: null }, true);
    const heading = await screen.findByRole("heading", { name: "Repo agents unreadable: waiting for owner" });
    const panel = within(heading.parentElement!);
    expect(panel.getByText(/the agent was not started/i)).toBeTruthy();
    expect(panel.getByText(/does not resume automatically/i)).toBeTruthy();
    expect(screen.queryByText(/the last checkpoint is pushed/i)).toBeNull();
    expect(screen.queryByText(/the branch is recovered from the checkpoint/i)).toBeNull();
    expect(screen.queryByRole("heading", { name: "Completion state" })).toBeNull();
    expect(screen.getAllByRole("button", { name: /resume/i })).toHaveLength(1);
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Resume" })); });
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Cancel" })); });
    await waitFor(() => expect(submit).toHaveBeenCalledWith("cancel", "", undefined, undefined, false));
  });

  it("a repo-agent source hold gives non-owners no Resume or Cancel controls", async () => {
    renderPage({ ...PAUSED, hold_reason: "repo_agent_source_unavailable" }, false);
    const heading = await screen.findByRole("heading", { name: "Repo agents unreadable: waiting for owner" });
    const panel = within(heading.parentElement!);
    expect(panel.getByText("Only the run owner can Resume or Cancel this hold.")).toBeTruthy();
    expect(panel.queryByRole("button")).toBeNull();
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
    expect(screen.queryByText(/the last checkpoint is pushed/i)).toBeNull();
    expect(screen.queryByRole("heading", { name: "Completion state" })).toBeNull();
  });

  // Issue #3250: the run's chosen model or effort cannot run on its harness. A non-completion
  // owner hold: its own pill text and announcement, no Completion state panel, and the generic
  // owner Resume (the retry) is offered.
  it("a run-override hold renders its own hold text, not a completion panel, and offers owner Resume", async () => {
    const { refreshRun } = renderPage({ ...PAUSED, hold_reason: "run_override_unavailable" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getAllByText("model choice unavailable: owner hold").length).toBeGreaterThan(0);
    expect(screen.queryByRole("heading", { name: "Completion state" })).toBeNull();
    expect(screen.queryByText("Completion blocked")).toBeNull();
    expect(screen.getAllByText(/cannot run on its harness/i).length).toBeGreaterThan(0);
    const resume = screen.getAllByRole("button", { name: /resume/i });
    expect(resume.length).toBeGreaterThan(0);
    await act(async () => { fireEvent.click(resume[0]); });
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  // Issue #3250 review: the hold has its own VISIBLE panel; the sr-only announcement is not the text.
  it("a run-override hold shows a visible panel with Resume and Cancel, and no Stop or 'session continues' text", async () => {
    const { refreshRun, submit, container } = renderPage({ ...PAUSED, hold_reason: "run_override_unavailable" }, true);
    const heading = await screen.findByRole("heading", { name: "Model choice unavailable: waiting for owner" });
    const panel = within(heading.parentElement!);
    expect(panel.getByText(/cannot run on this harness/i)).toBeTruthy();
    expect(panel.getByText(/Resume retries only if the choice has become available on that harness/i)).toBeTruthy();
    expect(panel.getByText(/start a new run with a different choice/i)).toBeTruthy();
    expect(panel.getByRole("button", { name: "Resume" })).toBeTruthy();
    expect(panel.getByRole("button", { name: "Cancel" })).toBeTruthy();
    expect(screen.getAllByRole("button", { name: /resume/i })).toHaveLength(1);
    // The page-wide steer card keeps its own Stop run; the hold panel itself offers none.
    expect(panel.queryByRole("button", { name: /stop/i })).toBeNull();
    // Visible text only: the sr-only announcement region is excluded.
    const visible = Array.from(container.querySelectorAll("*"))
      .filter((el) => !el.closest(".sr-only") && el.children.length === 0)
      .map((el) => el.textContent ?? "").join(" ");
    expect(visible).not.toMatch(/session continues/i);
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Resume" })); });
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Cancel" })); });
    await waitFor(() => expect(submit).toHaveBeenCalledWith("cancel", "", undefined, undefined, false));
  });

  // PRD #4416 M2: a receipted secret variable version is unreadable; the owner can Resume or Cancel.
  it("a run-env-history hold shows its panel with Resume and Cancel for the owner only", async () => {
    const { refreshRun } = renderPage({ ...PAUSED, hold_reason: "run_env_history_unavailable" }, true);
    const heading = await screen.findByRole("heading", { name: "Variable history unavailable: waiting for owner" });
    const panel = within(heading.parentElement!);
    expect(panel.getByText(/secret variable version it was given can no longer be read, so its output cannot be masked/i)).toBeTruthy();
    expect(panel.getByText(/Resume retries once the variable history is restored/i)).toBeTruthy();
    expect(panel.getByRole("button", { name: "Cancel" })).toBeTruthy();
    expect(screen.getAllByRole("button", { name: /resume/i })).toHaveLength(1);
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Resume" })); });
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("lists injected variables by name, scope and secret badge, only when present", async () => {
    renderPage({ ...PAUSED, injected_env: [{ name: "DB_URL", scope: "repo", secret: true }, { name: "LOG_LEVEL", scope: "user", secret: false }] }, true);
    const section = await screen.findByRole("region", { name: "Variables injected" });
    expect(within(section).getByText("DB_URL")).toBeTruthy();
    expect(within(section).getByText("LOG_LEVEL")).toBeTruthy();
    expect(within(section).getAllByText("secret")).toHaveLength(1);
    expect(within(section).getByText("user")).toBeTruthy();
    expect(within(section).getByText(/Set for this run.s current attempt/)).toBeTruthy();
  });

  it("renders a hostile injected variable name and scope with control and bidi characters stripped", async () => {
    renderPage({ ...PAUSED, injected_env: [{ name: "EVIL\u001b[31mNAME‮", scope: "us‮er\u001b[0m", secret: false }] }, true);
    const section = await screen.findByRole("region", { name: "Variables injected" });
    expect(section.textContent).not.toContain("\u001b");
    expect(section.textContent).not.toContain("‮");
    expect(within(section).getByText("EVIL[31mNAME")).toBeTruthy();
    expect(within(section).getByText("user[0m")).toBeTruthy();
  });

  it.each([[undefined], [[]]] as const)("renders no injected variables section when injected_env is %j", async (injected) => {
    renderPage({ ...PAUSED, injected_env: injected as never }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.queryByRole("region", { name: "Variables injected" })).toBeNull();
  });

  it("a run-env-history hold gives non-owners no Resume or Cancel controls", async () => {
    renderPage({ ...PAUSED, hold_reason: "run_env_history_unavailable" }, false);
    const heading = await screen.findByRole("heading", { name: "Variable history unavailable: waiting for owner" });
    expect(within(heading.parentElement!).queryByRole("button")).toBeNull();
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
  });

  it("a run-override hold gives non-owners no Resume or Cancel controls", async () => {
    renderPage({ ...PAUSED, hold_reason: "run_override_unavailable" }, false);
    const heading = await screen.findByRole("heading", { name: "Model choice unavailable: waiting for owner" });
    expect(within(heading.parentElement!).queryByRole("button")).toBeNull();
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
  });

  // Issue #3252: the runtime did not switch between the planning and implementation model or
  // effort. PhaseSwitchHoldPanel is the only Resume/Cancel control for this hold.
  it("a phase-switch hold renders its own hold text, not a completion panel", async () => {
    renderPage({ ...PAUSED, hold_reason: "phase_switch_unavailable" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getAllByText("planning switch unavailable: owner hold").length).toBeGreaterThan(0);
    expect(screen.queryByRole("heading", { name: "Completion state" })).toBeNull();
    expect(screen.queryByText("Completion blocked")).toBeNull();
  });

  it("a phase-switch hold shows a visible panel with Resume and Cancel", async () => {
    const { refreshRun, submit } = renderPage({ ...PAUSED, hold_reason: "phase_switch_unavailable" }, true);
    const heading = await screen.findByRole("heading", { name: "Planning switch unavailable: waiting for owner" });
    const panel = within(heading.parentElement!);
    expect(panel.getByText(/did not switch between the planning and implementation model or effort/i)).toBeTruthy();
    expect(panel.getByText(/does not resume automatically/i)).toBeTruthy();
    expect(screen.getAllByRole("button", { name: /resume/i })).toHaveLength(1);
    expect(panel.queryByRole("button", { name: /stop/i })).toBeNull();
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Resume" })); });
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
    await act(async () => { fireEvent.click(panel.getByRole("button", { name: "Cancel" })); });
    await waitFor(() => expect(submit).toHaveBeenCalledWith("cancel", "", undefined, undefined, false));
  });

  it("a phase-switch hold gives non-owners no Resume or Cancel controls", async () => {
    renderPage({ ...PAUSED, hold_reason: "phase_switch_unavailable" }, false);
    const heading = await screen.findByRole("heading", { name: "Planning switch unavailable: waiting for owner" });
    const panel = within(heading.parentElement!);
    expect(panel.getByText("Only the run owner can Resume or Cancel this hold.")).toBeTruthy();
    expect(panel.queryByRole("button")).toBeNull();
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
  });

  it("clicking Resume calls api.resumeRun(id) then refreshRun", async () => {
    const { refreshRun } = renderPage(PAUSED, true);
    await screen.findByText("Add rate limiting");
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: /resume/i })[0]);
    });
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("a NON-OWNER sees inert 'only the owner can resume' text, never a Resume button", async () => {
    renderPage(PAUSED, false);
    await screen.findByText("Add rate limiting");
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
    // Both the header and the panel state who can — assert at least one such sentence.
    expect(screen.getAllByText(/only the run's owner can resume/i).length).toBeGreaterThan(0);
  });

  it("renders the pending-pause chip from pause_requested_at, with Cancel pause + Pause now (running owner)", async () => {
    renderPage(
      {
        status: "running",
        pause_requested_at: "2026-01-01T02:00:00Z",
        pause_mode: "milestone",
        pause_after_count: 3,
        milestones: [
          { id: "m1", title: "a" },
          { id: "m2", title: "b" },
          { id: "m3", title: "c" },
          { id: "m4", title: "d" },
        ],
        milestones_completed: ["m1", "m2", "m3"],
      },
      true,
    );
    await screen.findByText("Add rate limiting");
    expect(screen.getByText("Pause requested · after M4")).toBeTruthy();
    expect(screen.getByRole("button", { name: /cancel pause/i })).toBeTruthy();
    expect(screen.getByRole("button", { name: /pause now/i })).toBeTruthy();
  });

  it("the chip's Cancel posts pause_cancel via api.cancelPause(id)", async () => {
    const { refreshRun } = renderPage(
      { status: "running", pause_requested_at: "2026-01-01T02:00:00Z", pause_mode: "now" },
      true,
    );
    await screen.findByText("Add rate limiting");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /cancel pause/i }));
    });
    await waitFor(() => expect(mockApi.cancelPause).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("hides 'Pause now' on the chip once the pending mode is already 'now'", async () => {
    renderPage({ status: "running", pause_requested_at: "2026-01-01T02:00:00Z", pause_mode: "now" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getByText("Pause requested · now")).toBeTruthy();
    expect(screen.getByRole("button", { name: /cancel pause/i })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /pause now/i })).toBeNull();
  });

  it("shows the chip but NO actions when the request rode an involuntary park (not running)", async () => {
    // M1 review: the server accepts pause_cancel ONLY while running, so a parked run with a
    // surviving request shows the chip read-only — never a Cancel/Pause-now that would 409.
    renderPage(
      { status: "limit_wait", pause_requested_at: "2026-01-01T02:00:00Z", pause_mode: "milestone", wait_on_limit: true },
      true,
    );
    await screen.findByText("Add rate limiting");
    expect(screen.getByText(/Pause requested/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: /cancel pause/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /pause now/i })).toBeNull();
  });

  it("only the status pill pulses — the pending chip never carries animate-pulse", async () => {
    renderPage({ status: "running", pause_requested_at: "2026-01-01T02:00:00Z", pause_mode: "now" }, true);
    await screen.findByText("Add rate limiting");
    // The running pill pulses (its dot).
    const pill = screen.getByText("running");
    expect(pill.querySelector(".animate-pulse")).not.toBeNull();
    // The chip does not — neither on itself nor anywhere in its subtree.
    const chip = screen.getByText("Pause requested · now");
    expect(chip.className).not.toContain("animate-pulse");
    expect(chip.querySelector(".animate-pulse")).toBeNull();
  });

  // PRD #1190 Fix 1 (web-ux F2, extending #35/#754): the green "● live" chip is a running
  // go-signal, so it must NOT render on a paused run — beside "‖ paused · clock stopped" it
  // is a false all-clear, the very reason limit_wait and pool_wait already exclude it. The
  // "Live" title is unique to that chip (the stage/health chips carry none), so its absence
  // is a meaningful miss, paired with the running-run positive control below so the
  // assertion cannot pass vacuously.
  it("does NOT render the 'live' chip on a paused run (a false go-signal beside '‖ paused')", async () => {
    renderPage(PAUSED, true);
    await screen.findByText("Add rate limiting");
    expect(screen.queryByTitle("Live")).toBeNull();
    // The clock-stopped elapsed is still there — the run is legitimately not live.
    expect(screen.getByText(/clock stopped/i)).toBeTruthy();
  });

  it("DOES render the 'live' chip on a running run (the positive control for the exclusion)", async () => {
    renderPage({ status: "running", started_at: "2026-01-01T00:00:00Z" }, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getByTitle("Live")).toBeTruthy();
  });

  // PRD #1190 Fix 2/3: a paused run keeps SteerQueueCard with parked=true, MATCHING the
  // limit_wait pattern (RunView renders SteerQueueCard unconditionally; on limit_wait both
  // LimitWaitPanel and the card carry a "Stop run"). So the paused page is DELIBERATELY a
  // panel/card split, not a single action surface, and this documents the PRD-intended
  // pairs rather than de-duplicating them:
  //   - TWO Resume paths — the header "▶ Resume" (D14, the Expedite pattern) + PausedPanel's
  //     Resume. Both are PRD-spec'd.
  //   - TWO Stop paths — PausedPanel's Stop + the card's Stop, exactly as limit_wait pairs
  //     LimitWaitPanel's Stop with the card's Stop.
  it("keeps the header+panel Resume pair and the panel/card Stop split, matching limit_wait", async () => {
    renderPage(PAUSED, true);
    await screen.findByText("Add rate limiting");
    expect(screen.getAllByRole("button", { name: /resume/i })).toHaveLength(2);
    expect(screen.getAllByRole("button", { name: /stop run/i })).toHaveLength(2);
  });

  it("still offers the follow-up composer on a paused run, with the QUEUED (not 'resumes') copy", async () => {
    renderPage(PAUSED, true);
    await screen.findByText("Add rate limiting");
    const box = screen.getByPlaceholderText(/send a follow-up message/i) as HTMLTextAreaElement;
    expect(box.placeholder).toContain("queued until the run resumes");
    expect(box.placeholder).not.toContain("resumes the agent as its next turn");
  });
});

// PRD #1190 (finding, outside-diff): `paused` is non-terminal, but nothing runs while
// paused — so the milestone checklist's live "now" strip (green/pulsing, derived
// client-side from the newest tool_use frame) must NOT render. It is excluded in the
// `activity` memo alongside terminal runs; limit_wait/pool_wait keep their own strip.
describe("RunView — a paused run shows no live 'now' activity strip (PRD #1190)", () => {
  const ACTIVITY_MSG: RunMessage[] = [
    {
      seq: 1,
      kind: "tool_use",
      agent: "coder",
      agent_instance: null,
      agent_label: "Wire the collector",
      payload: { name: "Write", input: { file_path: "api/collector.go" } },
      created_at: "2026-01-01T00:00:00Z",
    } as unknown as RunMessage,
  ];
  const MILESTONES: Partial<Run> = {
    milestones: [
      { id: "m1", title: "First" },
      { id: "m2", title: "Second" },
    ],
    milestones_completed: ["m1"],
    milestones_in_progress: ["m2"],
  };

  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run({ ...MILESTONES, ...over }),
      messages: ACTIVITY_MSG,
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  // The MilestoneNowStrip's root is the only `.border-l-2.py-1` on a running/paused page
  // (the ActivityFeed's own left-bordered rows use py-3). The agent label alone is NOT a
  // valid probe — it ALSO appears in the transcript feed as the lane label, so a text query
  // would find it even with no strip.
  const nowStrip = (c: HTMLElement) => c.querySelector(".border-l-2.py-1");

  it("DOES render the live 'now' strip on a RUNNING milestone run (positive control)", async () => {
    const { container } = renderPage({ status: "running", started_at: "2026-01-01T00:00:00Z" });
    await screen.findByText("Add rate limiting");
    expect(nowStrip(container)).not.toBeNull();
  });

  it("does NOT render the live 'now' strip on a PAUSED run", async () => {
    const { container } = renderPage({
      status: "paused",
      started_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T03:42:00Z",
    });
    await screen.findByText("Add rate limiting");
    // The frozen rows still render while paused.
    expect(container.querySelector("[data-run-progress-card] ul")).not.toBeNull();
    // … but the live "now" strip is gone (nothing runs while paused).
    expect(nowStrip(container)).toBeNull();
  });
});

// PRD #3522 M5: the weekly usage reserve on the run view.
describe("RunView — weekly usage reserve (PRD #3522)", () => {
  const CONFIRM = "Resuming overrides your weekly usage reserve until the next weekly reset";
  function renderPage(over: Partial<Run>, canSteer = true) {
    const refreshRun = vi.fn();
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun,
      inputs: [],
      canSteer,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const utils = render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    return { ...utils, refreshRun };
  }
  const RESERVE_PAUSED: Partial<Run> = {
    status: "paused",
    hold_reason: "weekly_reserve",
    started_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T03:42:00Z",
    branch: "agent/issue-33",
  };
  const RESERVE_REQUEST: Partial<Run> = {
    status: "running",
    pause_requested_at: "2026-01-01T02:00:00Z",
    pause_mode: "reserve",
    pause_after_count: 1,
    milestones: [
      { id: "m1", title: "a" },
      { id: "m2", title: "b" },
    ],
    milestones_completed: ["m1"],
  };

  const realConfirm = window.confirm;
  afterEach(() => { window.confirm = realConfirm; });

  it("labels a pending reserve request and hides Cancel pause, offering guidance and Pause now", async () => {
    renderPage(RESERVE_REQUEST);
    await screen.findByText("Add rate limiting");
    expect(screen.getByText("Pause requested · weekly usage reserve · after M2")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /cancel pause/i })).toBeNull();
    expect(screen.getByText(/Run defaults/)).toBeTruthy();
    expect(screen.getByRole("button", { name: /pause now/i })).toBeTruthy();
  });

  it("keeps Cancel pause for an owner request (positive control for the hidden button)", async () => {
    renderPage({ ...RESERVE_REQUEST, pause_mode: "milestone" });
    await screen.findByText("Add rate limiting");
    expect(screen.getByRole("button", { name: /cancel pause/i })).toBeTruthy();
    expect(screen.queryByText(/weekly usage reserve/)).toBeNull();
  });

  it("pauseRequestedLabel words the reserve source with and without milestones", () => {
    expect(pauseRequestedLabel(run({ pause_mode: "reserve" }))).toBe(
      "Pause requested · weekly usage reserve · after the current step",
    );
    expect(pauseRequestedLabel(run({ pause_mode: "milestone" }))).toBe("Pause requested · after the current step");
  });

  it("a reserve-parked run explains the hold in the panel", async () => {
    renderPage(RESERVE_PAUSED);
    await screen.findByText("Add rate limiting");
    const note = document.querySelector('[data-hold-reason="weekly_reserve"]')!;
    expect(note.textContent).toMatch(/Held by your weekly usage reserve/);
    expect(note.textContent).toMatch(/resumes automatically when usage drops below the\s+threshold/);
    expect(note.textContent).toMatch(/until the next weekly reset/);
  });

  it("an ordinary pause shows no reserve note", async () => {
    renderPage({ ...RESERVE_PAUSED, hold_reason: null });
    await screen.findByText("Add rate limiting");
    expect(document.querySelector('[data-hold-reason="weekly_reserve"]')).toBeNull();
  });

  it("header Resume asks the exact confirmation and does not resume on cancel", async () => {
    const confirm = vi.fn(() => false);
    window.confirm = confirm;
    renderPage(RESERVE_PAUSED);
    await screen.findByText("Add rate limiting");
    mockApi.resumeRun.mockClear();
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: /resume/i })[0]);
    });
    expect(confirm).toHaveBeenCalledWith(CONFIRM);
    expect(mockApi.resumeRun).not.toHaveBeenCalled();
  });

  it("header Resume proceeds once the owner confirms", async () => {
    const confirm = vi.fn(() => true);
    window.confirm = confirm;
    const { refreshRun } = renderPage(RESERVE_PAUSED);
    await screen.findByText("Add rate limiting");
    await act(async () => {
      fireEvent.click(screen.getAllByRole("button", { name: /resume/i })[0]);
    });
    expect(confirm).toHaveBeenCalledWith(CONFIRM);
    await waitFor(() => expect(mockApi.resumeRun).toHaveBeenCalledWith("r1"));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("the panel Resume asks too, and an ordinary pause resumes with no prompt", async () => {
    const confirm = vi.fn(() => false);
    window.confirm = confirm;
    const onResume = vi.fn();
    const { unmount } = render(
      <PausedPanel run={run(RESERVE_PAUSED)} busy={false} canSteer onResume={onResume} onStop={vi.fn()} />,
    );
    fireEvent.click(screen.getByRole("button", { name: /resume/i }));
    expect(confirm).toHaveBeenCalledWith(CONFIRM);
    expect(onResume).not.toHaveBeenCalled();
    unmount();
    confirm.mockClear();
    render(<PausedPanel run={run({ ...RESERVE_PAUSED, hold_reason: null })} busy={false} canSteer onResume={onResume} onStop={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: /resume/i }));
    expect(confirm).not.toHaveBeenCalled();
    expect(onResume).toHaveBeenCalledTimes(1);
  });

  it("shows the override line while reserve_exempt_until is in the future, and only then", async () => {
    const future = new Date(Date.now() + 3 * 24 * 3600 * 1000).toISOString();
    const { unmount } = render(<ReserveExemptLine run={run({ reserve_exempt_until: future })} />);
    expect(document.querySelector("[data-reserve-exempt]")!.textContent).toMatch(/^Weekly usage reserve overridden until /);
    unmount();
    const none = render(<ReserveExemptLine run={run({ reserve_exempt_until: null })} />);
    expect(none.container.firstChild).toBeNull();
    none.unmount();
    const past = render(<ReserveExemptLine run={run({ reserve_exempt_until: "2020-01-01T00:00:00Z" })} />);
    expect(past.container.firstChild).toBeNull();
  });

  it("shows the override line for a live run but not a finished one that still carries a future stamp", () => {
    // The server never clears reserve_exempt_until on completed/failed/cancelled runs.
    const future = new Date(Date.now() + 3 * 24 * 3600 * 1000).toISOString();
    for (const status of ["paused", "queued"] as const) {
      const live = render(<ReserveExemptLine run={run({ status, reserve_exempt_until: future })} />);
      expect(document.querySelector("[data-reserve-exempt]")).not.toBeNull();
      live.unmount();
    }
    for (const status of ["completed", "failed", "cancelled"] as const) {
      const done = render(<ReserveExemptLine run={run({ status, reserve_exempt_until: future })} />);
      expect(done.container.firstChild).toBeNull();
      done.unmount();
    }
  });

  it("the page header carries the override line for a run with an active override", async () => {
    renderPage({ status: "running", reserve_exempt_until: new Date(Date.now() + 86_400_000).toISOString() });
    await screen.findByText("Add rate limiting");
    expect(document.querySelector("[data-reserve-exempt]")).not.toBeNull();
  });

  it("HealthFlag shows the reserve reason for a held queued run, with a fallback and maintenance precedence", () => {
    const held = { status: "queued" as const, queue_reason: "weekly_reserve" as const, health: "waiting_worker" as const,
      health_since: "2026-10-25T12:00:00Z", health_reason: "waiting for a worker to pick up this run" };
    const a = render(<HealthFlag run={run({ ...held, reserve_hold_reason: "weekly usage reserve: 85% >= 80%" })} />);
    expect(a.container.querySelector('[data-queue-reason="weekly_reserve"]')!.textContent).toBe(
      "waiting: weekly usage reserve: 85% >= 80%",
    );
    expect(a.container.textContent).not.toContain("stuck for");
    expect(a.container.querySelector('[role="status"]')!.textContent).toBe("waiting: weekly usage reserve: 85% >= 80%");
    a.unmount();
    const b = render(<HealthFlag run={run(held)} />);
    expect(b.container.querySelector('[data-queue-reason="weekly_reserve"]')!.textContent).toBe("waiting: weekly usage reserve");
    b.unmount();
    const c = render(<HealthFlag run={run({ ...held, queue_reason: "maintenance" })} />);
    expect(c.container.querySelector('[data-queue-reason="weekly_reserve"]')).toBeNull();
    expect(c.container.querySelector('[data-queue-reason="maintenance"]')).not.toBeNull();
  });
});

// PRD #1190: the PausedPanel, mounted directly (it is exported, like LimitWaitPanel) so its
// copy and owner-gating are asserted without the full page.
describe("PausedPanel (PRD #1190)", () => {
  const paused = (over: Partial<Run> = {}): Run =>
    run({
      status: "paused",
      branch: "agent/issue-33",
      started_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T03:42:00Z",
      checkpoint_tip_at: "2026-01-01T01:00:00Z",
      milestones: [
        { id: "m1", title: "a" },
        { id: "m2", title: "b" },
        { id: "m3", title: "c" },
        { id: "m4", title: "d" },
        { id: "m5", title: "e" },
        { id: "m6", title: "f" },
      ],
      milestones_completed: ["m1", "m2", "m3"],
      ...over,
    });

  it("self-hides on a non-paused run", () => {
    const { container } = render(<PausedPanel run={run({ status: "running" })} busy={false} onResume={vi.fn()} onStop={vi.fn()} />);
    expect(container.firstChild).toBeNull();
  });

  it("says the checkpoint is safe and that nothing runs or is spent while it waits", () => {
    render(<PausedPanel run={paused()} busy={false} onResume={vi.fn()} onStop={vi.fn()} />);
    expect(screen.getByText(/Milestone 3 is finished and its checkpoint is pushed \(agent\/issue-33\)\./)).toBeTruthy();
    expect(screen.getByText("Nothing runs and nothing is spent while it waits.")).toBeTruthy();
    expect(screen.getByText("What happens on resume")).toBeTruthy();
  });

  it("shows the budget-remaining sentence AND the Extend affordance on a budgeted paused run (PRD #1189)", () => {
    // M2 LANDED the budget sentence and the Extend affordance, so the old vacuous fixture (no
    // budget on the wire → view null → nothing to omit) no longer tests anything. A BUDGETED
    // paused run must SHOW both: 28800 wall − 3600 used = 25200 = 7h remains when resumed.
    render(
      <PausedPanel
        run={paused({
          budget_wall_seconds: 28800,
          budget_used_seconds: 3600,
          budget_extension_seconds: 0,
          budget_extension_cap_seconds: 57600,
        })}
        busy={false}
        canSteer
        onResume={vi.fn()}
        onStop={vi.fn()}
        onExtend={vi.fn()}
      />,
    );
    expect(screen.getByText(/7h/)).toBeTruthy();
    expect(screen.getByText(/budget remains when you resume/i)).toBeTruthy();
    // Extend is offered while paused (owner + cap>0 + onExtend wired) — D4: inert until resume.
    expect(screen.getByRole("button", { name: /extend time/i })).toBeTruthy();
  });

  it("offers Resume + Stop for the owner", () => {
    const onResume = vi.fn();
    render(<PausedPanel run={paused()} busy={false} canSteer onResume={onResume} onStop={vi.fn()} />);
    fireEvent.click(screen.getByRole("button", { name: /resume/i }));
    expect(onResume).toHaveBeenCalled();
    expect(screen.getByRole("button", { name: /stop run/i })).toBeTruthy();
  });

  it("a NON-OWNER sees inert text, never a Resume/Stop button", () => {
    render(<PausedPanel run={paused()} busy={false} canSteer={false} onResume={vi.fn()} onStop={vi.fn()} />);
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();
    expect(screen.queryByRole("button", { name: /stop run/i })).toBeNull();
    expect(screen.getByText("Only the run's owner can resume or stop it.")).toBeTruthy();
  });

  // PRD #1190 (finding [5]): the heading MUST NOT carry role="status". A live region that
  // mounts holding its first message is typically silent to assistive tech (Board.tsx S5),
  // so the paused arrival is announced by RunView's persistent parkAnnounce region instead —
  // role="status" here too would either be silent-on-mount or a duplicate announcement.
  it("the heading carries NO role=\"status\" (parkAnnounce owns the announcement)", () => {
    render(<PausedPanel run={paused()} busy={false} onResume={vi.fn()} onStop={vi.fn()} />);
    const heading = screen.getByText(/Paused(?: at|$)/);
    expect(heading.getAttribute("role")).toBeNull();
    // The standalone panel declares no live region of its own at all.
    expect(document.querySelectorAll('[role="status"]').length).toBe(0);
  });
});

// PRD #841: the per-run "Auto-rework this MR's review comments" checkbox. Its gate is
// DELIBERATELY unlike wait-on-limit's (D2): visible for an issue run whose MR is null or
// `opened` — including a COMPLETED run, because the watcher acts after completion — and
// hidden once the MR merges/closes or for a non-owner. Every negative below queries with
// the SAME label matcher the positive uses, so an absent checkbox is a meaningful miss,
// not a vacuous one (.claude/rules/web.md).
describe("MrReworkPanel — per-run MR-rework checkbox (PRD #841)", () => {
  const LABEL = /auto-rework/i;

  it("SHOWS the checkbox for an owner on an issue run with an OPEN MR (completed)", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", status: "completed", mr_iid: 42, mr_state: "opened" })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    const cb = screen.getByLabelText(LABEL) as HTMLInputElement;
    expect(cb).toBeTruthy();
    // Inherit (run null) + user default null → the default-ON state → checked.
    expect(cb.checked).toBe(true);
  });

  it("SHOWS the checkbox when mr_state is null (MR not yet observed)", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: null })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    expect(screen.getByLabelText(LABEL)).toBeTruthy();
  });

  it("HIDES the checkbox once the MR is MERGED", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", status: "completed", mr_iid: 42, mr_state: "merged" })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    expect(screen.queryByLabelText(LABEL)).toBeNull();
  });

  it("HIDES the checkbox once the MR is CLOSED", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", status: "completed", mr_iid: 42, mr_state: "closed" })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    expect(screen.queryByLabelText(LABEL)).toBeNull();
  });

  it("HIDES the checkbox for a NON-OWNER (canSteer=false), even on an open MR", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", status: "completed", mr_iid: 42, mr_state: "opened" })}
        busy={false}
        canSteer={false}
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    expect(screen.queryByLabelText(LABEL)).toBeNull();
  });

  it("HIDES the checkbox for a non-issue run (e.g. ci_fix)", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "ci_fix", mr_state: "opened" })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    expect(screen.queryByLabelText(LABEL)).toBeNull();
  });

  it("effective value: a run override WINS over the user default", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: "opened", mr_rework_enabled: false })}
        busy={false}
        canSteer
        userDefault={true}
        onToggle={vi.fn()}
      />,
    );
    expect((screen.getByLabelText(LABEL) as HTMLInputElement).checked).toBe(false);
  });

  it("effective value: inherit (run null) shows the USER DEFAULT (off)", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: "opened", mr_rework_enabled: null })}
        busy={false}
        canSteer
        userDefault={false}
        onToggle={vi.fn()}
      />,
    );
    expect((screen.getByLabelText(LABEL) as HTMLInputElement).checked).toBe(false);
  });

  it("toggling calls onToggle with the FLIPPED effective value", () => {
    const onToggle = vi.fn();
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: "opened", mr_rework_enabled: true })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={onToggle}
      />,
    );
    fireEvent.click(screen.getByLabelText(LABEL)); // checked true → onToggle(false)
    expect(onToggle).toHaveBeenCalledWith(false);
  });

  // PRD #841: the tri-state is inherit/on/off. "Reset to default" is the web affordance for
  // the third state (null → inherit) and appears ONLY when an explicit override is set, so
  // both the shown and hidden cases are asserted positively (not a vacuous negative).
  const RESET = /reset to default/i;

  it("SHOWS 'Reset to default' only when an explicit run override (true/false) is set", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: "opened", mr_rework_enabled: false })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={vi.fn()}
      />,
    );
    expect(screen.getByRole("button", { name: RESET })).toBeTruthy();
  });

  it("HIDES 'Reset to default' when the run inherits (mr_rework_enabled null)", () => {
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: "opened", mr_rework_enabled: null })}
        busy={false}
        canSteer
        userDefault={true}
        onToggle={vi.fn()}
      />,
    );
    // The checkbox is still present (the panel renders); only the reset affordance is gone.
    expect(screen.getByLabelText(LABEL)).toBeTruthy();
    expect(screen.queryByRole("button", { name: RESET })).toBeNull();
  });

  it("clicking 'Reset to default' calls onToggle(null) to clear the override to inherit", () => {
    const onToggle = vi.fn();
    render(
      <MrReworkPanel
        run={run({ kind: "issue", mr_state: "opened", mr_rework_enabled: true })}
        busy={false}
        canSteer
        userDefault={null}
        onToggle={onToggle}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: RESET }));
    expect(onToggle).toHaveBeenCalledWith(null);
  });

  it("(page wiring) clicking the checkbox calls api.setRunMrRework(id, next) then refreshRun", async () => {
    const refreshRun = vi.fn();
    mockUseRunStream.mockReturnValue({
      run: run({ kind: "issue", status: "completed", mr_iid: 42, mr_state: "opened" }),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun,
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    // getMySettings keeps its factory default (settings.mr_rework_enabled: null), so the
    // effective value falls through to the default-ON state and the checkbox is checked.
    mockApi.setRunMrRework.mockResolvedValue({
      run: run({ kind: "issue", status: "completed", mr_iid: 42, mr_state: "opened", mr_rework_enabled: false }),
    });
    render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    await screen.findByText("Add rate limiting");
    // Effective default-ON → checked; a click sends the flipped value false.
    const cb = await screen.findByLabelText(LABEL);
    await act(async () => {
      fireEvent.click(cb);
    });
    await waitFor(() => expect(mockApi.setRunMrRework).toHaveBeenCalledWith("r1", false));
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });
});

describe("MrReworkPanel — on-demand rework + past-cap surface (PRD #1202)", () => {
  const REWORK_NOW = /rework now/i;
  const CYCLES = /Automatic rework: 5 of 5 cycles used · stopped/;

  // A completed reworkable run whose MR is still open — the canReworkNow shape.
  const reworkable = (over: Partial<Run> = {}) =>
    run({ kind: "issue", status: "completed", mr_iid: 61, mr_state: "opened", ...over });

  function renderPanel(over: Partial<Run>, canSteer = true) {
    return render(
      <MemoryRouter>
        <MrReworkPanel
          run={reworkable(over)}
          busy={false}
          canSteer={canSteer}
          userDefault={null}
          onToggle={vi.fn()}
        />
      </MemoryRouter>,
    );
  }

  it("HIDES 'Rework now' on a still-running run", () => {
    renderPanel({ status: "running", mr_iid: null, mr_state: null });
    expect(screen.queryByRole("button", { name: REWORK_NOW })).toBeNull();
  });

  it("HIDES 'Rework now' for a NON-OWNER (canSteer=false)", () => {
    renderPanel({}, false);
    expect(screen.queryByRole("button", { name: REWORK_NOW })).toBeNull();
  });

  it("HIDES 'Rework now' once the MR is MERGED", () => {
    renderPanel({ mr_state: "merged" });
    expect(screen.queryByRole("button", { name: REWORK_NOW })).toBeNull();
  });

  it("HIDES 'Rework now' on a chat run", () => {
    renderPanel({ kind: "chat" });
    expect(screen.queryByRole("button", { name: REWORK_NOW })).toBeNull();
  });

  it("SHOWS 'Rework now' on a completed ISSUE run with an open MR", () => {
    renderPanel({});
    expect(screen.getByRole("button", { name: REWORK_NOW })).toBeTruthy();
  });

  it("SHOWS 'Rework now' on a completed PROMPT run with an open MR (and the toggle renders too)", () => {
    renderPanel({ kind: "prompt" });
    expect(screen.getByRole("button", { name: REWORK_NOW })).toBeTruthy();
    expect(screen.getByLabelText(/auto-rework/i)).toBeTruthy();
  });

  it("renders the cycles line '5 of 5 cycles used · stopped' from a past-cap run", () => {
    renderPanel({ mr_rework_auto_cycles: 5, mr_rework_auto_cap: 5 });
    expect(screen.getByText(CYCLES)).toBeTruthy();
  });

  it("does NOT render the cycles line when mr_rework_auto_cycles is null/absent", () => {
    renderPanel({});
    expect(screen.queryByText(/cycles used/)).toBeNull();
  });

  it("does NOT append '· stopped' below the cap (2 of 5 cycles used)", () => {
    renderPanel({ mr_rework_auto_cycles: 2, mr_rework_auto_cap: 5 });
    expect(screen.getByText(/Automatic rework: 2 of 5 cycles used$/)).toBeTruthy();
  });

  it("clicking Rework now → Start rework POSTs the TRIMMED guidance and links to the new run", async () => {
    mockApi.startRunRework.mockResolvedValue({
      run: run({ id: "run-new-9", kind: "mr_rework", status: "queued" }),
    });
    renderPanel({});
    fireEvent.click(screen.getByRole("button", { name: REWORK_NOW }));
    const ta = screen.getByLabelText(/guidance \(optional\)/i);
    fireEvent.change(ta, { target: { value: "  focus on error handling  " } });
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /start rework/i }));
    });
    expect(mockApi.startRunRework).toHaveBeenCalledWith("r1", "focus on error handling");
    const link = await screen.findByRole("link", { name: /open the rework run/i });
    expect(link.getAttribute("href")).toBe("/runs/run-new-9");
  });

  it("shows a later rework refusal instead of the previous successful run", async () => {
    mockApi.startRunRework
      .mockResolvedValueOnce({ run: run({ id: "run-first", kind: "mr_rework", status: "queued" }) })
      .mockRejectedValueOnce(new ApiError(409, "a rework is already running for this MR"));
    renderPanel({});
    fireEvent.click(screen.getByRole("button", { name: REWORK_NOW }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /start rework/i }));
    });
    expect(screen.getByRole("link", { name: /open the rework run/i }).getAttribute("href"))
      .toBe("/runs/run-first");

    fireEvent.click(screen.getByRole("button", { name: REWORK_NOW }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /start rework/i }));
    });
    expect(mockApi.startRunRework).toHaveBeenCalledTimes(2);
    expect(screen.getByText("a rework is already running for this MR")).toBeTruthy();
    expect(screen.queryByRole("link", { name: /open the rework run/i })).toBeNull();
  });

  it("a 409 renders the server's message INLINE (role=status), not the page banner", async () => {
    mockApi.startRunRework.mockRejectedValue(
      new ApiError(409, "a rework is already running for this MR"),
    );
    renderPanel({});
    fireEvent.click(screen.getByRole("button", { name: REWORK_NOW }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /start rework/i }));
    });
    const note = await screen.findByText(/a rework is already running for this MR/);
    expect(note).toBeTruthy();
    // The panel renders no role="alert" — a rework-already-running state is not a failure.
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("refuses a guidance body over the 8 KiB cap client-side (Start rework disabled)", () => {
    renderPanel({});
    fireEvent.click(screen.getByRole("button", { name: REWORK_NOW }));
    const ta = screen.getByLabelText(/guidance \(optional\)/i);
    fireEvent.change(ta, { target: { value: "a".repeat(8193) } });
    expect((screen.getByRole("button", { name: /start rework/i }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(/too long/i)).toBeTruthy();
  });

  it("(page wiring) a 409 on Rework now leaves the page-level error banner empty", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    mockApi.startRunRework.mockRejectedValue(new ApiError(409, "nothing new to rework"));
    mockUseRunStream.mockReturnValue({
      run: run({ kind: "issue", status: "completed", mr_iid: 61, mr_state: "opened" }),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    await screen.findByText("Add rate limiting");
    fireEvent.click(screen.getByRole("button", { name: "Run settings ▾" }));
    fireEvent.click(await screen.findByRole("button", { name: REWORK_NOW }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /start rework/i }));
    });
    expect(await screen.findByText(/nothing new to rework/)).toBeTruthy();
    // The page-level actionErr/error Alert (role="alert") never fired — the state stayed
    // inline in the panel (role="status").
    expect(screen.queryByRole("alert")).toBeNull();
  });
});

// issue #279: the completed-hero "report only" chip and the Findings panel are inline in
// the RunView page. These render the whole page (useRunStream mocked) and assert the
// UNTRUSTED report_md is escaped plain text, never a live markup sink.
describe("RunView report-only surfaces (issue #279)", () => {
  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    // JudgePanel fetches its own review on mount; a null review settles it into the
    // never-judged empty state, which is irrelevant to these assertions.
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("renders the 'report only' chip, the deliverable line, and the escaped findings", async () => {
    const { container } = renderPage({
      status: "completed",
      report_only: true,
      report_md: "No unscoped queries found. Two admin reports read cross-tenant by design.",
      branch: null,
      mr_iid: null,
      mr_web_url: null,
      started_at: "2026-01-01T00:00:00Z",
      finished_at: "2026-01-01T00:03:00Z",
    });
    expect(await screen.findByText("report only")).toBeTruthy();
    expect(container.textContent).toContain("Report only — no merge request; findings below.");
    expect(screen.getByText("Findings")).toBeTruthy();
    expect(
      screen.getByText("No unscoped queries found. Two admin reports read cross-tenant by design."),
    ).toBeTruthy();
  });

  it("renders an HTML/markdown payload in report_md as literal text, never as markup", async () => {
    const payload = '<img src=x onerror="alert(1)"> [pwn](javascript:alert(1))';
    const { container } = renderPage({
      status: "completed",
      report_only: true,
      report_md: payload,
      branch: null,
      mr_iid: null,
      mr_web_url: null,
    });
    // The payload is present verbatim as text …
    expect(await screen.findByText(payload)).toBeTruthy();
    // … and nothing in the rendered tree became a live sink from it.
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector('a[href^="javascript"]')).toBeNull();
  });

  it("shows the MR button and no report-only chip for a normal completion", async () => {
    const mrUrl = "https://gitlab.example.com/g/p/-/merge_requests/42";
    const { container } = renderPage({
      status: "completed",
      report_only: false,
      branch: "agent/issue-87",
      mr_iid: 42,
      mr_state: "merged",
      mr_web_url: mrUrl,
    });
    // The MR link is the run's deliverable; its label is split across nodes + an icon,
    // so anchor on the href and the concatenated text.
    const link = await waitFor(() => {
      const a = container.querySelector(`a[href="${mrUrl}"]`);
      if (!a) throw new Error("MR link not rendered yet");
      return a;
    });
    expect(link.textContent).toContain("Open merge request");
    expect(screen.queryByText("report only")).toBeNull();
    expect(screen.queryByText("Findings")).toBeNull();
  });
});

describe("RunView incidental findings summary", () => {
  type Backlog = Awaited<ReturnType<typeof api.listFindings>>;
  function backlog(statuses: string[], runId = "r1", openCount = statuses.filter((s) => s === "open").length): Backlog {
    return {
      bucket: "to_file", repo: "", run: runId, open_count: openCount,
      findings: statuses.map((status, i) => ({
        location: `file-${i}`, repo_id: "repo1", repo_path: "owner/repo",
        status, last_title: `Finding ${i}`, seen_in_runs: 1,
      })),
    };
  }
  function show(over: Partial<Run>, messages: RunMessage[] = []) {
    mockUseRunStream.mockReturnValue({
      run: run(over), messages, connected: true, error: "", submit: vi.fn(),
      refreshRun: vi.fn(), inputs: [], canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
  }

  it("counts returned open rows, ignores global open_count and links to the filtered page", async () => {
    mockApi.listFindings.mockResolvedValue(backlog(["open", "open", "done", "filed"], "r/1 &", 99));
    show({ id: "r/1 &", status: "completed", report_only: true, report_md: "Report result" });
    render(<MemoryRouter initialEntries={["/runs/r%2F1%20%26"]}><RunView /></MemoryRouter>);
    expect(await screen.findByText("Incidental findings: 2 open")).toBeTruthy();
    expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "r/1 &", true);
    expect(screen.getByRole("link", { name: "View findings" }).getAttribute("href")).toBe("/findings?run=r%2F1%20%26");
    expect(screen.getByText("Report result")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Findings" })).toBeTruthy();
  });

  it("hides zero rows, nonterminal runs and fetch errors", async () => {
    mockApi.listFindings.mockResolvedValue(backlog([], "r1", 9));
    show({ status: "completed" });
    const view = render(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "r1", true));
    expect(screen.queryByText(/Incidental findings:/)).toBeNull();
    show({ status: "running" });
    view.rerender(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
    expect(screen.queryByText(/Incidental findings:/)).toBeNull();
    mockApi.listFindings.mockRejectedValue(new Error("offline"));
    show({ id: "r2", status: "failed" });
    view.rerender(<MemoryRouter initialEntries={["/runs/r2"]}><RunView /></MemoryRouter>);
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "r2", true));
    expect(screen.queryByText(/Incidental findings:/)).toBeNull();
  });

  it("refreshes the terminal summary after a feed card is marked done and undone", async () => {
    const finding: RunMessage = {
      seq: 1, kind: "finding", agent: "coder", agent_instance: null, agent_label: null,
      payload: { id: "find-1", title: "Leaked ticker", location: "a.go#loop", labels: [] },
      created_at: "2026-07-05T12:00:00Z",
    };
    mockApi.listFindings
      .mockResolvedValueOnce(backlog(["open"]))
      .mockResolvedValueOnce(backlog([]))
      .mockResolvedValueOnce(backlog(["open"]));
    mockApi.markFindingDone.mockResolvedValue({ status: "done", disposition_id: "disp-1" });
    mockApi.undoFinding.mockResolvedValue({
      location: "a.go#loop", repo_id: "repo1", repo_path: "owner/repo",
      status: "open", last_title: "Leaked ticker", seen_in_runs: 1,
    });
    show({ status: "completed" }, [finding]);
    render(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
    expect(await screen.findByText("Incidental findings: 1 open")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Mark done" }));
    await waitFor(() => expect(screen.queryByText(/Incidental findings:/)).toBeNull());
    expect(mockApi.listFindings).toHaveBeenCalledTimes(2);
    fireEvent.click(screen.getByRole("button", { name: "Undo" }));
    expect(await screen.findByText("Incidental findings: 1 open")).toBeTruthy();
    expect(mockApi.listFindings).toHaveBeenCalledTimes(3);
  });

  it("ignores a response from the previous run", async () => {
    let resolveOld!: (value: Awaited<ReturnType<typeof api.listFindings>>) => void;
    mockApi.listFindings.mockImplementation((_, __, id) => id === "r1"
      ? new Promise((resolve) => { resolveOld = resolve; })
      : Promise.resolve(backlog([], "r2")));
    show({ id: "r1", status: "completed" });
    const view = render(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "r1", true));
    show({ id: "r2", status: "completed" });
    view.rerender(<MemoryRouter initialEntries={["/runs/r2"]}><RunView /></MemoryRouter>);
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalledWith("to_file", undefined, "r2", true));
    await act(async () => resolveOld(backlog(["open"], "r1")));
    expect(screen.queryByText(/Incidental findings:/)).toBeNull();
  });
});

// PRD #377 M2: the failed card surfaces the worker-preserved diff for a GitHub run whose
// branch touched .github/workflows/** (the bot's repo-only PAT can't push it). The block is
// gated on run.preserved_patch on a terminal, non-completed run — the same gate as
// failure_reason — and must read as "valid work preserved", not a crash.
describe("RunView preserved-patch surface (PRD #377)", () => {
  const FRAMING = "Here’s the diff to land as a human PR:";
  const PATCH =
    "diff --git a/.github/workflows/main-guard.yml b/.github/workflows/main-guard.yml\n" +
    "+name: main-guard\n";

  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("renders the framing label and the diff on a failed run with a preserved patch", async () => {
    const { container } = renderPage({
      status: "failed",
      forge_type: "github",
      failure_reason: "Land the preserved diff as a human PR; see docs/github-bot-setup.md.",
      preserved_patch: PATCH,
    });
    // The framing reads as "valid work preserved", not an error.
    expect(await screen.findByText(FRAMING, { exact: false })).toBeTruthy();
    // The diff renders in a monospace <pre> block, verbatim.
    const pre = container.querySelector("pre");
    expect(pre).not.toBeNull();
    expect(pre?.textContent).toContain("diff --git a/.github/workflows/main-guard.yml");
    expect(pre?.textContent).toContain("+name: main-guard");
  });

  it("does not render the diff block on a failed run without a preserved patch", async () => {
    const { container } = renderPage({
      status: "failed",
      forge_type: "github",
      failure_reason: "run timed out after 2h0m0s (RUN_TIMEOUT)",
      preserved_patch: null,
    });
    // Wait for the failure card (the reason) to mount before asserting absence.
    expect(await screen.findByText("run timed out after 2h0m0s (RUN_TIMEOUT)")).toBeTruthy();
    expect(screen.queryByText(FRAMING, { exact: false })).toBeNull();
    expect(container.querySelector("pre")).toBeNull();
  });

  it("does not render the diff block on a completed run even if a patch is present", async () => {
    const { container } = renderPage({
      status: "completed",
      forge_type: "github",
      branch: "agent/issue-87",
      preserved_patch: PATCH,
    });
    expect(await screen.findByText("Run completed")).toBeTruthy();
    expect(screen.queryByText(FRAMING, { exact: false })).toBeNull();
    expect(container.querySelector("pre")).toBeNull();
  });
});

// Issue #1418: the run page surfaces a copyable `uzi run export` CLI hint (+ the capture id)
// beside an AVAILABLE recovery capture, but ONLY for a run in the server-derived needs_landing
// bucket. It mirrors M4's CLI fix — point at `uzi run export` where an available archive
// exists, at the preserved diff otherwise (the run page renders preserved_patch inline in the
// failed hero). So the hint is doubly recoverability-aware: needs_landing AND an available
// capture. The header pill for such a run reads "needs landing" (issue #1418 part A).
describe("RunView landing hint (issue #1418)", () => {
  const RUN_ID = "00000000-0000-4000-8000-000000001418";
  const CAPTURE_ID = "00000000-0000-4000-8000-000000001419";
  const EXPORT_CMD = `uzi run export ${RUN_ID} --output <path> --capture ${CAPTURE_ID}`;

  function archiveSummary(over: Record<string, unknown> = {}) {
    return {
      supported: true,
      legacy: false,
      has_open_hold: false,
      counts: {
        preparing: 0,
        uploading: 0,
        available: 0,
        needs_action: 0,
        expired: 0,
        discarded: 0,
      },
      archives: [],
      ...over,
    };
  }
  function availableCapture(over: Record<string, unknown> = {}) {
    return {
      id: CAPTURE_ID,
      run_id: RUN_ID,
      hold_id: "h1",
      state: "available",
      source_sha: "0123456789abcdef0123456789abcdef01234567",
      created_at: "2026-09-13T00:00:00Z",
      ...over,
    };
  }

  function renderPage(over: Partial<Run>, summary: ReturnType<typeof archiveSummary>) {
    mockUseRunStream.mockReturnValue({
      run: run({ id: RUN_ID, ...over }),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    mockApi.getRunArchives.mockResolvedValue(
      summary as unknown as Awaited<ReturnType<typeof api.getRunArchives>>,
    );
    return render(
      <MemoryRouter initialEntries={[`/runs/${RUN_ID}`]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("shows the capture id + `uzi run export` hint for a needs_landing run with an available capture", async () => {
    renderPage(
      {
        status: "failed",
        forge_type: "github",
        landing_state: "needs_landing",
        failure_reason: "The run failed; its committed work is preserved for you to land.",
      },
      archiveSummary({ archives: [availableCapture()] }),
    );
    // Part A: the header pill reads "needs landing", not "failed".
    expect(await screen.findByText("needs landing")).toBeTruthy();
    // Part B: the copyable CLI hint with the real run + capture ids, and the capture id as text.
    expect(await screen.findByText(EXPORT_CMD)).toBeTruthy();
    expect(screen.getByText(/Capture id:/)).toBeTruthy();
    const section = document.getElementById("recovery-archives") as HTMLElement;
    expect(within(section).getByRole("button", { name: "Copy" })).toBeTruthy();
    // The existing download link is untouched — the hint sits ALONGSIDE it.
    expect(within(section).getByRole("link", { name: "Export archive" })).toBeTruthy();
  });

  it("shows NO export hint for a needs_landing run with only a preserved_patch (no available capture)", async () => {
    renderPage(
      {
        status: "failed",
        forge_type: "github",
        landing_state: "needs_landing",
        failure_reason: "Land the preserved diff as a human PR.",
        preserved_patch:
          "diff --git a/.github/workflows/x.yml b/.github/workflows/x.yml\n+name: x\n",
      },
      // No captures at all — the preserved_patch is the recovery path here.
      archiveSummary({ archives: [] }),
    );
    // The preserved-patch inline block still renders in the failed hero (the recovery path).
    expect(
      await screen.findByText("Here’s the diff to land as a human PR:", { exact: false }),
    ).toBeTruthy();
    // ...but there is no CLI export hint, because export can read nothing without a capture.
    expect(screen.queryByText(/uzi run export/)).toBeNull();
    expect(screen.queryByText(/Capture id:/)).toBeNull();
  });

  it("renders the recovery panel WITHOUT the export hint for a non-needs_landing run with retained captures", async () => {
    renderPage(
      { status: "completed", branch: "agent/issue-87", landing_state: "none" },
      archiveSummary({ archives: [availableCapture()] }),
    );
    // Ordinary recovery-archive rendering is unchanged: the download link is present...
    expect(await screen.findByRole("link", { name: "Export archive" })).toBeTruthy();
    // ...but the needs_landing-only CLI hint is absent.
    expect(screen.queryByText(/uzi run export/)).toBeNull();
    expect(screen.queryByText(/Capture id:/)).toBeNull();
  });
});

describe("RunHeading — the forge issue title carries no format characters (#124)", () => {
  it("strips bidi/zero-width characters, and keeps the iid beside them", () => {
    const { container } = render(
      <RunHeading
        run={run({
          issue_title: "Fix the \u202Eparser\u200B bug",
          issue_iid: 7,
        })}
      />,
    );
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(screen.getByText("Fix the parser bug")).toBeTruthy();
    expect(screen.getByText("#7")).toBeTruthy();
  });
});

describe("JudgePanel (PRD #46 M4)", () => {
  function review(over: Partial<RunReview> = {}): RunReview {
    return {
      id: "rev1",
      target_run_id: "r1",
      verdict: "issues",
      summary_md: "Lost time to a missing tool.",
      judge_model: "haiku",
      status: "complete",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-01T00:00:00Z",
      recommendations: [
        {
          id: "rc1",
          category: "install_worker_tool",
          target: "shellcheck",
          rationale_md: "hit command not found twice",
          confidence: "high",
          created_at: "2026-01-01T00:00:00Z",
        },
      ],
      filed_issues: [],
      // PRD #94/#1183: default to an untriaged review (every rec reads "To triage"). The
      // triage bar reads these server counts directly — the panel never re-derives them.
      dispositions: [],
      triage: {
        total: 1,
        todo: 1,
        filed: 0,
        done: 0,
        dismissed: 0,
        false_positives: 0,
      },
      ...over,
    };
  }

  it("renders the verdict chip + recommendations for a judged run", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    render(<JudgePanel run={run({ status: "completed" })} />);

    expect(await screen.findByText("Issues found")).toBeTruthy();
    expect(screen.getByText("Lost time to a missing tool.")).toBeTruthy();
    expect(screen.getByText("Install a worker tool")).toBeTruthy();
    expect(screen.getByText("shellcheck")).toBeTruthy();
    expect(screen.getByText("hit command not found twice")).toBeTruthy();
    expect(mockApi.getRunReview).toHaveBeenCalledWith("r1");
  });

  it("renders the judge run cost/time strip when the judge posted usage (PRD #69 M6)", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        judge_run: {
          judge_run_id: "judge-1",
          claimed_at: "2026-01-01T00:00:00Z",
          started_at: "2026-01-01T00:00:05Z",
          finished_at: "2026-01-01T00:00:19Z", // 14s
          usage: {
            input_tokens: 48200,
            cache_read_tokens: 12800,
            cache_creation_tokens: 3100,
            output_tokens: 1840,
            cost_usd: 0.42,
            cost_status: "metered" as const, // PRD #1429 M1 (D7)
          },
        },
      }),
    });
    const { container } = render(<JudgePanel run={run({ status: "completed" })} />);

    const strip = await waitFor(() => {
      const el = container.querySelector('[aria-label="Judge run cost and time"]');
      expect(el).not.toBeNull();
      return el as HTMLElement;
    });
    const text = strip.textContent ?? "";
    // The four tiles: tokens in/out (formatTokens), duration (14s), cost (formatCost).
    expect(text).toContain("Tokens in");
    expect(text).toContain("48.2k"); // formatTokens(48200)
    expect(text).toContain("Tokens out");
    expect(text).toContain("1.8k"); // formatTokens(1840) → "1.8k"
    expect(text).toContain("Duration");
    expect(text).toContain("Cost");
    expect(text).toContain("$0.42");
  });

  it("omits the judge cost/time strip for a pre-feature judge with null usage (PRD #69 M6)", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        judge_run: {
          judge_run_id: "judge-1",
          claimed_at: "2026-01-01T00:00:00Z",
          started_at: "2026-01-01T00:00:05Z",
          finished_at: "2026-01-01T00:00:19Z",
          usage: null, // no run_usage row ⇒ no strip, never a fabricated 0
        },
      }),
    });
    const { container } = render(<JudgePanel run={run({ status: "completed" })} />);

    // Wait for the panel to settle (the verdict chip renders), THEN assert no strip.
    await screen.findByText("Issues found");
    expect(container.querySelector('[aria-label="Judge run cost and time"]')).toBeNull();
  });

  it("renders review markdown as elements while keeping raw HTML inert", async () => {
    // summary_md now renders through the shared hardened <Markdown> (same as plan_md):
    // markdown syntax becomes real elements, but raw HTML stays INERT text because the
    // pipeline carries NO rehype-raw. So `**not bold**` is a <strong>, while the
    // <img onerror> string never becomes an <img> node (nothing to fire onerror on).
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        summary_md: "<img src=x onerror=alert(1)> **not bold**",
        recommendations: [],
      }),
    });
    const { container } = render(
      <JudgePanel run={run({ status: "completed" })} />,
    );

    // The bold markdown became a real <strong>.
    const strong = await waitFor(() => {
      const el = container.querySelector("strong");
      expect(el).not.toBeNull();
      return el!;
    });
    expect(strong.textContent).toBe("not bold");
    // The raw HTML did NOT become a real element / active script.
    expect(container.querySelector("img")).toBeNull();
    expect(container.querySelector("script")).toBeNull();
    // The <img ...> markup survives as inert text on the page.
    expect(container.textContent).toContain("<img src=x onerror=alert(1)>");
  });

  it("renders summary_md and rationale_md markdown as elements (bold/list/code/link)", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        summary_md: "**bold** and `code`\n\n- bullet\n\n[label](https://example.com)",
        recommendations: [
          {
            id: "rc1",
            category: "install_worker_tool",
            target: "shellcheck",
            rationale_md: "**why** and `cmd`\n\n- reason\n\n[docs](https://example.com)",
            confidence: "high",
            created_at: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    });
    const { container } = render(<JudgePanel run={run({ status: "completed" })} />);

    await screen.findByText("Issues found");

    // Both surfaces (summary + the one rationale) render markdown elements.
    const strongs = [...container.querySelectorAll("strong")].map((s) => s.textContent);
    expect(strongs).toContain("bold");
    expect(strongs).toContain("why");
    const codes = [...container.querySelectorAll("code")].map((c) => c.textContent);
    expect(codes).toContain("code");
    expect(codes).toContain("cmd");
    const items = [...container.querySelectorAll("li")].map((li) => (li.textContent ?? "").trim());
    expect(items).toContain("bullet");
    expect(items).toContain("reason");
    // Links are real anchors, forced external.
    const links = [...container.querySelectorAll("a")].filter(
      (a) => a.getAttribute("href") === "https://example.com",
    );
    expect(links.length).toBe(2);
    for (const a of links) {
      expect(a.getAttribute("target")).toBe("_blank");
      expect(a.getAttribute("rel")).toBe("noopener noreferrer");
    }
  });

  it("neutralizes dangerous URL schemes in judge markdown links", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        summary_md: "[x](javascript:alert(1)) and [y](data:text/html,evil)",
        recommendations: [],
      }),
    });
    const { container } = render(<JudgePanel run={run({ status: "completed" })} />);

    await screen.findByText("Issues found");
    // No active link carries a dangerous scheme — urlTransform + schemeIsDangerous strip it.
    expect(container.querySelector('a[href^="javascript:"]')).toBeNull();
    expect(container.querySelector('a[href^="data:"]')).toBeNull();
  });

  it("keeps raw <script>/<img onerror> in summary_md AND rationale_md inert", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        summary_md: "<script>alert(1)</script> and <img src=x onerror=alert(1)>",
        recommendations: [
          {
            id: "rc1",
            category: "install_worker_tool",
            target: "shellcheck",
            rationale_md: "<script>alert(2)</script> and <img src=y onerror=alert(2)>",
            confidence: "high",
            created_at: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    });
    const { container } = render(<JudgePanel run={run({ status: "completed" })} />);

    await screen.findByText("Issues found");
    // No rehype-raw: neither surface produces a live script or image node.
    expect(container.querySelector("script")).toBeNull();
    expect(container.querySelector("img")).toBeNull();
  });

  it("renders nothing for empty/whitespace summary_md and rationale_md", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        summary_md: "   ",
        recommendations: [
          {
            id: "rc1",
            category: "install_worker_tool",
            target: "shellcheck",
            rationale_md: "",
            confidence: "high",
            created_at: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    });
    const { container } = render(<JudgePanel run={run({ status: "completed" })} />);

    // The panel still renders (positive anchor) but the .trim() guards suppress the
    // empty markdown surfaces entirely — no empty prose box on either field.
    await screen.findByText("Issues found");
    expect(container.querySelector(".judge-prose")).toBeNull();
  });

  // Issue #124. React escaping (pinned above) does not touch Unicode format characters,
  // and the api's review-ingest scrub dropped Cc only — Cc and Cf are disjoint — so a bidi
  // override reached the browser intact and the browser's bidi algorithm honours it. Ingest
  // strips Cf now; rows stored before that still arrive carrying it. The rendered text is
  // what a human READS, so that is what gets asserted.
  it("strips bidi/zero-width characters out of judge free text before rendering (#124)", async () => {
    const RLO = "\u202E"; // RIGHT-TO-LEFT OVERRIDE — reorders the line that follows it
    const ZWSP = "\u200B"; // zero-width space — also defeats search over the rendered text
    // EVERY judge-derived free-text field in this fixture carries a hostile character, and
    // that is the point rather than thoroughness. The whole-subtree assertion below can only
    // see a field the FIXTURE makes hostile — so while `judge_model` sat here as the clean
    // literal "haiku", the case passed with that field unstripped and the comment's promise
    // ("a new judge field added to this panel without the strip fails here") was false. It
    // survived four #124 commits in that blind spot. A field added to the DTO must be added
    // here too, or this case silently stops covering it.
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        summary_md: `The review ${RLO}approved this change`,
        judge_model: `hai${RLO}ku`,
        recommendations: [
          {
            id: "rc1",
            category: "install_worker_tool",
            target: `shell${ZWSP}check`,
            rationale_md: `hit ${RLO}command not found`,
            confidence: "high",
            created_at: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    });
    const { container } = render(
      <JudgePanel run={run({ status: "completed" })} />,
    );
    // The await must resolve whether or not the strip works. Awaiting the CLEANED text
    // here would make a mutation red at a 5s findByText timeout instead of at the
    // assertion below — a red that looks like proof and measures something else. The
    // verdict chip is a closed enum, so it is on screen in both states.
    await screen.findByText("Issues found");

    // Nothing in the panel's rendered text carries a character from either category,
    // asserted over the WHOLE subtree. The guarantee is exactly as wide as the fixture is
    // hostile — see the note above; it is not "any new field is covered automatically".
    // Asserted FIRST, so it is what a mutation reds on.
    const rendered = container.textContent ?? "";
    expect(rendered).not.toMatch(/[\p{Cf}]/u);
    expect(rendered).toContain("The review approved this change");
    expect(rendered).toContain("hit command not found");
    // The target renders as the searchable string, not one with an invisible seam in it.
    expect(screen.getByText("shellcheck")).toBeTruthy();
    expect(rendered).toContain("via haiku");
  });

  it("offers Run judge for an unjudged run and enqueues a re-run", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    mockApi.rerunJudge.mockResolvedValue({
      run: run({ id: "judge1", kind: "judge", status: "queued" }),
    });
    render(<JudgePanel run={run({ status: "failed" })} />);

    const btn = await screen.findByText("Run judge");
    expect(screen.getByText(/hasn't been judged yet/i)).toBeTruthy();
    fireEvent.click(btn);
    expect(mockApi.rerunJudge).toHaveBeenCalledWith("r1");
    // "Judge re-queued" verbatim, and ONLY on this arm: the note is armed here by the
    // local optimistic flag, set right after THIS tab's POST resolved and before any
    // fetch has returned — the one place the panel actually knows the viewer re-queued
    // it. Two matches because the sr-only live region carries the same sentence.
    const requeued = await screen.findAllByText(
      "Judge re-queued — the new verdict will appear here when it finishes.",
    );
    expect(requeued).toHaveLength(2);
  });

  // ── Pending judge (PRD #119) ──────────────────────────────────────────────────────────
  // The panel's two "no verdict" causes are opposite affordances: nobody is judging this
  // (offer the button) vs a judge is already coming (say so, and take the button away —
  // its only possible outcome is the 409 from the one-active-judge-per-target index).
  const pending = (state: "scheduled" | "running") => ({
    state,
    enqueued_at: "2026-03-01T00:00:00Z",
  });

  it("shows the scheduled copy and a disabled button for an unjudged run with a judge queued (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: pending("scheduled") });
    render(<JudgePanel run={run({ status: "failed" })} />);

    const btn = await screen.findByRole("button", { name: "Judge scheduled" });
    expect((btn as HTMLButtonElement).disabled).toBe(true);
    // Twice: the visible paragraph, and the sr-only live region that is the only thing
    // announcing this state to a screen reader (the button carrying it is disabled, so
    // it is out of the tab order and cannot be reached to hear the label).
    expect(
      screen.getAllByText("Judge scheduled — the verdict will appear here when it finishes."),
    ).toHaveLength(2);
    // The never-judged copy is the OTHER cause and must not appear for this one.
    expect(screen.queryByText(/hasn't been judged yet/i)).toBeNull();
    // The redundant click is gone: pressing the disabled button fires no POST.
    fireEvent.click(btn);
    expect(mockApi.rerunJudge).not.toHaveBeenCalled();
  });

  it("shows the in-progress copy and a disabled button once a worker has the judge (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: pending("running") });
    render(<JudgePanel run={run({ status: "failed" })} />);

    const btn = await screen.findByRole("button", { name: "Judge running…" });
    expect((btn as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getAllByText("Judge in progress…")).toHaveLength(2);
    fireEvent.click(btn);
    expect(mockApi.rerunJudge).not.toHaveBeenCalled();
  });

  // The live region itself, asserted by NAME rather than only through the two-match
  // counts above: those pass for any second copy of the string, including a visible one.
  // What a screen reader needs is specifically an sr-only polite status region that was
  // ALREADY MOUNTED before the text arrived — a region created in the same render as its
  // first message is typically silent, and looks perfectly correct in the DOM.
  it("announces the pending state through an sr-only region mounted before its text (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const { rerender } = render(<JudgePanel run={run({ status: "failed" })} />);
    await screen.findByText(/hasn't been judged yet/i);

    const live = document.querySelector('span.sr-only[role="status"]') as HTMLElement;
    expect(live).toBeTruthy();
    expect(live.getAttribute("aria-live")).toBe("polite");
    // Mounted and EMPTY while nothing is in flight.
    expect(live.textContent).toBe("");

    // A judge appears on the next fetch: the SAME node gains the text, which is the
    // change assistive tech announces.
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: pending("running") });
    rerender(<JudgePanel run={run({ id: "r2", status: "failed" })} />);
    await screen.findByRole("button", { name: "Judge running…" });
    expect(document.querySelector('span.sr-only[role="status"]')!.textContent).toBe(
      "Judge in progress…",
    );
  });

  // Exactly ONE region carries the sentence: two live regions on the same string make a
  // screen reader say it twice, so the visible paragraph must stay purely visual.
  it("does not double-announce the pending copy (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: pending("scheduled") });
    render(<JudgePanel run={run({ status: "completed" })} />);
    await screen.findByRole("button", { name: "Judge scheduled" });

    const regions = [...document.querySelectorAll('[role="status"][aria-live="polite"]')];
    const carrying = regions.filter((r) => /A judge is scheduled/.test(r.textContent ?? ""));
    expect(carrying).toHaveLength(1);
    expect((carrying[0] as HTMLElement).classList.contains("sr-only")).toBe(true);
  });

  // The survives-a-reload case, and the reason it is asserted on a FRESH mount with no
  // click in the test: before #119 the re-queued note and the disabled button came from a
  // local flag that only existed in the tab that pressed the button, so any other viewer —
  // or the same viewer after a reload — was re-offered an action that would only 409.
  it("shows the re-judge-in-flight note over an existing verdict on a fresh mount (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: pending("running") });
    render(<JudgePanel run={run({ status: "completed" })} />);

    const btn = await screen.findByRole("button", { name: "Judge running…" });
    expect((btn as HTMLButtonElement).disabled).toBe(true);
    // NEUTRAL wording on this arm, and that is the point of asserting it on a fresh
    // mount with no click: all the panel knows here is that the SERVER reports an active
    // judge. It may have been auto-enqueued at the terminal transition, or started by
    // another admin. "Judge re-queued" would tell this viewer they did something they
    // did not do — and it is in the wrong tense besides, sitting next to a button that
    // reads "Judge running…".
    expect(
      screen.getAllByText("A judge is running for this run — the new verdict will appear here when it finishes."),
    ).toHaveLength(2);
    expect(screen.queryByText(/re-queued/i)).toBeNull();
    // The existing verdict keeps rendering underneath it.
    expect(screen.getByText("Issues found")).toBeTruthy();
  });

  // The scheduled sibling of the arm above: the note tracks pendingJudge.state, so it
  // agrees with the button rather than describing a judge that is already running.
  it("says SCHEDULED, not running, while the server-truth judge is still queued (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: pending("scheduled") });
    render(<JudgePanel run={run({ status: "completed" })} />);

    await screen.findByRole("button", { name: "Judge scheduled" });
    expect(
      screen.getAllByText("A judge is scheduled for this run — the new verdict will appear here when it finishes."),
    ).toHaveLength(2);
    expect(screen.queryByText(/re-queued/i)).toBeNull();
  });

  // The other arm, on the same panel state: once THIS tab has fired the POST — and only
  // until the next fetch answers — "Judge re-queued" is an accurate claim and is kept
  // verbatim. Same note, different sentence, because the two arms know different facts.
  it("keeps the re-queued wording for this tab's own optimistic click (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.rerunJudge.mockResolvedValue({
      run: run({ id: "judge1", kind: "judge", status: "queued" }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Re-run judge"));
    expect(
      await screen.findAllByText("Judge re-queued — the new verdict will appear here when it finishes."),
    ).toHaveLength(2);
    // Not the neutral server-truth sentence: nothing on the wire said a judge is active.
    expect(screen.queryByText(/A judge is (scheduled|running) for this run/)).toBeNull();
  });

  // The TOCTOU backstop. The button is disabled whenever the last fetch saw a pending
  // judge, but that answer is point-in-time: an auto-judge can enqueue between the fetch
  // and the click. That 409 is absorbed — re-fetch, converge to pending — because the user
  // asked for a judge and a judge is running; that is not an error to show them.
  it("absorbs the already-active 409 into a re-fetch that converges to the pending state (#119)", async () => {
    const { ApiError } = await import("../lib/api");
    mockApi.getRunReview
      .mockResolvedValueOnce({ review: review(), pending_judge: null })
      .mockResolvedValue({ review: review(), pending_judge: pending("running") });
    mockApi.rerunJudge.mockRejectedValue(
      new ApiError(409, "a judge run is already in progress for this run"),
    );
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Re-run judge"));

    // The panel converged to the server's answer…
    const btn = await screen.findByRole("button", { name: "Judge running…" });
    expect((btn as HTMLButtonElement).disabled).toBe(true);
    // …and the raw 409 never reached the user as an error.
    expect(screen.queryByText(/already in progress/i)).toBeNull();
  });

  // The route answers 409 for a SECOND reason — ErrJudgeDisabled — and that one must still
  // surface: a user who turned the judge off has to see why nothing happened. Absorbing
  // every 409 would swallow it into a silent, pointless re-fetch.
  it("still surfaces the judge-disabled 409 rather than absorbing it (#119)", async () => {
    const { ApiError } = await import("../lib/api");
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.rerunJudge.mockRejectedValue(new ApiError(409, "run judging is disabled"));
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Re-run judge"));
    expect(await screen.findByText(/run judging is disabled/i)).toBeTruthy();
  });

  it("surfaces a non-409 re-run error", async () => {
    const { ApiError } = await import("../lib/api");
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.rerunJudge.mockRejectedValue(new ApiError(500, "internal error"));
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Re-run judge"));
    expect(await screen.findByText(/internal error/i)).toBeTruthy();
    // A failed enqueue leaves the action available — nothing is in flight.
    const btn = await screen.findByRole("button", { name: "Re-run judge" });
    expect((btn as HTMLButtonElement).disabled).toBe(false);
  });

  // The poll, on fake timers SCOPED to this test (every JudgePanel test that uses them
  // restores real timers in a finally). This is the happy path where the swap and the stop
  // coincide: one response carries both the new verdict and a cleared pending_judge. The
  // two are independent, though — a stop with no swap is the next case, and a swap with no
  // stop is "keeps polling while the judge is still active" below — so read this one as
  // "the verdict reaches the panel", not as "a landed verdict is what ends the poll" (it
  // is not: only a cleared pending_judge or the cap stops it).
  it("polls while a judge is pending and swaps to the verdict when it lands (#119)", async () => {
    vi.useFakeTimers();
    try {
      mockApi.getRunReview
        .mockResolvedValueOnce({ review: null, pending_judge: pending("running") })
        .mockResolvedValue({
          review: review({ updated_at: "2026-03-02T00:00:00Z" }),
          pending_judge: null,
        });
      render(<JudgePanel run={run({ status: "failed" })} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getAllByText("Judge in progress…")).toHaveLength(2);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      expect(screen.getByText("Issues found")).toBeTruthy();
      expect(screen.getByText("Lost time to a missing tool.")).toBeTruthy();
      // Pending cleared, so the action is offered again.
      const btn = screen.getByRole("button", { name: "Re-run judge" });
      expect((btn as HTMLButtonElement).disabled).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("stops polling when a judge leaves the active set without producing a review (#119)", async () => {
    vi.useFakeTimers();
    try {
      // A judge that fails/cancels: pending_judge clears and updated_at never moves,
      // because there is no review at all. Only the cleared pending can end this poll.
      mockApi.getRunReview
        .mockResolvedValueOnce({ review: null, pending_judge: pending("scheduled") })
        .mockResolvedValue({ review: null, pending_judge: null });
      render(<JudgePanel run={run({ status: "failed" })} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(
        screen.getAllByText("Judge scheduled — the verdict will appear here when it finishes."),
      ).toHaveLength(2);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      // Back to the genuine never-judged state, with a live button.
      expect(screen.getByText(/hasn't been judged yet/i)).toBeTruthy();
      expect((screen.getByRole("button", { name: "Run judge" }) as HTMLButtonElement).disabled).toBe(
        false,
      );

      // And the poll really stopped: no further fetches after the stop condition.
      const callsAfterStop = mockApi.getRunReview.mock.calls.length;
      await act(async () => {
        await vi.advanceTimersByTimeAsync(20_000);
      });
      expect(mockApi.getRunReview.mock.calls.length).toBe(callsAfterStop);
    } finally {
      vi.useRealTimers();
    }
  });

  // The reload-mid-re-judge journey, which is the headline case #119 exists for: the poll
  // now starts from SERVER truth, so it can begin on a mount that already has a verdict on
  // screen. The baseline the poll compares against therefore has to be seeded by the FETCH,
  // not only by a click — otherwise tick 1 compares the old, already-displayed verdict
  // against a null baseline, calls it "landed", and kills the interval on its first tick
  // while the judge that will actually replace it is still running.
  it("keeps polling across ticks that re-serve the SAME old verdict on a fresh mount (#119)", async () => {
    vi.useFakeTimers();
    try {
      const old = review({ updated_at: "2026-03-01T00:00:00Z", summary_md: "The old verdict." });
      mockApi.getRunReview.mockResolvedValue({ review: old, pending_judge: pending("running") });
      render(<JudgePanel run={run({ status: "completed" })} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByText("The old verdict.")).toBeTruthy();
      expect(
        (screen.getByRole("button", { name: "Judge running…" }) as HTMLButtonElement).disabled,
      ).toBe(true);

      // Three ticks that all re-serve the SAME verdict with the judge still active. The
      // poll must survive every one of them: nothing has changed since the mount fetch.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(12_000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(4);
      expect(screen.getByText("The old verdict.")).toBeTruthy();

      // Now the judge finishes and the new verdict lands.
      mockApi.getRunReview.mockResolvedValue({
        review: review({ updated_at: "2026-03-02T00:00:00Z", summary_md: "The NEW verdict." }),
        pending_judge: null,
      });
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(5);
      expect(screen.getByText("The NEW verdict.")).toBeTruthy();
      expect(screen.queryByText("The old verdict.")).toBeNull();
      const btn = screen.getByRole("button", { name: "Re-run judge" });
      expect((btn as HTMLButtonElement).disabled).toBe(false);
      // Pending cleared, so the poll is done.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(20_000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(5);
    } finally {
      vi.useRealTimers();
    }
  });

  // The ordering the API actually has: PostReview authorizes against the caller's STILL
  // ACTIVE judge run (workersvc/judge_review.go authorizeJudgeTrace), so the review row is
  // written BEFORE the judge leaves the active set — the worker reports completion later.
  // A tick landing in that window legitimately sees (fresh review, pending_judge non-null),
  // and it must swap the panel WITHOUT stopping: stopping there freezes a disabled
  // "Judge running…" button over the verdict that already arrived.
  it("swaps to a landed verdict but keeps polling while the judge is still active (#119)", async () => {
    vi.useFakeTimers();
    try {
      const fresh = review({ updated_at: "2026-03-02T00:00:00Z", summary_md: "The NEW verdict." });
      mockApi.getRunReview
        .mockResolvedValueOnce({ review: null, pending_judge: pending("running") })
        // Tick 1: the verdict is written, the judge run has not gone terminal yet.
        .mockResolvedValueOnce({ review: fresh, pending_judge: pending("running") })
        // Tick 2+: the worker's completion report landed.
        .mockResolvedValue({ review: fresh, pending_judge: null });
      render(<JudgePanel run={run({ status: "failed" })} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getAllByText("Judge in progress…")).toHaveLength(2);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      // The verdict swapped in…
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(2);
      expect(screen.getByText("The NEW verdict.")).toBeTruthy();
      // …and the panel still reports the judge as active, because the server does.
      expect(
        (screen.getByRole("button", { name: "Judge running…" }) as HTMLButtonElement).disabled,
      ).toBe(true);

      // The poll did NOT stop on the landed verdict: tick 2 runs and sees pending clear.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(3);
      const btn = screen.getByRole("button", { name: "Re-run judge" });
      expect((btn as HTMLButtonElement).disabled).toBe(false);

      // …and once pending cleared, it stopped.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(20_000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(3);
    } finally {
      vi.useRealTimers();
    }
  });

  // ── The poll-try cap (#119) ───────────────────────────────────────────────────────────
  // The cap is the LAST stop condition: a judge that neither produces a verdict nor leaves
  // the active set would otherwise be polled every 4s for the life of the tab. In
  // production it is JUDGE_POLL_MAX_TRIES = 150 (× 4s ≈ 10 minutes, chosen because the old
  // 15-try (~1 min) cap gave up on judges that were still running). The two tests below
  // assert the EXACT stop boundary — 1 mount fetch + N ticks, then one more tick trips the
  // cap and no later tick fires — rather than "eventually stops", because an off-by-a-lot
  // cap still "stops".
  //
  // 🔴 THEY DRIVE THE CAP THROUGH THE `pollMaxTries` PROP AT 5, NOT THE PRODUCTION 150
  // (issue #227). The stop MECHANISM is identical at any cap, and exercising it at 5 costs
  // ~5 fake-timer turns instead of 149. That 149-turn chain — one `advanceTimersByTimeAsync(149
  // * 4000)` inside a single `it()`, each turn flushing a mocked promise + a React `act` —
  // was these two tests' whole cost: ~4228 ms mean in the full suite, >49000 ms under CPU
  // contention (PRD #103 M5 MR-C, `probes/prd-103-mrc-tester-tt/`), and it forced a per-test
  // 120000 timeout while the other 1658 tests kept the 20000 default. Splitting the file did
  // not help (solo was SLOWER); reducing the ITERATION COUNT is the fix, so with it gone the
  // per-test caps come off and these inherit the suite-wide 20000. The production value 150 is
  // no longer asserted through timers here — it is pinned directly by the timer-free test
  // below, so a change to the default still reddens the suite.
  it("pins the production poll-try cap default", () => {
    // Guards the value the mechanism tests deliberately do NOT drive (they use pollMaxTries=5).
    expect(JUDGE_POLL_MAX_TRIES).toBe(150);
  });

  it("stops after the poll-try cap when a pending judge never clears (#119)", async () => {
    vi.useFakeTimers();
    try {
      // ONE object, reused for every response: setPendingJudge with an identical reference
      // lets React bail out of the re-render, so this is ticks of poll, not re-renders.
      const stuck = { review: null, pending_judge: pending("running") };
      mockApi.getRunReview.mockResolvedValue(stuck);
      render(<JudgePanel run={run({ status: "failed" })} pollMaxTries={5} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      // The mount fetch, and nothing else yet.
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(1);

      // One tick short of the cap (4 ticks → tries=4 < 5): still polling.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4 * 4000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(5);

      // The 5th tick (tries=5 >= 5) trips the cap.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(6);

      // And it is really over — half an hour of ticks adds nothing. Without the cap the
      // interval would keep firing, because `polling` stays true while pendingJudge holds
      // its last non-null value: the effect never re-runs, so its cleanup never runs.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(30 * 60_000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(6);
    } finally {
      vi.useRealTimers();
    }
  });

  // The same bound on the FETCH-FAILURE path, which is a separate `clearInterval` in the
  // `!next` branch — and one that could not have existed before #119. The effect used to
  // key on `queued` alone, so `setQueued(false)` re-ran the effect and the cleanup stopped
  // the timer. Now it keys on `polling = queued || pendingJudge !== null`, which stays TRUE
  // over a permanently-failing endpoint (pendingJudge keeps its last non-null value and no
  // response ever arrives to change it). The explicit clearInterval there is the ONLY thing
  // that ever stops a /review that fails forever.
  it("stops after the same poll-try cap when every poll tick FAILS (#119)", async () => {
    vi.useFakeTimers();
    try {
      // The mount fetch must SUCCEED and report a pending judge, or the poll never arms.
      mockApi.getRunReview
        .mockResolvedValueOnce({ review: null, pending_judge: pending("running") })
        .mockRejectedValue(new Error("network down"));
      render(<JudgePanel run={run({ status: "failed" })} pollMaxTries={5} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(1);
      // The in-flight state the panel is showing while the endpoint is dead — the reason
      // the failure is swallowed rather than banner-ed.
      expect(screen.getAllByText("Judge in progress…")).toHaveLength(2);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(4 * 4000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(5);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(6);

      // 🔴 This is the assertion that reddens if the `clearInterval` in the `!next` branch
      // is dropped: setQueued(false) alone does not stop this timer.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(30 * 60_000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(6);
    } finally {
      vi.useRealTimers();
    }
  });

  // The rollout-skew normalization has TWO sites, and this is the POLL one. The mount-fetch
  // site is covered by "treats an absent pending_judge…" below; this covers the case where
  // the panel mounts against an api that HAS the key (so the poll arms) and a later tick is
  // served by a pod that does NOT — exactly what a rolling api deploy produces mid-poll.
  // Without `next.pending_judge ?? null` the poll writes `undefined` into state, and
  // `pendingJudge !== null` is true for undefined, so the button label walks into
  // `pendingJudge.state` and throws during render — AND the poll never stops, because
  // `nextPending === null` is false too.
  it("normalizes an absent pending_judge on a POLL tick, not just on the mount fetch (#119)", async () => {
    vi.useFakeTimers();
    try {
      mockApi.getRunReview.mockResolvedValueOnce({
        review: review({ updated_at: "2026-03-01T00:00:00Z", summary_md: "The old verdict." }),
        pending_judge: pending("running"),
      });
      render(<JudgePanel run={run({ status: "completed" })} />);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(screen.getByText("The old verdict.")).toBeTruthy();
      expect(
        (screen.getByRole("button", { name: "Judge running…" }) as HTMLButtonElement).disabled,
      ).toBe(true);

      // The mid-poll response from the OLDER api: the key is absent entirely.
      mockApi.getRunReview.mockResolvedValue({
        review: review({ updated_at: "2026-03-02T00:00:00Z", summary_md: "The NEW verdict." }),
      } as unknown as Awaited<ReturnType<typeof api.getRunReview>>);
      await act(async () => {
        await vi.advanceTimersByTimeAsync(4000);
      });

      // It converged instead of throwing: verdict swapped, pending treated as cleared.
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(2);
      expect(screen.getByText("The NEW verdict.")).toBeTruthy();
      expect(screen.queryByText("The old verdict.")).toBeNull();
      const btn = screen.getByRole("button", { name: "Re-run judge" });
      expect((btn as HTMLButtonElement).disabled).toBe(false);

      // …and an absent key is a CLEARED pending, so the poll stopped on it.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(20_000);
      });
      expect(mockApi.getRunReview).toHaveBeenCalledTimes(2);
    } finally {
      vi.useRealTimers();
    }
  });

  // Rollout skew: api and web are separate Deployments, so a web pod can talk to an api
  // that predates the pending_judge key. The key is then ABSENT, destructuring to
  // undefined — and `undefined !== null` is true, so every `pendingJudge !== null` guard
  // walks straight into `pendingJudge.state` and throws during render. There is no
  // ErrorBoundary in web/src, so that TypeError unmounts the whole app over a missing
  // optional field. api/internal/uzicli/client_runs.go handles the same skew on the CLI side.
  it("treats an absent pending_judge as no pending judge rather than throwing (#119)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review() } as unknown as Awaited<
      ReturnType<typeof api.getRunReview>
    >);
    render(<JudgePanel run={run({ status: "completed" })} />);

    const btn = await screen.findByRole("button", { name: "Re-run judge" });
    expect((btn as HTMLButtonElement).disabled).toBe(false);
    expect(screen.getByText("Issues found")).toBeTruthy();
  });

  it("renders nothing for an ineligible kind (chat) and never fetches a review", async () => {
    const { container } = render(
      <JudgePanel run={run({ kind: "chat", status: "completed" })} />,
    );
    expect(container.textContent).toBe("");
    expect(mockApi.getRunReview).not.toHaveBeenCalled();
  });

  // Regression for the coordinate-key mismatch (web-ux blocking): a recommendation with a
  // PERSISTED filed link (from ReviewDTO.filed_issues on reload) must render the filed ROW
  // with the issue link, NOT the idle "File issue" button. Same-session smoke missed this
  // because the just-filed LOCAL state masked it; only a persisted link exercises coordKey.
  it("renders a persisted filed link as the filed row, not the idle button", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        filed_issues: [
          {
            category: "install_worker_tool",
            target: "shellcheck",
            issue_iid: 71,
            issue_url: "https://gitlab.example/vtmocanu/uzi/-/issues/71",
            filed_at: "2026-01-02T00:00:00Z",
          },
        ],
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    const link = await screen.findByRole("link", { name: /#71/ });
    expect(link.getAttribute("href")).toBe(
      "https://gitlab.example/vtmocanu/uzi/-/issues/71",
    );
    // The idle affordance for this (now-filed) recommendation is gone.
    expect(screen.queryByText("File issue")).toBeNull();
  });

  // ── File-issue draft flow (PRD #68 M4 states A–E) ──────────────────────────────────────
  function repoOpt(id: string, path: string): Repo {
    return {
      id,
      connection_id: "c1",
      forge_project_id: 1,
      path_with_namespace: path,
      web_url: `https://gitlab.example/${path}`,
      default_branch: "main",
      enabled: true,
      repo_skills_enabled: false,
      repo_claudemd_enabled: false,
      repo_devbox_opt_in: false,
      repo_fold_improve_uzi_backlog: false,
      env_var_count: 0,
      pipeline: null,
      guardrail_blocked: false,
      docker_allowlisted: false,
      docker_blocked: false,
    };
  }
  function draftFixture(over: Partial<IssueDraft> = {}): IssueDraft {
    return {
      default_repo_id: "repo1",
      title: "Improve the reviewer: reviewer",
      description: "## What the judge found\n\n````\nrationale\n````",
      labels: ["uzi"],
      provenance: "from vlad's worker, run 8f2c1d04",
      default_note: "Defaulted to the judged run's repo.",
      ...over,
    };
  }

  // Issue #124 / LOW-1. The draft is templated server-side from `rec.target` +
  // `rationale_md`, so a review stored BEFORE the ingest strip can still seed a bidi
  // override into it — and this body is written to the user's forge. The strip belongs at
  // the SEED, not on `value=`: these are controlled components, so the state IS the POST
  // body, and filtering the value would silently rewrite what the user typed.
  it("strips format characters from the SEEDED draft, before the user can edit it (#124)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.listRepos.mockResolvedValue({
      repos: [repoOpt("repo1", "vtmocanu/uzi")],
    });
    mockApi.getIssueDraft.mockResolvedValue({
      draft: draftFixture({
        title: "Improve the \u202Ereviewer",
        description: "## What the judge found\n\n\u200Bmalicious\u202E line",
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);
    fireEvent.click(await screen.findByText("File issue"));
    await screen.findByText("Draft issue");

    // Read the CONTROL VALUES, not the rendered text: these are what a Create click posts.
    const title = screen.getByDisplayValue(/Improve the/) as HTMLInputElement;
    const body = screen.getByDisplayValue(
      /What the judge found/,
    ) as HTMLTextAreaElement;
    expect(title.value).not.toMatch(/[\p{Cf}]/u);
    expect(body.value).not.toMatch(/[\p{Cf}]/u);
    expect(title.value).toBe("Improve the reviewer");
    // …and the markdown structure is intact: the strip spares \n, so the fenced template
    // the server built is still a template and not one run-on line.
    expect(body.value).toContain("## What the judge found");
    expect(body.value).toContain("\n");
  });

  it("opens the draft with templated fields on File issue click (state B)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.listRepos.mockResolvedValue({
      repos: [repoOpt("repo1", "vtmocanu/uzi")],
    });
    mockApi.getIssueDraft.mockResolvedValue({ draft: draftFixture() });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("File issue"));
    expect(mockApi.getIssueDraft).toHaveBeenCalledWith("r1", "rc1");
    expect(await screen.findByText("Draft issue")).toBeTruthy();
    // Provenance is prominent (Decision 8), the label is the server-assembled `uzi`
    // label (PRD #764), and the title is an editable field seeded from the draft.
    expect(screen.getByText(/from vlad's worker, run 8f2c1d04/)).toBeTruthy();
    expect(screen.getByText("uzi")).toBeTruthy();
    expect(
      (
        screen.getByDisplayValue(
          "Improve the reviewer: reviewer",
        ) as HTMLInputElement
      ).tagName,
    ).toBe("INPUT");
  });

  it("files the issue, then the refetch flips the row to the Filed #N chip (state C)", async () => {
    // The card no longer keeps a local just-filed state: onCreate posts the file-issue call
    // then REFETCHES, so the filed link arrives on the next getRunReview and the shared
    // "Filed #N ↗" chip replaces the "Issue created." box the old flow rendered.
    mockApi.getRunReview
      .mockResolvedValueOnce({ review: review(), pending_judge: null })
      .mockResolvedValue({
        pending_judge: null,
        review: review({
          filed_issues: [
            {
              category: "install_worker_tool",
              target: "shellcheck",
              issue_iid: 71,
              issue_url: "https://gitlab.example/vtmocanu/uzi/-/issues/71",
              filed_at: "2026-01-02T00:00:00Z", // newer than updated_at → not stale
            },
          ],
        }),
      });
    mockApi.listRepos.mockResolvedValue({
      repos: [repoOpt("repo1", "vtmocanu/uzi")],
    });
    mockApi.getIssueDraft.mockResolvedValue({ draft: draftFixture() });
    mockApi.fileIssue.mockResolvedValue({
      issue: {
        iid: 71,
        web_url: "https://gitlab.example/vtmocanu/uzi/-/issues/71",
        title: "t",
      },
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("File issue"));
    fireEvent.click(await screen.findByText("Create issue"));
    expect(mockApi.fileIssue).toHaveBeenCalledWith("r1", "rc1", {
      repo_id: "repo1",
      title: "Improve the reviewer: reviewer",
      description: draftFixture().description,
    });
    const link = await screen.findByRole("link", { name: /Filed #71/ });
    expect(link.getAttribute("href")).toBe(
      "https://gitlab.example/vtmocanu/uzi/-/issues/71",
    );
    // "Issue created." is gone — the filed state is the chip now.
    expect(screen.queryByText("Issue created.")).toBeNull();
    // And File issue hides once filed.
    expect(screen.queryByText("File issue")).toBeNull();
  });

  it("keeps the created issue + its warning up when the refetch does not settle the link (created-with-warning)", async () => {
    // fileIssue's `warning` is a created-with-warning SUCCESS: the forge issue WAS created, only
    // its local link/cache could not settle, so it is set EXACTLY when the review refetch will
    // NOT carry the filed link. Every getRunReview here returns the UNFILED review (the link
    // never settles). Without the local just-filed override the row would fall back to "To
    // triage" and re-arm File issue over a live forge issue (a silent duplicate); the override
    // keeps "Filed #N" + the warning on screen and withholds File issue.
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.listRepos.mockResolvedValue({
      repos: [repoOpt("repo1", "vtmocanu/uzi")],
    });
    mockApi.getIssueDraft.mockResolvedValue({ draft: draftFixture() });
    mockApi.fileIssue.mockResolvedValue({
      issue: {
        iid: 71,
        web_url: "https://gitlab.example/vtmocanu/uzi/-/issues/71",
        title: "t",
      },
      warning: "Issue created, but its local link could not be saved.",
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("File issue"));
    fireEvent.click(await screen.findByText("Create issue"));
    expect(mockApi.fileIssue).toHaveBeenCalledWith("r1", "rc1", {
      repo_id: "repo1",
      title: "Improve the reviewer: reviewer",
      description: draftFixture().description,
    });

    // (a) the "Filed #N ↗" chip/link renders from the local override, not the refetch.
    const link = await screen.findByRole("link", { name: /Filed #71/ });
    expect(link.getAttribute("href")).toBe(
      "https://gitlab.example/vtmocanu/uzi/-/issues/71",
    );
    // (b) the created-with-warning line renders under the chip.
    expect(
      screen.getByText("Issue created, but its local link could not be saved."),
    ).toBeTruthy();
    // (c) File issue does NOT reappear — no duplicate invitation over a live issue.
    expect(screen.queryByText("File issue")).toBeNull();
  });

  it("disables Create until a repo is picked when no default resolves (state D)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.listRepos.mockResolvedValue({
      repos: [repoOpt("repo1", "vtmocanu/uzi")],
    });
    mockApi.getIssueDraft.mockResolvedValue({
      draft: draftFixture({
        default_repo_id: "",
        default_note: "No uzi repo is configured.",
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("File issue"));
    const create = (await screen.findByText(
      "Create issue",
    )) as HTMLButtonElement;
    expect(create.disabled).toBe(true);
    expect(screen.getByText("No uzi repo is configured.")).toBeTruthy();
    // Picking a repo enables Create.
    fireEvent.change(screen.getByRole("combobox"), {
      target: { value: "repo1" },
    });
    expect(
      (screen.getByText("Create issue") as HTMLButtonElement).disabled,
    ).toBe(false);
  });

  it("keeps the draft open and shows the error when the forge rejects (state E)", async () => {
    const { ApiError } = await import("../lib/api");
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.listRepos.mockResolvedValue({
      repos: [repoOpt("repo1", "vtmocanu/uzi")],
    });
    mockApi.getIssueDraft.mockResolvedValue({ draft: draftFixture() });
    mockApi.fileIssue.mockRejectedValue(
      new ApiError(502, "the forge rejected the request (403)"),
    );
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("File issue"));
    fireEvent.click(await screen.findByText("Create issue"));
    expect(await screen.findByText(/forge rejected the request/i)).toBeTruthy();
    // The draft stays open with its fields intact (not collapsed to the filed row).
    expect(
      screen.getByDisplayValue("Improve the reviewer: reviewer"),
    ).toBeTruthy();
  });

  it("flags a stale filed link (filed before the current review revision)", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        updated_at: "2026-02-01T00:00:00Z",
        filed_issues: [
          {
            category: "install_worker_tool",
            target: "shellcheck",
            issue_iid: 71,
            issue_url: "https://gitlab.example/vtmocanu/uzi/-/issues/71",
            filed_at: "2026-01-01T00:00:00Z", // older than updated_at → stale
          },
        ],
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);
    expect(
      await screen.findByText(/filed for an earlier version/i),
    ).toBeTruthy();
  });

  it("recovers from a draft-load failure with Retry and Cancel (no dead end)", async () => {
    const { ApiError } = await import("../lib/api");
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    mockApi.listRepos.mockResolvedValue({ repos: [] });
    mockApi.getIssueDraft.mockRejectedValue(new ApiError(500, "boom"));
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("File issue"));
    expect(await screen.findByText("Retry")).toBeTruthy();
    // Cancel dismisses the failed card, restoring the File-issue button.
    fireEvent.click(screen.getByText("Cancel"));
    expect(await screen.findByText("File issue")).toBeTruthy();
  });

  // ── Triage: chips, controls, stale flag, triage bar, collapse (PRD #94 M3) ────────────
  function rec(
    id: string,
    category: string,
    target: string,
    rationale = `rationale ${id}`,
  ): RunReview["recommendations"][number] {
    return {
      id,
      category: category as RunReview["recommendations"][number]["category"],
      target,
      rationale_md: rationale,
      confidence: "",
      created_at: "2026-01-01T00:00:00Z",
    };
  }

  it("renders a status chip per row by the disposition→filed→to-triage ladder", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        recommendations: [
          rec("rc1", "install_worker_tool", "shellcheck"),
          rec("rc2", "improve_agent", "reviewer"),
          rec("rc3", "improve_uzi", "poller"),
          rec("rc4", "add_agent", "deploy-agent"),
          rec("rc5", "improve_uzi", "timeout"),
        ],
        filed_issues: [
          {
            category: "add_agent",
            target: "deploy-agent",
            issue_iid: 72,
            issue_url: "https://gitlab.example/x/-/issues/72",
            filed_at: "2026-01-01T00:00:00Z",
          },
        ],
        dispositions: [
          {
            category: "install_worker_tool",
            target: "shellcheck",
            status: "done",
            reason: "",
            set_at: "2026-01-01T00:00:00Z",
            stale: false,
          },
          {
            category: "improve_agent",
            target: "reviewer",
            status: "dismissed",
            reason: "wont_do",
            set_at: "2026-01-01T00:00:00Z",
            stale: false,
          },
          {
            category: "improve_uzi",
            target: "timeout",
            status: "dismissed",
            reason: "not_an_issue",
            set_at: "2026-01-01T00:00:00Z",
            stale: false,
          },
        ],
        triage: {
          total: 5,
          todo: 1,
          filed: 1,
          done: 1,
          dismissed: 2,
          false_positives: 1,
        },
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    // The ✓ is a decorative aria-hidden glyph, so the chip's own text is just "Done".
    expect(await screen.findByText("Done")).toBeTruthy(); // done > filed
    expect(screen.getByText("Dismissed · Won't do")).toBeTruthy();
    expect(screen.getByText("Dismissed · Not an issue")).toBeTruthy();
    expect(screen.getByText("To triage")).toBeTruthy(); // no disposition, not filed
    // A settled link with no disposition is the shared "Filed #N ↗" chip (a link when https).
    expect(screen.getByRole("link", { name: /Filed #72/ })).toBeTruthy();
  });

  it("Mark done sets a done disposition (no reason) and refetches the review", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Mark done"));
    await waitFor(() =>
      expect(mockApi.setDisposition).toHaveBeenCalledWith("r1", "rc1", "done"),
    );
    // Refetch: getRunReview ran on mount AND again after the mutation.
    await waitFor(() =>
      expect(mockApi.getRunReview.mock.calls.length).toBeGreaterThanOrEqual(2),
    );
  });

  it("Dismiss → Not an issue sets a not_an_issue dismissal", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Dismiss ▾"));
    fireEvent.click(await screen.findByText("Not an issue"));
    await waitFor(() =>
      expect(mockApi.setDisposition).toHaveBeenCalledWith(
        "r1",
        "rc1",
        "dismissed",
        "not_an_issue",
      ),
    );
  });

  it("Undo clears the disposition via deleteDisposition and refetches", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        dispositions: [
          {
            category: "install_worker_tool",
            target: "shellcheck",
            status: "done",
            reason: "",
            set_at: "2026-01-01T00:00:00Z",
            stale: false,
          },
        ],
        triage: {
          total: 1,
          todo: 0,
          filed: 0,
          done: 1,
          dismissed: 0,
          false_positives: 0,
        },
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Undo"));
    await waitFor(() =>
      expect(mockApi.deleteDisposition).toHaveBeenCalledWith("r1", "rc1"),
    );
    await waitFor(() =>
      expect(mockApi.getRunReview.mock.calls.length).toBeGreaterThanOrEqual(2),
    );
  });

  it("renders the stale note straight from the DTO's stale flag", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        dispositions: [
          {
            category: "install_worker_tool",
            target: "shellcheck",
            status: "done",
            reason: "",
            set_at: "2026-01-01T00:00:00Z",
            stale: true,
          },
        ],
        triage: {
          total: 1,
          todo: 0,
          filed: 0,
          done: 1,
          dismissed: 0,
          false_positives: 0,
        },
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);
    expect(
      await screen.findByText(/recommendation changed since you resolved/i),
    ).toBeTruthy();
  });

  it("renders the triage bar from server counts, never re-derived from the on-screen rows", async () => {
    // ONE recommendation is rendered, but the server triage totals 5 — so the bar's
    // numbers can only come from review.triage, proving no TS re-derivation.
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        triage: {
          total: 5,
          todo: 2,
          filed: 1,
          done: 1,
          dismissed: 1,
          false_positives: 1,
        },
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    expect(await screen.findByText("3 of 5 handled")).toBeTruthy(); // filed+done+dismissed of total
    expect(screen.getByText("2")).toBeTruthy(); // the server todo count, though 1 row shows
    expect(
      screen.getByText(/1 of 1 dismissed was a false positive/),
    ).toBeTruthy();
  });

  it("collapse-dismissed toggle hides the dismissed rows", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        recommendations: [
          rec("rc1", "install_worker_tool", "shellcheck", "keep me"),
          rec("rc2", "improve_agent", "reviewer", "hide me"),
        ],
        dispositions: [
          {
            category: "improve_agent",
            target: "reviewer",
            status: "dismissed",
            reason: "wont_do",
            set_at: "2026-01-01T00:00:00Z",
            stale: false,
          },
        ],
        triage: {
          total: 2,
          todo: 1,
          filed: 0,
          done: 0,
          dismissed: 1,
          false_positives: 0,
        },
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    expect(await screen.findByText("hide me")).toBeTruthy();
    expect(screen.getByText("keep me")).toBeTruthy();
    fireEvent.click(screen.getByText(/Hide dismissed \(1\)/));
    await waitFor(() => expect(screen.queryByText("hide me")).toBeNull());
    expect(screen.getByText("keep me")).toBeTruthy();
  });

  // A rec filed THEN marked done keeps both facts: the "Done" chip AND the clickable
  // issue link, but NOT the create-issue affordance (you can't file a second issue).
  it("a filed-then-done row keeps the issue link but drops the File-issue action", async () => {
    mockApi.getRunReview.mockResolvedValue({
      pending_judge: null,
      review: review({
        recommendations: [rec("rc1", "add_agent", "deploy-agent")],
        filed_issues: [
          {
            category: "add_agent",
            target: "deploy-agent",
            issue_iid: 72,
            issue_url: "https://gitlab.example/x/-/issues/72",
            filed_at: "2026-01-01T00:00:00Z",
          },
        ],
        dispositions: [
          {
            category: "add_agent",
            target: "deploy-agent",
            status: "done",
            reason: "",
            set_at: "2026-01-01T00:00:00Z",
            stale: false,
          },
        ],
        triage: {
          total: 1,
          todo: 0,
          filed: 0,
          done: 1,
          dismissed: 0,
          false_positives: 0,
        },
      }),
    });
    render(<JudgePanel run={run({ status: "completed" })} />);

    // Done wins the chip ladder…
    expect(await screen.findByText("Done")).toBeTruthy();
    // …but the filed issue link survives the disposition (Resolved Q: file then done).
    const link = screen.getByRole("link", { name: /#72/ });
    expect(link.getAttribute("href")).toBe(
      "https://gitlab.example/x/-/issues/72",
    );
    // No way to file a second issue on a disposed row.
    expect(screen.queryByText("File issue")).toBeNull();
  });

  it("Escape closes the Dismiss menu and returns focus to the trigger (a11y)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    render(<JudgePanel run={run({ status: "completed" })} />);

    const trigger = await screen.findByRole("button", { name: /Dismiss/ });
    fireEvent.click(trigger);
    expect(await screen.findByText("Won't do")).toBeTruthy();

    fireEvent.keyDown(document, { key: "Escape" });
    await waitFor(() => expect(screen.queryByText("Won't do")).toBeNull());
    expect(document.activeElement).toBe(trigger);
  });

  it("moves focus to the Undo control after a mutation, not to <body> (a11y)", async () => {
    // Mount reads untriaged; the post-mutation refetch reads the row as done, so the row
    // swaps to the Undo branch and focus must land there.
    mockApi.getRunReview
      .mockResolvedValueOnce({ review: review(), pending_judge: null })
      .mockResolvedValue({
        pending_judge: null,
        review: review({
          dispositions: [
            {
              category: "install_worker_tool",
              target: "shellcheck",
              status: "done",
              reason: "",
              set_at: "2026-01-01T00:00:00Z",
              stale: false,
            },
          ],
          triage: {
            total: 1,
            todo: 0,
            filed: 0,
            done: 1,
            dismissed: 0,
            false_positives: 0,
          },
        }),
      });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Mark done"));
    const undo = await screen.findByText("Undo");
    await waitFor(() => expect(document.activeElement).toBe(undo));
  });

  it("announces the mutation result via the polite live region (a11y)", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: review(), pending_judge: null });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Mark done"));
    expect(await screen.findByText("Marked done")).toBeTruthy();
  });

  // PRD #1183 live-region fix (carried-forward review finding): in owned mode the row swaps
  // TriageActions→TriageDisposedRow on a mutation. If the announce region lived INSIDE
  // TriageActions it would unmount with the row exactly as the message is set, dropping the
  // screen-reader announcement. The panel hosts a PERSISTENT region a level up; this guards
  // that the "Marked done" message is still in a polite sr-only region AFTER the swap.
  it("keeps the owned-mode disposition announcement in a live region that SURVIVES the row swap (#1183)", async () => {
    mockApi.getRunReview
      .mockResolvedValueOnce({ review: review(), pending_judge: null })
      .mockResolvedValue({
        pending_judge: null,
        review: review({
          dispositions: [
            {
              category: "install_worker_tool",
              target: "shellcheck",
              status: "done",
              reason: "",
              set_at: "2026-01-01T00:00:00Z",
              stale: false,
            },
          ],
          triage: {
            total: 1,
            todo: 0,
            filed: 0,
            done: 1,
            dismissed: 0,
            false_positives: 0,
          },
        }),
      });
    render(<JudgePanel run={run({ status: "completed" })} />);

    fireEvent.click(await screen.findByText("Mark done"));
    // The row has swapped to the disposed state — the action row (and its would-be region) is
    // gone, exactly where the m1 bug dropped the message.
    await screen.findByText("Undo");
    expect(screen.queryByText("Mark done")).toBeNull();
    // …yet the announcement persists, in a polite sr-only status region.
    const region = await screen.findByText("Marked done");
    expect(region.getAttribute("role")).toBe("status");
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.className).toContain("sr-only");
  });
});

// ── Plan revision at the gate (PRD #41) ────────────────────────────────────────
function planMsg(seq: number, kind: string, payload: unknown): RunMessage {
  return {
    seq,
    kind,
    agent: "lead",
    agent_instance: null,
    agent_label: null,
    payload,
    created_at: "2026-07-04T00:00:00.000Z",
  };
}

describe("derivePlanRevision (PRD #41)", () => {
  it("counts versions from `plan` and rounds from `plan_feedback`; re-gated after a newer plan", () => {
    const rev = derivePlanRevision([
      planMsg(1, "plan", { plan_md: "v1" }),
      planMsg(2, "plan_feedback", { feedback: "drop step 1" }),
      planMsg(3, "plan_revising", { round: 1 }),
      planMsg(4, "plan", { plan_md: "v2" }),
    ]);
    expect(rev.versions).toBe(2);
    expect(rev.rounds).toBe(1);
    expect(rev.revising).toBe(false); // latest of {plan, plan_revising} by seq is the v2 plan
    expect(rev.latestFeedback).toBe("drop step 1");
    expect(rev.priorPlans).toEqual(["v1"]);
  });

  it("is `revising` when the latest of {plan, plan_revising} by seq is plan_revising", () => {
    const rev = derivePlanRevision([
      planMsg(1, "plan", { plan_md: "v1" }),
      planMsg(2, "plan_feedback", { feedback: "please rework" }),
      planMsg(3, "plan_revising", { round: 1 }),
    ]);
    expect(rev.revising).toBe(true);
    expect(rev.versions).toBe(1);
    expect(rev.rounds).toBe(1);
    expect(rev.latestFeedback).toBe("please rework");
  });

  it("uses the latest feedback bubble by seq", () => {
    const rev = derivePlanRevision([
      planMsg(1, "plan", { plan_md: "v1" }),
      planMsg(2, "plan_feedback", { feedback: "first" }),
      planMsg(3, "plan", { plan_md: "v2" }),
      planMsg(4, "plan_feedback", { feedback: "second" }),
    ]);
    expect(rev.latestFeedback).toBe("second");
    expect(rev.rounds).toBe(2);
  });
});

describe("PlanPanel — three-action gate + revision (PRD #41)", () => {
  const baseMessages = [planMsg(1, "plan", { plan_md: "# Plan\n- step one" })];

  function renderGate(
    over: {
      run?: Partial<Run>;
      messages?: RunMessage[];
      onRequestChanges?: (f: string) => void;
      onCancel?: () => void;
    } = {},
  ) {
    const onRequestChanges = over.onRequestChanges ?? vi.fn();
    const onCancel = over.onCancel ?? vi.fn();
    const utils = render(
      <PlanPanel
        run={run(over.run ?? { repo_agents: [], own_agents: [] })}
        messages={over.messages ?? baseMessages}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
        onRequestChanges={onRequestChanges}
        onCancel={onCancel}
      />,
    );
    return { ...utils, onRequestChanges, onCancel };
  }

  it("shows Approve / Request changes / Reject with a v1 chip and 'revision 0 of 3'", () => {
    const { getByRole, container } = renderGate();
    expect(getByRole("button", { name: /approve plan/i })).toBeTruthy();
    expect(getByRole("button", { name: /request changes/i })).toBeTruthy();
    expect(getByRole("button", { name: /^reject$/i })).toBeTruthy();
    expect(container.textContent).toContain("v1");
    expect(container.textContent).toContain("revision 0 of 3");
  });

  it("Request changes reveals the composer and hides the header gate actions", () => {
    const { getByRole, queryByRole } = renderGate();
    fireEvent.click(getByRole("button", { name: /request changes/i }));
    expect(getByRole("button", { name: /send & revise/i })).toBeTruthy();
    expect(queryByRole("button", { name: /approve plan/i })).toBeNull();
    expect(queryByRole("button", { name: /^reject$/i })).toBeNull();
  });

  it("Cancel restores the header actions and closes the composer", () => {
    const { getByRole, queryByRole } = renderGate();
    fireEvent.click(getByRole("button", { name: /request changes/i }));
    fireEvent.click(getByRole("button", { name: /^cancel$/i }));
    expect(getByRole("button", { name: /approve plan/i })).toBeTruthy();
    expect(queryByRole("button", { name: /send & revise/i })).toBeNull();
  });

  it("Send & revise calls onRequestChanges with the typed feedback", () => {
    const onRequestChanges = vi.fn();
    const { getByRole, container } = renderGate({ onRequestChanges });
    fireEvent.click(getByRole("button", { name: /request changes/i }));
    const textarea = container.querySelector("textarea")!;
    fireEvent.change(textarea, { target: { value: "build it client-side" } });
    fireEvent.click(getByRole("button", { name: /send & revise/i }));
    expect(onRequestChanges).toHaveBeenCalledWith("build it client-side");
  });

  it("Send & revise is disabled until the feedback is non-empty", () => {
    const { getByRole } = renderGate();
    fireEvent.click(getByRole("button", { name: /request changes/i }));
    expect(
      (getByRole("button", { name: /send & revise/i }) as HTMLButtonElement)
        .disabled,
    ).toBe(true);
  });

  it("renders the revising parked state when latest-by-seq is plan_revising", () => {
    const messages = [
      planMsg(1, "plan", { plan_md: "v1 body" }),
      planMsg(2, "plan_feedback", { feedback: "rework the endpoint" }),
      planMsg(3, "plan_revising", { round: 1 }),
    ];
    const onCancel = vi.fn();
    const { container, getByRole, queryByRole } = renderGate({
      messages,
      onCancel,
    });
    expect(container.textContent).toContain("Revising the plan");
    expect(container.textContent).toContain("rework the endpoint");
    expect(container.textContent).toContain("revision 1 of 3");
    // Parked: the approve gate is gone, replaced by a Cancel-run affordance.
    expect(queryByRole("button", { name: /approve plan/i })).toBeNull();
    fireEvent.click(getByRole("button", { name: /cancel run/i }));
    expect(onCancel).toHaveBeenCalled();
  });

  it("flips back to an open v2 gate with a history accordion when a newer plan arrives", () => {
    const messages = [
      planMsg(1, "plan", { plan_md: "v1 body" }),
      planMsg(2, "plan_feedback", { feedback: "rework the endpoint" }),
      planMsg(3, "plan_revising", { round: 1 }),
      planMsg(4, "plan", { plan_md: "v2 body" }),
    ];
    const { container, getByRole } = renderGate({
      run: {
        repo_agents: [],
        own_agents: [],
        plan_md: "# Plan v2\n- new step",
      },
      messages,
    });
    expect(getByRole("button", { name: /approve plan/i })).toBeTruthy();
    expect(container.textContent).toContain(
      "Updated plan awaiting your approval",
    );
    expect(container.textContent).toContain("v2");
    expect(container.textContent).toContain("revision 1 of 3");
    // The superseded v1 is preserved in the collapsed history accordion.
    expect(container.textContent).toContain("superseded");
    expect(container.textContent).toContain("v1 body");
  });
});

// PRD #111 M1: the credential chip must be WIRED INTO the page, not merely exist.
//
// Measured before this test was written: deleting `<RunCredential run={run} />` from
// RunView left the entire web suite green — 94 files, 1069 tests, exit 0. The
// component had its own unit tests and the page fixtures had gained two fields, but
// nothing anywhere asserted the two were connected, so M1's only user-visible web
// surface was effectively untested.
//
// A SOURCE assertion rather than a render one, and the limit is worth stating: the
// chip sits inside PageHeader's titleNode, deep in the page component, which this
// file does not render (it exports and tests the panels, not the page — rendering it
// needs a router, the auth context and a live WS stream). So this proves the wiring
// EXISTS; RunCredential.test.tsx proves what it renders. Together they cover what a
// single page-level render would, and this half reddens on exactly the mutation that
// went undetected.
describe("PlanPanel canSteer (PRE-EXISTING hole, fixed alongside PRD #88)", () => {
  // POST /inputs is user-scoped, so a non-owner admin — who can legitimately OPEN this
  // owner-or-admin run view — had an Approve button that 404s. useRunStream states the
  // rule outright ("never a broken Send that 404s") and SteerQueueCard already obeyed it;
  // this panel never did. Unrelated to #88 and fixed with it, because fixing only the
  // newer question composer would have left the identical hole one panel over.
  const gated = () =>
    render(
      <PlanPanel
        run={run({ repo_agents: [agent("coder")], own_agents: [agent("coder")] })}
        busy={false}
        canSteer={false}
        onApprove={() => {}}
        onReject={() => {}}
        onRequestChanges={() => {}}
        onCancel={() => {}}
      />,
    );

  it("hides every verdict control from a non-owner", () => {
    gated();
    expect(screen.queryByRole("button", { name: /Approve plan/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Request changes" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Reject" })).toBeNull();
  });

  it("does not contradict itself: the HEADING follows canSteer like the subtitle", () => {
    // Measured in the browser: a non-owner saw "Plan awaiting your approval" directly
    // above "Only they can approve or reject it" — the subtitle was conditional and the
    // heading was not. QuestionPanel's non-owner branch changes both; this is the older
    // panel's half of the same fix, left incomplete.
    gated();
    expect(screen.getByText(/Plan awaiting the owner's approval/)).toBeTruthy();
    expect(screen.queryByText(/awaiting your approval/)).toBeNull();
  });

  it("keeps the REVISED heading viewer-aware too", () => {
    // A v2+ re-gate has its own heading string, so gating only the first would put the
    // contradiction straight back for any run that was revised once.
    render(
      <PlanPanel
        run={run({ repo_agents: [], own_agents: [] })}
        messages={[
          { seq: 1, kind: "plan", agent: "lead", agent_instance: null, agent_label: null, payload: { plan_md: "a" }, created_at: "2026-07-28T00:00:00Z" },
          { seq: 2, kind: "plan", agent: "lead", agent_instance: null, agent_label: null, payload: { plan_md: "b" }, created_at: "2026-07-28T00:00:02Z" },
        ]}
        busy={false}
        canSteer={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(screen.getByText(/Updated plan awaiting the owner's approval/)).toBeTruthy();
    expect(screen.queryByText(/awaiting your approval/)).toBeNull();
  });

  it("keeps the plan READABLE — the reason a non-owner admin opens this page", () => {
    // Hiding the panel outright would turn a permissions boundary into a blank page.
    gated();
    expect(screen.getByText("step one")).toBeTruthy();
    expect(screen.getByText(/Only they can approve or reject it/)).toBeTruthy();
  });

  it("hides the agent picker, which exists only to shape a verdict they cannot cast", () => {
    gated();
    expect(screen.queryByRole("button", { name: /^●?\s*coder/i })).toBeNull();
  });

  it("defaults to steerable, so an owner is never gated by an absent prop", async () => {
    render(
      <PlanPanel
        run={run({ repo_agents: [agent("coder")], own_agents: [agent("coder")] })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByRole("button", { name: /Approve plan/ })).toBeTruthy();
  });

  it("hides Cancel run from a non-owner in the REVISING state too", () => {
    // A second branch with its own controls; gating only the open gate would leave the
    // revising panel offering a Cancel that 404s.
    render(
      <PlanPanel
        run={run({ repo_agents: [], own_agents: [] })}
        messages={[
          { seq: 1, kind: "plan", agent: "lead", agent_instance: null, agent_label: null, payload: { plan_md: "p" }, created_at: "2026-07-28T00:00:00Z" },
          { seq: 2, kind: "plan_revising", agent: "lead", agent_instance: null, agent_label: null, payload: { round: 1 }, created_at: "2026-07-28T00:00:01Z" },
        ]}
        busy={false}
        canSteer={false}
        onApprove={() => {}}
        onReject={() => {}}
        onCancel={() => {}}
      />,
    );
    expect(screen.getByText("Revising the plan")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Cancel run" })).toBeNull();
  });
});

describe("RunView ↔ RunCredential wiring (PRD #111 M1)", () => {
  // 🔴 A SOURCE-TEXT CONTROL IS SATISFIED BY DISABLED CODE, and the first version of
  // this guard was. `toContain` over raw file text does not know what a comment is,
  // so `{/* <RunCredential run={run} /> */}` passed while the chip rendered nowhere.
  // Measured: deleting the JSX reddened, commenting it out left all 42 green.
  //
  // The generalisation is worth more than the fix, because this is the SECOND
  // presence-over-source control on this branch (with M3-D's backfill assertion):
  // a control that asserts something EXISTS in source must strip comments first, or
  // it proves only that the text is present, not that it runs. Note the direction
  // matters — an ABSENCE assertion (see rateLimits.ts's "derives nothing" guard) is
  // correct to ignore commented-out code, because disabled code is not a second
  // implementation. Presence and absence have opposite relationships to comments.
  // (This said THIRD while naming two; the commit that introduced it argued in its
  // own message that it is two and not three, so the artefact a reader finds here
  // carried the very miscount the commit was written to correct.)
  //
  // 🔴 STRIPPING COMMENTS CLOSES ONE MEMBER OF THE CLASS, NOT THE CLASS. The class is
  // DISABLED CODE, and a comment is only one way to disable something. Measured
  // against RunView.tsx: `{/* … */}`, `/* … */` and `// …` all redden now, but
  // `{false && <RunCredential run={run} />}` still PASSES — and it is not a comment,
  // so no amount of comment-stripping reaches it. The honest ceiling of any
  // source-text presence guard is "the text is present", never "it runs", which is
  // what the block comment above already says and what stays true after this fix.
  // Closing the rest needs a real render, which this file cannot do (the chip sits in
  // PageHeader's titleNode and the page needs a router, the auth context and a live
  // WS stream). ACKNOWLEDGED GAP, covered by the web-ux browser pass — recorded here
  // so the next reader does not see three comment forms handled and conclude the
  // class is closed.
  const live = runViewSource
    .replace(/\{\/\*[\s\S]*?\*\/\}/g, "") // JSX comments
    .replace(/\/\*[\s\S]*?\*\//g, "") // block comments
    .replace(/^\s*\/\/.*$/gm, ""); // line comments

  it("renders the credential chip in the run header", () => {
    expect(live).toContain("<RunCredential run={run} />");
  });

  it("imports the component it renders", () => {
    expect(live).toContain('from "../components/RunCredential"');
  });

  // PRD #4123: the weekly-limit banner sits in the same header, under the credential chip.
  // Same source-presence ceiling as above; WeeklyLimitBanner.test.tsx proves what it renders.
  it("renders the weekly-limit banner from run.weekly_limit, after the credential chip", () => {
    const banner = live.indexOf("<WeeklyLimitBanner block={run.weekly_limit} parked={weeklyLimitParked(run)} />");
    expect(banner).toBeGreaterThan(-1);
    expect(banner).toBeGreaterThan(live.indexOf("<RunCredential run={run} />"));
    expect(live).toContain('from "../components/WeeklyLimitBanner"');
  });
});

// PRD #35: the usage-limit strip on the run view.
describe("LimitWaitPanel (PRD #35)", () => {
  // A fixed clock: the countdown's whole job is arithmetic against now, and a test
  // that reads the real clock either tolerates a range (and stops discriminating) or
  // flakes on a second boundary.
  const NOW = Date.UTC(2026, 6, 27, 12, 0, 0);
  const ahead = (ms: number) => new Date(NOW + ms).toISOString();

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(NOW);
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  // The parked shape, with the two instants DELIBERATELY different — see the
  // countdown case below for why every field here is load-bearing.
  const parked = (over: Partial<Run> = {}) =>
    run({
      status: "limit_wait",
      wait_on_limit: true,
      retry_not_before: ahead(2 * 3_600_000 + 14 * 60_000), // 2h 14m
      limit_resets_at: ahead(5 * 3_600_000), // 5h — LATER, and not what counts down
      rate_limit_type: "five_hour",
      limit_wait_count: 2,
      ...over,
    });

  // PRD #4320 module 5: a provider-bound gateway-limit park names the gateway, not a subscription
  // window, and is the one limit_wait the owner can Resume.
  const gateway = (over: Partial<Run> = {}) =>
    run({
      status: "limit_wait",
      wait_on_limit: true,
      rate_limit_type: "provider_gateway_limit",
      limit_resets_at: null,
      retry_not_before: ahead(5 * 60_000),
      limit_wait_count: 2,
      ...over,
    });

  it("renders a provider gateway-limit park with the retry time and a Resume button, never a usage limit", () => {
    const onResume = vi.fn();
    const { container } = render(
      <LimitWaitPanel run={gateway()} busy={false} onToggle={() => {}} onStop={() => {}} onResume={onResume} />,
    );
    expect(container.textContent).toContain("Waiting: your provider's gateway rate limit");
    expect(container.textContent).toContain("Retrying at");
    expect(container.textContent).toContain("5m 00s");
    expect(container.textContent).not.toContain("Anthropic usage limit");
    expect(container.textContent).not.toContain("Paused on");
    fireEvent.click(screen.getByRole("button", { name: "Resume" }));
    expect(onResume).toHaveBeenCalledTimes(1);
  });

  it("renders the owner-wait row (no retry time) as waiting for the owner to resume", () => {
    const { container } = render(
      <LimitWaitPanel run={gateway({ retry_not_before: null })} busy={false} onToggle={() => {}} onStop={() => {}} onResume={() => {}} />,
    );
    expect(container.textContent).toContain("Waiting for you to resume.");
    expect(container.textContent).not.toContain("Retrying at");
    expect(screen.getByRole("button", { name: "Resume" })).toBeTruthy();
  });

  it("offers no Resume for a vendor limit_wait or to a non-owner", () => {
    render(<LimitWaitPanel run={parked()} busy={false} onToggle={() => {}} onStop={() => {}} onResume={() => {}} />);
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
    cleanup();
    render(<LimitWaitPanel run={gateway()} busy={false} canSteer={false} onToggle={() => {}} onStop={() => {}} onResume={() => {}} />);
    expect(screen.queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("renders NOTHING for a terminal run — there is no future limit to opt into", () => {
    for (const status of ["completed", "failed", "cancelled"] as const) {
      cleanup();
      const { container } = render(
        <LimitWaitPanel
          run={run({ status })}
          busy={false}
          onToggle={() => {}}
          onStop={() => {}}
        />,
      );
      // Not "a disabled checkbox": a control that cannot do anything only invites the
      // question of why it is there.
      expect(container.textContent).toBe("");
      expect(container.querySelector("input")).toBeNull();
    }
  });

  it("shows only the quiet toggle for a live, never-parked run", () => {
    const { container } = render(
      <LimitWaitPanel
        run={run({ status: "running" })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.querySelector("input[type=checkbox]")).not.toBeNull();
    expect(container.textContent).toContain(
      "Wait out future usage limits",
    );
    // No park has happened, so nothing may claim one has.
    expect(container.textContent).not.toContain("Paused");
    expect(container.textContent).not.toContain("Resumes in");
  });

  it("🔴 counts down to retry_not_before, NOT to limit_resets_at", () => {
    // These are different instants and the gap is not an offset: retry_not_before
    // carries jitter, is clamped, is cross-checked against the owner's gauge, and is
    // POOL-AWARE — an owner whose second credential still has headroom is promoted
    // before the dead credential's window rolls over, so the stamp is routinely
    // EARLIER. A countdown wired to limit_resets_at would tell the user to wait 5h
    // for a run that comes back in 2h 14m, and would look entirely plausible.
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toContain("2h 14m");
    expect(container.textContent).not.toContain("5h 0m");
  });

  it("renders limit_resets_at as CONTEXT, named as its window", () => {
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toContain("5-hour window reopens");
    // Formatted WITHOUT seconds (web-ux nit): toLocaleString() renders "7:00:00 PM"
    // for an instant known only to within a poll interval, so the precision is a
    // lie as well as noise.
    expect(container.textContent).toContain(
      new Date(ahead(5 * 3_600_000)).toLocaleString(undefined, {
        dateStyle: "medium",
        timeStyle: "short",
      }),
    );
    expect(container.textContent).not.toMatch(/\d:\d\d:\d\d/);
  });

  it("🔴 explains the gap when the run resumes BEFORE its window reopens", () => {
    // web-ux F4. Rendered plainly the two numbers read as a contradiction: "resumes in
    // 2h 14m" beside a window reopening ~3h later. The code was right and nothing said
    // why, so a user who notices concludes one number is wrong.
    //
    // The claim is the RULE, not a cause: retry_not_before means "the earliest moment
    // this user could spend anything". Naming a second credential would be a guess —
    // no DTO field says which leg of the computation won.
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toMatch(
      /sooner than the 5-hour window reopens/,
    );
    expect(container.textContent).toMatch(
      /as soon as any of your tokens can pay for it/,
    );
  });

  it("does NOT explain a gap that does not exist — the ordering can go either way", () => {
    // The stamp starts at max(worker reset, gauge reset), so jitter and the
    // cross-check push it LATER; only an alternative credential pulls it earlier. A
    // panel that always printed "sooner than…" would be wrong half the time, so this
    // is derived from the values rather than assumed from the feature.
    const { container } = render(
      <LimitWaitPanel
        run={parked({ retry_not_before: ahead(6 * 3_600_000) })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).not.toMatch(/sooner than/);
    expect(container.textContent).toContain("The 5-hour window reopens");
  });

  it("keeps the attempt clause OUT of the explanatory sentence", () => {
    // The first version joined window and attempt with " · " before composing, which
    // put "attempt 2" between "reopens <date>" and "because uzi resumes…" — one
    // sentence split around an unrelated fact.
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toMatch(/pay for it\.\s*Attempt 2\./);
  });

  it("🔴 offers Stop IN the panel, not 600px below it", () => {
    // web-ux F1: the only pointer to the real control was "Stop it if you would rather
    // not wait" at 4.56 contrast, and `Stop run` lived past the whole activity card.
    // Meanwhile the page's one FILLED primary button was `Send follow-up`, which on a
    // parked run promises the opposite of what it does.
    const onStop = vi.fn();
    render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={onStop}
      />,
    );
    const stop = screen.getByRole("button", { name: /stop run/i });
    fireEvent.click(stop);
    expect(onStop).toHaveBeenCalledTimes(1);
  });

  it("does not offer Stop on a live, never-parked run — the steer card owns that", () => {
    render(
      <LimitWaitPanel
        run={run({ status: "running" })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(screen.queryByRole("button", { name: /stop run/i })).toBeNull();
  });

  it("says 'Resuming shortly' once the clock has passed, never a negative countdown", () => {
    // The promotion pass runs on a ticker, so an expired stamp means "waiting on the
    // next sweep", not "late". Counting up would read as a fault where there is none.
    const { container } = render(
      <LimitWaitPanel
        run={parked({ retry_not_before: ahead(-90_000) })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toContain("Resuming shortly");
    // Targeted at a NEGATIVE DURATION, not at the character: "5-hour window" and the
    // ISO-ish date both carry hyphens, so a bare not.toContain("-") passes and fails
    // for reasons that have nothing to do with the countdown.
    expect(container.textContent).not.toMatch(/-\d+[smhd]\b/);
    expect(container.textContent).not.toContain("Resumes in");
    // Still a park, so the heading and the reassurance stay.
    expect(container.textContent).toContain(
      "Paused on an Anthropic usage limit",
    );
  });

  it("ticks the countdown down as time passes", () => {
    const { container } = render(
      <LimitWaitPanel
        run={parked({ retry_not_before: ahead(65_000) })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toContain("1m 05s");
    act(() => {
      vi.advanceTimersByTime(10_000);
    });
    expect(container.textContent).toContain("55s");
  });

  it("shows 'attempt N' only from the second park", () => {
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    // Case-insensitive on the word, exact on the number: it is capitalised now that it
    // stands as its own sentence rather than riding a " · " join.
    expect(container.textContent).toMatch(/attempt 2/i);
    cleanup();
    const first = render(
      <LimitWaitPanel
        run={parked({ limit_wait_count: 1 })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(first.container.textContent).not.toContain("attempt");
  });

  it("🔴 keeps the toggle LIVE on a parked run, and flipping it off reports only the flag", () => {
    // The semantic trap this whole control has: the name reads like a cancel. It is
    // not. Flipping it off changes what happens at the NEXT limit; this park keeps its
    // clock and the run still resumes. So the checkbox must be present, enabled, and
    // must hand the caller nothing but the new boolean.
    const onToggle = vi.fn();
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={onToggle}
        onStop={() => {}}
      />,
    );
    const box = container.querySelector(
      "input[type=checkbox]",
    ) as HTMLInputElement;
    expect(box).not.toBeNull();
    expect(box.disabled).toBe(false);
    expect(box.checked).toBe(true);
    fireEvent.click(box);
    expect(onToggle).toHaveBeenCalledTimes(1);
    expect(onToggle).toHaveBeenCalledWith(false);
    // The panel does not decide anything itself — the run is still parked, still
    // counting down, and nothing in the surface suggests it was cancelled or stopped.
    expect(container.textContent).toContain("2h 14m");
    expect(container.textContent).not.toMatch(/cancel|stopp?ed|abort/i);
  });

  it("reflects wait_on_limit=false as an unchecked box on a run that parked anyway", () => {
    // Reachable: the owner turned it off mid-park. The box must follow the flag, not
    // the status, or the user cannot tell that their change landed.
    const { container } = render(
      <LimitWaitPanel
        run={parked({ wait_on_limit: false })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    const box = container.querySelector(
      "input[type=checkbox]",
    ) as HTMLInputElement;
    expect(box.checked).toBe(false);
    expect(container.textContent).toContain(
      "Paused on an Anthropic usage limit",
    );
  });

  it("disables the box while a write is in flight", () => {
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(
      (container.querySelector("input[type=checkbox]") as HTMLInputElement)
        .disabled,
    ).toBe(true);
  });

  it("announces the park politely rather than silently", () => {
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.querySelector('[role="status"]')?.textContent).toContain(
      "Paused on an Anthropic usage limit",
    );
  });

  it("degrades honestly when the server sent no timestamps at all", () => {
    // A pre-feature row, or a park whose stamps did not survive. It must not render
    // "NaN", "Invalid Date", or a fabricated time.
    const { container } = render(
      <LimitWaitPanel
        run={parked({
          retry_not_before: null,
          limit_resets_at: null,
          rate_limit_type: null,
        })}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.textContent).toContain("Resuming shortly");
    expect(container.textContent).not.toContain("NaN");
    expect(container.textContent).not.toContain("Invalid");
  });

  // Issue #183: a NON-OWNER (canSteer=false) can open this owner-or-admin run view, but
  // POST /inputs is user-scoped, so a Stop or a wait-on-limit write would 404. Both
  // controls are HIDDEN and replaced by inert text — never a greyed button that lies —
  // mirroring PlanPanel/QuestionPanel's non-owner branches.
  it("🔴 shows inert text and NO clickable controls for a non-owner on a parked run (#183)", () => {
    const onStop = vi.fn();
    const onToggle = vi.fn();
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        canSteer={false}
        onToggle={onToggle}
        onStop={onStop}
      />,
    );
    // No live Stop button and no wait-on-limit checkbox.
    expect(screen.queryByRole("button", { name: /stop run/i })).toBeNull();
    expect(container.querySelector("input[type=checkbox]")).toBeNull();
    // The park still reads for everyone — heading and countdown are unchanged…
    expect(container.textContent).toContain("Paused on an Anthropic usage limit");
    expect(container.textContent).toContain("2h 14m");
    // …and the two controls become inert statements of who can act.
    expect(container.textContent).toMatch(/only its owner can change this/i);
    expect(container.textContent).toMatch(/only the run's owner can stop it/i);
  });

  it("hides the non-owner toggle on a live, never-parked run too (#183)", () => {
    // The faint-toggle (non-parked) branch is gated by the SAME shared `toggle`, so it
    // must not leave a clickable checkbox for a non-owner either.
    const { container } = render(
      <LimitWaitPanel
        run={run({ status: "running" })}
        busy={false}
        canSteer={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.querySelector("input[type=checkbox]")).toBeNull();
    expect(screen.queryByRole("button", { name: /stop run/i })).toBeNull();
    expect(container.textContent).toMatch(/only its owner can change this/i);
  });

  it("keeps the LIVE toggle and Stop for an owner (canSteer default true)", () => {
    // The positive control for the two absence checks above: with canSteer defaulting to
    // true, an owner still gets the real checkbox and Stop button.
    const { container } = render(
      <LimitWaitPanel
        run={parked()}
        busy={false}
        onToggle={() => {}}
        onStop={() => {}}
      />,
    );
    expect(container.querySelector("input[type=checkbox]")).not.toBeNull();
    expect(screen.getByRole("button", { name: /stop run/i })).toBeTruthy();
    expect(container.textContent).not.toMatch(/only the run's owner can stop it/i);
  });
});

describe("RunView ↔ LimitWaitPanel wiring (PRD #35)", () => {
  // Same comment-stripping control as the RunCredential wiring above, and the same
  // acknowledged ceiling: this proves the text is present and runs, not that it
  // renders — `{false && …}` would still pass. The panel's own behaviour is covered
  // by the describe above, which renders it for real.
  const live = runViewSource
    .replace(/\{\/\*[\s\S]*?\*\/\}/g, "")
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/^\s*\/\/.*$/gm, "");

  it("renders the panel on the run page", () => {
    expect(live).toContain("<LimitWaitPanel");
  });

  it("wires the toggle to the run-scoped endpoint, not to a cancel", () => {
    expect(live).toContain("api.setRunWaitOnLimit(run.id, enabled)");
  });

  it("refetches the run after the write", () => {
    // The flag is not a status change, so no WS frame announces it. Without the
    // refetch the checkbox snaps back to the stale run on the next render, which
    // reads exactly like the write having failed.
    expect(live).toMatch(/setRunWaitOnLimit[\s\S]{0,200}refreshRun\(\)/);
  });

  it("threads canSteer to the panel, so a non-owner is not offered a Stop that 404s (#183)", () => {
    // Same pattern as PlanPanel/QuestionPanel (MR !149): canSteer is destructured from
    // useRunStream at the call site and must reach LimitWaitPanel, or the non-owner
    // inert-text branch is unreachable from the page.
    const panel = live.indexOf("<LimitWaitPanel");
    expect(panel).toBeGreaterThan(-1);
    expect(live.slice(panel, panel + 400)).toContain("canSteer={canSteer}");
  });
});

// Issue #1197: the transient-recovery hold panel. COPY ONLY — it explains the automatic
// resume and self-hides on every other status, exactly like PoolWaitPanel.
describe("RecoveryWaitPanel (issue #1197)", () => {
  it("renders the recovery copy for a recovery_wait run", () => {
    const { container } = render(<RecoveryWaitPanel run={run({ status: "recovery_wait" })} />);
    // The park is announced (role=status heading) and the copy explains the automatic
    // resume and the owner's cancel option — distinct from a pooled-token / usage-limit park.
    expect(container.querySelector('[role="status"]')).not.toBeNull();
    expect(container.textContent).toContain("transient interruption");
    expect(container.textContent).toContain("resumes on");
    expect(container.textContent).toContain("cancel");
    // COPY ONLY: no "Resume now" control (no resume-now verb for this park) and no countdown.
    expect(container.querySelector("button")).toBeNull();
    expect(container.textContent).not.toContain("Resumes in");
  });

  it("renders NOTHING for any other status, including the sibling parks and terminal runs", () => {
    for (const status of [
      "running",
      "limit_wait",
      "pool_wait",
      "completed",
      "failed",
      "cancelled",
    ] as const) {
      cleanup();
      const { container } = render(<RecoveryWaitPanel run={run({ status })} />);
      expect(container.textContent).toBe("");
    }
  });

  // PRD #1392 M5: a forge_unreachable park swaps in forge-specific copy — it is waiting
  // for the forge, with the retry time and the park count against its cap.
  it("renders forge-specific copy for a forge_unreachable park, with retry time and N of MAX", () => {
    const { container } = render(
      <RecoveryWaitPanel
        run={run({
          status: "recovery_wait",
          recovery_wait_cause: "forge_unreachable",
          recovery_retry_not_before: "2026-01-01T09:30:00Z",
          forge_park_count: 2,
          forge_park_max: 5,
        })}
      />,
    );
    expect(container.textContent).toContain("Forge retry scheduled");
    expect(container.textContent).toContain("2 of 5");
    // The retry time renders as a wall-clock HH:MM (locale/tz-formatted, so match loosely).
    expect(container.textContent).toMatch(/Retry at \d{1,2}:\d{2}/);
    // It must NOT fall back to the generic transient-interruption wording.
    expect(container.textContent).not.toContain("transient interruption");
  });

  it("renders 'unlimited' as the cap when forge_park_max is 0", () => {
    const { container } = render(
      <RecoveryWaitPanel
        run={run({
          status: "recovery_wait",
          recovery_wait_cause: "forge_unreachable",
          recovery_retry_not_before: "2026-01-01T09:30:00Z",
          forge_park_count: 3,
          forge_park_max: 0,
        })}
      />,
    );
    expect(container.textContent).toContain("3 of unlimited");
  });

  it("keeps the generic transient-interruption copy when the cause is null (issue #1088 generalization)", () => {
    const { container } = render(
      <RecoveryWaitPanel run={run({ status: "recovery_wait", recovery_wait_cause: null })} />,
    );
    expect(container.textContent).toContain("transient interruption");
    expect(container.textContent).not.toContain("Forge retry scheduled");
  });

  // Issue #1766: a vault_locked park (a Codex credential refresh or release found the run
  // owner's vault locked) is queued promptly on explicit unlock; the DTO's retry time
  // remains the scheduled fallback. The copy is owner-neutral: an admin may be reading
  // another owner's run, and the Run DTO does not say whose it is.
  const vaultPark = (over: Partial<Run> = {}) =>
    run({
      status: "recovery_wait",
      recovery_wait_cause: "vault_locked",
      recovery_retry_not_before: "2026-01-01T09:30:00Z",
      // Forge counters set on purpose: this cause must never borrow the forge park count.
      forge_park_count: 2,
      forge_park_max: 5,
      ...over,
    });
  // The same wall-clock HH:MM idiom the panel uses for every retry stamp.
  const hhmm = (iso: string) =>
    new Date(Date.parse(iso)).toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" });

  it("vault_locked, viewer's vault LOCKED: owner-neutral copy, next retry time, and the banner hint", () => {
    viewerVault(false);
    const { container } = render(<RecoveryWaitPanel run={vaultPark()} />);
    const heading = container.querySelector('[role="status"]')?.textContent ?? "";
    expect(heading).toContain("Waiting for vault unlock");
    // N2: `paused` is a different status; this park never calls itself paused.
    expect(container.textContent).not.toMatch(/paused/i);
    expect(container.textContent).toContain(
      `The run owner's vault was locked when this Codex run needed its credential. The run owner's explicit vault unlock queues this run promptly; work resumes when a worker picks it up. Scheduled retry fallback (${hhmm("2026-01-01T09:30:00Z")}).`,
    );
    // The banner is on screen while the viewer's vault is locked; the hint is conditional on
    // ownership, which the page cannot tell.
    expect(container.textContent).toContain(
      "If this is your run, unlock your vault with the banner at the top of the page.",
    );
    expect(container.textContent).toContain("The run saved its work before parking");
    expect(container.textContent).not.toContain("transient interruption");
    expect(container.textContent).not.toContain("Forge retry scheduled");
    expect(container.textContent).not.toContain("2 of 5");
    // Unlock lives on the global banner: the panel offers no control of its own.
    expect(container.querySelector("button")).toBeNull();
  });

  it("vault_locked, viewer's vault UNLOCKED: no banner hint (the banner is gone), only when it resumes", () => {
    viewerVault(true);
    const { container } = render(<RecoveryWaitPanel run={vaultPark()} />);
    expect(container.querySelector('[role="status"]')?.textContent).toContain("Waiting for vault unlock");
    expect(container.textContent).toContain(
      `The run owner's explicit vault unlock queues this run promptly; work resumes when a worker picks it up. Scheduled retry fallback (${hhmm("2026-01-01T09:30:00Z")}).`,
    );
    expect(container.textContent).not.toMatch(/banner/i);
    expect(container.textContent).not.toMatch(/unlock your vault/i);
  });

  it("vault_locked copy is owner-neutral in both states and never promises an instant resume", () => {
    for (const unlocked of [false, true]) {
      cleanup();
      viewerVault(unlocked);
      const { container } = render(<RecoveryWaitPanel run={vaultPark()} />);
      const text = container.textContent ?? "";
      expect(text).toContain("The run owner's vault");
      // Never asserts the vault is the viewer's ("your vault was locked", "This run's vault").
      expect(text).not.toMatch(/your vault (was|is) locked/i);
      expect(text).not.toContain("This run's vault");
      expect(text).not.toMatch(/as soon as|the instant|immediately/i);
    }
  });

  it("off viewers retain another owner's recovery state without their own unlock hint", () => {
    mockUseAuth.mockReturnValue({ vaultUnlocked: false, vaultMode: "unprotected" } as unknown as ReturnType<typeof useAuth>);
    const { container } = render(<RecoveryWaitPanel run={vaultPark()} />);
    expect(container.textContent).toContain("The run owner's explicit vault unlock queues this run promptly");
    expect(container.querySelector('[role="status"]')?.textContent).toContain("Waiting for vault unlock");
    expect(container.textContent).not.toContain("If this is your run, unlock your vault with the banner at the top of the page.");
  });

  it("vault_locked with no retry stamp drops the time, not the sentence", () => {
    viewerVault(true);
    const { container } = render(
      <RecoveryWaitPanel run={vaultPark({ recovery_retry_not_before: null })} />,
    );
    expect(container.textContent).toContain("The run owner's explicit vault unlock queues this run promptly; work resumes when a worker picks it up. Scheduled retry fallback.");
    expect(container.textContent).not.toMatch(/retry fallback \(/);
  });

  // PRD #1809 M5: a data_volume_full park (the worker's data volume is full or nearly full)
  // waits for disk space, resumes at its next retry, and shows the run's counted disk parks.
  const diskPark = (over: Partial<Run> = {}) =>
    run({
      status: "recovery_wait",
      recovery_wait_cause: "data_volume_full",
      recovery_retry_not_before: "2026-01-01T09:30:00Z",
      disk_park_count: 2,
      // Forge counters set on purpose: this cause must never borrow the forge park count.
      forge_park_count: 4,
      forge_park_max: 5,
      ...over,
    });

  it("data_volume_full: disk copy, next retry time and the disk-park count", () => {
    const { container } = render(<RecoveryWaitPanel run={diskPark()} />);
    expect(container.querySelector('[role="status"]')?.textContent).toContain("Waiting for disk space");
    expect(container.textContent).toContain(
      `Retry at ${hhmm("2026-01-01T09:30:00Z")}.`,
    );
    expect(container.textContent).toContain(
      "Counted disk parks so far: 2. Resume does not reset this count.",
    );
    expect(container.textContent).not.toContain("uzi freed");
    expect(container.textContent).not.toContain("transient interruption");
    expect(container.textContent).not.toContain("Forge retry scheduled");
    expect(container.textContent).not.toContain("4 of 5");
    expect(container.textContent).not.toMatch(/vault/i);
    expect(container.querySelector("button")).toBeNull();
  });

  it("data_volume_full with explicit null is an owner hold and reads 0 parks", () => {
    const { container } = render(
      <RecoveryWaitPanel run={diskPark({ recovery_retry_not_before: null, disk_park_count: undefined })} />,
    );
    expect(container.textContent).toContain("Automatic disk recovery has stopped.");
    expect(container.textContent).not.toContain("Retry at");
    expect(container.textContent).toContain("Counted disk parks so far: 0.");
  });

  // PRD #1809: the disk park's footer says what actually holds (any branch or pushed checkpoint
  // the run already has, the worker keeping the run's work), not the generic "keeps its branch and its history" line.
  // Reddening mutation: drop the diskPark arm of the footer ternary.
  it("data_volume_full: disk-specific footer, not the generic nothing-is-lost line", () => {
    const { container } = render(<RecoveryWaitPanel run={diskPark()} />);
    expect(container.textContent).toContain(
      "Any branch or pushed checkpoint the run already has is kept, and the worker keeps the run's work until it resumes.",
    );
    expect(container.textContent).not.toContain("Nothing is lost");
    expect(container.textContent).not.toContain("its branch and its history");
  });
});

// PRD #1590 D6: a run held on an unusable Codex account. The copy is keyed on the
// server-derived codex_account_action; the hold has no timer, so nothing counts down.
describe("RecoveryWaitPanel: codex_account_unavailable (PRD #1590)", () => {
  const codexRun = (over: Partial<Run> = {}) =>
    run({
      status: "recovery_wait",
      recovery_wait_cause: "codex_account_unavailable",
      // A stale forge retry stamp must not leak a countdown into this cause.
      recovery_retry_not_before: "2026-01-01T09:30:00Z",
      forge_park_count: 2,
      forge_park_max: 5,
      ...over,
    });
  const renderPanel = (r: Run) =>
    render(
      <MemoryRouter>
        <RecoveryWaitPanel run={r} />
      </MemoryRouter>,
    );

  it.each([
    [
      "reconciling",
      "Waiting: Codex account is reconciling",
      "The Codex account this run uses is repairing its login on its own. The run resumes automatically once it does, so no action is needed.",
    ],
    [
      "verifying_login",
      "Waiting: verifying the new Codex login",
      "uzi is checking that the new login belongs to the same ChatGPT account. The run resumes as soon as it is verified.",
    ],
    [
      "resuming",
      "Resuming: Codex account available again",
      "The Codex account is usable again. The run goes back in the queue on the next sweep and picks up where it left off.",
    ],
  ])("renders the %s action", (action, heading, body) => {
    const { container } = renderPanel(codexRun({ codex_account_action: action, codex_secret_label: "work" }));
    expect(container.querySelector('[role="status"]')?.textContent).toContain(heading);
    expect(container.textContent).toContain(body);
    // Only relogin_required sends the owner to Settings.
    expect(container.querySelector('a[href="/settings"]')).toBeNull();
    expect(container.textContent).not.toContain("transient interruption");
    expect(container.textContent).not.toContain("Forge retry scheduled");
  });

  it("renders relogin_required with the run's label and a link to the Codex credentials settings", () => {
    const { container } = renderPanel(
      codexRun({ codex_account_action: "relogin_required", codex_secret_label: "work-codex" }),
    );
    expect(container.querySelector('[role="status"]')?.textContent).toBe(
      "⏸ Waiting: re-log in Codex credential “work-codex” to continue",
    );
    const link = container.querySelector('a[href="/settings"]');
    expect(link).not.toBeNull();
    expect(link?.textContent).toBe("Log in again in Settings");
  });

  it("uses label-less wording for relogin_required when the run has no label", () => {
    for (const label of [null, "", "   ", "\u200b"]) {
      cleanup();
      const { container } = renderPanel(codexRun({ codex_account_action: "relogin_required", codex_secret_label: label }));
      expect(container.querySelector('[role="status"]')?.textContent).toBe(
        "⏸ Waiting: re-log in the run's Codex credential to continue",
      );
      expect(container.querySelector('a[href="/settings"]')).not.toBeNull();
    }
  });

  it("renders the label as text only, never as markup, with format characters stripped", () => {
    const { container } = renderPanel(
      codexRun({ codex_account_action: "relogin_required", codex_secret_label: "<img src=x onerror=alert(1)>\u202eab" }),
    );
    expect(container.querySelector("img")).toBeNull();
    const heading = container.querySelector('[role="status"]')?.textContent ?? "";
    expect(heading).toContain("“<img src=x onerror=alert(1)>ab”");
    expect(heading).not.toContain("\u202e");
  });

  it("falls back to an honest generic line for an unknown or null action", () => {
    for (const action of [null, "some_future_action"]) {
      cleanup();
      const { container } = renderPanel(codexRun({ codex_account_action: action, codex_secret_label: "work" }));
      const heading = container.querySelector('[role="status"]')?.textContent ?? "";
      expect(heading).toContain("Waiting: Codex account unavailable");
      // It never claims a known action, never shows the label and never links out.
      expect(heading).not.toContain("work");
      expect(container.querySelector('a[href="/settings"]')).toBeNull();
      expect(container.textContent).not.toContain("transient interruption");
    }
  });

  it("shows no countdown, retry time or park count: the hold has no timer", () => {
    for (const action of ["reconciling", "relogin_required", "verifying_login", "resuming", null]) {
      cleanup();
      const { container } = renderPanel(codexRun({ codex_account_action: action, codex_secret_label: "work" }));
      const text = container.textContent ?? "";
      expect(text).not.toMatch(/Retry at/);
      expect(text).not.toMatch(/Attempt/);
      expect(text).not.toContain("2 of 5");
      expect(text).not.toContain("Resumes in");
      // Every held action says the hold does not expire; resuming is no longer a hold.
      if (action === "resuming") expect(text).not.toContain("This hold does not expire");
      else expect(text).toContain("This hold does not expire");
      // Cancel stays the page's Stop control; the panel offers no button of its own.
      expect(container.querySelector("button")).toBeNull();
    }
  });
});

// Issue #1197: the page wiring for recovery_wait — the panel is mounted, the stray "live"
// chip is suppressed, and the now-line treats it as a waiting park. Same source-text
// instrument (and the same acknowledged ceiling — presence, not render) as the wiring
// blocks above: the page needs a router, the auth context and a live WS stream to mount.
describe("RunView ↔ recovery_wait wiring (issue #1197)", () => {
  const live = runViewSource
    .replace(/\{\/\*[\s\S]*?\*\/\}/g, "")
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/^\s*\/\/.*$/gm, "");

  it("mounts the panel on the run page", () => {
    expect(live).toContain("<RecoveryWaitPanel");
  });

  it("suppresses the green 'live' chip on a recovery_wait run (no false all-clear)", () => {
    // The self-resuming park must be excluded alongside limit_wait/pool_wait, or a green
    // "live" chip sits beside the amber "recovery wait" pill telling two opposite things.
    expect(live).toContain('run.status !== "recovery_wait"');
  });

  it("counts recovery_wait as a waiting park in the now-line strip", () => {
    // MilestoneNowStrip's waiting flag must list recovery_wait so the strip does not
    // pretend the lane is working while the run is backing off to retry.
    expect(live).toContain('status === "recovery_wait"');
  });
});

describe("RunView ↔ QuestionPanel wiring (PRD #88 M2)", () => {
  // Same instrument and the SAME acknowledged ceiling as the block above: this proves
  // the text is present and not commented out, never that it runs. `{false && …}` still
  // passes, and no comment-stripping reaches it. The panel's own behaviour — chips,
  // index alignment, the escaped sinks — is covered by QuestionPanel.test.tsx against a
  // real render; what cannot be reached from here is the PAGE, which needs a router, the
  // auth context and a live WS stream to mount. Recorded so the next reader does not
  // mistake four assertions for coverage of the journey.
  const live = runViewSource
    .replace(/\{\/\*[\s\S]*?\*\/\}/g, "")
    .replace(/\/\*[\s\S]*?\*\//g, "")
    .replace(/^\s*\/\/.*$/gm, "");

  it("gates the panel on BOTH the parked status and a derived open question", () => {
    // Either half alone is wrong in a real window: the status alone renders a composer
    // with nothing to answer while the question message is still replaying, and the
    // question alone keeps offering one after the run resumed (the `answer` message is
    // emitted BEFORE the `running` state report).
    const statusGate = live.indexOf('run.status === "awaiting_input" &&');
    const questionGate = live.indexOf("openQuestion ? (");
    const panel = live.indexOf("<QuestionPanel");
    expect(statusGate).toBeGreaterThan(-1);
    expect(questionGate).toBeGreaterThan(statusGate);
    expect(panel).toBeGreaterThan(questionGate);
  });

  it("renders the UNREADABLE branch when the status is parked but the payload is not", () => {
    // The else arm of that same conditional. Without it a parked run with an unusable
    // payload renders nothing at all — no panel, no explanation — until the deadline.
    const questionGate = live.indexOf("openQuestion ? (");
    const fallback = live.indexOf("<UnreadableQuestion");
    expect(fallback).toBeGreaterThan(questionGate);
    expect(live).toContain('from "../components/QuestionPanel"');
  });

  it("passes canSteer to BOTH gate panels, so neither offers a Send that 404s", () => {
    // PlanPanel's hole is PRE-EXISTING and unrelated to #88; fixing only the question
    // composer would have left the identical hole one panel over.
    const planPanel = live.indexOf("<PlanPanel");
    const questionPanel = live.indexOf("<QuestionPanel");
    expect(live.slice(planPanel, planPanel + 400)).toContain("canSteer={canSteer}");
    expect(live.slice(questionPanel, questionPanel + 400)).toContain("canSteer={canSteer}");
  });

  it("derives the question from the feed rather than reading a DTO field", () => {
    // PRD #88 D-L: no new column and no new DTO field. If this becomes `run.something`,
    // web, Slack and the CLI stop sharing one derivation rule.
    expect(live).toContain("deriveOpenQuestion(messages)");
    expect(live).toContain('from "../lib/runQuestion"');
  });

  it("submits the answer under the `answer` steering kind", () => {
    expect(live).toContain('submit("answer", body)');
  });

  it("announces the park from an ALWAYS-MOUNTED live region, outside the panel's gate", () => {
    // The structural property is the whole fix and it is not the obvious shape: a region
    // created in the same tick as its first message is typically silent, because
    // assistive tech announces CHANGES to a region that already existed. Board.tsx's S5
    // note records this and calls it "the worst kind of accessibility bug: the markup
    // looks right". role="status" on QuestionPanel — which mounts WITH the park — would
    // have been exactly that, and would have browser-tested as present.
    //
    // Same source-text instrument and same ceiling as above: it proves the text is there
    // and uncommented, not that it runs. What it CAN prove structurally is placement, by
    // where the region sits relative to the panel's conditional.
    const region = live.indexOf('role="status" aria-live="polite"');
    const panelGate = live.indexOf('run.status === "awaiting_input" &&');
    expect(region).toBeGreaterThan(-1);
    expect(panelGate).toBeGreaterThan(-1);
    expect(region).toBeLessThan(panelGate);
  });
});

describe("the park announcement does not live inside the panel (PRD #88 M2, a11y)", () => {
  // An ABSENCE assertion, and deliberately on the OTHER file. It is the durable half of
  // the pair above: someone tidying the announcement "closer to where it belongs" would
  // move it into QuestionPanel, where it mounts with its own content and goes silent.
  // Absence assertions are correct to ignore commented-out code (disabled code is not a
  // second implementation), so this needs no comment-stripping.
  it("QuestionPanel declares no live region of its own", () => {
    expect(questionPanelSource).not.toContain("aria-live");
    expect(questionPanelSource).not.toContain('role="status"');
  });
});

// PRD #517 (a11y): a run parking into awaiting_followup is a needs-you state classified
// identically by needsHumanAttention, so it must announce too — not only awaiting_input.
// These render the whole page (useRunStream mocked) and read the ALWAYS-MOUNTED sr-only
// region's CONTENT, which is the actual fix (a region born holding text is silent; the
// content change is what assistive tech narrates). The parkAnnounce region is a <div>;
// HealthFlag's is a <span>, so `div.sr-only[role="status"]` targets parkAnnounce uniquely.
describe("RunView park announcement — awaiting_followup (PRD #517, a11y)", () => {
  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("announces the follow-up park through the always-mounted sr-only region", async () => {
    renderPage({ status: "awaiting_followup" });
    const region = await waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement | null;
      if (!el || el.textContent === "") throw new Error("not announced yet");
      return el;
    });
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toBe("The run is waiting for your next follow-up.");
    // Mutation guard: it is the follow-up copy, NOT the awaiting_input question copy.
    expect(region.textContent).not.toContain("asking you a question");
  });

  it("leaves the region empty on a plain running run (nothing to announce)", async () => {
    renderPage({ status: "running" });
    await screen.findByText("Add rate limiting");
    const region = document.querySelector('div.sr-only[role="status"]') as HTMLElement;
    expect(region.textContent).toBe("");
  });
});

// Issue #2760: a run re-planning after a revise stays awaiting_approval, but the server
// derives is_revising + progress.state "planning", so the header pill and the progress card
// must not say the run waits on the owner.
describe("RunView — a revising run does not read as waiting on the owner (issue #2760)", () => {
  const PROGRESS_BASE = {
    pct: null,
    milestone_done: 0,
    milestone_total: 0,
    active_milestone_id: "",
    phase: "",
  } as const;
  const extra = mockApi as unknown as Record<string, unknown>;
  beforeEach(() => {
    extra.listWorkers = vi.fn().mockResolvedValue({ workers: [] });
    extra.listSecrets = vi.fn().mockResolvedValue({ secrets: [] });
  });
  afterEach(() => {
    delete extra.listWorkers;
    delete extra.listSecrets;
  });

  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("shows no 'awaiting approval' pill and no 'waits on you' while revising", async () => {
    renderPage({
      status: "awaiting_approval",
      is_revising: true,
      progress: { ...PROGRESS_BASE, state: "planning" },
    });
    await screen.findByText("Add rate limiting");
    expect(screen.queryByText(/awaiting approval/i)).toBeNull();
    expect(screen.queryByText(/waits on you/i)).toBeNull();
    expect(screen.getAllByText(/revising/i).length).toBeGreaterThan(0);
  });

  it("still reads waiting on the owner for a plan gate that is not revising", async () => {
    renderPage({
      status: "awaiting_approval",
      is_revising: false,
      progress: { ...PROGRESS_BASE, state: "waiting" },
    });
    await screen.findByText("Add rate limiting");
    expect(screen.getAllByText(/awaiting approval/i).length).toBeGreaterThan(0);
    expect(screen.getByText(/waits on you/i)).toBeTruthy();
  });
});

// Issue #1197 (a11y): recovery_wait is a self-resuming park with NO ActivityFeed message
// backup (unlike limit_wait, whose run message the feed's polite region narrates) and
// RecoveryWaitPanel mounts in the same tick as its content — so, exactly like pool_wait,
// the ALWAYS-MOUNTED page-level sr-only region is what reliably announces it. Same
// instrument as the awaiting_followup block above.
describe("RunView park announcement — recovery_wait (issue #1197, a11y)", () => {
  function renderPage(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("announces the recovery park through the always-mounted sr-only region", async () => {
    renderPage({ status: "recovery_wait" });
    const region = await waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement | null;
      if (!el || el.textContent === "") throw new Error("not announced yet");
      return el;
    });
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toBe(
      "This run paused to recover from a transient interruption and will resume automatically.",
    );
    // Mutation guard: it is the recovery copy, NOT the pool_wait or awaiting_input copy.
    expect(region.textContent).not.toContain("pooled Anthropic token");
    expect(region.textContent).not.toContain("asking you a question");
  });

  // Issue #1766: a vault_locked park announces the vault unlock it waits on, not the
  // generic transient interruption, in owner-neutral words (an admin may be the viewer).
  it("announces a vault_locked park as waiting for vault unlock", async () => {
    viewerVault(true);
    renderPage({ status: "recovery_wait", recovery_wait_cause: "vault_locked" });
    const region = await waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement | null;
      if (!el || el.textContent === "") throw new Error("not announced yet");
      return el;
    });
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toBe(
      "This run is waiting for vault unlock. The run owner's vault was locked when this Codex run needed its credential. The run owner's explicit vault unlock queues this run promptly; work resumes when a worker picks it up. The scheduled retry remains the fallback.",
    );
    expect(region.textContent).not.toContain("transient interruption");
    expect(region.textContent).not.toMatch(/paused|unlock your vault/i);
  });

  // PRD #1809 M5: a data_volume_full park announces the disk space it waits on, not the
  // generic transient interruption.
  it("announces a data_volume_full park as waiting for disk space", async () => {
    renderPage({ status: "recovery_wait", recovery_wait_cause: "data_volume_full", recovery_retry_not_before: "2026-01-01T09:30:00Z" });
    const region = await waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement | null;
      if (!el || el.textContent === "") throw new Error("not announced yet");
      return el;
    });
    expect(region.textContent).toBe(
      "The worker's disk is full or nearly full. uzi frees space on the worker and the run retries automatically after its scheduled time, including when already due. Admission may still refuse execution.",
    );
    expect(region.textContent).not.toContain("transient interruption");
  });

  // PRD #1590 D6: a Codex account hold announces its own action, never the transient park.
  const codexHold = (action: string | null): Partial<Run> => ({
    status: "recovery_wait",
    recovery_wait_cause: "codex_account_unavailable",
    codex_account_action: action,
    codex_secret_id: null,
    codex_secret_label: "work",
    codex_select_reason: null,
  });
  const announced = () =>
    waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement | null;
      if (!el || el.textContent === "") throw new Error("not announced yet");
      return el;
    });

  it("announces a relogin_required Codex hold as a re-login, not a transient park or a question", async () => {
    renderPage(codexHold("relogin_required"));
    const region = await announced();
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toBe("This run is waiting for you to log in to its Codex credential again.");
    expect(region.textContent).not.toContain("transient interruption");
    expect(region.textContent).not.toContain("asking you a question");
  });

  it.each([
    ["reconciling", "This run is waiting while its Codex account repairs its login. No action is needed."],
    ["verifying_login", "This run is waiting while uzi verifies the new Codex login."],
    ["resuming", "The Codex account is usable again. This run is resuming."],
    [null, "This run is waiting on its Codex account and will resume once the account is usable."],
  ])("announces the %s Codex action with its own sentence", async (action, sentence) => {
    renderPage(codexHold(action));
    const region = await announced();
    expect(region.textContent).toBe(sentence);
    expect(region.textContent).not.toContain("transient interruption");
    expect(region.textContent).not.toContain("asking you a question");
    expect(region.textContent).not.toContain("log in to its Codex credential");
  });

  it("re-announces on a verifying_login → resuming transition", async () => {
    const { rerender } = renderPage(codexHold("verifying_login"));
    expect((await announced()).textContent).toBe("This run is waiting while uzi verifies the new Codex login.");
    mockUseRunStream.mockReturnValue({
      run: run(codexHold("resuming")),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    rerender(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    await waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement;
      expect(el.textContent).toBe("The Codex account is usable again. This run is resuming.");
    });
    // Resuming no longer promises a future recovery: the account is already usable.
    const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement;
    expect(el.textContent).not.toContain("once the account is usable");
  });
});

// PRD #1190 (finding [5]): a run parking into `paused` is a deliberate owner hold a
// screen-reader user must be told about — it must announce through the SAME persistent
// region as the other parks, on the CONTENT CHANGE (a region born holding text is silent).
describe("RunView park announcement — paused (PRD #1190, a11y)", () => {
  function setStream(over: Partial<Run>) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
  }

  it("announces the paused park on a running→paused transition through the always-mounted region", async () => {
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    setStream({ status: "running", started_at: "2026-01-01T00:00:00Z" });
    const { rerender } = render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    await screen.findByText("Add rate limiting");
    // Running: the region exists but is empty (nothing to announce yet).
    const before = document.querySelector('div.sr-only[role="status"]') as HTMLElement;
    expect(before.textContent).toBe("");

    // Transition to paused: the SAME region gains the paused message.
    setStream({ status: "paused", started_at: "2026-01-01T00:00:00Z", updated_at: "2026-01-01T03:42:00Z" });
    rerender(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    const region = await waitFor(() => {
      const el = document.querySelector('div.sr-only[role="status"]') as HTMLElement | null;
      if (!el || el.textContent === "") throw new Error("not announced yet");
      return el;
    });
    expect(region.getAttribute("aria-live")).toBe("polite");
    expect(region.textContent).toBe(
      "The run is paused. Resume it from this page or with the uzi run resume command.",
    );
    // Mutation guards: it is the paused copy, not another park's.
    expect(region.textContent).not.toContain("asking you a question");
    expect(region.textContent).not.toContain("pooled Anthropic token");
    expect(region.textContent).not.toContain("next follow-up");
  });
});

// Count checks exercise the real card; row-only checks use MilestoneRows directly.
function ProgressCountCard({ run }: { run: Run }) {
  return <RunProgressCard run={{...run, progress: null}} />;
}
describe("RunProgressCard reported counts (PRD #122)", () => {
  const ms = (n: number) =>
    Array.from({ length: n }, (_, i) => ({ id: `m${i + 1}`, title: `Milestone ${i + 1}` }));

  it("renders reported counts for a milestone-structured run", () => {
    render(<ProgressCountCard run={run({ milestones: ms(7), milestones_completed: ["m1", "m2", "m3"] })} />);
    expect(screen.getByText("3 of 7 reported complete")).toBeTruthy();
  });

  it("renders NOTHING for a run with no milestones — the iteration badge stands alone", () => {
    const { container } = render(<ProgressCountCard run={run({ milestones: null })} />);
    expect(container.textContent).toBe("");
  });

  it("renders – of N reported (not a reported zero) when the tracker was never reported (PRD #265 M2)", () => {
    render(<ProgressCountCard run={run({ milestones: ms(4), milestones_completed: null })} />);
    expect(screen.getByText("– of 4 reported")).toBeTruthy();
    expect(screen.queryByText("0 of 4 reported complete")).toBeNull();
  });

  it("still renders 0 of N reported complete when an empty completion set WAS reported (genuine zero)", () => {
    render(<ProgressCountCard run={run({ milestones: ms(4), milestones_completed: [] })} />);
    expect(screen.getByText("0 of 4 reported complete")).toBeTruthy();
  });

  // PRD #390 D5 / M4. The two cases above assert the visible LABEL; the tooltip that tells the
  // states apart on hover is a `title` ATTRIBUTE, invisible to a text query — so a regression
  // that handed the neutral state the "reported complete" wording (or the reverse) would slip
  // past them. Assert the attribute on both states directly.
  it("carries the 'not reported' tooltip on the neutral state and 'reported complete' on a genuine zero (PRD #390 D5)", () => {
    const { rerender } = render(<ProgressCountCard run={run({ milestones: ms(4), milestones_completed: null })} />);
    const neutral = screen.getByText("– of 4 reported");
    expect(neutral.getAttribute("title")).toBe("No milestone completion reported for this run");
    rerender(<ProgressCountCard run={run({ milestones: ms(4), milestones_completed: [] })} />);
    const zero = screen.getByText("0 of 4 reported complete");
    expect(zero.getAttribute("title")).toBe("Milestones reported complete of the approved plan");
  });
});

describe("ProgressCountCard (done / in-progress / left, PRD #122)", () => {
  const milestones = [
    { id: "a", title: "First milestone" },
    { id: "b", title: "Second milestone" },
    { id: "c", title: "Third milestone" },
  ];

  it("renders every title with a done / in-progress / left indicator", () => {
    render(
      <MilestoneRows run={run({ milestones, milestones_completed: ["a"], milestones_in_progress: ["b"] })} />,
    );
    expect(screen.getByText("First milestone")).toBeTruthy();
    expect(screen.getByText("Second milestone")).toBeTruthy();
    expect(screen.getByText("Third milestone")).toBeTruthy();
    expect(screen.getByLabelText("reported complete")).toBeTruthy();
    expect(screen.getByLabelText("in progress")).toBeTruthy();
    expect(screen.getByLabelText("not started")).toBeTruthy();
  });

  // PRD Decision 6: the worker REPORTS completion; nothing in uzi verified it, so the
  // copy must not say "verified". This is the header-wording guard.
  it("says 'reported complete' and NEVER implies verification", () => {
    const { container } = render(<ProgressCountCard run={run({ milestones, milestones_completed: ["a"] })} />);
    expect(screen.getByText("1 of 3 reported complete")).toBeTruthy();
    expect(container.textContent?.toLowerCase()).not.toContain("verified");
  });

  it("shows a done/total count that is clamped to frozen membership", () => {
    render(<ProgressCountCard run={run({ milestones, milestones_completed: ["a", "b", "gone"] })} />);
    // "gone" is not a frozen member, so the count clamps to 2/3, never 3/3.
    expect(screen.getByText("2 of 3 reported complete")).toBeTruthy();
  });

  it("renders NOTHING for a run with no milestones", () => {
    const { container } = render(<ProgressCountCard run={run({ milestones: null })} />);
    expect(container.textContent).toBe("");
  });

  it("shows '–/N' (not '0/N') in the header when completion was never reported (PRD #265 M2)", () => {
    render(<ProgressCountCard run={run({ milestones, milestones_completed: null })} />);
    expect(screen.getByText("– of 3 reported")).toBeTruthy();
    expect(screen.queryByText("0 of 3 reported complete")).toBeNull();
    // Every milestone still renders as not-started — honest, just no longer a failure-look.
    expect(screen.getAllByLabelText("not started")).toHaveLength(3);
  });

  it("shows a genuine '0/3' when an empty completion set WAS reported", () => {
    render(<ProgressCountCard run={run({ milestones, milestones_completed: [] })} />);
    expect(screen.getByText("0 of 3 reported complete")).toBeTruthy();
  });

  it("renders an untrusted title as PLAIN text, never a Markdown link", () => {
    const { container } = render(
      <MilestoneRows
        run={run({ milestones: [{ id: "x", title: "[pwn](http://evil.test)" }], milestones_completed: [] })}
      />,
    );
    const title = screen.getByText("[pwn](http://evil.test)");
    expect(title).toBeTruthy();
    expect(title.closest("a")).toBeNull();
    expect(container.querySelector("a")).toBeNull();
  });
});

describe("CompletionStatePanel — honest completion-interlock detail (PRD #1226 M5, D8)", () => {
  // Issue #3250: the non-completion hold set must not change what the panel did for each
  // pre-existing reason. The old sites disagreed on membership (an early return for two reasons,
  // a "held" deny-list for five plus the paused-only token-switch holds), so pin each outcome.
  it.each([
    ["provider_unavailable", false],
    ["iteration_budget_exhausted", false],
    ["codex_policy_hold", false],
    ["credential_disabled", true],
    ["credentials_reset", true],
    ["base_attestation_missing", true],
    ["repo_agent_source_unavailable", true],
    ["credential_switch_settling", true],
    ["credential_switch_unsettled", true],
    ["run_override_unavailable", false],
    ["run_env_history_unavailable", false],
    ["phase_switch_unavailable", false],
    ["provider_not_granted", false],
  ] as const)("a paused run held on %s with a live completion phase shows the panel: %s", (hold, shown) => {
    const { container } = render(<CompletionStatePanel run={run({ status: "paused", completion_phase: "checking", hold_reason: hold })} />);
    expect(container.textContent?.includes("Completion state") ?? false).toBe(shown);
  });

  it.each([
    ["provider_unavailable", false],
    ["iteration_budget_exhausted", true],
    ["codex_policy_hold", true],
    ["credential_disabled", false],
    ["credentials_reset", false],
    ["base_attestation_missing", false],
    ["repo_agent_source_unavailable", false],
    ["credential_switch_settling", true],
    ["credential_switch_unsettled", true],
    ["run_override_unavailable", false],
    ["run_env_history_unavailable", false],
    ["phase_switch_unavailable", false],
    ["provider_not_granted", false],
  ] as const)("a retained %s marker on a non-paused run with no phase shows the panel: %s", (hold, shown) => {
    const { container } = render(<CompletionStatePanel run={run({ status: "queued", completion_phase: "", hold_reason: hold })} />);
    expect(container.textContent?.includes("Completion state") ?? false).toBe(shown);
  });

  it("renders unmet ids, the attempt count, and the same-worker-only hold context when blocked", () => {
    const { container } = render(
      <CompletionStatePanel
        run={run({
          completion_phase: "blocked",
          completion_unmet: ["m3", "m5"],
          completion_attempts: 2,
          hold_reason: "completion_blocked",
          hold_context: "unavailable(same_worker_only)",
        })}
      />,
    );
    // The bounded unmet milestone ids.
    expect(screen.getByText("m3")).toBeTruthy();
    expect(screen.getByText("m5")).toBeTruthy();
    // The structural attempt count.
    expect(screen.getByText("2")).toBeTruthy();
    // The hold context, verbatim — the durability limitation is VISIBLE.
    expect(container.textContent).toContain("unavailable(same_worker_only)");
    // D8: the copy states the hold is same-worker-only and explicitly disclaims
    // cross-worker durability — it must NOT present the hold as cross-worker durable.
    expect(container.textContent).toContain("same worker only");
    expect(container.textContent).toContain("not durable across workers");
    expect(container.textContent?.toLowerCase()).not.toContain("durable across all workers");
    expect(container.textContent?.toLowerCase()).not.toContain("cross-worker durable");
  });

  it("renders while checking (live state) with no hold context box", () => {
    const { container } = render(
      <CompletionStatePanel
        run={run({ completion_phase: "checking", completion_unmet: [], completion_attempts: 1 })}
      />,
    );
    expect(screen.getByText("Completion state")).toBeTruthy();
    expect(screen.getByText("1")).toBeTruthy();
    // No hold while merely checking — the same-worker-only note is absent.
    expect(container.textContent).not.toContain("same worker only");
  });

  it("sanitizes an unmet id at the render boundary (D8), stripping format characters", () => {
    // The ids are server-validated milestone keys, but D8 says sanitize at the render
    // boundary anyway — a bidi/zero-width character in the id must not survive to the DOM.
    // Built from escapes at runtime (never raw control bytes in source): U+202E RIGHT-TO-
    // LEFT OVERRIDE and U+200B ZERO WIDTH SPACE.
    const rlo = "m\u202E7";
    const zwsp = "m\u200B8";
    render(
      <CompletionStatePanel
        run={run({
          completion_phase: "reworking",
          completion_unmet: [rlo, zwsp],
          completion_attempts: 1,
        })}
      />,
    );
    // The override/zero-width characters are stripped, leaving the bare id text.
    expect(screen.getByText("m7")).toBeTruthy();
    expect(screen.getByText("m8")).toBeTruthy();
  });

  it("renders NOTHING when completion_phase is '' and hold_reason is null", () => {
    const { container } = render(
      <CompletionStatePanel
        run={run({ completion_phase: "", hold_reason: null, completion_unmet: [], completion_attempts: 0 })}
      />,
    );
    expect(container.textContent).toBe("");
  });

  // Issue #3181: a token-switch hold has its own panel; it is not a completion hold, so this
  // panel stays empty for it. The control shows an unknown hold_reason does render here.
  it.each([
    ["credential_switch_settling", false],
    ["credential_switch_unsettled", false],
    ["some_future_hold", true],
  ] as const)("hold_reason %s on a paused run with no completion phase renders: %s", (hold, renders) => {
    const { container } = render(
      <CompletionStatePanel
        run={run({ status: "paused", completion_phase: "", hold_reason: hold, completion_unmet: [], completion_attempts: 0 })}
      />,
    );
    expect(container.textContent !== "").toBe(renders);
  });

  it("renders NOTHING for a run that carries none of the completion fields (rollout skew / non-interlocked)", () => {
    // The default run() builder sets no completion fields — a non-interlocked run (or an
    // old api pod omitting them) must look exactly as today.
    const { container } = render(<CompletionStatePanel run={run({})} />);
    expect(container.textContent).toBe("");
  });
});

// PRD #1227 M4: the owner completion-decision surface. Rendered whole-page (useRunStream
// mocked) so the controls are exercised where they live — the act() wiring (page banner +
// busy), canSteer gating and refreshRun are all real. A realistic completion-blocked DTO
// (completion_phase "blocked", frozen milestones, a fenced revision) backs every case.
describe("RunView — owner completion decisions (PRD #1227 M4)", () => {
  const BLOCKED: Partial<Run> = {
    status: "paused",
    completion_interlock: true,
    completion_phase: "blocked",
    completion_attempts: 2,
    completion_revision: 3,
    completion_unmet: ["m2"],
    hold_reason: "completion_blocked",
    hold_context: "unavailable(same_worker_only)",
    milestones: [
      { id: "m1", title: "Add the endpoint" },
      { id: "m2", title: "Write the tests" },
      { id: "m3", title: "Update the docs" },
    ],
    milestones_completed: ["m1"],
  };

  function renderPage(over: Partial<Run>, canSteer: boolean) {
    const refreshRun = vi.fn();
    const submit = vi.fn();
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit,
      refreshRun,
      inputs: [],
      canSteer,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const utils = render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
    return { ...utils, refreshRun, submit };
  }

  it("shows the owner decision controls (tabs + revision) on a completion-blocked run", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    // The three decision modes + the current revision are all present for the owner.
    expect(screen.getByRole("button", { name: "Continue" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Reduce scope" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Accept criteria" })).toBeTruthy();
    expect(screen.getByText("revision 3")).toBeTruthy();
    // Continue is the default mode, so its submit is reachable straight away.
    expect(screen.getByRole("button", { name: "Continue run" })).toBeTruthy();
  });

  it("a NON-OWNER sees inert explanatory text and NO decision buttons", async () => {
    renderPage(BLOCKED, false);
    await screen.findByText("Completion decision");
    expect(
      screen.getByText(/only the run's owner can decide how to resolve a completion block/i),
    ).toBeTruthy();
    // None of the write affordances render for a non-owner (never a button that would 404).
    expect(screen.queryByRole("button", { name: "Reduce scope" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Accept criteria" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Continue run" })).toBeNull();
  });

  it("continue submit posts api.continueCompletionDecision(id, guidance) then refreshRun", async () => {
    const { refreshRun } = renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.change(screen.getByLabelText(/guidance \(optional\)/i), {
      target: { value: "try the alternative approach for m2" },
    });
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Continue run" }));
    });
    await waitFor(() =>
      expect(mockApi.continueCompletionDecision).toHaveBeenCalledWith(
        "r1",
        "try the alternative approach for m2",
      ),
    );
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("partial submit (after Review & confirm) posts the kept set + fenced revision", async () => {
    const { refreshRun } = renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    // Defer m3 (uncheck "keep in scope"); m1 + m2 stay in scope.
    fireEvent.click(screen.getByRole("checkbox", { name: /keep update the docs in scope/i }));
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Docs are deprioritized for this release." },
    });
    fireEvent.click(screen.getByRole("button", { name: "Review & confirm" }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Confirm scope reduction" }));
    });
    await waitFor(() =>
      expect(mockApi.partialCompletionDecision).toHaveBeenCalledWith(
        "r1",
        ["m1", "m2"],
        "Docs are deprioritized for this release.",
        3,
      ),
    );
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("accept submit (after Review & confirm) posts the exact criterion ids + fenced revision", async () => {
    const { refreshRun } = renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Accept criteria" }));
    // Only in-scope, not-completed, not-accepted milestones offer a criterion — m1 is
    // completed, so the candidates are m2 and m3. Accept m2's criterion only.
    fireEvent.click(screen.getByRole("checkbox", { name: /accept write the tests/i }));
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Manual QA covers this criterion." },
    });
    fireEvent.click(screen.getByRole("button", { name: "Review & confirm" }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Confirm acceptance" }));
    });
    await waitFor(() =>
      expect(mockApi.acceptCompletionDecision).toHaveBeenCalledWith(
        "r1",
        ["m2.c1"],
        "Manual QA covers this criterion.",
        3,
      ),
    );
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
  });

  it("a completed milestone offers no accept criterion (m1 is completed)", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Accept criteria" }));
    expect(screen.getByRole("checkbox", { name: /accept write the tests/i })).toBeTruthy();
    expect(screen.getByRole("checkbox", { name: /accept update the docs/i })).toBeTruthy();
    // m1 ("Add the endpoint") is completed, so its criterion is never offered.
    expect(screen.queryByRole("checkbox", { name: /accept add the endpoint/i })).toBeNull();
  });

  // ── Client-side submit guards (partialOk / acceptOk) and the accept-mode exclusion ─────
  // The "Review & confirm" gate stays DISABLED until a decision is actually valid, so an
  // invalid request is never formed. These pin each disabling arm so a regression weakening
  // partialOk / acceptOk / acceptCandidates is caught rather than silently round-tripping.
  it("partial: keeping ALL milestones (nothing deferred) + a reason keeps Review & confirm disabled", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    // Every in-scope milestone stays kept (no checkbox toggled) — defer set is empty.
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "A reason, but nothing is being deferred." },
    });
    expect(
      (screen.getByRole("button", { name: "Review & confirm" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("partial: deferring ALL in-scope milestones (nothing kept) + a reason keeps Review & confirm disabled", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    // Uncheck every in-scope milestone (m1, m2, m3) — the kept set becomes empty.
    fireEvent.click(screen.getByRole("checkbox", { name: /keep add the endpoint in scope/i }));
    fireEvent.click(screen.getByRole("checkbox", { name: /keep write the tests in scope/i }));
    fireEvent.click(screen.getByRole("checkbox", { name: /keep update the docs in scope/i }));
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Deferring everything is not a partial." },
    });
    expect(
      (screen.getByRole("button", { name: "Review & confirm" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("partial: a valid kept/deferred split but a BLANK reason keeps Review & confirm disabled", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    // Defer m3, keep m1 + m2 — a valid split, but leave the required reason empty.
    fireEvent.click(screen.getByRole("checkbox", { name: /keep update the docs in scope/i }));
    expect(
      (screen.getByRole("button", { name: "Review & confirm" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("accept: no criterion checked + a reason keeps Review & confirm disabled", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Accept criteria" }));
    // A reason but no criterion selected — an accept must name ≥1 criterion.
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Nothing is actually selected to accept." },
    });
    expect(
      (screen.getByRole("button", { name: "Review & confirm" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("accept: one criterion checked but a BLANK reason keeps Review & confirm disabled", async () => {
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Accept criteria" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /accept write the tests/i }));
    // Criterion selected but the required reason is left empty.
    expect(
      (screen.getByRole("button", { name: "Review & confirm" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  });

  it("accept: excludes completed/accepted/deferred milestones, leaving the empty state", async () => {
    renderPage(
      {
        ...BLOCKED,
        completion_revision: 4,
        // m1 completed (milestones_completed from BLOCKED), m2 accepted, m3 deferred — so no
        // milestone is a candidate and acceptCandidates is empty.
        completion_deferred: [{ milestone_id: "m3", reason: "Out of scope now", revision: 2 }],
        completion_accepted: [
          { id: "m2.c1", milestone_id: "m2", text: "Write the tests", reason: "Manual QA covers it", revision: 3 },
        ],
      },
      true,
    );
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Accept criteria" }));
    expect(screen.getByText("No unmet criteria are available to accept.")).toBeTruthy();
    // None of the milestones offers an accept checkbox.
    expect(screen.queryByRole("checkbox", { name: /accept add the endpoint/i })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: /accept write the tests/i })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: /accept update the docs/i })).toBeNull();
  });

  it("a 409 revision conflict surfaces the server message inline (role=alert) and does not crash", async () => {
    mockApi.partialCompletionDecision.mockRejectedValue(
      new ApiError(409, "the contract revision has changed; re-read and re-decide"),
    );
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /keep update the docs in scope/i }));
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Docs later." },
    });
    fireEvent.click(screen.getByRole("button", { name: "Review & confirm" }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Confirm scope reduction" }));
    });
    // The conflict message is legible at the form (and on the page banner) — never a crash.
    expect(
      (await screen.findAllByText(/the contract revision has changed/i)).length,
    ).toBeGreaterThan(0);
    expect(screen.getAllByRole("alert").length).toBeGreaterThan(0);
    expect(screen.getByText("Completion decision")).toBeTruthy();
  });

  it("a FAILED decision (409 conflict) still refreshes the run so the panel leaves the stale revision", async () => {
    mockApi.partialCompletionDecision.mockRejectedValue(
      new ApiError(409, "the contract revision has changed; re-read and re-decide"),
    );
    const { refreshRun } = renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /keep update the docs in scope/i }));
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Docs later." },
    });
    fireEvent.click(screen.getByRole("button", { name: "Review & confirm" }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Confirm scope reduction" }));
    });
    // The submit failed, yet the run is refreshed so a re-submit sees the server's current
    // revision instead of looping on the same stale contract_revision, and the error still shows.
    await waitFor(() => expect(refreshRun).toHaveBeenCalled());
    expect(
      (await screen.findAllByText(/the contract revision has changed/i)).length,
    ).toBeGreaterThan(0);
  });

  it("a 400 on the accept call (unknown criterion) is surfaced inline", async () => {
    mockApi.acceptCompletionDecision.mockRejectedValue(
      new ApiError(400, 'criterion "m9.c1" is not a known unmet criterion'),
    );
    renderPage(BLOCKED, true);
    await screen.findByText("Completion decision");
    fireEvent.click(screen.getByRole("button", { name: "Accept criteria" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /accept write the tests/i }));
    fireEvent.change(screen.getByLabelText(/reason \(required\)/i), {
      target: { value: "Waiving this one." },
    });
    fireEvent.click(screen.getByRole("button", { name: "Review & confirm" }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Confirm acceptance" }));
    });
    expect(
      (await screen.findAllByText(/is not a known unmet criterion/i)).length,
    ).toBeGreaterThan(0);
  });

  it("renders the immutable deferred/accepted history, and shows an already-deferred milestone read-only in the partial control", async () => {
    renderPage(
      {
        ...BLOCKED,
        // m3 already deferred at rev 2; m2's criterion already accepted at rev 3.
        completion_revision: 4,
        completion_deferred: [{ milestone_id: "m3", reason: "Out of scope now", revision: 2 }],
        completion_accepted: [
          { id: "m2.c1", milestone_id: "m2", text: "Write the tests", reason: "Manual QA covers it", revision: 3 },
        ],
      },
      true,
    );
    await screen.findByText("Completion decision");
    // The read-only history lists both decisions with their revision + reason.
    expect(screen.getByText(/deferred at rev 2/)).toBeTruthy();
    expect(screen.getByText(/Out of scope now/)).toBeTruthy();
    expect(screen.getByText(/accepted at rev 3/)).toBeTruthy();
    expect(screen.getByText(/Manual QA covers it/)).toBeTruthy();

    // In the partial control, m3 is no longer selectable (it is already deferred), and an
    // accepted milestone (m2) is keep-locked so it can never be deferred.
    fireEvent.click(screen.getByRole("button", { name: "Reduce scope" }));
    expect(screen.queryByRole("checkbox", { name: /keep update the docs in scope/i })).toBeNull();
    expect(screen.getByText(/Already deferred/)).toBeTruthy();
    const acceptedKeep = screen.getByRole("checkbox", {
      name: /keep write the tests in scope/i,
    }) as HTMLInputElement;
    expect(acceptedKeep.disabled).toBe(true);
    expect(acceptedKeep.checked).toBe(true);
  });

  it("self-hides on a run that is not completion-blocked (direct component render)", () => {
    const { container } = render(
      <CompletionDecisionPanel
        run={run({ completion_phase: "checking", completion_interlock: true })}
        canSteer
        busy={false}
        act={async (fn) => {
          await fn();
          return true;
        }}
        refreshRun={vi.fn()}
      />,
    );
    expect(container.textContent).toBe("");
  });
});

describe("PlanPanel proposed milestones (candidate list, PRD #122)", () => {
  it("renders the candidate titles as plain JSX at the gate, never through Markdown", async () => {
    render(
      <PlanPanel
        run={run({
          milestones_candidate: [
            { id: "c1", title: "Ship the thing" },
            { id: "c2", title: "[pwn](http://evil.test)" },
          ],
        })}
        busy={false}
        onApprove={() => {}}
        onReject={() => {}}
      />,
    );
    expect(await screen.findByText("Proposed milestones")).toBeTruthy();
    expect(screen.getByText("Ship the thing")).toBeTruthy();
    // The untrusted candidate title stays literal text — an approval dialog must never
    // mint a clickable link from an agent-authored title.
    const hostile = screen.getByText("[pwn](http://evil.test)");
    expect(hostile.closest("a")).toBeNull();
  });

  it("renders no proposed-milestones block when the candidate list is null", async () => {
    render(
      <PlanPanel run={run({ milestones_candidate: null })} busy={false} onApprove={() => {}} onReject={() => {}} />,
    );
    // Wait for the panel to settle (its best-effort repos fetch resolves), then assert absence.
    await screen.findByRole("button", { name: /Approve plan/ });
    expect(screen.queryByText("Proposed milestones")).toBeNull();
  });
});

// PRD #1391 Run B M3d (D13): the held-outcome banner + the discard-confirmation modal that
// gates the cancel. Rendered whole-page (useRunStream mocked) so the CENTRAL cancel path is
// exercised where it lives, covering every cancel entry point at once.
describe("RunView — held-outcome banner + discard confirmation (PRD #1391 M3d)", () => {
  function renderPage(over: Partial<Run>, submit: ReturnType<typeof vi.fn>, canSteer = true) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit,
      refreshRun: vi.fn(),
      inputs: [],
      canSteer,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  const HELD: Partial<Run> = {
    status: "running",
    started_at: "2026-01-01T00:00:00Z",
    outcome_pending: { reason: "gap_unrecoverable" },
  };

  function renderRoutedPage(submits: Record<string, ReturnType<typeof vi.fn>>) {
    mockUseRunStream.mockImplementation((runId) => ({
      run: run({ ...HELD, id: runId }),
      messages: [],
      connected: true,
      error: "",
      submit: submits[runId],
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: true,
    }) as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const router = createMemoryRouter(
      [{ path: "/runs/:id", element: <RunView /> }],
      { initialEntries: ["/runs/r1"] },
    );
    return { router, ...render(<RouterProvider router={router} />) };
  }

  // A stable substring of the modal body copy that names the concrete loss (avoids the
  // apostrophe/em-dash so the regex stays plain). Presence == the modal is open.
  const MODAL_BODY = /Discarding it cancels the run and throws that finished result away/i;

  it("renders the banner naming the held outcome's reason in plain terms", async () => {
    renderPage(HELD, vi.fn());
    await screen.findByText("Add rate limiting");
    expect(
      screen.getByText(/Outcome held on the worker: some of the run's updates can't be recovered/i),
    ).toBeTruthy();
  });

  it("does NOT render the banner when outcome_pending is null", async () => {
    renderPage({ status: "running", started_at: "2026-01-01T00:00:00Z", outcome_pending: null }, vi.fn());
    await screen.findByText("Add rate limiting");
    expect(screen.queryByText(/Outcome held on the worker:/i)).toBeNull();
  });

  it("a cancel that returns the typed 409 opens the modal; confirming retries with the discard bit", async () => {
    // The server refuses the first cancel with the typed 409 (no discard bit) and accepts the
    // confirmed retry (discard bit set). submit is the ONLY cancel path, so this proves the
    // whole central flow.
    const submit = vi.fn(
      async (
        _kind: string,
        _body?: string,
        _selection?: unknown,
        _override?: boolean,
        discardPendingOutcome?: boolean,
      ) => {
        if (!discardPendingOutcome) {
          throw new ApiError(409, "cancel refused", {
            reason: "outcome_pending_confirmation_required",
          });
        }
        return undefined;
      },
    );
    renderPage(HELD, submit);
    await screen.findByText("Add rate limiting");

    // Trigger the cancel from the banner's own resolution button.
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard held outcome/i }));
    });

    // The typed 409 pops the modal that names what is lost, NOT a raw error banner.
    await screen.findByText(MODAL_BODY);

    // Confirm → the cancel is retried WITH the discard bit.
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard and cancel/i }));
    });
    await waitFor(() => {
      const last = submit.mock.calls[submit.mock.calls.length - 1];
      expect(last[0]).toBe("cancel");
      expect(last[4]).toBe(true);
    });
    // The modal closes on success.
    await waitFor(() => expect(screen.queryByText(MODAL_BODY)).toBeNull());
    // The first (unconfirmed) cancel carried no discard bit.
    expect(submit.mock.calls[0][4]).toBeFalsy();
  });

  it("closes an open discard confirmation when the route changes runs", async () => {
    const submitR1 = vi.fn(async () => {
      throw new ApiError(409, "cancel refused", {
        reason: "outcome_pending_confirmation_required",
      });
    });
    const submitR2 = vi.fn(async () => undefined);
    const { router } = renderRoutedPage({ r1: submitR1, r2: submitR2 });
    await screen.findByText("Add rate limiting");

    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard held outcome/i }));
    });
    await screen.findByText(MODAL_BODY);

    await act(async () => {
      await router.navigate("/runs/r2");
    });

    await waitFor(() => expect(screen.queryByText(MODAL_BODY)).toBeNull());
    expect(submitR2).not.toHaveBeenCalled();
  });

  it("ignores a confirmation-required response from the run shown before navigation", async () => {
    let rejectR1!: (reason?: unknown) => void;
    const pendingR1 = new Promise<never>((_resolve, reject) => {
      rejectR1 = reject;
    });
    const submitR1 = vi.fn(() => pendingR1);
    const submitR2 = vi.fn(async () => undefined);
    const { router } = renderRoutedPage({ r1: submitR1, r2: submitR2 });
    await screen.findByText("Add rate limiting");

    fireEvent.click(screen.getByRole("button", { name: /discard held outcome/i }));
    await waitFor(() => expect(submitR1).toHaveBeenCalledTimes(1));

    await act(async () => {
      await router.navigate("/runs/r2");
    });
    await act(async () => {
      rejectR1(
        new ApiError(409, "cancel refused", {
          reason: "outcome_pending_confirmation_required",
        }),
      );
      await Promise.resolve();
    });

    await waitFor(() => {
      const discard = screen.getByRole("button", { name: /discard held outcome/i }) as HTMLButtonElement;
      expect(discard.disabled).toBe(false);
    });
    expect(screen.queryByText(MODAL_BODY)).toBeNull();
    expect(submitR2).not.toHaveBeenCalled();
  });

  it("'Keep waiting' closes the modal without cancelling", async () => {
    const submit = vi.fn(async () => {
      throw new ApiError(409, "cancel refused", {
        reason: "outcome_pending_confirmation_required",
      });
    });
    renderPage(HELD, submit);
    await screen.findByText("Add rate limiting");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard held outcome/i }));
    });
    await screen.findByText(MODAL_BODY);
    const callsBefore = submit.mock.calls.length;
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /keep waiting/i }));
    });
    await waitFor(() => expect(screen.queryByText(MODAL_BODY)).toBeNull());
    // No further cancel was issued by closing the modal.
    expect(submit.mock.calls.length).toBe(callsBefore);
  });

  it("the destructive confirm uses the solid danger variant, not the soft one", async () => {
    const submit = vi.fn(async () => {
      throw new ApiError(409, "cancel refused", {
        reason: "outcome_pending_confirmation_required",
      });
    });
    renderPage(HELD, submit);
    await screen.findByText("Add rate limiting");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard held outcome/i }));
    });
    await screen.findByText(MODAL_BODY);
    // dangerSolid (bg-danger) is the "confirmed-destructive" style; the soft `danger`
    // variant (bg-danger/10) is reserved for routine deletes and must not be used here.
    const confirm = screen.getByRole("button", { name: /discard and cancel/i });
    expect(confirm.className).toContain("bg-danger");
    expect(confirm.className).not.toContain("bg-danger/10");
  });

  it("a non-409 discard-retry failure renders INSIDE the modal and keeps it open", async () => {
    // The first (unconfirmed) cancel is refused with the typed 409 → modal opens. The
    // confirmed retry then fails with a plain 500, which must surface in the modal body — the
    // page-level <Alert> renders behind the `fixed inset-0 z-50` overlay and would be invisible.
    const submit = vi.fn(
      async (
        _kind: string,
        _body?: string,
        _selection?: unknown,
        _override?: boolean,
        discardPendingOutcome?: boolean,
      ): Promise<undefined> => {
        if (!discardPendingOutcome) {
          throw new ApiError(409, "cancel refused", {
            reason: "outcome_pending_confirmation_required",
          });
        }
        throw new ApiError(500, "worker unreachable");
      },
    );
    renderPage(HELD, submit);
    await screen.findByText("Add rate limiting");

    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard held outcome/i }));
    });
    await screen.findByText(MODAL_BODY);

    // Confirm → the retry throws a non-409 error.
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard and cancel/i }));
    });

    // The reason is shown IN the modal (which stays open), not on the page banner.
    await screen.findByText("worker unreachable");
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText("worker unreachable")).toBeTruthy();
    expect(within(dialog).getByText(MODAL_BODY)).toBeTruthy();
    // The page-level actionErr <Alert> (role="alert") must NOT carry this failure — routing
    // it there instead of the modal would hide it behind the overlay. This pins the modal-vs-page
    // routing: on the unfixed code the text lands on the page alert, failing both checks.
    for (const alert of screen.queryAllByRole("alert")) {
      expect(alert.textContent ?? "").not.toContain("worker unreachable");
    }

    // A fresh confirm clears the stale modal-local error. Point submit at success this time.
    submit.mockImplementation(async () => undefined);
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: /discard and cancel/i }));
    });
    await waitFor(() => expect(screen.queryByText("worker unreachable")).toBeNull());
    // …and the modal closes on the now-successful retry.
    await waitFor(() => expect(screen.queryByText(MODAL_BODY)).toBeNull());
  });
});

// issue #1486: when mr_web_url is null (rows created before it was persisted), the MR/PR
// link is RECONSTRUCTED from the repo web URL, and that reconstruction must be forge-aware.
// A GitHub run must build a `/pull/<n>` link, not GitLab's `/-/merge_requests/<n>` (the bug:
// the old code hard-coded the GitLab path, producing a 404 link on GitHub). The repo web
// URL is fetched via api.listRepos, so this renders the whole page with that mock supplying
// an https GitHub repo base.
describe("RunView — forge-aware MR/PR link fallback when mr_web_url is null (#1486)", () => {
  function renderPage(over: Partial<Run>, repoWebUrl: string) {
    mockUseRunStream.mockReturnValue({
      run: run(over),
      messages: [],
      connected: true,
      error: "",
      submit: vi.fn(),
      refreshRun: vi.fn(),
      inputs: [],
      canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    // The default listRepos mock returns []; give it a repo matching the run's repo_id so
    // the page resolves repoWebUrl and the fallback reconstruction can run.
    mockApi.listRepos.mockResolvedValue({
      repos: [{ id: "repo1", web_url: repoWebUrl } as unknown as Repo],
    });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("builds a /pull/<n> anchor for a github run (never GitLab's /-/merge_requests/)", async () => {
    renderPage(
      {
        status: "completed",
        forge_type: "github",
        mr_web_url: null,
        mr_iid: 42,
        branch: "agent/issue-1486",
      },
      "https://github.com/ns/repo",
    );
    // The listRepos fetch resolves in an effect, so the anchor appears after settle.
    const link = (await screen.findByRole("link", {
      name: /Open pull request/i,
    })) as HTMLAnchorElement;
    const href = link.getAttribute("href") ?? "";
    expect(href).toBe("https://github.com/ns/repo/pull/42");
    // Non-vacuous: the old hard-coded GitLab path would end /-/merge_requests/42 and fail here.
    expect(href.endsWith("/pull/42")).toBe(true);
    expect(href).not.toContain("/-/merge_requests/");
  });
});

// PRD #1809 M6 (D8): each parked panel carries the checkpoint-durability line and the run's HOME
// size on its worker, and says neither when the server sent neither.
describe("parked panels: checkpoint durability and run size (PRD #1809 M6)", () => {
  const GIB = 1073741824;
  const facts = { checkpoint_contains_latest: false, home_bytes: 4 * GIB, cache_bytes: 3 * GIB } as const;

  it("the recovery park shows both facts", () => {
    render(<RecoveryWaitPanel run={run({ status: "recovery_wait", ...facts })} />);
    expect(screen.getByText(/does not contain the latest committed work/)).toBeTruthy();
    expect(screen.getByText("Home on the worker: 4 GiB, including 3 GiB of rebuildable caches.")).toBeTruthy();
  });

  it("the pause park shows both facts", () => {
    render(<PausedPanel run={run({ status: "paused", ...facts, checkpoint_contains_latest: true })} busy={false} onResume={vi.fn()} onStop={vi.fn()} />);
    expect(screen.getByText("The published checkpoint contains the latest work.")).toBeTruthy();
    expect(screen.getByText(/Home on the worker: 4 GiB/)).toBeTruthy();
  });

  it("the usage-limit park shows both facts", () => {
    render(
      <LimitWaitPanel run={run({ status: "limit_wait", wait_on_limit: true, ...facts })} busy={false} onToggle={vi.fn()} onStop={vi.fn()} />,
    );
    expect(screen.getByText(/does not contain the latest committed work/)).toBeTruthy();
    expect(screen.getByText(/Home on the worker: 4 GiB/)).toBeTruthy();
  });

  it("a park with no report and no size adds neither line", () => {
    render(<RecoveryWaitPanel run={run({ status: "recovery_wait" })} />);
    expect(screen.queryByText(/published checkpoint/)).toBeNull();
    expect(screen.queryByText(/Home on the worker/)).toBeNull();
  });
});

// PRD #1795 D5: the whole-page plan-gate path. The verdict names the revision of the plan on
// screen; a 409 gate_revision_mismatch is not a page-banner failure but a panel notice naming
// the revision to review, and the run is refetched so the panel shows the plan that replaced it.
describe("RunView — plan-gate verdicts bound to the gate revision (PRD #1795 M4)", () => {
  const extra = mockApi as unknown as Record<string, unknown>;
  beforeEach(() => {
    // The gate page's worker list and token picker self-fetch; neither is in the shared mock.
    extra.listWorkers = vi.fn().mockResolvedValue({ workers: [] });
    extra.listSecrets = vi.fn().mockResolvedValue({ secrets: [] });
  });
  afterEach(() => {
    delete extra.listWorkers;
    delete extra.listSecrets;
  });

  function streamWith(r: ReturnType<typeof run>, submit: ReturnType<typeof vi.fn>, refreshRun: ReturnType<typeof vi.fn>) {
    mockUseRunStream.mockReturnValue({
      run: r,
      messages: [],
      connected: true,
      error: "",
      submit,
      refreshRun,
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
  }
  function mismatch(current: number) {
    return new ApiError(409, `the plan gate changed: this verdict was sent for revision 2, the run is at revision ${current}`, {
      error: "the plan gate changed",
      reason: "gate_revision_mismatch",
      current_gate_revision: current,
    });
  }

  function renderGate(submit: ReturnType<typeof vi.fn>, refreshRun: ReturnType<typeof vi.fn>) {
    mockUseRunStream.mockReturnValue({
      run: run({ status: "awaiting_approval", gate_revision: 2, plan_md: "# Plan two" }),
      messages: [],
      connected: true,
      error: "",
      submit,
      refreshRun,
      inputs: [],
      canSteer: true,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    return render(
      <MemoryRouter initialEntries={["/runs/r1"]}>
        <RunView />
      </MemoryRouter>,
    );
  }

  it("approve submits the displayed gate revision", async () => {
    const submit = vi.fn().mockResolvedValue(undefined);
    renderGate(submit, vi.fn());
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await waitFor(() => expect(submit).toHaveBeenCalledTimes(1));
    const call = submit.mock.calls[0];
    expect(call[0]).toBe("approve_plan");
    expect(call[5]).toBe(2);
  });

  it("a reject refused with 409 gate_revision_mismatch shows the notice and refetches the run", async () => {
    const submit = vi.fn(async () => {
      throw new ApiError(409, "the plan gate changed: this verdict was sent for revision 2, the run is at revision 3", {
        error: "the plan gate changed",
        reason: "gate_revision_mismatch",
        current_gate_revision: 3,
      });
    });
    const refreshRun = vi.fn().mockResolvedValue(undefined);
    renderGate(submit, refreshRun);

    fireEvent.click(await screen.findByRole("button", { name: "Reject" }));
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Send rejection" }));
    });

    expect(submit.mock.calls[0]).toEqual(["reject_plan", "", undefined, undefined, undefined, 2]);
    await screen.findByText("Your decision was not applied: the run now shows plan revision 3. Review it and decide again.");
    expect(refreshRun).toHaveBeenCalled();
    // The refusal is the panel notice, not the page's generic error banner (paired with the
    // positive notice assertion above, so this cannot pass on an empty render).
    expect(screen.queryByText(/the plan gate changed: this verdict was sent/)).toBeNull();
  });

  it("a verdict refused with 409 plan_expired shows the expiry notice and refetches the run", async () => {
    const submit = vi.fn(async () => {
      throw new ApiError(409, "The plan approval expired and the run was cancelled; this decision was not applied.", {
        error: "The plan approval expired and the run was cancelled; this decision was not applied.",
        reason: "plan_expired",
      });
    });
    const refreshRun = vi.fn().mockResolvedValue(undefined);
    renderGate(submit, refreshRun);

    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });

    await screen.findByText("The plan approval expired and the run was cancelled; your decision was not applied.");
    expect(refreshRun).toHaveBeenCalled();
    // Not the revision-mismatch retry notice, and not the server's raw "this decision" wording.
    expect(screen.queryByText(/decide again/)).toBeNull();
    expect(screen.queryByText(/this decision was not applied/)).toBeNull();
  });

  it("any other verdict error still surfaces on the page banner with no revision notice", async () => {
    const submit = vi.fn(async () => {
      throw new ApiError(409, "run has already finished");
    });
    const refreshRun = vi.fn();
    renderGate(submit, refreshRun);

    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await screen.findByText("run has already finished");
    expect(screen.queryByText(/was not applied/)).toBeNull();
    expect(refreshRun).not.toHaveBeenCalled();
  });

  // Between the 409 and the refetch the run on screen is still the refused revision; the page
  // stays busy until the refetch settles, so no click can bind a verdict to it.
  it("stays busy after a mismatch until the refetch settles", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    let settle: () => void = () => {};
    const refreshRun = vi.fn(
      () =>
        new Promise<void>((res) => {
          settle = res;
        }),
    );
    renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await waitFor(() => expect(refreshRun).toHaveBeenCalledTimes(1));
    expect((screen.getByRole("button", { name: /Approve plan/ }) as HTMLButtonElement).disabled).toBe(true);

    await act(async () => {
      settle();
    });
    await waitFor(() =>
      expect((screen.getByRole("button", { name: /Approve plan/ }) as HTMLButtonElement).disabled).toBe(false),
    );
  });

  // The refetch shows the run left the gate, so PlanPanel unmounts with its notice: the page
  // itself must still tell the owner their decision was not applied.
  it("a mismatch whose refetch shows the run left the gate gets a page-level notice", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(2);
    });
    const refreshRun = vi.fn(async () => {
      streamWith(run({ status: "running", gate_revision: 2, plan_md: "# Plan two" }), submit, refreshRun);
    });
    renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await screen.findByText("Your plan decision was not applied: the run is no longer waiting for plan approval.");
    expect(screen.queryByRole("button", { name: /Approve plan/ })).toBeNull();
  });

  const LEFT_GATE = "Your plan decision was not applied: the run is no longer waiting for plan approval.";
  const tree = () => (
    <MemoryRouter initialEntries={["/runs/r1"]}>
      <RunView />
    </MemoryRouter>
  );

  // The page-level notice is for a run that LEFT the gate. A refetch that keeps the run at the
  // gate leaves the wording to the panel; the page must not also claim it stopped waiting.
  it("a mismatch whose refetch keeps the run at the gate gets no page-level notice", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(async () => {
      streamWith(run({ status: "awaiting_approval", gate_revision: 3, plan_md: "# Plan three" }), submit, refreshRun);
    });
    renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    // Paired with the positive panel notice, so the negative cannot pass on an empty render.
    await screen.findByText("Your decision was not applied: the run now shows plan revision 3. Review it and decide again.");
    expect(screen.queryByText(LEFT_GATE)).toBeNull();
  });

  // The refetch already shows a later gate (4) than the one the refusal named (3): the notice
  // about revision 3 is stale on arrival and must not greet plan four.
  it("a mismatch at 3 whose run is at revision 4 clears the panel notice", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(async () => {
      streamWith(run({ status: "awaiting_approval", gate_revision: 4, plan_md: "# Plan four" }), submit, refreshRun);
    });
    renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await waitFor(() => expect(refreshRun).toHaveBeenCalledTimes(1));
    await waitFor(() =>
      expect((screen.getByRole("button", { name: /Approve plan/ }) as HTMLButtonElement).disabled).toBe(false),
    );
    expect(screen.getByText("Plan four")).toBeTruthy();
    expect(screen.queryByText(/was not applied/)).toBeNull();
  });

  it("a mismatch notice clears when a later gate revision arrives after the refetch", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(async () => {
      streamWith(run({ status: "awaiting_approval", gate_revision: 3, plan_md: "# Plan three" }), submit, refreshRun);
    });
    const { rerender } = renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await screen.findByText("Your decision was not applied: the run now shows plan revision 3. Review it and decide again.");

    streamWith(run({ status: "awaiting_approval", gate_revision: 4, plan_md: "# Plan four" }), submit, refreshRun);
    rerender(tree());
    await screen.findByText("Plan four");
    await waitFor(() => expect(screen.queryByText(/was not applied/)).toBeNull());
  });

  // The page-level notice describes the run as the refetch showed it. Once the run moves on
  // (running -> completed), the notice is history and is retired.
  it("the page-level notice clears when the run's status changes after the refetch", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(2);
    });
    const refreshRun = vi.fn(async () => {
      streamWith(run({ status: "running", gate_revision: 2, plan_md: "# Plan two" }), submit, refreshRun);
    });
    const { rerender } = renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await screen.findByText(LEFT_GATE);

    // A re-render with the same status keeps it (the notice is not retired by any render).
    rerender(tree());
    expect(screen.getByText(LEFT_GATE)).toBeTruthy();

    streamWith(run({ status: "completed", gate_revision: 2, plan_md: "# Plan two" }), submit, refreshRun);
    rerender(tree());
    await waitFor(() => expect(screen.queryByText(LEFT_GATE)).toBeNull());
  });

  // A current-0 refusal names no revision, so the revision rule cannot retire it: the next
  // gate revision the run shows does.
  it("a current-0 refusal clears when the run shows a new gate revision", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(0);
    });
    const refreshRun = vi.fn().mockResolvedValue(undefined);
    const { rerender } = renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    await act(async () => {
      fireEvent.click(approve);
    });
    await screen.findByText("Your decision was not applied because the plan gate changed. Check the plan and try again.");

    streamWith(run({ status: "awaiting_approval", gate_revision: 3, plan_md: "# Plan three" }), submit, refreshRun);
    rerender(tree());
    await screen.findByText("Plan three");
    await waitFor(() => expect(screen.queryByText(/was not applied/)).toBeNull());
  });

  // A hung refetch cannot hold the gate busy: the wait is bounded, after which the page is
  // usable again with the notice still showing.
  it("a hung refetch after a mismatch releases busy after the bounded wait", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(() => new Promise<void>(() => {}));
    renderGate(submit, refreshRun);
    const approve = await screen.findByRole("button", { name: /Approve plan/ });
    vi.useFakeTimers();
    try {
      await act(async () => {
        fireEvent.click(approve);
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(refreshRun).toHaveBeenCalledTimes(1);
      expect((screen.getByRole("button", { name: /Approve plan/ }) as HTMLButtonElement).disabled).toBe(true);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(4900);
      });
      expect((screen.getByRole("button", { name: /Approve plan/ }) as HTMLButtonElement).disabled).toBe(true);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(100);
      });
      expect((screen.getByRole("button", { name: /Approve plan/ }) as HTMLButtonElement).disabled).toBe(false);
      expect(
        screen.getByText("Your decision was not applied: the run now shows plan revision 3. Review it and decide again."),
      ).toBeTruthy();
    } finally {
      vi.useRealTimers();
    }
  });

  // PRD #1795 B6: once the bounded wait releases busy, plan two may still be on screen. A retry
  // from the still-open composer must keep naming the revision it was opened on (2), never the
  // revision the 409 reported (3), which the owner has not seen.
  it("retry after a hung refetch still targets the displayed plan", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(() => new Promise<void>(() => {}));
    renderGate(submit, refreshRun);
    await screen.findByRole("button", { name: "Reject" });
    fireEvent.click(screen.getByRole("button", { name: "Reject" }));
    vi.useFakeTimers();
    try {
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "Send rejection" }));
        await vi.advanceTimersByTimeAsync(5000);
      });
      expect(screen.getByText("Plan two")).toBeTruthy();
      expect((screen.getByRole("button", { name: "Send rejection" }) as HTMLButtonElement).disabled).toBe(false);
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: "Send rejection" }));
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(submit).toHaveBeenCalledTimes(2);
      expect(submit.mock.calls[1]).toEqual(["reject_plan", "", undefined, undefined, undefined, 2]);
    } finally {
      vi.useRealTimers();
    }
  });

  it("a request-changes retry after a hung refetch still targets the displayed plan", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(() => new Promise<void>(() => {}));
    renderGate(submit, refreshRun);
    fireEvent.click(await screen.findByRole("button", { name: "Request changes" }));
    fireEvent.change(screen.getByPlaceholderText(/sent to the planning session/), { target: { value: "split M2" } });
    vi.useFakeTimers();
    try {
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /Send & revise/ }));
        await vi.advanceTimersByTimeAsync(5000);
      });
      expect(screen.getByText("Plan two")).toBeTruthy();
      // The refused revise leaves the composer open with the owner's text.
      expect((screen.getByPlaceholderText(/sent to the planning session/) as HTMLTextAreaElement).value).toBe(
        "split M2",
      );
      expect((screen.getByRole("button", { name: /Send & revise/ }) as HTMLButtonElement).disabled).toBe(false);
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: /Send & revise/ }));
        await vi.advanceTimersByTimeAsync(0);
      });
      expect(submit).toHaveBeenCalledTimes(2);
      expect(submit.mock.calls[1]).toEqual(["revise_plan", "split M2", undefined, undefined, undefined, 2]);
    } finally {
      vi.useRealTimers();
    }
  });

  // A FAILED refetch (refreshRun rejects) propagates out of the bounded wait into `act`: busy is
  // released, the failure is on the page banner, the refusal notice stays, and plan two is still on
  // screen. The retry from the still-open composer keeps naming revision 2. (useRunStream's own
  // refreshRun catches a failed GET and resolves, which is the hung/unchanged case above; this
  // pins the contract for a refetch that does reject.)
  const composers = [
    {
      name: "reject",
      open: "Reject",
      send: "Send rejection",
      draft: undefined,
      verb: "reject_plan",
      text: "",
    },
    {
      name: "request-changes",
      open: "Request changes",
      send: /Send & revise/,
      draft: "split M2",
      verb: "revise_plan",
      text: "split M2",
    },
  ] as const;
  for (const c of composers) {
    it(`a ${c.name} retry after a failed refetch still targets the displayed plan`, async () => {
      const submit = vi.fn(async () => {
        throw mismatch(3);
      });
      const refreshRun = vi.fn().mockRejectedValue(new ApiError(503, "refetch failed: network down"));
      renderGate(submit, refreshRun);
      fireEvent.click(await screen.findByRole("button", { name: c.open }));
      if (c.draft !== undefined) {
        fireEvent.change(screen.getByPlaceholderText(/sent to the planning session/), { target: { value: c.draft } });
      }
      await act(async () => {
        fireEvent.click(screen.getByRole("button", { name: c.send }));
      });
      await waitFor(() => expect(refreshRun).toHaveBeenCalledTimes(1));
      await screen.findByText("refetch failed: network down");
      expect(
        screen.getByText("Your decision was not applied: the run now shows plan revision 3. Review it and decide again."),
      ).toBeTruthy();
      expect(screen.getByText("Plan two")).toBeTruthy();
      const send = screen.getByRole("button", { name: c.send }) as HTMLButtonElement;
      expect(send.disabled).toBe(false);
      // Nothing newer is displayed, so there is nothing to re-bind to.
      expect(screen.queryByRole("button", { name: /Decide on the displayed plan/ })).toBeNull();

      await act(async () => {
        fireEvent.click(send);
      });
      await waitFor(() => expect(submit).toHaveBeenCalledTimes(2));
      expect(submit.mock.calls[1]).toEqual([c.verb, c.text, undefined, undefined, undefined, 2]);
    });
  }

  // The explicit restart, end to end: the 409 reported 3, the refetch shows 4. The composer offers
  // to decide on the plan shown (4), and the retry then names 4, never the reported 3.
  it("the restart button re-binds an open composer to the displayed plan after a refetch", async () => {
    const submit = vi.fn(async () => {
      throw mismatch(3);
    });
    const refreshRun = vi.fn(async () => {
      streamWith(run({ status: "awaiting_approval", gate_revision: 4, plan_md: "# Plan four" }), submit, refreshRun);
    });
    renderGate(submit, refreshRun);
    fireEvent.click(await screen.findByRole("button", { name: "Reject" }));
    fireEvent.change(screen.getByPlaceholderText(/sent back to the agent/), { target: { value: "too broad" } });
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Send rejection" }));
    });
    await screen.findByText("Plan four");
    expect(submit.mock.calls[0]).toEqual(["reject_plan", "too broad", undefined, undefined, undefined, 2]);

    const restart = await screen.findByRole("button", { name: "Decide on the displayed plan (revision 4)" });
    await waitFor(() => expect((restart as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(restart);
    expect((screen.getByPlaceholderText(/sent back to the agent/) as HTMLTextAreaElement).value).toBe("too broad");
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Send rejection" }));
    });
    await waitFor(() => expect(submit).toHaveBeenCalledTimes(2));
    expect(submit.mock.calls[1]).toEqual(["reject_plan", "too broad", undefined, undefined, undefined, 4]);
  });
});

describe("M1 plan cross-check detail refresh", () => {
  function message(seq: number): RunMessage {
    return { seq, kind: "cross_check", agent: null, agent_instance: null, agent_label: null,
      created_at: "2026-07-04T00:00:00Z", payload: { stage: "plan", verdict: "approve", reason_class: "approve", findings: null } };
  }
  function setup() {
    let current = run({ status: "running" });
    let messages: RunMessage[] = [];
    let resolve: (() => void) | undefined;
    const refreshRunPassive = vi.fn(() => new Promise<void>((done) => { resolve = done; }));
    const refreshRun = vi.fn();
    const router = createMemoryRouter([{ path: "/runs/:id", element: <RunView /> }], { initialEntries: ["/runs/r1"] });
    mockUseRunStream.mockImplementation(() => ({ run: current, messages, connected: true, error: "",
      submit: vi.fn(), refreshRun, refreshRunPassive, inputs: [], canSteer: false } as unknown as ReturnType<typeof useRunStream>));
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    const r = render(<RouterProvider router={router} />);
    return { ...r, router, refreshRun, refreshRunPassive,
      async update(next: RunMessage[], detail?: Run["plan_cross_check_summary"]) {
        messages = next;
        if (detail) current = { ...current, plan_cross_check_summary: detail };
        await act(async () => { await router.navigate("/runs/" + current.id); });
      },
      async settle() { await act(async () => { resolve?.(); }); },
      changeRun(id: string) { current = { ...current, id }; messages = []; },
    };
  }
  it("refreshes absent detail from an event without reload, deduplicates replay and coalesces bursts", async () => {
    const r = setup();
    expect(r.refreshRunPassive).not.toHaveBeenCalled();
    await r.update([message(3)]);
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(1);
    // useRunStream deduplicates replay frames before RunView receives messages.
    await r.update([message(3)]);
    await r.update([message(3), message(4), message(5)]);
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(1);
    await r.settle();
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(2);
    await r.settle();
    await r.update([message(3), message(4), message(5)], {
      round: 1, verdict: "approve", reason_class: "approve", findings: { summary: "# Refreshed evidence", items: null },
      checker_run_id: null, checker_model: null, checker_effort: null, checker_model_source: null, checker_effort_source: null, usage: null, historical: false,
    });
    expect(screen.getByRole("heading", { name: "Refreshed evidence" })).toBeTruthy();
    await r.update([message(3), message(4), message(5)]);
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(2);
    // Socket-driven reads stay passive so they never restore a vault keyslot (ADR-3508).
    expect(r.refreshRun).not.toHaveBeenCalled();
  });
  it("M1 pending detail refreshes and non-plan events do not trigger reads", async () => {
    const r = setup();
    await r.update([{ ...message(1), payload: { stage: "implementation" } }], {
      round: 1, verdict: "pending", reason_class: null, findings: null,
      checker_run_id: null, checker_model: null, checker_effort: null, checker_model_source: null, checker_effort_source: null, usage: null, historical: false,
    });
    expect(r.refreshRunPassive).not.toHaveBeenCalled();
    expect(screen.getByText("Checked candidate: Pending")).toBeTruthy();
    await r.update([message(2)]);
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(1);
    await r.settle();
    await r.update([message(2)], {
      round: 1, verdict: "revise", reason_class: "revise", findings: { summary: "New checker evidence", items: null },
      checker_run_id: null, checker_model: null, checker_effort: null, checker_model_source: null, checker_effort_source: null, usage: null, historical: false,
    });
    expect(screen.getByText("New checker evidence")).toBeTruthy();
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(1);
  });
  it("drops queued follow-ups after navigation and tracks sequence per run", async () => {
    const r = setup();
    await r.update([message(3)]);
    await r.update([message(4)]);
    r.changeRun("r2");
    await act(async () => { await r.router.navigate("/runs/r2"); });
    await r.settle();
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(1);
    await r.update([message(1)]);
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(2);
    await r.settle();
    r.changeRun("r1");
    await act(async () => { await r.router.navigate("/runs/r1"); });
    await r.update([message(4)]);
    expect(r.refreshRunPassive).toHaveBeenCalledTimes(2);
  });
});

describe("ADR-3508 status-driven reads stay passive", () => {
  const extra = mockApi as unknown as Record<string, unknown>;
  afterEach(() => { delete extra.listWorkers; });
  it("a socket-driven status change fetches workers, settings and findings passively", async () => {
    const listWorkers = vi.fn().mockResolvedValue({ workers: [] });
    extra.listWorkers = listWorkers;
    let current = run({ kind: "issue", status: "running" });
    const refreshRun = vi.fn();
    mockUseRunStream.mockImplementation(() => ({ run: current, messages: [], connected: true, error: "",
      submit: vi.fn(), refreshRun, refreshRunPassive: vi.fn(), inputs: [], canSteer: true } as unknown as ReturnType<typeof useRunStream>));
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    mockApi.getMySettings.mockClear();
    mockApi.listFindings.mockClear();
    const router = createMemoryRouter([{ path: "/runs/:id", element: <RunView /> }], { initialEntries: ["/runs/r1"] });
    render(<RouterProvider router={router} />);
    expect(listWorkers).not.toHaveBeenCalled();
    // A state frame moves the run to its plan gate, then to completed with an open MR.
    current = { ...current, status: "awaiting_approval" };
    await act(async () => { await router.navigate("/runs/r1"); });
    await waitFor(() => expect(listWorkers).toHaveBeenCalled());
    current = { ...current, status: "completed", mr_iid: 42, mr_state: "opened" };
    await act(async () => { await router.navigate("/runs/r1"); });
    await waitFor(() => expect(mockApi.getMySettings).toHaveBeenCalled());
    await waitFor(() => expect(mockApi.listFindings).toHaveBeenCalled());
    expect(listWorkers.mock.calls.every(call => call[0] === true)).toBe(true);
    expect(mockApi.getMySettings.mock.calls.every(call => call[0] === true)).toBe(true);
    expect(mockApi.listFindings.mock.calls.every(call => call[3] === true)).toBe(true);
    expect(refreshRun).not.toHaveBeenCalled();
  });
});

describe("usage-limit provider regression #2360", () => {
  it.each([false, undefined])("qualifies recovery when latest publication is not established: %s", (checkpoint_contains_latest) => {
    const { container } = render(<LimitWaitPanel run={run({ status: "limit_wait", harness: "codex", checkpoint_contains_latest })} busy={false} onToggle={vi.fn()} onStop={vi.fn()} />);
    expect(container.textContent).toContain("A successful recovery restores saved work.");
    expect(container.textContent).toContain("recovery on another worker may be incomplete");
    expect(container.textContent).not.toContain("Nothing is lost");
  });
  it.each([
    ["codex", "Paused on a Codex usage limit"],
    ["claude", "Paused on an Anthropic usage limit"],
    [undefined, "Paused on a usage limit"],
    ["unrecognized-provider", "Paused on a usage limit"],
  ])("names only closed parked context %s", (harness, heading) => {
    render(<LimitWaitPanel run={run({ status: "limit_wait", harness: harness as Run["harness"], wait_on_limit: true })} busy={false} onToggle={vi.fn()} onStop={vi.fn()} />);
    expect(screen.getByRole("status").textContent).toContain(heading);
    expect(screen.getByLabelText("Wait out future usage limits on this run")).toBeTruthy();
    expect(screen.queryByText(/unrecognized-provider/)).toBeNull();
  });
  it.each([true, false])("keeps the shared setting neutral for read-only state %s", (wait_on_limit) => {
    render(<LimitWaitPanel run={run({ status: "running", harness: "codex", wait_on_limit })} canSteer={false} busy={false} onToggle={vi.fn()} onStop={vi.fn()} />);
    expect(screen.getByText(`${wait_on_limit ? "Waiting" : "Not waiting"} out future usage limits on this run — only its owner can change this.`)).toBeTruthy();
  });
});

describe("RunView side-only usage panel", () => {
  const entry = (over: Record<string, unknown> = {}) => ({
    "claude-haiku-4-5": { inputTokens: 400, outputTokens: 40, cacheReadInputTokens: 0, cacheCreationInputTokens: 0, costUSD: 0.01, costStatus: "metered", ...over },
  });
  const msg = (kind: string, payload: unknown): RunMessage => ({
    seq: 1, kind, agent: "lead", agent_instance: null, agent_label: null, payload, created_at: "2026-07-12T00:00:00Z",
  });
  const usageOf = (cost_status: "metered" | "unreported") => ({
    input_tokens: 0, cache_read_tokens: 0, cache_creation_tokens: 0, output_tokens: 0, cost_usd: 0, cost_status,
  });
  function showWith(messages: RunMessage[], cost_status: "metered" | "unreported" = "metered") {
    mockUseRunStream.mockReturnValue({
      run: run({ status: "failed", usage: usageOf(cost_status) }), messages, connected: true, error: "", submit: vi.fn(),
      refreshRun: vi.fn(), inputs: [], canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    render(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
  }
  const rowsOf = (table: HTMLElement) =>
    Array.from(table.querySelectorAll("tbody tr")).map((tr) => Array.from(tr.querySelectorAll("td")).map((td) => td.textContent ?? ""));

  it("renders the summary rows and Run total for a summary-only run", async () => {
    showWith([msg("summary_usage", { pass: "plan", model_usage: entry() })]);
    const table = await screen.findByRole("table", { name: "Summary usage" });
    expect(rowsOf(table)).toEqual([
      ["Intent, plan & PR summaries", "—", "400", "0", "40", "$0.01"],
      ["Run total", "—", "400", "0", "40", "$0.01"],
    ]);
    expect(screen.queryByRole("table", { name: "Per-phase usage" })).toBeNull();
  });

  it("renders Now summaries and Run total for a Now-note-only run", async () => {
    showWith([msg("progress_note", { text: "Reading the code", model_usage: entry() })]);
    const table = await screen.findByRole("table", { name: "Summary usage" });
    expect(rowsOf(table)).toEqual([
      ["Now summaries", "—", "400", "0", "40", "$0.01"],
      ["Run total", "—", "400", "0", "40", "$0.01"],
    ]);
  });

  it("shows unpriced side spend as n/a, not $0, under a metered run status", async () => {
    showWith([msg("summary_usage", { pass: "plan", model_usage: entry({ costUSD: 0, costStatus: "unreported" }) })], "metered");
    const table = await screen.findByRole("table", { name: "Summary usage" });
    const rows = rowsOf(table);
    expect(rows[0]?.[5]).toBe("n/a");
    expect(rows[1]?.[5]).toBe("n/a");
    expect(rows.flat().join(" ")).not.toMatch(/\$0/);
  });
});

describe("RunView rejection presentation", () => {
  it.each([
    ["base_diverged", null, "rejected", "neutral"],
    ["base_diverged", "plan_rejected", "stopped", "neutral"],
    ["agent_failure", null, "failed", "danger"],
  ] as const)("renders %s / %s hero and reason", async (fail_origin, stop_kind, label, tone) => {
    mockUseRunStream.mockReturnValue({
      run: run({ status: "failed", fail_origin, stop_kind, landing_state: "needs_landing", failure_reason: "terminal reason" }),
      messages: [], connected: true, error: "", submit: vi.fn(), refreshRun: vi.fn(), inputs: [], canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    render(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
    const hero = await screen.findByText(`Run ${label}`);
    expect(hero.classList.contains(tone === "neutral" ? "text-fg" : "text-danger")).toBe(true);
    expect(screen.getByText("terminal reason").classList.contains(tone === "neutral" ? "text-muted" : "text-danger/80")).toBe(true);
    const pill = screen.getByText(label === "failed" ? "needs landing" : label);
    expect(pill.classList.contains(tone === "neutral" ? "text-neutral-fg" : "text-danger")).toBe(true);
  });
});


describe("HealthFlag Codex admission", () => {
  it.each([["rate_limit", "a rate limit"], ["overload", "overload"]] as const)("shows %s from read-time fields and clears on expiry", (cls, words) => {
    const now = vi.spyOn(Date, "now").mockReturnValue(Date.parse("2026-10-27T12:00:00Z"));
    try {
      const at = "2026-10-27T12:01:37Z";
      const r = run({ status: "queued", health: "waiting_worker", codex_admission_class: cls,
        codex_admission_eligible_at: at, health_reason: `waiting: provider reported a rate limit; account admission eligible after ${at}` });
      const { container, unmount } = render(<HealthFlag run={r} />);
      expect(container.textContent).toContain(`waiting: provider reported ${words}; account admission eligible after ${at}`);
      expect(container.textContent).not.toContain("stuck for");
      unmount();
      now.mockReturnValue(Date.parse(at));
      const expired = render(<HealthFlag run={r} />);
      expect(expired.container.textContent).toContain("waiting for worker");
      expect(expired.container.textContent).not.toContain("provider reported");
    } finally { now.mockRestore(); }
  });
  it("keeps maintenance primary and eligibility in its tooltip", () => {
    const now = vi.spyOn(Date, "now").mockReturnValue(0);
    try {
      const { container } = render(<HealthFlag run={run({ status: "queued", queue_reason: "maintenance",
        codex_admission_class: "overload", codex_admission_eligible_at: "2026-10-27T12:01:37Z" })} />);
      const pill = container.querySelector('[data-queue-reason="maintenance"]')!;
      expect(pill.textContent).toBe("waiting: uzi is in maintenance mode");
      expect(pill.getAttribute("title")).toBe("waiting: provider reported overload; account admission eligible after 2026-10-27T12:01:37Z");
    } finally { now.mockRestore(); }
  });
});


it.each([
  "handoff setup has not finished",
  "your vault is locked, so this run can't start",
  "recovery custody capacity is full; retained holds still protect your work; resolve or discard a retained hold to free capacity",
  "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Workers settings",
  // Issue #4423: legacy wording from an older API during a rolling upgrade.
  "new runs are paused: the custody hold limit setting could not be read; an admin should check Admin → Instance settings",
  "this run has reached its own custody hold limit; retained holds still protect its work; resolve or discard this run's own retained holds to let it start",
  "your Codex account is unavailable (quarantined or being re-linked), so this run can't start",
])("HealthFlag Codex admission keeps %s primary", (reason) => {
  const now = vi.spyOn(Date, "now").mockReturnValue(0);
  try {
    const { container } = render(<HealthFlag run={run({ status: "queued", health: "waiting_worker", health_reason: reason,
      codex_admission_class: "overload", codex_admission_eligible_at: "2026-10-27T12:01:37Z" })} />);
    expect(container.textContent).toContain(reason);
    expect(container.querySelector("[title]")!.getAttribute("title")).toBe("waiting: provider reported overload; account admission eligible after 2026-10-27T12:01:37Z");
  } finally { now.mockRestore(); }
});


describe("RunView stored harness decision placement", () => {
  it("shows creation evidence for queued runs without a credential label", () => {
    viewerVault(true);
    mockUseRunStream.mockReturnValue({
      run: run({ status: "queued", harness: "codex", anthropic_secret_label: null, codex_secret_label: null,
        harness_decision: { preferred: "claude", chosen: "codex", reason: "overflow",
          preferred_score: 0, other_score: 60, preferred_measured: null, other_measured: 60,
          preferred_held: true, other_held: false,
          preferred_weekly_reset_at: null, other_weekly_reset_at: null } }),
      messages: [], connected: true, error: "", submit: vi.fn(), refreshRun: vi.fn(), inputs: [], canSteer: false,
    } as unknown as ReturnType<typeof useRunStream>);
    mockApi.getRunReview.mockResolvedValue({ review: null, pending_judge: null });
    render(<MemoryRouter initialEntries={["/runs/r1"]}><RunView /></MemoryRouter>);
    expect(screen.getByRole("region", { name: "Harness decision at creation time" }).textContent).toContain("preferred claude, chosen codex. Reason: overflow");
  });
});

describe("CiAutofixPanel — per-run CI-autofix checkbox (issue #4617)", () => {
  const LABEL = /automatically fix ci failures/i;
  const okResponse = {
    run: null as unknown as Run,
    ci_autofix_governing_run_id: null,
    ci_autofix_inflight_fix_run_ids: [] as string[],
  };
  const renderPanel = (over: Partial<Run>, extra: { canSteer?: boolean; userDefault?: boolean | null; busy?: boolean; onChanged?: () => void } = {}) =>
    render(
      <MemoryRouter>
        <CiAutofixPanel
          run={run(over)}
          busy={extra.busy ?? false}
          canSteer={extra.canSteer ?? true}
          userDefault={extra.userDefault ?? null}
          onChanged={extra.onChanged}
        />
      </MemoryRouter>,
    );

  beforeEach(() => {
    mockApi.setRunCiAutofix.mockReset();
    mockApi.setRunCiAutofix.mockResolvedValue(okResponse);
  });
  afterEach(cleanup);

  it("renders for an owner's issue run, checked by default", () => {
    renderPanel({ kind: "issue" });
    expect((screen.getByLabelText(LABEL) as HTMLInputElement).checked).toBe(true);
  });

  it("is hidden for a chat run and for a non-owner", () => {
    renderPanel({ kind: "chat" });
    expect(screen.queryByLabelText(LABEL)).toBeNull();
    cleanup();
    renderPanel({ kind: "issue" }, { canSteer: false });
    expect(screen.queryByLabelText(LABEL)).toBeNull();
  });

  it("reflects an explicit override over the user default, and inherits otherwise", () => {
    renderPanel({ ci_autofix_enabled: false }, { userDefault: true });
    expect((screen.getByLabelText(LABEL) as HTMLInputElement).checked).toBe(false);
    cleanup();
    renderPanel({ ci_autofix_enabled: null }, { userDefault: false });
    expect((screen.getByLabelText(LABEL) as HTMLInputElement).checked).toBe(false);
  });

  it("unchecking sends an explicit false", async () => {
    renderPanel({ id: "r9" });
    fireEvent.click(screen.getByLabelText(LABEL));
    await waitFor(() => expect(mockApi.setRunCiAutofix).toHaveBeenCalledWith("r9", false));
  });

  it("shows Reset to default only when overridden, and it sends null", async () => {
    renderPanel({ ci_autofix_enabled: null });
    expect(screen.queryByRole("button", { name: /reset to default/i })).toBeNull();
    cleanup();
    renderPanel({ id: "r9", ci_autofix_enabled: false });
    fireEvent.click(screen.getByRole("button", { name: /reset to default/i }));
    await waitFor(() => expect(mockApi.setRunCiAutofix).toHaveBeenCalledWith("r9", null));
  });

  it("disables the controls while the page is busy", () => {
    renderPanel({ ci_autofix_enabled: true }, { busy: true });
    expect((screen.getByLabelText(LABEL) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: /reset to default/i }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("names the governing run and in-flight fixes with links", async () => {
    mockApi.setRunCiAutofix.mockResolvedValue({
      ...okResponse,
      ci_autofix_governing_run_id: "gov12345-aaaa",
      ci_autofix_inflight_fix_run_ids: ["fix11111-bbbb", "fix22222-cccc"],
    });
    renderPanel({});
    fireEvent.click(screen.getByLabelText(LABEL));
    expect(await screen.findByText(/governs automatic CI fixes on this branch/i)).toBeTruthy();
    expect(screen.getByRole("link", { name: "gov12345" }).getAttribute("href")).toBe("/runs/gov12345-aaaa");
    expect(screen.getByText(/keep their own setting/i)).toBeTruthy();
    expect(screen.getByRole("link", { name: "fix11111" }).getAttribute("href")).toBe("/runs/fix11111-bbbb");
    expect(screen.getByRole("link", { name: "fix22222" }).getAttribute("href")).toBe("/runs/fix22222-cccc");
  });

  it("renders an API error inline", async () => {
    mockApi.setRunCiAutofix.mockRejectedValue(new ApiError(403, "boom: forbidden"));
    renderPanel({});
    fireEvent.click(screen.getByLabelText(LABEL));
    expect(await screen.findByText(/boom: forbidden/)).toBeTruthy();
  });

  it("calls onChanged after a successful toggle", async () => {
    const onChanged = vi.fn();
    renderPanel({}, { onChanged });
    fireEvent.click(screen.getByLabelText(LABEL));
    await waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1));
  });

  it("removes earlier notes after a later successful toggle with empty hints", async () => {
    mockApi.setRunCiAutofix.mockResolvedValueOnce({
      ...okResponse,
      ci_autofix_governing_run_id: "gov12345-aaaa",
      ci_autofix_inflight_fix_run_ids: ["fix11111-bbbb"],
    });
    renderPanel({});
    fireEvent.click(screen.getByLabelText(LABEL));
    expect(await screen.findByText(/governs automatic CI fixes on this branch/i)).toBeTruthy();
    fireEvent.click(screen.getByLabelText(LABEL));
    await waitFor(() => expect(mockApi.setRunCiAutofix).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText(/governs automatic CI fixes on this branch/i)).toBeNull());
    expect(screen.queryByText(/keep their own setting/i)).toBeNull();
  });

  it("shows the error and no stale notes after a failed toggle following one with notes", async () => {
    mockApi.setRunCiAutofix.mockResolvedValueOnce({
      ...okResponse,
      ci_autofix_governing_run_id: "gov12345-aaaa",
      ci_autofix_inflight_fix_run_ids: ["fix11111-bbbb"],
    });
    mockApi.setRunCiAutofix.mockRejectedValueOnce(new ApiError(403, "boom: forbidden"));
    renderPanel({});
    fireEvent.click(screen.getByLabelText(LABEL));
    expect(await screen.findByText(/governs automatic CI fixes on this branch/i)).toBeTruthy();
    fireEvent.click(screen.getByLabelText(LABEL));
    expect(await screen.findByText(/boom: forbidden/)).toBeTruthy();
    expect(screen.queryByText(/governs automatic CI fixes on this branch/i)).toBeNull();
    expect(screen.queryByText(/keep their own setting/i)).toBeNull();
  });
});
