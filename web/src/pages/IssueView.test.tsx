// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { act, cleanup, render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useNavigate } from "react-router-dom";
import { IssueView } from "./IssueView";
import {
  api,
  ApiError,
  type Card,
  type IssueDetail,
  type Run,
  type RunListItem,
  type SecretMeta,
  type Worker,
} from "../lib/api";
import { useAuth } from "../auth/AuthContext";
import { RECORDED_EFFECTIVE_SCENARIOS } from "../mocks/data/effectiveSettings";

// IssueView loads four endpoints and, for Promote (PRD #764), calls promoteIssue.
// Mock the api and useAuth so the test stays offline.
vi.mock("../lib/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../lib/api")>();
  return {
    ...actual,
    api: {
      getIssue: vi.fn(),
      listRuns: vi.fn(),
      listWorkers: vi.fn(),
      listSecrets: vi.fn(),
      getMySettings: vi.fn(),
      getEffectiveSettings: vi.fn(),
      previewStartSettings: vi.fn(),
      promoteIssue: vi.fn(),
      createRun: vi.fn(),
    },
  };
});
vi.mock("../auth/AuthContext", () => {
  const useAuth = vi.fn();
  // The run-start preview store reads the signed-in user through useOptionalAuth; serve it from
  // the same mocked value so one mockReturnValue(useAuth) drives both.
  return { useAuth, useOptionalAuth: () => useAuth() };
});

const mockApi = vi.mocked(api);

const user = {
  id: "u1",
  email: "admin@uzi.local",
  display_name: "Admin",
  is_admin: false,
  is_active: true,
  autopilot_enabled: false,
  judge_enabled: false,
  ci_autofix_enabled: false,
  attribution_enabled: true,
  ephemeral_workers_enabled: false,
  ephemeral_docker_enabled: false,
  wait_on_limit: false,
  notify_early_limit_reset: false,
  judge_anthropic_secret_id: null,
  judge_anthropic_secret_label: null,
  judge_anthropic_bind_mode: "default" as const,
  created_at: "2026-01-01T00:00:00Z",
  last_login: null,
};

function anIssue(over: Partial<IssueDetail> = {}): IssueDetail {
  return {
    iid: 7,
    title: "A small typo fix",
    state: "opened",
    labels: ["uzi"],
    assignee_ids: [],
    web_url: "https://gitlab.example.com/grp/proj/-/issues/7",
    forge_type: "gitlab",
    author: "alice",
    has_prd_link: false,
    column: "",
    closed: false,
    conflict: false,
    description: "no PRD here",
    bot_forge_user_id: 4021,
    ...over,
  };
}

function aCard(labels: string[]): Card {
  return {
    iid: 7,
    title: "A small typo fix",
    state: "opened",
    labels,
    assignee_ids: [],
    web_url: "https://gitlab.example.com/grp/proj/-/issues/7",
    forge_type: "gitlab",
    author: "alice",
    has_prd_link: false,
    column: "",
    closed: false,
    conflict: false,
    forge_updated_at: "2026-01-01T00:00:00Z",
    latest_run: null,
    pipeline: null,
  };
}

function aRunItem(over: Partial<RunListItem> = {}): RunListItem {
  return {
    id: "run-1",
    repo_id: "repo-1",
    forge_type: "gitlab",
    mr_web_url: null,
    issue_web_url: null,
    kind: "issue",
    issue_iid: 7,
    issue_title: "A run",
    issue_description: "",
    harness: "claude",
    title: null,
    resume_of_run_id: null,
    status: "completed",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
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
    plan_md: null,
    repo_agents: null,
    agent_source: null,
    agent_exclusions: null,
    own_agents: null,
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
    forge_park_max: 0,
    claimed_at: null,
    started_at: "2026-07-05T12:00:00Z",
    finished_at: "2026-07-05T12:05:00Z",
    created_at: "2026-07-05T12:00:00Z",
    updated_at: "2026-07-05T12:05:00Z",
    repo_path: "ns/repo",
    worker_name: "w1",
    judge_verdict: null,
    judge_todo_count: 0,
    ...over,
  } as RunListItem;
}

function setAuth() {
  vi.mocked(useAuth).mockReturnValue({
    user,
    loading: false,
    uziLabel: "uzi",
    autopilotLabel: "autopilot",
    appearance: {
      mode: "dark",
      light_theme: "hall",
      dark_theme: "ember",
      typeface: "system",
      overrides: { mode: null, light_theme: null, dark_theme: null, typeface: null },
      defaults: { mode: "dark", light_theme: "hall", dark_theme: "ember", typeface: "system" },
    },
    vaultUnlocked: true,
    vaultExists: true,
    hasPassword: true,
    judgeEnforcedByAdmin: false,
    effectiveJudgeModel: "opus",
    register: vi.fn(),
    login: vi.fn(),
    logout: vi.fn(),
    refresh: vi.fn(),
    updateUser: vi.fn(),
    serverUnreachable: false,
    retry: vi.fn(),
  });
}

function renderIssueView() {
  return render(
    <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
      <Routes>
        <Route path="/repos/:repoId/issues/:iid" element={<IssueView />} />
      </Routes>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  mockApi.listRuns.mockResolvedValue({ runs: [] });
  mockApi.listWorkers.mockResolvedValue({ workers: [] });
  mockApi.listSecrets.mockResolvedValue({ secrets: [] });
  // PRD #1429 M4a review Fix 1: the viewer's default_harness, no preference by default.
  mockApi.getMySettings.mockResolvedValue({
    settings: {
      harness_overflow_enabled: false,
      default_harness: null,
      judge_runs_on: null,
      default_model: null,
      default_effort: null,
      judge_model: null,
      summary_model: null,
      appearance_mode: null,
      light_theme: null,
      dark_theme: null,
      typeface: null,
      theme: null,
    },
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  // clearAllMocks keeps queued mock*Once implementations, so a test that fails before
  // consuming its queued createRun outcomes would leak them into the next test.
  mockApi.createRun.mockReset();
});

// Issue #124, item 9. The issue TITLE and DESCRIPTION are both forge-supplied, and the
// issue's own audit list names descriptions alongside titles. The description renders
// through <Markdown>, which is hardened against raw HTML and dangerous URL schemes and,
// since issue #319, ALSO strips Cf/bidi control characters centrally — so that pipeline
// now closes the bidi hole by construction for the description (the page's own
// stripUnsafeChars wrap on it is redundant but harmless). The title is a non-Markdown
// escaped-JSX sink and still strips per-site.
describe("IssueView — the forge title and description carry no format characters (#124)", () => {
  it("strips bidi/zero-width characters from both", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({
        title: "Fix the \u202Eparser\u200B bug",
        description: "The \u202Eapproved fix is in `api/`.",
      }),
    });
    const { container } = renderIssueView();
    // Wait for the LOADED, sanitized title before asserting. The "#7" breadcrumb
    // renders from the URL param during the loading state, before getIssue resolves,
    // so anchoring on it let the synchronous assertions below race the async fetch.
    // The stripped title only appears once the issue has loaded and been sanitized,
    // so findByText on it is the deterministic gate for both assertions.
    expect(await screen.findByText("Fix the parser bug")).toBeTruthy();
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(container.textContent).toContain("The approved fix is in");
  });
});

describe("IssueView run history — closed retained recovery detail", () => {
  it.each(["source_end_declined", "private-unknown-detail", null, undefined] as const)(
    "renders RunHistoryRow detail %s without exposing unknown values",
    async detail => {
      setAuth();
      mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
      mockApi.listRuns.mockResolvedValue({
        runs: [aRunItem({
          status: "recovery_wait",
          recovery_wait_cause: "retained_recovery_adoption_failed",
          // Exercise a newer server's unknown value at the API boundary.
          recovery_wait_detail: detail as RunListItem["recovery_wait_detail"],
          recovery_retry_not_before: "2099-01-01T00:00:00Z",
        })],
      });
      renderIssueView();
      const link = await screen.findByRole("link", { name: "view →" });
      expect(link.getAttribute("href")).toBe("/runs/run-1");
      const row = link.closest("li");
      expect(row).not.toBeNull();
      const history = within(row!);
      if (detail === "source_end_declined") {
        expect(history.getByText("source-use end declined")).toBeTruthy();
        const guidance = history.getByTitle(/earlier flight declined source-use end/).getAttribute("title")!;
        expect(guidance).toContain("unchanged worker registration is refused (409)");
        expect(guidance).toContain("different worker registration only enables a guarded attempt");
        expect(guidance).toContain("verified backup");
        expect(guidance).toContain("Only the run owner");
        expect(guidance).toContain("Cancel remains available");
        expect(guidance).toContain("no scheduled retry");
      } else {
        expect(history.getByText("retained recovery integrity hold")).toBeTruthy();
        expect(history.queryByTitle(/earlier flight declined source-use end/)).toBeNull();
      }
      expect(row!.textContent).not.toContain("private-unknown-detail");
      expect(row!.outerHTML).not.toContain("private-unknown-detail");
      expect(row!.textContent).not.toContain("2099");
    },
  );
});

// issue #1486: a run-history row's MR/PR link is reconstructed from the issue's project
// URL when the run has no persisted mr_web_url, and that reconstruction must be
// forge-aware. A github issue + github run must produce a /pull/<n> link, not GitLab's
// hard-coded /-/merge_requests/<n> (a 404 on GitHub) and not an inert chip.
describe("IssueView run history — forge-aware MR/PR link when mr_web_url is null (#1486)", () => {
  it("builds a /pull/<n> RunHistoryRow link for a github issue+run", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({
        forge_type: "github",
        web_url: "https://github.com/ns/repo/issues/7",
      }),
    });
    mockApi.listRuns.mockResolvedValue({
      runs: [
        aRunItem({
          id: "run-1",
          status: "completed",
          forge_type: "github",
          mr_iid: 799,
          mr_state: "opened",
          mr_web_url: null,
        }),
      ],
    });

    const { container } = renderIssueView();

    await screen.findByText("A small typo fix");
    // A real anchor (not an inert span) carrying the GitHub /pull/ path.
    const chip = await waitFor(() => {
      const a = container.querySelector('a[href*="/pull/"]') as HTMLAnchorElement | null;
      expect(a).not.toBeNull();
      return a!;
    });
    expect(chip.getAttribute("href")).toBe("https://github.com/ns/repo/pull/799");
    // Non-vacuous: the old hard-coded path would have produced /-/merge_requests/799.
    expect(container.querySelector('a[href*="merge_requests"]')).toBeNull();
  });
});

it.each([["paused", "Codex policy hold"], ["queued", "queued"], ["completed", "completed"]] as const)("policy history label for %s", async (status, label) => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status, hold_reason: "codex_policy_hold" })] });
  renderIssueView();
  expect(await screen.findByText(label)).toBeTruthy();
  expect(screen.queryByText("codex policy_hold")).toBeNull();
  if (status !== "paused") expect(screen.queryByText("Codex policy hold")).toBeNull();
});

// Issue #3250: only codex_policy_hold and the new run-override hold print the park label in a
// history row; every other pre-existing hold keeps the de-underscored status word.
it.each([
  ["provider_unavailable", "provider unavailable"],
  ["iteration_budget_exhausted", "iteration budget_exhausted"],
  ["credential_disabled", "credential disabled"],
  ["credentials_reset", "credentials reset"],
  ["base_attestation_missing", "base attestation_missing"],
  ["repo_agent_source_unavailable", "repo agent_source_unavailable"],
  ["credential_switch_settling", "credential switch_settling"],
  ["credential_switch_unsettled", "credential switch_unsettled"],
  ["run_override_unavailable", "model choice unavailable: owner hold"],
  ["run_env_history_unavailable", "variable history unavailable: owner hold"],
  ["provider_not_granted", "provider access revoked: owner hold"],
] as const)("history label for a paused run held on %s", async (hold, label) => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "paused", hold_reason: hold })] });
  renderIssueView();
  expect(await screen.findByText(label)).toBeTruthy();
});

// issue #2004: a resumed run's started_at is reset to the last leg, so the history row's
// duration must span from first_started_at to finished_at.
describe("IssueView run history — duration spans from first start (#2004)", () => {
  it("shows the whole-run span for a resumed run", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
    mockApi.listRuns.mockResolvedValue({
      runs: [
        aRunItem({
          id: "run-1",
          status: "completed",
          first_started_at: "2026-07-05T10:00:00Z",
          started_at: "2026-07-05T11:55:00Z",
          finished_at: "2026-07-05T12:00:00Z",
        }),
      ],
    });
    const { container } = renderIssueView();
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(container.textContent).toContain("2h"));
    // The last leg alone (5m) must not be what the row reports.
    expect(container.textContent).not.toMatch(/· 5m/);
  });
});

describe("IssueView PRD presence badge (PRD #764)", () => {
  // A linked prds/*.md is optional but still detected: an issue that has one shows a
  // neutral "PRD" badge; one that does not shows no badge (and no "no PRD link" warning,
  // which the old PRD-required model rendered).
  const BADGE_TITLE = "This issue links a prds/*.md file";

  it("shows the neutral PRD badge when the issue links a PRD", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ has_prd_link: true }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByTitle(BADGE_TITLE)).toBeTruthy();
  });

  it("shows no PRD badge — and no 'no PRD link' warning — when the issue has no PRD", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ has_prd_link: false }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.queryByTitle(BADGE_TITLE)).toBeNull();
    // The retired "no PRD link" warning must not render — a PRD is optional now.
    expect(screen.queryByText("no PRD link")).toBeNull();
  });
});

// PRD #102 M4 gave the board and the issue view one shared chip predicate. PRD #764:
// chipLabels still excludes only the autopilot marker and the column labels (so PRD and
// other content labels chip normally), but IssueView additionally drops the `uzi`
// runnable marker from its own chip row — it is surfaced as the brand "runnable" badge
// instead, so it never renders both as a chip and as a badge.
describe("IssueView label chips (PRD #102 M4, PRD #764)", () => {
  it("chips content labels (incl. PRD) and drops the autopilot marker + columns", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      // A non-uzi issue (so the runnable badge does not render a second "uzi" element),
      // and has_prd_link:false so the neutral PRD presence badge does not add a second
      // "PRD" element beside the PRD chip under test.
      issue: anIssue({
        labels: ["PRD", "autopilot", "In Progress", "bug"],
        column: "In Progress",
        has_prd_link: false,
      }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByText("bug")).toBeTruthy();
    // PRD #764: "PRD" is no longer special to chipLabels; it chips as an ordinary label.
    expect(screen.getByText("PRD")).toBeTruthy();
    // autopilot is excluded from the CHIPS and always was. Since review M-1 it renders
    // as a BADGE instead, which is a different element with a different meaning — so
    // the assertion is that exactly one element carries the name and it is the badge,
    // not that the name is absent. Asserting absence here would forbid the badge.
    const autopilotEls = screen.getAllByText("autopilot");
    expect(autopilotEls).toHaveLength(1);
    expect(autopilotEls[0].getAttribute("title")).toMatch(/Autopilot/);
    // The issue's own column already names the header badge; a second copy of it as
    // a chip is the duplication Decision 6's column exclusion exists to prevent.
    expect(screen.getAllByText("In Progress")).toHaveLength(1);
  });

  // m-2. The strip on this page had NO test: folding stripUnsafeChars(l) to a raw {l}
  // left nine tests green, because nothing here rendered a label carrying one.
  it("strips format characters out of a chip (#124)", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({ labels: ["PRD", "se\u202Ecurity"], has_prd_link: true }),
    });
    const { container } = renderIssueView();
    await screen.findByText("A small typo fix");
    expect(container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    expect(screen.getByText("security")).toBeTruthy();
  });

  // m-3. The ATTRIBUTE channel, on this surface too. container.textContent cannot see
  // a title=, so the strip there was ungated on both pages at once.
  it("strips the chip's title ATTRIBUTE, not only its text (#124)", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({ labels: ["PRD", "se\u202Ecurity"], has_prd_link: true }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    const chip = screen.getByText("security");
    expect(chip.getAttribute("title")).toBe("security");
  });
});

// M-1. The autopilot label lost its only user-visible surface in web/ when M4 removed
// it from the chip list. Removing it from the CHIPS was right — it is a workflow
// marker, not content — but the consequence was that an issue armed for an unattended
// run showed nothing at all until a run existed to carry RunView's badge.
//
// A badge is not a chip, so Decision 6 is untouched: the chip row still excludes the
// label, and this says the distinct thing the chip never did.
describe("IssueView autopilot badge (PRD #102 review M-1)", () => {
  it("shows an autopilot badge when the label is applied", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({ labels: ["PRD", "autopilot"], has_prd_link: true }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByTitle(/Autopilot/)).toBeTruthy();
    expect(screen.getByText("autopilot")).toBeTruthy();
  });

  it("shows nothing when the label is absent", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["PRD"], has_prd_link: true }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.queryByTitle(/Autopilot/)).toBeNull();
  });

  it("reads the CONFIGURED label name, never the literal 'autopilot'", async () => {
    // The label is operator-configurable, like the other three. A hardcoded name would
    // silently stop marking armed issues the moment an admin renames it.
    vi.mocked(useAuth).mockReturnValue({
      ...vi.mocked(useAuth)(),
      autopilotLabel: "robot",
    } as unknown as ReturnType<typeof useAuth>);
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({ labels: ["PRD", "robot"], has_prd_link: true }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByText("robot")).toBeTruthy();
  });

  it("does NOT put autopilot back in the chip row (Decision 6 stays intact)", async () => {
    // The badge must not become a second route for a label the chip predicate excludes:
    // exactly one element carries the name, and it is the badge.
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({ labels: ["PRD", "autopilot"], has_prd_link: true }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getAllByText("autopilot")).toHaveLength(1);
    expect(screen.getByText("autopilot").getAttribute("title")).toMatch(/Autopilot/);
  });
});

// A worker and an Anthropic token, the facts a runnable Start needs (shared by the
// Start gate suite and the #1727 navigation suite).
const aWorker = (): Worker => ({
  hibernation_state: "none",
  hibernation_reason: null,
  hibernated_at: null,
  wake_requested_at: null,
  wake_error: null,
  id: "w1",
  name: "laptop",
  status: "online",
  busy: false,
  kind: "external",
  hosted_size: null,
  active_runs: 0,
  max_concurrent_runs: null,
  active_cross_checks: 0,
  max_cross_check_slots: null,
  template_declared: null,
  template_reported: null,
  version: null,
  upgrade_status: "unknown",
  upgrade_detail: null,
  upgrade_target: "",
  upgrade_blocking_container: null,
  upgrade_blocking_reason: null,
  upgrade_last_exit_code: null,
  last_heartbeat_at: null,
  created_at: "2026-01-01T00:00:00Z",
  stats_cpu_pct: null,
  stats_mem_bytes: null,
  stats_mem_limit_bytes: null,
  stats_source: null,
  stats_disk_nix_bytes: null,
  stats_disk_nix_total_bytes: null,
  stats_disk_data_bytes: null,
  stats_disk_data_total_bytes: null,
  stats_disk_dind_bytes: null,
  stats_disk_dind_total_bytes: null,
  stats_disk_dind_inodes: null,
  stats_disk_dind_total_inodes: null,
  anthropic_secret_id: null,
  anthropic_secret_label: null,
  anthropic_bind_mode: "default",
  draining_since: null,
});
const aToken = (): SecretMeta => ({
  id: "sec-1",
  label: "default",
  is_default: true,
  enabled: true,
  disabled_at: null,
  auto_eligible: false,
  kind: "anthropic_token",
  created_at: "2026-01-01T00:00:00Z",
  updated_at: "2026-01-01T00:00:00Z",
});

describe("IssueView Start gate (PRD #764)", () => {

  it("enables Start on a uzi issue with NO PRD link once a worker + token exist (PRD #764)", async () => {
    setAuth();
    // A run no longer requires a PRD link (PRD #764), so a worker + token is all it takes.
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
  });

  // PRD #3250 M2: Start run stays one click; the harness and token pickers moved into the
  // Run options dialog, opened by the secondary Options button. The rows keep their PRD
  // #1429 gates (D2, Fix 1, Fix 2), now asserted inside the dialog.
  const openOptions = async () => {
    await screen.findByText("A small typo fix");
    const button = await screen.findByRole("button", { name: "Run options for #7" });
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
    button.focus();
    fireEvent.click(button);
    return { button, dialog: screen.getByRole("dialog", { name: "Run options for #7" }) };
  };
  const bothUsable = () => [aToken(), { ...aToken(), id: "sec-codex", kind: "openai_api_key" as const }];

  it("renders no inline pickers; Options sits beside one-click Start run", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: bothUsable() });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    await screen.findByText("A small typo fix");
    await screen.findByRole("button", { name: /start run/i });
    expect(screen.getByRole("button", { name: "Run options for #7" }).textContent).toBe("Options");
    expect(screen.queryByLabelText(/Harness/)).toBeNull();
    expect(screen.queryByLabelText(/Anthropic token/)).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("one-click Start run sends the empty start object (today's body)", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: bothUsable() });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    mockApi.createRun.mockResolvedValue({ run: { id: "run-1" } as unknown as Run });
    renderIssueView();

    await screen.findByText("A small typo fix");
    const start = (await screen.findByRole("button", { name: /start run/i })) as HTMLButtonElement;
    await waitFor(() => expect(start.disabled).toBe(false));
    fireEvent.click(start);
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalled());
    expect(mockApi.createRun.mock.calls).toEqual([["repo-1", 7, {}]]);
  });

  it("puts Options under the same gate as Start run", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    await screen.findByText("A small typo fix");
    const options = (await screen.findByRole("button", { name: "Run options for #7" })) as HTMLButtonElement;
    expect(options.disabled).toBe(true);
    expect((screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("hides the Harness row for a Claude-only user; the token row shows", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    const { dialog } = await openOptions();
    expect(within(dialog).queryByLabelText("Harness")).toBeNull();
    expect(within(dialog).getByLabelText("Anthropic token")).toBeTruthy();
  });

  it("shows the Harness row once BOTH harnesses are usable, defaulting to inherit, with the token row", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: bothUsable() });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    const { dialog } = await openOptions();
    expect((within(dialog).getByLabelText("Harness") as HTMLSelectElement).value).toBe("inherit");
    // Usage-free inherit with both usable resolves to Claude, so the token row stays.
    expect(within(dialog).getByLabelText("Anthropic token")).toBeTruthy();
  });

  it("keyboard only: open, pick Codex, start; the token row hides and the harness rides the body", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: bothUsable() });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    mockApi.createRun.mockResolvedValue({ run: { id: "run-codex-1" } as unknown as Run });
    renderIssueView();

    const { dialog } = await openOptions();
    const harness = within(dialog).getByLabelText("Harness") as HTMLSelectElement;
    harness.focus();
    fireEvent.change(harness, { target: { value: "codex" } });
    expect(within(dialog).queryByLabelText("Anthropic token")).toBeNull();
    const start = within(dialog).getByRole<HTMLButtonElement>("button", { name: "Start run" });
    await waitFor(() => expect(start.disabled).toBe(false));
    start.focus();
    fireEvent.click(start);
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalled());
    expect(mockApi.createRun.mock.calls).toEqual([["repo-1", 7, { harness: "codex" }]]);
  });

  it("hides both the Harness and the token rows for a Codex-only user", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({
      secrets: [{ ...aToken(), id: "sec-codex", kind: "openai_api_key" }],
    });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    const { dialog } = await openOptions();
    expect(within(dialog).queryByLabelText("Harness")).toBeNull();
    expect(within(dialog).queryByLabelText("Anthropic token")).toBeNull();
  });

  it("hides the token row for a both-usable user whose default_harness is codex", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: bothUsable() });
    mockApi.getMySettings.mockResolvedValue({
      settings: {
        harness_overflow_enabled: false,
        default_harness: "codex",
        judge_runs_on: null,
        default_model: null,
        default_effort: null,
        judge_model: null,
        summary_model: null,
        appearance_mode: null,
        light_theme: null,
        dark_theme: null,
        typeface: null,
        theme: null,
      },
    });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    const { dialog } = await openOptions();
    expect((within(dialog).getByLabelText("Harness") as HTMLSelectElement).value).toBe("inherit");
    // D11 rule 2 resolves this inherit pick to Codex.
    expect(within(dialog).queryByLabelText("Anthropic token")).toBeNull();
  });

  it("Escape closes the dialog and restores focus to Options", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    renderIssueView();

    const { button, dialog } = await openOptions();
    fireEvent.keyDown(dialog, { key: "Escape" });
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(button);
  });

  it("a 422 shows inside the dialog, which stays open with its choices", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
    const text = "opus cannot run on this harness; choose a Claude model";
    mockApi.createRun.mockRejectedValueOnce(new ApiError(422, text, { code: "model_incompatible_with_harness", harness: "claude" }));
    renderIssueView();

    const { dialog } = await openOptions();
    fireEvent.change(within(dialog).getByLabelText("Reasoning effort"), { target: { value: "xhigh" } });
    const start = within(dialog).getByRole<HTMLButtonElement>("button", { name: "Start run" });
    await waitFor(() => expect(start.disabled).toBe(false));
    fireEvent.click(start);
    await waitFor(() => expect(within(dialog).getByRole("alert").textContent).toBe(text));
    expect(mockApi.createRun.mock.calls).toEqual([["repo-1", 7, { effort: "xhigh" }]]);
    expect((within(dialog).getByLabelText("Reasoning effort") as HTMLSelectElement).value).toBe("xhigh");
    // The page banner stays clear: the refusal belongs to the dialog.
    expect(screen.getAllByRole("alert")).toHaveLength(1);
  });

  // The issue can be closed on the forge, or lose its uzi label, after the page loaded.
  // A Start from the dialog is then refused, and the settle reload returns the issue
  // closed or ineligible: the dialog must stay mounted (Board's rule) so the refusal is
  // seen there, with the choices kept, rather than vanishing with the Options button.
  it.each([
    ["closed", { closed: true, state: "closed" }],
    ["ineligible", { labels: ["documentation"] }],
  ] as const)("a refusal stays visible in the dialog when the reload returns the issue %s", async (_name, after) => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue
      .mockResolvedValueOnce({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) })
      .mockResolvedValue({ issue: anIssue({ ...after, has_prd_link: false } as Partial<IssueDetail>) });
    const text = "issue #7 is not uzi's to run: it is closed or no longer carries the uzi label";
    mockApi.createRun.mockRejectedValueOnce(new ApiError(422, text));
    renderIssueView();

    const { dialog } = await openOptions();
    fireEvent.change(within(dialog).getByLabelText("Reasoning effort"), { target: { value: "xhigh" } });
    const start = within(dialog).getByRole<HTMLButtonElement>("button", { name: "Start run" });
    await waitFor(() => expect(start.disabled).toBe(false));
    fireEvent.click(start);
    // The settle reload has landed: the page no longer offers Start or Options.
    await waitFor(() => expect(mockApi.getIssue).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Run options for #7" })).toBeNull());
    const still = screen.getByRole("dialog", { name: "Run options for #7" });
    expect(within(still).getByRole("alert").textContent).toBe(text);
    expect((within(still).getByLabelText("Reasoning effort") as HTMLSelectElement).value).toBe("xhigh");
  });

  // Issue #856 M3: a completed prior run that still owns an open MR makes the
  // server refuse a fresh run with a coded 409 (issue_has_open_mr). Start catches
  // it, confirms (the message names the MR), and retries with force on confirm.
  const openMRError = () =>
    new ApiError(
      409,
      "issue #7 already has open MR !42 — merge or close it, or leave review comments on the MR to iterate, before starting a new run (pass --force to re-run anyway)",
      { code: "issue_has_open_mr", mr_iid: 42 },
    );

  const renderWithRunRoute = () =>
    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route path="/repos/:repoId/issues/:iid" element={<IssueView />} />
          <Route path="/runs/:runId" element={<div>run page</div>} />
        </Routes>
      </MemoryRouter>,
    );

  const runnable = () => {
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
  };

  it("on the open-MR 409, confirms and retries Start with force, then navigates (#856)", async () => {
    setAuth();
    runnable();
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(true);
    mockApi.createRun
      .mockRejectedValueOnce(openMRError())
      .mockResolvedValueOnce({ run: { id: "run-9" } as unknown as Run });
    renderWithRunRoute();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());

    // The confirm is web-composed: names the MR, states the action, no --force jargon.
    await waitFor(() => expect(confirmSpy).toHaveBeenCalledTimes(1));
    const confirmMsg = confirmSpy.mock.calls[0][0] as string;
    expect(confirmMsg).toContain("!42");
    expect(confirmMsg).toContain("Start a new run anyway?");
    expect(confirmMsg).not.toContain("--force");
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalledTimes(2));
    expect(mockApi.createRun.mock.calls[0]).toEqual(["repo-1", 7, {}]);
    expect(mockApi.createRun.mock.calls[1]).toEqual(["repo-1", 7, {}, true]);
    await screen.findByText("run page");
    confirmSpy.mockRestore();
  });

  it("on the open-MR 409, declining Start does not retry and shows no error (#856)", async () => {
    setAuth();
    runnable();
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
    mockApi.createRun.mockRejectedValueOnce(openMRError());
    renderIssueView();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());

    await waitFor(() => expect(confirmSpy).toHaveBeenCalledTimes(1));
    expect(mockApi.createRun).toHaveBeenCalledTimes(1);
    // The coded-conflict message is not shown as an error alert on decline.
    expect(screen.queryByText(/already has open MR/)).toBeNull();
    // The Start control is re-enabled after decline (starting state cleared): a
    // stuck-in-"Starting…" regression would leave it disabled and fail here.
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    expect(screen.queryByText("Starting…")).toBeNull();
    confirmSpy.mockRestore();
  });

  it("on the open-MR 409, a confirmed forced retry that fails clears starting (#856)", async () => {
    setAuth();
    runnable();
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(true);
    mockApi.createRun
      .mockRejectedValueOnce(openMRError())
      .mockRejectedValueOnce(new ApiError(500, "boom while forcing"));
    renderIssueView();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());

    await waitFor(() => expect(confirmSpy).toHaveBeenCalledTimes(1));
    // Retried with force === true; that retry failed, and the starting state is
    // cleared (button re-enabled). Like Board, the forced-retry failure now stays on
    // screen (issue #1727): settlement and its reload no longer wipe it.
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalledTimes(2));
    expect(mockApi.createRun.mock.calls[1]).toEqual(["repo-1", 7, {}, true]);
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    expect(screen.getByText("boom while forcing")).toBeTruthy();
    confirmSpy.mockRestore();
  });

  // Issue #1727 item 1. A failed start called onError then onSettled, and onSettled
  // cleared the error it had just been handed; the reload it fires then ran the hook's
  // onFetchStart, which cleared it a second time. Either wipe alone hides the failure.
  //
  // Mutation-checked: restoring setError("") in onSettled, or restoring the
  // onFetchStart clear, each leaves no alert (observed red: "worker pool is full" not
  // found).
  it("keeps a failed start's error on screen through settlement and the reload (#1727)", async () => {
    setAuth();
    runnable();
    mockApi.createRun.mockRejectedValueOnce(new ApiError(500, "worker pool is full"));
    renderIssueView();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    const loadsBefore = mockApi.listRuns.mock.calls.length;
    fireEvent.click(startBtn());

    // Settled (button re-enabled) and the reload has run and resolved...
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    await waitFor(() => expect(mockApi.listRuns.mock.calls.length).toBe(loadsBefore + 1));
    await act(async () => {});
    // ...and the error is still shown.
    expect(screen.getByText("worker pool is full")).toBeTruthy();
  });

  it("clears a failed start's error when the next attempt starts (#1727)", async () => {
    setAuth();
    runnable();
    const scenario = RECORDED_EFFECTIVE_SCENARIOS[0];
    mockApi.getEffectiveSettings.mockResolvedValue(structuredClone(scenario.get));
    mockApi.previewStartSettings.mockResolvedValue(structuredClone(
      scenario.start_previews.find((preview) => preview.name === "claude")!.response,
    ));
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
    mockApi.createRun
      .mockRejectedValueOnce(new ApiError(500, "worker pool is full"))
      .mockRejectedValueOnce(openMRError());
    renderIssueView();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByRole("button", { name: /If it started now: Claude/ });
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    mockApi.previewStartSettings.mockRejectedValue(new Error("preview refresh failed"));
    fireEvent.click(startBtn());
    await screen.findByText("worker pool is full");
    // Settlement reloads the issue and invalidates its start preview. Wait for the
    // refreshed preview to settle before retrying instead of clicking a transient button.
    await screen.findByText("Preview unavailable; Start will validate your choices.");

    // The second attempt is declined at the open-MR confirm (no error of its own), so
    // the only thing that can remove the first error is the attempt-start clear.
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalledTimes(2));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    expect(screen.queryByText("worker pool is full")).toBeNull();
    confirmSpy.mockRestore();
  });

  it("a successful start still navigates to the run with no error shown (#1727)", async () => {
    setAuth();
    runnable();
    mockApi.createRun.mockResolvedValueOnce({ run: { id: "run-9" } as unknown as Run });
    renderWithRunRoute();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());
    await screen.findByText("run page");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("a settled (declined) start still reloads the run history (#1727)", async () => {
    setAuth();
    runnable();
    const confirmSpy = vi.spyOn(window, "confirm").mockReturnValue(false);
    mockApi.createRun.mockRejectedValueOnce(openMRError());
    renderIssueView();

    const startBtn = () => screen.getByRole("button", { name: /start run/i }) as HTMLButtonElement;
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    const loadsBefore = mockApi.listRuns.mock.calls.length;
    fireEvent.click(startBtn());
    await waitFor(() => expect(mockApi.listRuns.mock.calls.length).toBe(loadsBefore + 1));
    confirmSpy.mockRestore();
  });
});

// PRD #764. The runnable marker + Promote affordance key off the single `uzi` label: an
// issue carrying it is uzi's to run (Start run + a runnable badge); one without it offers
// Promote (which adds `uzi`).
describe("IssueView — runnable marker + Promote (PRD #764)", () => {
  // The runnable badge is queried by its distinctive title (its text "uzi" also appears
  // as a chip), so this assertion does not move when the label is renamed in settings.
  const RUNNABLE_TITLE = /uzi will run it/;

  it("marks a NON-uzi issue and offers Promote in place of Start run", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["documentation"] }) });
    renderIssueView();
    await screen.findByText("A small typo fix");

    // No runnable badge; Promote is offered instead of Start run.
    expect(screen.queryByTitle(RUNNABLE_TITLE)).toBeNull();
    expect(screen.getByRole("button", { name: /Promote to uzi/ })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /start run/i })).toBeNull();
  });

  it("shows the runnable marker + Start run on a uzi issue, not Promote", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"] }) });
    renderIssueView();
    await screen.findByText("A small typo fix");

    // The runnable marker renders (the POSITIVE assertion for the new model)...
    expect(screen.getByTitle(RUNNABLE_TITLE)).toBeTruthy();
    // ...and Start run shows, not Promote.
    expect(screen.queryByRole("button", { name: /Promote to uzi/ })).toBeNull();
    expect(screen.getByRole("button", { name: /start run/i })).toBeTruthy();
  });

  it("marks an ASSIGNED-but-unlabelled issue runnable with honest copy, not the uzi pill (PRD #767 M5)", async () => {
    setAuth();
    // No `uzi` label, but assigned to the repo's bot (bot_forge_user_id 4021).
    mockApi.getIssue.mockResolvedValue({
      issue: anIssue({ labels: ["documentation"], assignee_ids: [4021] }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");

    // Runnable + Start run, not Promote.
    expect(screen.getByRole("button", { name: /start run/i })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Promote to uzi/ })).toBeNull();
    // The marker is the assignment badge with honest copy...
    const marker = screen.getByTitle(/assigned to the uzi bot, so it's eligible for a uzi run/i);
    expect(marker.textContent).toBe("assigned");
    // ...and it must NOT claim the uzi label (the false-copy bug this fixes).
    expect(screen.queryByTitle(/carries the uzi label/i)).toBeNull();
  });

  it("promotes forge-first and adopts the returned labels", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["documentation"] }) });
    mockApi.promoteIssue.mockResolvedValue({ card: aCard(["uzi", "documentation"]) });
    renderIssueView();
    await screen.findByText("A small typo fix");

    fireEvent.click(screen.getByRole("button", { name: /Promote to uzi/ }));
    await waitFor(() => expect(mockApi.promoteIssue).toHaveBeenCalledWith("repo-1", 7));
    // The page re-reads as a runnable issue: the runnable marker appears, Start run shows.
    await waitFor(() => expect(screen.getByTitle(RUNNABLE_TITLE)).toBeTruthy());
    expect(screen.getByRole("button", { name: /start run/i })).toBeTruthy();
  });

  it("does not offer Promote on the self-improve tracker (Decision 13a)", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi-self-improve"] }) });
    renderIssueView();
    await screen.findByText("A small typo fix");

    // Not runnable (no `uzi` label) and not promotable — the server refuses it too, so an
    // offered button would be a 422 waiting to happen.
    expect(screen.queryByTitle(RUNNABLE_TITLE)).toBeNull();
    expect(screen.queryByRole("button", { name: /Promote to uzi/ })).toBeNull();
  });
});

// web-ux S3. A column name is user-supplied and effectively unbounded: the Columns
// editor applies no maxlength and GitLab allows 255 characters. Measured at 375x812,
// a 105-char name rendered a 594px badge in a 375px viewport and pushed
// document.scrollWidth to 610 — the whole page scrolled sideways.
//
// jsdom has no layout, so this CANNOT assert the width. It asserts the mechanism
// instead: the badge must not be whitespace-nowrap, which is what forced the
// overflow. Stated plainly because a passing test here is weaker evidence than the
// browser measurement that found it.
describe("IssueView — a long column name does not overflow the page (web-ux S3)", () => {
  it("renders the column badge wrapping rather than nowrap", async () => {
    setAuth();
    const long = "Waiting on the upstream vendor to confirm the migration window and sign off";
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ column: long }) });
    renderIssueView();
    await screen.findByText("A small typo fix");

    const badge = screen.getByText(long).closest("span[class*='rounded-md']") as HTMLElement;
    expect(badge).toBeTruthy();
    expect(badge.classList.contains("whitespace-nowrap")).toBe(false);
    expect(badge.classList.contains("whitespace-normal")).toBe(true);
  });

  it("still renders an ordinary column name", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ column: "In Progress" }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByText("In Progress")).toBeTruthy();
  });
});

// Issue #961 item 3 (m2). Navigating A→B on the same route element refetches on the
// [repoId, iidNum] deps change. If A's in-flight fetch resolves AFTER B's, its
// `setIssue(A)` must be dropped: the fetcher guards `setIssue` with `if (isCurrent())`,
// and the hook's own generation guard already protects `data` (the runs). Without the
// guard the header flips to A's title while the runs stay B's — the exact "A's header
// beside B's runs" mix this pins against.
//
// Mutation-checked: dropping `if (isCurrent())` around setIssue makes A's late resolve
// call setIssue(A), so "Issue A" renders (observed red: Unable to satisfy — "Issue A"
// found where the test expects null, "Issue B" header replaced).
describe("IssueView — a superseded fetch cannot seed a stale issue header (item 3)", () => {
  function NavToB() {
    const navigate = useNavigate();
    return (
      <button type="button" onClick={() => navigate("/repos/repo-1/issues/8")}>
        go to B
      </button>
    );
  }

  it("keeps B's header when A's fetch resolves last", async () => {
    setAuth();

    let resolveA!: (v: { issue: IssueDetail }) => void;
    let resolveB!: (v: { issue: IssueDetail }) => void;
    const pA = new Promise<{ issue: IssueDetail }>((r) => (resolveA = r));
    const pB = new Promise<{ issue: IssueDetail }>((r) => (resolveB = r));
    mockApi.getIssue.mockImplementation((_repo: string, iid: number) => (iid === 7 ? pA : pB));

    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route
            path="/repos/:repoId/issues/:iid"
            element={
              <>
                <NavToB />
                <IssueView />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    );

    // A is in flight (getIssue(7) pending); navigate to B before A resolves.
    await waitFor(() => expect(mockApi.getIssue).toHaveBeenCalledWith("repo-1", 7));
    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await waitFor(() => expect(mockApi.getIssue).toHaveBeenCalledWith("repo-1", 8));

    // B resolves first and lands its header...
    await act(async () => {
      resolveB({ issue: anIssue({ iid: 8, title: "Issue B" }) });
    });
    await screen.findByText("Issue B");

    // ...then A resolves LAST and must be dropped as stale — no A/B header mix.
    await act(async () => {
      resolveA({ issue: anIssue({ iid: 7, title: "Issue A" }) });
    });
    expect(screen.getByText("Issue B")).toBeTruthy();
    expect(screen.queryByText("Issue A")).toBeNull();
  });
});

// Issue #961 item 4a (m2). A promote failure sets the shared `error` slot. Navigating to
// another issue is a route-identity change; the reset effect keyed on [repoId, iidNum]
// wipes that error so a stale promote toast does not bleed onto the next issue. (Issue
// #1727 moved this clear off the hook's onFetchStart, which also fired on the post-start
// reload and wiped a fresh start error.)
//
// Mutation-checked: removing setActionError("") from the reset effect leaves the promote
// error on screen after navigation (observed red: "forge said no" still present).
describe("IssueView — a promote error clears on issue navigation (item 4a)", () => {
  function NavToB() {
    const navigate = useNavigate();
    return (
      <button type="button" onClick={() => navigate("/repos/repo-1/issues/8")}>
        go to B
      </button>
    );
  }

  it("wipes the promote error when navigating to another issue", async () => {
    setAuth();
    mockApi.getIssue.mockImplementation(async (_repo: string, iid: number) => ({
      issue:
        iid === 7
          ? anIssue({ iid: 7, title: "Issue A", labels: ["documentation"] })
          : anIssue({ iid: 8, title: "Issue B", labels: ["documentation"] }),
    }));
    mockApi.promoteIssue.mockRejectedValue(new ApiError(500, "forge said no"));

    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route
            path="/repos/:repoId/issues/:iid"
            element={
              <>
                <NavToB />
                <IssueView />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    );

    await screen.findByText("Issue A");
    fireEvent.click(screen.getByRole("button", { name: /Promote to uzi/ }));
    await waitFor(() => expect(screen.getByText("forge said no")).toBeTruthy());

    // Navigate to B: the route-identity reset effect wipes the promote error.
    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    expect(screen.queryByText("forge said no")).toBeNull();
  });
});

// Issue #1727 review. The action error no longer clears on settle, so an outcome that
// arrives AFTER the user navigated A -> B (same IssueView instance; the route reset effect
// has already run) would land on B. The handlers drop an outcome whose route identity
// changed since the attempt began.
//
// Mutation-checked: removing the route-identity check from the start/promote handlers
// shows A's error on B (observed red: "worker pool is full" / "forge said no" found), and
// removing it from the promote success path replaces B's header with A's ("Issue A").
describe("IssueView — an action outcome cannot land on the next issue (#1727)", () => {
  function NavToB() {
    const navigate = useNavigate();
    return (
      <button type="button" onClick={() => navigate("/repos/repo-1/issues/8")}>
        go to B
      </button>
    );
  }

  function renderAB(labels: string[]) {
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockImplementation(async (_repo: string, iid: number) => ({
      issue:
        iid === 7
          ? anIssue({ iid: 7, title: "Issue A", labels, has_prd_link: false })
          : anIssue({ iid: 8, title: "Issue B", labels, has_prd_link: false }),
    }));
    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route
            path="/repos/:repoId/issues/:iid"
            element={
              <>
                <NavToB />
                <IssueView />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    );
  }

  it("drops a start failure for A that arrives after navigating to B", async () => {
    setAuth();
    let rejectA!: (e: unknown) => void;
    mockApi.createRun.mockReturnValueOnce(new Promise((_, rej) => (rejectA = rej)));
    renderAB(["uzi"]);

    const startBtn = () => screen.getByRole("button", { name: /start run|starting/i }) as HTMLButtonElement;
    await screen.findByText("Issue A");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalledWith("repo-1", 7, {}));

    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    await act(async () => {
      rejectA(new ApiError(500, "worker pool is full"));
    });
    // A's attempt still settles (B's Start is usable again), but its error is dropped.
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    expect(screen.queryByText("worker pool is full")).toBeNull();
    expect(screen.getByText("Issue B")).toBeTruthy();
  });

  it("drops a promote failure for A that arrives after navigating to B", async () => {
    setAuth();
    let rejectA!: (e: unknown) => void;
    mockApi.promoteIssue.mockReturnValueOnce(new Promise((_, rej) => (rejectA = rej)));
    renderAB(["documentation"]);

    await screen.findByText("Issue A");
    fireEvent.click(screen.getByRole("button", { name: /Promote to uzi/ }));
    await waitFor(() => expect(mockApi.promoteIssue).toHaveBeenCalledWith("repo-1", 7));

    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    await act(async () => {
      rejectA(new ApiError(500, "forge said no"));
    });
    expect(screen.queryByText("forge said no")).toBeNull();
    expect(screen.getByText("Issue B")).toBeTruthy();
  });

  it("drops a promote success for A that arrives after navigating to B", async () => {
    setAuth();
    let resolveA!: (v: { card: ReturnType<typeof aCard> }) => void;
    mockApi.promoteIssue.mockReturnValueOnce(new Promise((res) => (resolveA = res)));
    renderAB(["documentation"]);

    await screen.findByText("Issue A");
    fireEvent.click(screen.getByRole("button", { name: /Promote to uzi/ }));
    await waitFor(() => expect(mockApi.promoteIssue).toHaveBeenCalledWith("repo-1", 7));

    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    await act(async () => {
      resolveA({ card: aCard(["uzi", "documentation"]) });
    });
    // A's captured issue must not overwrite B's header, nor mark B runnable.
    expect(screen.getByText("Issue B")).toBeTruthy();
    expect(screen.queryByText("Issue A")).toBeNull();
    expect(screen.queryByTitle(/uzi will run it/)).toBeNull();
  });

  // #1727 review (blocking). The reset effect used to leave A's `issue` in place until
  // B's getIssue resolved, so A's header and its Promote/Start buttons stayed live while
  // the route (and routeKeyRef) already read B: a click there acted on A, and a late
  // promote success adopted A's header over B's. The reset now clears `issue` so nothing
  // of A renders while B loads.
  //
  // Fail-before (HEAD 70aa9575): "Issue A" and "Promote to uzi" were still on screen after
  // navigating to B with B's getIssue pending.
  it("shows none of A's header or actions while B loads, and keeps B's header after A's late promote", async () => {
    setAuth();
    let resolveB!: (v: { issue: IssueDetail }) => void;
    const pB = new Promise<{ issue: IssueDetail }>((r) => (resolveB = r));
    mockApi.getIssue.mockImplementation((_repo: string, iid: number) =>
      iid === 7
        ? Promise.resolve({ issue: anIssue({ iid: 7, title: "Issue A", labels: ["documentation"] }) })
        : pB,
    );
    let resolvePromoteA!: (v: { card: ReturnType<typeof aCard> }) => void;
    mockApi.promoteIssue.mockReturnValueOnce(new Promise((res) => (resolvePromoteA = res)));
    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route
            path="/repos/:repoId/issues/:iid"
            element={
              <>
                <NavToB />
                <IssueView />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    );

    await screen.findByText("Issue A");
    fireEvent.click(screen.getByRole("button", { name: /Promote to uzi/ }));
    await waitFor(() => expect(mockApi.promoteIssue).toHaveBeenCalledWith("repo-1", 7));

    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await waitFor(() => expect(mockApi.getIssue).toHaveBeenCalledWith("repo-1", 8));
    // B is still loading: nothing of A is left to read or click.
    expect(screen.queryByText("Issue A")).toBeNull();
    expect(screen.queryByRole("button", { name: /Promote to uzi|…/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /start run|starting/i })).toBeNull();
    expect(screen.getByText("Loading issue…")).toBeTruthy();

    await act(async () => {
      resolveB({ issue: anIssue({ iid: 8, title: "Issue B", labels: ["documentation"] }) });
    });
    await screen.findByText("Issue B");
    // B's own Promote is idle, not A's in-flight spinner.
    expect(screen.getByRole("button", { name: /Promote to uzi/ })).toBeTruthy();

    await act(async () => {
      resolvePromoteA({ card: aCard(["uzi", "documentation"]) });
    });
    expect(screen.getByText("Issue B")).toBeTruthy();
    expect(screen.queryByText("Issue A")).toBeNull();
    expect(screen.queryByTitle(/uzi will run it/)).toBeNull();
    expect(mockApi.promoteIssue).toHaveBeenCalledTimes(1);
  });

  // #1727 review (blocking), the Start half. `starting` was not reset on navigation, so
  // B's Start button rendered "Starting…" (and disabled) for as long as A's attempt was
  // in flight.
  //
  // Fail-before (HEAD 70aa9575): B's button read "Starting…" after B loaded.
  it("does not leave B's Start button in A's Starting state", async () => {
    setAuth();
    mockApi.createRun.mockReturnValueOnce(new Promise(() => {}));
    renderAB(["uzi"]);

    const startBtn = () => screen.getByRole("button", { name: /start run|starting/i }) as HTMLButtonElement;
    await screen.findByText("Issue A");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());
    await waitFor(() => expect(startBtn().textContent).toBe("Starting…"));

    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    expect(startBtn().textContent).toBe("Start run");
    expect(mockApi.createRun).toHaveBeenCalledTimes(1);
  });
});

// PRD #1247 (CodeRabbit finding [5]). IssueView is REUSED across a route-param change
// without remounting (the data effect keys on [repoId, iidNum] and refetches), so the
// picked credential must reset to inherit when the route identity changes — otherwise a
// token pinned for issue A silently carries to issue B's Start run.
// #1727 review: the route key alone cannot tell two visits to the same issue apart. After
// A -> B -> A, a late outcome of the FIRST visit's attempt matched the key again, surfaced
// its stale error and cleared the busy flag of the attempt started on the second visit.
describe("IssueView — a first-visit outcome cannot land on a return visit (#1727)", () => {
  function Nav() {
    const navigate = useNavigate();
    return (
      <>
        <button type="button" onClick={() => navigate("/repos/repo-1/issues/8")}>
          go to B
        </button>
        <button type="button" onClick={() => navigate("/repos/repo-1/issues/7")}>
          go to A
        </button>
      </>
    );
  }

  function renderABA(labels: string[]) {
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockImplementation(async (_repo: string, iid: number) => ({
      issue:
        iid === 7
          ? anIssue({ iid: 7, title: "Issue A", labels, has_prd_link: false })
          : anIssue({ iid: 8, title: "Issue B", labels, has_prd_link: false }),
    }));
    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route
            path="/repos/:repoId/issues/:iid"
            element={
              <>
                <Nav />
                <IssueView />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    );
  }

  async function goBToA() {
    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    fireEvent.click(screen.getByRole("button", { name: "go to A" }));
    await screen.findByText("Issue A");
  }

  it("drops the first visit's start failure and keeps the second attempt busy", async () => {
    setAuth();
    let rejectA1!: (e: unknown) => void;
    mockApi.createRun
      .mockReturnValueOnce(new Promise((_, rej) => (rejectA1 = rej)))
      .mockReturnValueOnce(new Promise(() => {}));
    renderABA(["uzi"]);

    const startBtn = () => screen.getByRole("button", { name: /start run|starting/i }) as HTMLButtonElement;
    await screen.findByText("Issue A");
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalledTimes(1));

    await goBToA();
    await waitFor(() => expect(startBtn().disabled).toBe(false));
    fireEvent.click(startBtn());
    await waitFor(() => expect(mockApi.createRun).toHaveBeenCalledTimes(2));
    expect(startBtn().disabled).toBe(true);

    await act(async () => {
      rejectA1(new ApiError(500, "worker pool is full"));
    });
    expect(screen.queryByText("worker pool is full")).toBeNull();
    expect(startBtn().disabled).toBe(true);
  });

  it("drops the first visit's promote failure and keeps the second promote busy", async () => {
    setAuth();
    let rejectA1!: (e: unknown) => void;
    mockApi.promoteIssue
      .mockReturnValueOnce(new Promise((_, rej) => (rejectA1 = rej)))
      .mockReturnValueOnce(new Promise(() => {}));
    renderABA(["documentation"]);

    const promoteBtn = () => screen.getByTitle(/Add the uzi label/) as HTMLButtonElement;
    await screen.findByText("Issue A");
    fireEvent.click(promoteBtn());
    await waitFor(() => expect(mockApi.promoteIssue).toHaveBeenCalledTimes(1));

    await goBToA();
    fireEvent.click(promoteBtn());
    await waitFor(() => expect(mockApi.promoteIssue).toHaveBeenCalledTimes(2));
    expect(promoteBtn().disabled).toBe(true);

    await act(async () => {
      rejectA1(new ApiError(500, "forge said no"));
    });
    expect(screen.queryByText("forge said no")).toBeNull();
    expect(promoteBtn().disabled).toBe(true);
  });
});

describe("IssueView — the picked credential resets on issue navigation (PRD #1247)", () => {
  const aWorker = (): Worker => ({
    hibernation_state: "none",
    hibernation_reason: null,
    hibernated_at: null,
    wake_requested_at: null,
    wake_error: null,
    id: "w1",
    name: "laptop",
    status: "online",
    busy: false,
    kind: "external",
    hosted_size: null,
    active_runs: 0,
    max_concurrent_runs: null,
    active_cross_checks: 0,
    max_cross_check_slots: null,
    template_declared: null,
    template_reported: null,
    version: null,
    upgrade_status: "unknown",
    upgrade_detail: null,
    upgrade_target: "",
    upgrade_blocking_container: null,
    upgrade_blocking_reason: null,
    upgrade_last_exit_code: null,
    last_heartbeat_at: null,
    created_at: "2026-01-01T00:00:00Z",
    stats_cpu_pct: null,
    stats_mem_bytes: null,
    stats_mem_limit_bytes: null,
    stats_source: null,
    stats_disk_nix_bytes: null,
    stats_disk_nix_total_bytes: null,
    stats_disk_data_bytes: null,
    stats_disk_data_total_bytes: null,
    stats_disk_dind_bytes: null,
    stats_disk_dind_total_bytes: null,
    stats_disk_dind_inodes: null,
    stats_disk_dind_total_inodes: null,
    anthropic_secret_id: null,
    anthropic_secret_label: null,
    anthropic_bind_mode: "default",
    draining_since: null,
  });
  const aToken = (): SecretMeta => ({
    id: "sec-1",
    label: "console-key",
    is_default: false,
    enabled: true,
    disabled_at: null,
    auto_eligible: true,
    kind: "anthropic_token",
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  });

  function NavToB() {
    const navigate = useNavigate();
    return (
      <button type="button" onClick={() => navigate("/repos/repo-1/issues/8")}>
        go to B
      </button>
    );
  }

  it("closes Run options and returns the token to inherit after navigating to another issue", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    // Both issues are runnable uzi issues, so the token picker renders for each.
    mockApi.getIssue.mockImplementation(async (_repo: string, iid: number) => ({
      issue:
        iid === 7
          ? anIssue({ iid: 7, title: "Issue A", labels: ["uzi"] })
          : anIssue({ iid: 8, title: "Issue B", labels: ["uzi"] }),
    }));

    render(
      <MemoryRouter initialEntries={["/repos/repo-1/issues/7"]}>
        <Routes>
          <Route
            path="/repos/:repoId/issues/:iid"
            element={
              <>
                <NavToB />
                <IssueView />
              </>
            }
          />
        </Routes>
      </MemoryRouter>,
    );

    await screen.findByText("Issue A");
    // Pin the token for issue A in its Run options dialog (the user CHANGING the selection).
    fireEvent.click(await screen.findByRole("button", { name: "Run options for #7" }));
    const pickerA = within(screen.getByRole("dialog", { name: "Run options for #7" })).getByLabelText(
      "Anthropic token",
    ) as HTMLSelectElement;
    const opt = (await within(pickerA).findByRole("option", { name: /console-key/ })) as HTMLOptionElement;
    fireEvent.change(pickerA, { target: { value: opt.value } });
    expect(pickerA.value).toBe("sec-1");

    // Navigate to issue B (same route element, no remount): the dialog closes.
    fireEvent.click(screen.getByRole("button", { name: "go to B" }));
    await screen.findByText("Issue B");
    expect(screen.queryByRole("dialog")).toBeNull();

    // The pin must not carry over: issue B's dialog opens on inherit.
    const optionsB = (await screen.findByRole("button", { name: "Run options for #8" })) as HTMLButtonElement;
    await waitFor(() => expect(optionsB.disabled).toBe(false));
    fireEvent.click(optionsB);
    const pickerB = within(screen.getByRole("dialog", { name: "Run options for #8" })).getByLabelText(
      "Anthropic token",
    ) as HTMLSelectElement;
    await waitFor(() => expect(pickerB.value).toBe("mode:inherit"));
  });
});

// Issue #2661: the run history reads the compact summary projection and still renders a
// row that lacks the four heavy detail keys.
describe("IssueView run history — summary projection (#2661)", () => {
  it("requests view=summary and shows the duration from a summary row", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
    const { plan_md: _p, repo_agents: _a, issue_description: _d, preserved_patch: _x, ...summary } = aRunItem({
      id: "run-1",
      status: "completed",
      first_started_at: "2026-07-05T10:00:00Z",
      started_at: "2026-07-05T10:00:00Z",
      finished_at: "2026-07-05T12:00:00Z",
    });
    mockApi.listRuns.mockResolvedValue({ runs: [summary as never] });
    const { container } = renderIssueView();
    await screen.findByText("A small typo fix");
    await waitFor(() => expect(container.textContent).toContain("2h"));
    expect(mockApi.listRuns).toHaveBeenCalledWith(
      expect.objectContaining({ view: "summary", issueIid: expect.any(Number) }),
    );
  });
});

describe("IssueView history rejection presentation", () => {
  it.each([
    ["base_diverged", null, "rejected", "neutral"],
    ["base_diverged", "plan_rejected", "stopped", "neutral"],
    ["agent_failure", null, "failed", "danger"],
  ] as const)("renders %s / %s as %s", async (fail_origin, stop_kind, label, tone) => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
    mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "failed", fail_origin, stop_kind, landing_state: "needs_landing" })] });
    renderIssueView();
    const badge = await screen.findByText(label);
    expect(badge.classList.contains(tone === "neutral" ? "text-neutral-fg" : "text-danger")).toBe(true);
  });
});


it.each([null, "2099-01-01T00:00:00Z"])("adoption refusal history uses integrity hold label with timestamp %s", async (stamp) => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "recovery_wait", recovery_wait_cause: "retained_recovery_adoption_failed", recovery_retry_not_before: stamp } as Partial<RunListItem>)] });
  renderIssueView();
  const badge = await screen.findByText("retained recovery integrity hold");
  expect(badge.classList.contains("text-warn")).toBe(true);
  expect(screen.queryByText("retained recovery retrying")).toBeNull();
});

// Issue #3767: the spend-limit label needs the recovery_wait status, not just the cause.
it("spend-limit history shows the owner-hold label only while held, not for a queued run with a stale cause", async () => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "queued", recovery_wait_cause: "anthropic_spend_limit" } as Partial<RunListItem>)] });
  renderIssueView();
  expect(await screen.findByText("queued")).toBeTruthy();
  expect(screen.queryByText("spend limit: owner hold")).toBeNull();
  // Control: the same run held in recovery_wait renders the label.
  cleanup();
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "recovery_wait", recovery_wait_cause: "anthropic_spend_limit" } as Partial<RunListItem>)] });
  renderIssueView();
  const badge = await screen.findByText("spend limit: owner hold");
  expect(badge.classList.contains("text-warn")).toBe(true);
});

it.each([null, "2099-01-01T00:00:00Z"])("unwitnessed continuation history uses its hold label with timestamp %s", async (stamp) => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "recovery_wait", recovery_wait_cause: "retained_continuation_unwitnessed", recovery_retry_not_before: stamp } as Partial<RunListItem>)] });
  renderIssueView();
  const badge = await screen.findByText("unwitnessed continuation hold");
  expect(badge.classList.contains("text-warn")).toBe(true);
  expect(screen.queryByText("retained recovery retrying")).toBeNull();
});

it.each([
  ["2099-01-01T00:00:00Z", "retained recovery retrying"],
  ["2020-01-01T00:00:00Z", "retained recovery retrying"],
  [null, "retained recovery needs decision"],
  [undefined, "retained recovery timing unknown"],
  ["invalid", "retained recovery timing unknown"],
] as const)("retained recovery history renders timing %s", async (stamp, label) => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "recovery_wait", recovery_wait_cause: "retained_recovery_exhausted", recovery_retry_not_before: stamp } as Partial<RunListItem>)] });
  renderIssueView();
  const badge = await screen.findByText(label);
  expect(badge.classList.contains("text-warn")).toBe(true);
});

it.each([
  ["2099-01-01T00:00:00Z", "Codex idle stall retrying"],
  ["2020-01-01T00:00:00Z", "Codex idle stall retrying"],
  [null, "Codex idle stall needs decision"],
  [undefined, "Codex idle stall timing unknown"],
  ["invalid", "Codex idle stall timing unknown"],
] as const)("Codex idle stall history renders timing %s", async (stamp, label) => {
  setAuth();
  mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
  mockApi.listRuns.mockResolvedValue({ runs: [aRunItem({ status: "recovery_wait", recovery_wait_cause: "codex_idle_stall", recovery_retry_not_before: stamp } as Partial<RunListItem>)] });
  renderIssueView();
  const badge = await screen.findByText(label);
  expect(badge.classList.contains("text-warn")).toBe(true);
});

// Issue #3261: the open "If it started now" list under the start row, driven by the shared
// preview store with the page's data identity as its refresh generation.
describe("IssueView — run-start preview (#3261)", () => {
  const SCENARIO = RECORDED_EFFECTIVE_SCENARIOS[0];
  const named = (name: string) => structuredClone(SCENARIO.start_previews.find((p) => p.name === name)!.response);
  const gets = () => mockApi.getEffectiveSettings.mock.calls.length;
  const posts = () => mockApi.previewStartSettings.mock.calls.length;

  beforeEach(async () => {
    // Earlier tests in this file render a signed-in page too; a preview read they scheduled as
    // their tree unmounted can land just after afterEach cleared the mocks. Let it land, then
    // reset, so the counts below are this test's own.
    await new Promise((r) => setTimeout(r, 0));
    mockApi.getEffectiveSettings.mockReset();
    mockApi.previewStartSettings.mockReset();
    setAuth();
    mockApi.getEffectiveSettings.mockResolvedValue(structuredClone(SCENARIO.get));
    mockApi.previewStartSettings.mockResolvedValue(named("claude"));
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi"], has_prd_link: false }) });
  });

  it("renders the server values open by default, with one GET and one default POST for the page load", async () => {
    renderIssueView();
    const button = await screen.findByRole("button", { name: /If it started now: Claude · opus · medium/ });
    expect(button.getAttribute("aria-expanded")).toBe("true");
    const panel = document.getElementById(button.getAttribute("aria-controls")!)!;
    expect(within(panel).getByText("Model").nextElementSibling?.textContent).toContain("opus");
    expect(within(panel).getByRole("link", { name: "Models" }).getAttribute("href")).toBe("/settings/models");
    expect([gets(), posts()]).toEqual([1, 1]);
    expect(mockApi.previewStartSettings.mock.calls[0][0]).toEqual({
      repo_id: "repo-1", issue_iid: 7, harness: null, credential_override: null,
    });
  });

  it("keeps Options available when the account source is refused and waits for the typed model preview", async () => {
    const gateway = { id: "claude-gateway", name: "Team Gateway", engine: "claude" };
    mockApi.previewStartSettings.mockImplementation(async (request) => {
      if (!request.provider) {
        return {
          version: 1, harness: null, credential: null, refusal: "provider_source_unusable",
          refusal_detail: "key_disabled", provider_candidates: [gateway],
        };
      }
      return { ...named("claude"), credential: null, provider: gateway, provider_candidates: [gateway] };
    });
    renderIssueView();
    await screen.findByRole("button", { name: /If it started now: The chosen provider key is disabled/ });
    expect(screen.getByRole<HTMLButtonElement>("button", { name: "Start run" }).disabled).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Run options for #7" }));
    const dialog = within(screen.getByRole("dialog"));
    fireEvent.change(await dialog.findByLabelText("Provider"), { target: { value: gateway.id } });
    const start = dialog.getByRole<HTMLButtonElement>("button", { name: "Start run" });
    await waitFor(() => expect(start.disabled).toBe(false));
    fireEvent.change(dialog.getByLabelText("Model"), { target: { value: "custom" } });
    fireEvent.change(dialog.getByLabelText("Custom model ID"), { target: { value: "claude-draft" } });
    expect(start.disabled).toBe(true);
    expect(mockApi.previewStartSettings).not.toHaveBeenCalledWith(expect.objectContaining({ model: "claude-draft" }));
    fireEvent.click(start);
    expect(mockApi.createRun).not.toHaveBeenCalled();

    await waitFor(() => expect(start.disabled).toBe(false));
    expect(mockApi.previewStartSettings).toHaveBeenCalledWith({
      repo_id: "repo-1", issue_iid: 7, harness: null, credential_override: null,
      provider: gateway.id, model: "claude-draft",
    });
    mockApi.createRun.mockResolvedValueOnce({ run: { id: "run-provider" } as Run });
    fireEvent.click(start);
    expect(mockApi.createRun).toHaveBeenCalledWith("repo-1", 7, { provider: gateway.id, model: "claude-draft" });
  });

  it("a reload after a refused start is a new generation: one more GET and POST", async () => {
    mockApi.createRun.mockRejectedValueOnce(new ApiError(422, "no PRD"));
    renderIssueView();
    await screen.findByRole("button", { name: /If it started now/ });
    const start = (await screen.findByRole("button", { name: /^start run$/i })) as HTMLButtonElement;
    await waitFor(() => expect(start.disabled).toBe(false));
    fireEvent.click(start);
    await waitFor(() => expect([gets(), posts()]).toEqual([2, 2]));
    expect(await screen.findByText("no PRD")).toBeTruthy();
  });

  it("a preview failure leaves Start enabled and shows the error text", async () => {
    mockApi.previewStartSettings.mockRejectedValue(new Error("boom"));
    renderIssueView();
    expect(await screen.findByText("Preview unavailable; Start will validate your choices.")).toBeTruthy();
    const start = (await screen.findByRole("button", { name: /^start run$/i })) as HTMLButtonElement;
    await waitFor(() => expect(start.disabled).toBe(false));
  });

  it("chosen at create lists each alternative", async () => {
    mockApi.previewStartSettings.mockResolvedValue(named("default start"));
    renderIssueView();
    const button = await screen.findByRole("button", { name: /If it started now: Chosen when started/ });
    const panel = document.getElementById(button.getAttribute("aria-controls")!)!;
    expect(within(panel).getByText("Claude").nextElementSibling?.textContent).toContain("opus");
    expect(within(panel).getByText("Codex").nextElementSibling?.textContent).toContain("gpt-6-sol");
  });
});

// PRD 4173 M6: an issue of a repo linked to an issue tracker carries issue_key and the
// stored eligibility tag name. The page names the key, decides eligibility by the tag,
// hides the autopilot badge (D12) and links to the issue tracker.
describe("IssueView — a repo linked to an issue tracker (PRD 4173 M6)", () => {
  const linked = (over: Partial<IssueDetail> = {}) =>
    anIssue({
      issue_key: "ABC-12",
      eligibility_label: "send-to-uzi",
      labels: ["send-to-uzi"],
      web_url: "https://youtrack.example.com/issue/ABC-12",
      ...over,
    });

  it("shows the key in the header and the breadcrumb once loaded, never #7", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: linked() });
    const { container } = renderIssueView();
    await screen.findByText("A small typo fix");
    const crumb = container.querySelector("nav")!;
    expect(crumb.textContent).toContain("ABC-12");
    expect(crumb.textContent).not.toContain("#7");
    expect(screen.getByRole("heading", { level: 1 }).parentElement!.textContent).toContain("ABC-12");
    expect(container.textContent).not.toContain("#7");
  });

  it("keeps #iid on an unlinked repo's page", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
    const { container } = renderIssueView();
    await screen.findByText("A small typo fix");
    expect(container.querySelector("nav")!.textContent).toContain("#7");
    expect(screen.getByRole("heading", { level: 1 }).parentElement!.textContent).toContain("#7");
  });

  it("names the key in the Options button", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: linked() });
    renderIssueView();
    expect(await screen.findByRole("button", { name: "Run options for ABC-12" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Run options for #7" })).toBeNull();
  });

  it("names the key in the Run options dialog", async () => {
    setAuth();
    mockApi.listWorkers.mockResolvedValue({ workers: [aWorker()] });
    mockApi.listSecrets.mockResolvedValue({ secrets: [aToken()] });
    mockApi.getIssue.mockResolvedValue({ issue: linked() });
    renderIssueView();
    const button = await screen.findByRole("button", { name: "Run options for ABC-12" });
    await waitFor(() => expect((button as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(button);
    expect(screen.getByRole("dialog", { name: "Run options for ABC-12" })).toBeTruthy();
  });

  it("offers Promote on a linked issue without the eligibility tag, even with the uzi label and a bot assignment", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({
      issue: linked({ labels: ["uzi", "bug"], assignee_ids: [4021] }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByRole("button", { name: /Promote to send-to-uzi/ })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /start run/i })).toBeNull();
  });

  it("is runnable by the eligibility tag alone", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: linked({ labels: ["send-to-uzi"] }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByRole("button", { name: /start run/i })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Promote to/ })).toBeNull();
  });

  it("hides the autopilot badge on a linked repo and keeps it on an unlinked one", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: linked({ labels: ["send-to-uzi", "autopilot"] }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.queryByTitle(/Autopilot: a run starts automatically/)).toBeNull();
    cleanup();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue({ labels: ["uzi", "autopilot"] }) });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByTitle(/Autopilot: a run starts automatically/)).toBeTruthy();
  });

  it("reads the link Open in issue tracker, and Open on GitLab on an unlinked repo", async () => {
    setAuth();
    mockApi.getIssue.mockResolvedValue({ issue: linked() });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByRole("button", { name: "Open in issue tracker" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Open on/ })).toBeNull();
    cleanup();
    mockApi.getIssue.mockResolvedValue({ issue: anIssue() });
    renderIssueView();
    await screen.findByText("A small typo fix");
    expect(screen.getByRole("button", { name: "Open on GitLab" })).toBeTruthy();
  });

  it("follows the eligibility tag, not the configured uzi label, in the run badge", async () => {
    setAuth(); // the configured uzi label is "uzi"
    mockApi.getIssue.mockResolvedValue({
      issue: linked({ eligibility_label: "ready-for-uzi", labels: ["ready-for-uzi"] }),
    });
    renderIssueView();
    await screen.findByText("A small typo fix");
    const badge = screen.getByTitle("This issue carries the ready-for-uzi tag, so uzi will run it.");
    expect(badge.textContent).toBe("ready-for-uzi");
    expect(screen.queryByTitle(/assigned to the uzi bot/)).toBeNull();
  });
});
