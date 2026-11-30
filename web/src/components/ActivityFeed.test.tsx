import { MemoryRouter } from "react-router-dom";
// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { act, cleanup, fireEvent, render } from "@testing-library/react";
import type { Run, RunHealth, RunMessage, RunStatus } from "../lib/api";
import { ActivityFeed } from "./ActivityFeed";
import { mockBusyMessages } from "../mocks/data";

// This jsdom build does not expose window.localStorage (see prefs.test.ts), so the view
// preference has to be backed by a Map-based Storage stub — without one `prefs` silently
// falls back and selectTimelineView() would be a no-op that still passes.
function makeStorage(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => (m.has(k) ? (m.get(k) as string) : null),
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
  // Fresh per test: the view toggle persists GLOBALLY (PRD #99 Decision 2), so a test
  // that selects Timeline would otherwise leak that choice into every later test.
  Object.defineProperty(window, "localStorage", { configurable: true, value: makeStorage() });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

// The pane defaults to By-agent instance lanes (PRD #99). Two behaviours below are the
// pre-#99 chronological rendering, which is RETAINED but now lives only behind the
// Timeline toggle — seed the persisted preference before rendering to reach it.
function selectTimelineView() {
  window.localStorage.setItem("uzi.activity.view", JSON.stringify("timeline"));
}

function m(
  seq: number,
  kind: string,
  payload: unknown,
  agent = "lead",
  created_at = "2026-07-04T00:00:00.000Z",
): RunMessage {
  return { seq, kind, agent, agent_instance: null, agent_label: null, payload, created_at };
}

// A minimal Run fixture — the crew ladder reads only status + health; the rest is
// filler the DTO requires.
function runFixture(over: Partial<Run> = {}): Run {
  return {
    harness_decision: null,
    id: "r1",
    repo_id: "repo1",
    forge_type: "gitlab",
    kind: "issue",
    issue_iid: 7,
    issue_title: "t",
    issue_description: "d",
    harness: "claude", // PRD #1429 M1: harness joined RunDTO (NOT NULL, default claude).
    title: null,
    resume_of_run_id: null,
    status: "running",
    requeue_count: 0,
    iteration_count: 0,
    auto_approve: false,
    plan_cross_check_required: false,
    worker_id: "w1",
    branch: null,
    model: null,
    override_subagent_model: false,
    mr_iid: null,
    mr_web_url: null,
    issue_web_url: null,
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

describe("draft capture presentation", () => {
  const draft = (seq: number, plan_md: string, over: Record<string, unknown> = {}) =>
    m(seq, "status", { event: "draft_plan_capture", version: 1,
      label: "draft, unapproved, possibly incomplete", plan_md, truncated: false, ...over });

  for (const view of ["agent", "timeline"] as const) {
    it(`latest valid draft wins by seq in ${view}, including an appended revision`, () => {
      window.localStorage.setItem("uzi.activity.view", JSON.stringify(view));
      const messages = [
        draft(4, "# Current draft"), draft(1, "# Earlier draft"),
        draft(5, "# Future draft", { version: 2 }),
        draft(6, "# Malformed draft", { truncated: null }),
        { ...m(7, "text", { text: "Validator report: revise the scope" }, "reviewer"), agent_instance: "validation-review" },
        m(8, "plan", { plan_md: "# Submitted plan" }),
        m(9, "status", { text: "Plan status remains ordinary" }),
      ];
      const original = JSON.stringify(messages);
      const props = { run: runFixture(), runningLive: true, connected: true, terminal: false };
      const r = render(<ActivityFeed messages={messages} {...props} />);
      fireEvent.click(r.getByText("Expand all"));
      expect(r.getAllByTestId("draft-plan-capture")).toHaveLength(1);
      expect(r.getByRole("heading", { name: "Current draft" })).toBeTruthy();
      expect(r.queryByRole("heading", { name: "Earlier draft" })).toBeNull();
      expect(r.queryByRole("heading", { name: "Future draft" })).toBeNull();
      expect(r.queryByRole("heading", { name: "Malformed draft" })).toBeNull();
      expect(r.getAllByText("status: draft_plan_capture")).toHaveLength(2);
      expect(r.getByText("Validator report: revise the scope", { selector: "p" })).toBeTruthy();
      expect(r.getByText("plan submitted (awaiting approval)")).toBeTruthy();
      expect(r.getAllByText("Plan status remains ordinary").length).toBeGreaterThan(0);
      const card = r.getByTestId("draft-plan-capture");
      expect(card.querySelector("button")).toBeNull();
      if (view === "timeline") {
        expect(card.compareDocumentPosition(r.getByText("Validator report: revise the scope", { selector: "p" })) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
      }
      r.rerender(<ActivityFeed messages={[...messages, draft(10, "# Revised draft")]} {...props} />);
      expect(r.getAllByTestId("draft-plan-capture")).toHaveLength(1);
      expect(r.getByRole("heading", { name: "Revised draft" })).toBeTruthy();
      expect(r.queryByRole("heading", { name: "Current draft" })).toBeNull();
      expect(r.getByText("Validator report: revise the scope", { selector: "p" })).toBeTruthy();
      expect(JSON.stringify(messages)).toBe(original);
    });

    it(`derives from the full stream before the cap in ${view} and retains Show all`, () => {
      window.localStorage.setItem("uzi.activity.view", JSON.stringify(view));
      // Highest seq is outside the capped suffix: array order must not select a draft.
      const messages = [draft(2000, "# Full stream latest"), ...Array.from({ length: 1000 }, (_, i) =>
        m(i + 2, "status", { text: `ordinary ${i}` })), draft(1, "# Stale suffix")];
      const original = JSON.stringify(messages);
      const r = renderFeed(messages);
      expect(r.queryByTestId("draft-plan-capture")).toBeNull();
      fireEvent.click(r.getByRole("button", { name: /Show .* earlier messages/i }));
      expect(r.getByRole("heading", { name: "Full stream latest" })).toBeTruthy();
      expect(r.queryByRole("heading", { name: "Stale suffix" })).toBeNull();
      expect(JSON.stringify(messages)).toBe(original);
    });
  }
});

describe("summary skipped note (#3248)", () => {
  const text = "Plan summary skipped: the run's Codex account is unavailable. The run continues.";
  for (const view of ["agent", "timeline"] as const) {
    it(`shows the fixed worker text in the ${view} view`, () => {
      window.localStorage.setItem("uzi.activity.view", JSON.stringify(view));
      const messages = [m(1, "status", { text, event: "summary_skipped", pass: "plan", reason: "account_unavailable" }, "worker")];
      const r = renderFeed(messages);
      expect(r.getAllByText(text).length).toBeGreaterThan(0);
    });
  }
});

const TERMINAL: RunStatus[] = ["completed", "failed", "cancelled"];

// renderFeed centralizes the now-required `run` prop and keeps runningLive/terminal
// consistent with status, so a test states only status + health.
function renderFeed(
  messages: RunMessage[],
  opts: {
    status?: RunStatus;
    health?: RunHealth;
    connected?: boolean;
    harness?: Run["harness"];
    is_revising?: boolean;
    account_cooldown_class?: Run["account_cooldown_class"];
    account_cooldown_eligible_at?: string;
  } = {},
) {
  const { status = "running", health = "ok", connected = true, harness = "claude", is_revising } = opts;
  return render(
    <ActivityFeed
      messages={messages}
      run={runFixture({ status, health, harness, is_revising, account_cooldown_class: opts.account_cooldown_class, account_cooldown_eligible_at: opts.account_cooldown_eligible_at })}
      runningLive={status === "running"}
      connected={connected}
      terminal={TERMINAL.includes(status)}
    />,
  );
}

function stubMetrics(el: HTMLElement, scrollHeight: number, clientHeight: number) {
  Object.defineProperty(el, "scrollHeight", { configurable: true, get: () => scrollHeight });
  Object.defineProperty(el, "clientHeight", { configurable: true, get: () => clientHeight });
}

// A lead→worker→lead feed: two non-contiguous lead blocks around a worker block.
function leadWorkerLead(): RunMessage[] {
  return [
    m(1, "text", { text: "planning the change" }, "lead"),
    m(2, "tool_use", { id: "u-read", name: "Read", input: { file_path: "/x" } }, "lead"),
    m(3, "tool_result", { tool_use_id: "u-read", content: "line1\nline2" }, "lead"),
    m(4, "text", { text: "implementing now" }, "worker"),
    m(5, "tool_use", { id: "u-bash", name: "Bash", input: { command: "go build" } }, "worker"),
    m(6, "tool_result", { tool_use_id: "u-bash", content: "ok" }, "worker"),
    m(7, "text", { text: "reviewing the diff" }, "lead"),
    m(8, "tool_use", { id: "u-grep", name: "Grep", input: { pattern: "foo" } }, "lead"),
    m(9, "tool_result", { tool_use_id: "u-grep", content: "hit" }, "lead"),
  ];
}

// ── Crew roster ladder (PRD #95 Decision 2) ───────────────────────────────────
describe("ActivityFeed crew roster", () => {
  it("active speaker reads `working` (pulsing green) on a healthy live run", () => {
    const { getByTitle, container } = renderFeed([m(1, "text", { text: "hi" }, "lead")], {
      status: "running",
      health: "ok",
    });
    expect(getByTitle("lead: working")).toBeTruthy();
    // The working dot pulses (honored by prefers-reduced-motion via index.css).
    expect(container.querySelector(".animate-pulse")).not.toBeNull();
  });

  it("active speaker stays `working` through a MULTI-MINUTE tool call (B2 — recency does not gate it)", () => {
    // The newest message is a tool_use from 5 minutes ago; recency alone would read
    // idle, but a healthy active speaker must still pulse (the server stall flag is
    // 300s, so a long go-test/npm-ci is the common busy case).
    const long = new Date(Date.now() - 5 * 60_000).toISOString();
    const { getByTitle, queryByTitle } = renderFeed(
      [m(1, "tool_use", { id: "u1", name: "Bash", input: { command: "go test ./..." } }, "lead", long)],
      { status: "running", health: "ok" },
    );
    expect(getByTitle("lead: working")).toBeTruthy();
    expect(queryByTitle("lead: idle")).toBeNull();
  });

  it("a `looping` active speaker reads amber `stalled`, never green `working`", () => {
    const { getByTitle, queryByTitle, container } = renderFeed([m(1, "text", { text: "hi" }, "lead")], {
      status: "running",
      health: "looping",
    });
    expect(getByTitle("lead: stalled")).toBeTruthy();
    expect(queryByTitle("lead: working")).toBeNull();
    // stalled is not working → no pulse.
    expect(container.querySelector(".animate-pulse")).toBeNull();
  });

  it("a `stalled` active speaker reads amber `stalled`", () => {
    const { getByTitle, queryByTitle, container } = renderFeed([m(1, "text", { text: "hi" }, "lead")], {
      status: "running",
      health: "stalled",
    });
    expect(getByTitle("lead: stalled")).toBeTruthy();
    expect(queryByTitle("lead: working")).toBeNull();
    // stalled is not working → no pulse.
    expect(container.querySelector(".animate-pulse")).toBeNull();
  });

  it("a `slow` run's active speaker still reads `working` — near timeout is a budget fact, not no-progress", () => {
    // Since PRD #1170 `slow` means "near timeout": the run has used most of its wall-clock
    // budget while running — a fact about its deadline, not about activity — so a run can be
    // `slow` while it is actively emitting. The currently-speaking lane is genuinely working
    // and must keep its green pulsing dot — only `stalled`/`looping` (real no-progress) read amber.
    const { getByTitle, queryByTitle, container } = renderFeed([m(1, "text", { text: "hi" }, "lead")], {
      status: "running",
      health: "slow",
    });
    expect(getByTitle("lead: working")).toBeTruthy();
    expect(queryByTitle("lead: stalled")).toBeNull();
    // The working dot pulses.
    expect(container.querySelector(".animate-pulse")).not.toBeNull();
  });

  it("every agent reads `waiting` at a plan gate", () => {
    const { getByTitle } = renderFeed(leadWorkerLead(), { status: "awaiting_approval", health: "ok" });
    expect(getByTitle("lead: waiting")).toBeTruthy();
    expect(getByTitle("worker: waiting")).toBeTruthy();
  });

  // Issue #2760: a revising run stays awaiting_approval but the lead is re-planning, so the
  // speaking lane reads `working` instead of the whole crew waiting on the owner.
  it("a revising run's speaking lead reads `working`, not the whole crew `waiting`", () => {
    const { getByTitle, queryByTitle } = renderFeed(leadWorkerLead(), {
      status: "awaiting_approval",
      health: "ok",
      is_revising: true,
    });
    expect(getByTitle("lead: working")).toBeTruthy();
    expect(queryByTitle("lead: waiting")).toBeNull();
  });

  it("a plan gate that is not revising (is_revising false) still reads `waiting`", () => {
    const { getByTitle, queryByTitle } = renderFeed(leadWorkerLead(), {
      status: "awaiting_approval",
      health: "ok",
      is_revising: false,
    });
    expect(getByTitle("lead: waiting")).toBeTruthy();
    expect(queryByTitle("lead: working")).toBeNull();
  });

  // PRD #88: a clarification park stops the lead BETWEEN turns, so nothing else can
  // proceed either — the same crew-wide block the plan gate is. Without this arm the
  // status falls to the recency split and every lane ages to `idle` after 45s while a
  // human is simply thinking, which reads as a dead run rather than a parked one.
  it("every agent reads `waiting` at a clarification park", () => {
    const { getByTitle } = renderFeed(leadWorkerLead(), { status: "awaiting_input", health: "ok" });
    expect(getByTitle("lead: waiting")).toBeTruthy();
    expect(getByTitle("worker: waiting")).toBeTruthy();
  });

  it("every agent reads `waiting` when the worker is gone (waiting_worker)", () => {
    const { getByTitle } = renderFeed(leadWorkerLead(), { status: "running", health: "waiting_worker" });
    expect(getByTitle("lead: waiting")).toBeTruthy();
    expect(getByTitle("worker: waiting")).toBeTruthy();
  });

  // Issue #1727: a run parked on a usage limit (limit_wait) or on the auto-lane credential
  // pool (pool_wait) is blocked crew-wide like a gate. Without the gate arm the active
  // speaker read a green `working` and every quiet lane aged to `idle`. leadWorkerLead's
  // messages are long past STALE_MS, so `worker` is the stale non-active lane and `lead`
  // (the newest speaker) the active one.
  it.each(["limit_wait", "pool_wait"] as const)(
    "every agent, active or stale, reads `waiting` while parked at %s",
    (status) => {
      const { getByTitle, queryByTitle, container } = renderFeed(leadWorkerLead(), { status, health: "ok" });
      expect(getByTitle("lead: waiting")).toBeTruthy();
      expect(getByTitle("worker: waiting")).toBeTruthy();
      expect(queryByTitle("lead: working")).toBeNull();
      expect(queryByTitle("worker: idle")).toBeNull();
      // Nothing pulses: no lane is working.
      expect(container.querySelector(".animate-pulse")).toBeNull();
    },
  );

  it("a non-active agent splits waiting↔idle by recency", () => {
    const now = Date.now();
    const old = new Date(now - 60_000).toISOString(); // ≥45s → idle
    const recent = new Date(now - 5_000).toISOString(); // <45s → waiting
    const fresh = new Date(now - 500).toISOString();
    const msgs = [
      m(1, "text", { text: "old lead" }, "lead", old),
      m(2, "text", { text: "recent reviewer" }, "reviewer", recent),
      m(3, "text", { text: "active worker" }, "worker", fresh),
    ];
    const { getByTitle } = renderFeed(msgs, { status: "running", health: "ok" });
    expect(getByTitle("worker: working")).toBeTruthy(); // active
    expect(getByTitle("reviewer: waiting")).toBeTruthy(); // recent, non-active
    expect(getByTitle("lead: idle")).toBeTruthy(); // quiet, non-active
  });

  it("the header one-liner never reuses the crew-state lexicon (a tool_result reads 'Ran a tool')", () => {
    // web-ux regression: agentOneLiner returned the literal "Working" for a
    // tool_result, so a blocked/non-active agent's header read "Working" while its
    // crew chip read "idle" — a momentary contradiction. The one-liner must use a
    // non-state phrase.
    const now = Date.now();
    const old = new Date(now - 60_000).toISOString();
    const fresh = new Date(now - 500).toISOString();
    const msgs = [
      m(1, "text", { text: "planning" }, "lead", old),
      m(2, "tool_use", { id: "u1", name: "Read", input: { file_path: "/x" } }, "lead", old),
      m(3, "tool_result", { tool_use_id: "u1", content: "ok" }, "lead", old), // lead's newest → idle
      m(4, "text", { text: "implementing" }, "worker", fresh), // active
    ];
    const { getByText, getByTitle } = renderFeed(msgs, { status: "running", health: "ok" });
    // lead is non-active + quiet → its chip reads `idle`…
    expect(getByTitle("lead: idle")).toBeTruthy();
    // …so its header one-liner must NOT echo a state word — a tool_result reads "Ran a tool".
    expect(getByText("Ran a tool")).toBeTruthy();
  });

  it("summarizes the clarification round-trip WITHOUT echoing the question text", () => {
    // PRD #88. The header one-liner is a short phrase, and the question is untrusted
    // model output that would render here as a plain string, OUTSIDE the <Markdown> sink
    // the feed row routes it through. So the summary is a fixed phrase by design, not by
    // omission — the row below carries the content.
    const now = Date.now();
    const fresh = new Date(now - 500).toISOString();
    const msgs = [
      m(1, "text", { text: "planning" }, "lead", fresh),
      m(
        2,
        "question",
        {
          question_id: "q-1",
          questions: [{ question: "Which <script>alert(1)</script> backend?", header: "H" }],
        },
        "lead",
        fresh,
      ),
    ];
    const { getByText, container } = renderFeed(msgs, { status: "awaiting_input", health: "ok" });
    expect(getByText("Asked you a question")).toBeTruthy();
    expect(container.querySelector("script")).toBeNull();

    cleanup();
    const answered = [
      ...msgs,
      m(3, "answer", { answers: ["Postgres"] }, "lead", fresh),
    ];
    expect(renderFeed(answered, { status: "running", health: "ok" }).getByText("Received your answer")).toBeTruthy();
  });

  it("summarizes a steer_ack (scope cap) as its worker-authored text in the lane header (PRD #634)", () => {
    // The worker acknowledges an operator scope directive by finalizing at the ceiling;
    // its steer_ack `text` becomes the lane header one-liner, so a scope-capped run whose
    // newest message is the ack shows a meaningful summary instead of an empty one. The
    // same text also renders in the feed row below (RunEvent's steer_ack MetaLine), so
    // this assertion targets the header one-liner span specifically.
    const now = Date.now();
    const fresh = new Date(now - 500).toISOString();
    const msgs = [
      m(1, "text", { text: "implementing" }, "worker", fresh),
      m(
        2,
        "steer_ack",
        { text: "scope capped: finalized 2 of 4 milestones", directive: "scope", ceiling: 2, completed: 2 },
        "worker",
        fresh,
      ),
    ];
    const { container } = renderFeed(msgs, { status: "running", health: "ok" });
    const oneLiners = Array.from(container.querySelectorAll("span.truncate.text-xs.text-muted"));
    expect(oneLiners.some((el) => el.textContent === "scope capped: finalized 2 of 4 milestones")).toBe(true);
  });

  it("a terminal run reads every agent `done`", () => {
    const { getByTitle, container } = renderFeed(leadWorkerLead(), { status: "completed" });
    expect(getByTitle("lead: done")).toBeTruthy();
    expect(getByTitle("worker: done")).toBeTruthy();
    expect(container.querySelector(".animate-pulse")).toBeNull();
  });

  it("renders a single muted placeholder (not zero chips) before the first agent speaks", () => {
    const { getByText, queryByRole } = renderFeed([], { status: "queued" });
    expect(getByText("Waiting for the first agent…")).toBeTruthy();
    // No crew chips at all (an empty roster is a placeholder, not zero buttons).
    expect(queryByRole("button", { name: /^Jump to/ })).toBeNull();
  });

  it("clicking a crew chip expands that agent (Timeline — the strip's home)", () => {
    // The jump strip is Timeline-only now: under By-agent the collapsed lanes ARE the
    // roster, so a small crew renders no strip at all (PRD #99 Decision 5).
    selectTimelineView();
    // Newest message is lead (seq 9) → lead is the active speaker; worker is non-active.
    const { getByRole } = renderFeed(leadWorkerLead(), { status: "running", health: "ok" });
    // Multi-agent live run → collapsed by default.
    expect(getByRole("button", { name: /worker activity$/ }).getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(getByRole("button", { name: /^Jump to worker/ }));
    expect(getByRole("button", { name: /worker activity$/ }).getAttribute("aria-expanded")).toBe("true");
  });
});

// ── Collapse-by-default + auto-expand (S5) ────────────────────────────────────
describe("ActivityFeed collapse-by-default", () => {
  it("collapses every agent by default on a multi-agent live run", () => {
    const { getAllByRole } = renderFeed(leadWorkerLead(), { status: "running", health: "ok" });
    for (const t of getAllByRole("button", { name: /activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("false");
  });

  it("opens a terminal run collapsed", () => {
    const { getAllByRole } = renderFeed(leadWorkerLead(), { status: "completed" });
    for (const t of getAllByRole("button", { name: /activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("false");
  });

  it("auto-expands a single-agent run", () => {
    const { getByRole } = renderFeed([m(1, "text", { text: "solo" }, "lead")], { status: "running" });
    expect(getByRole("button", { name: /lead activity$/ }).getAttribute("aria-expanded")).toBe("true");
  });

  it("collapsing lead reduces BOTH lead blocks, worker untouched (Timeline, keyed by agent name)", () => {
    // Two non-contiguous lead blocks only exist in Timeline: By-agent coalesces them
    // into one lane, which is the whole point of PRD #99's Problem 1.
    selectTimelineView();
    const { getAllByRole, getByRole, getByText } = renderFeed(leadWorkerLead(), { status: "completed" });
    // Establish an all-expanded baseline via Expand all, then collapse lead via its
    // first block's chevron.
    fireEvent.click(getByText("Expand all"));
    const leadToggles = getAllByRole("button", { name: /lead activity$/ });
    expect(leadToggles).toHaveLength(2);
    fireEvent.click(leadToggles[0]);
    for (const t of getAllByRole("button", { name: /lead activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("false");
    expect(getByRole("button", { name: /worker activity$/ }).getAttribute("aria-expanded")).toBe("true");
    // Both lead bodies hidden; the worker body is not.
    expect(document.getElementById("agent-body-1")?.hidden).toBe(true);
    expect(document.getElementById("agent-body-7")?.hidden).toBe(true);
    expect(document.getElementById("agent-body-4")?.hidden).toBe(false);
  });

  it("Expand all / Collapse all flips every agent", () => {
    const { getByText, getAllByRole } = renderFeed(leadWorkerLead(), { status: "running", health: "ok" });
    // Collapsed by default → the control offers "Expand all".
    fireEvent.click(getByText("Expand all"));
    for (const t of getAllByRole("button", { name: /activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("true");
    // Now it offers "Collapse all".
    fireEvent.click(getByText("Collapse all"));
    for (const t of getAllByRole("button", { name: /activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("false");
  });

  it("a new message from a collapsed agent keeps it collapsed and counts in the +N pill", () => {
    const { container, getAllByRole, rerender } = renderFeed(leadWorkerLead(), {
      status: "running",
      health: "ok",
    });
    // lead is collapsed by default (multi-agent live). No pill yet.
    expect(getAllByRole("button", { name: /lead activity$/ })[0].getAttribute("aria-expanded")).toBe("false");
    expect(container.textContent).not.toContain("+1");

    // A new lead message arrives while collapsed.
    rerender(
      <ActivityFeed
        messages={[...leadWorkerLead(), m(10, "text", { text: "still going" }, "lead")]}
        run={runFixture({ status: "running", health: "ok" })}
        runningLive={true}
        connected={true}
        terminal={false}
      />,
    );
    // Still collapsed (no auto-expand)…
    expect(getAllByRole("button", { name: /lead activity$/ })[0].getAttribute("aria-expanded")).toBe("false");
    // …and the +N pill counted it.
    expect(container.textContent).toContain("+1");
  });

  it("a run finishing WHILE watched keeps un-touched lanes collapsed (no auto-expand on live transition)", () => {
    // Expansion no longer branches on run state: a multi-agent run is collapsed by
    // default whether opened-when-done or watched-live, so there is nothing to freeze
    // and `terminal` flipping live cannot fling every lane open.
    const { getAllByRole, rerender } = renderFeed(leadWorkerLead(), {
      status: "running",
      health: "ok",
    });
    for (const t of getAllByRole("button", { name: /activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("false");

    // The run finishes in front of the user: status → completed, terminal flips true.
    rerender(
      <ActivityFeed
        messages={leadWorkerLead()}
        run={runFixture({ status: "completed", health: "ok" })}
        runningLive={false}
        connected={true}
        terminal={true}
      />,
    );

    // Lanes stay collapsed — the collapsed view is preserved across the transition.
    for (const t of getAllByRole("button", { name: /activity$/ }))
      expect(t.getAttribute("aria-expanded")).toBe("false");
  });
});

// ── Opt-in Follow (Decision 3) ────────────────────────────────────────────────
describe("ActivityFeed opt-in Follow live", () => {
  it("with Follow OFF (default), an append does NOT auto-scroll the body", () => {
    const { container, rerender } = renderFeed([m(1, "text", { text: "one" }, "lead")], {
      status: "running",
    });
    const body = document.getElementById("agent-body-1") as HTMLElement;
    stubMetrics(body, 1000, 200);
    body.scrollTop = 0;
    rerender(
      <ActivityFeed
        messages={[m(1, "text", { text: "one" }, "lead"), m(2, "text", { text: "two" }, "lead")]}
        run={runFixture({ status: "running", health: "ok" })}
        runningLive={true}
        connected={true}
        terminal={false}
      />,
    );
    // No follow → the viewport never moved.
    expect(body.scrollTop).toBe(0);
    expect(container).toBeTruthy();
  });

  it("with Follow ON, an expanded body tails to the bottom on append", () => {
    const { getByLabelText, rerender } = renderFeed([m(1, "text", { text: "one" }, "lead")], {
      status: "running",
    });
    const body = document.getElementById("agent-body-1") as HTMLElement;
    stubMetrics(body, 1000, 200);
    body.scrollTop = 0;
    // Turn Follow live on.
    act(() => {
      fireEvent.click(getByLabelText("Follow live"));
    });
    rerender(
      <ActivityFeed
        messages={[m(1, "text", { text: "one" }, "lead"), m(2, "text", { text: "two" }, "lead")]}
        run={runFixture({ status: "running", health: "ok" })}
        runningLive={true}
        connected={true}
        terminal={false}
      />,
    );
    expect(body.scrollTop).toBe(1000);
  });
});

// ── Preserved behavior (tool pairing, cap, reconnect, rail, a11y) ─────────────
describe("ActivityFeed tool pairing (preserved)", () => {
  it("folds a result under its call by id and renders an unmatched result standalone", () => {
    const messages: RunMessage[] = [
      m(1, "tool_use", { id: "use-paired", name: "Read", input: { file_path: "/x" } }),
      m(2, "tool_result", { tool_use_id: "use-paired", content: "paired output" }),
      m(3, "tool_result", { tool_use_id: "use-orphan", content: "orphan output" }),
    ];
    const { container } = renderFeed(messages, { status: "completed" });
    const text = container.textContent ?? "";
    expect(text).toContain("Read");
    expect(text).toContain("paired output");
    expect(text).toContain("orphan output");
    expect(text).toContain("use-orphan");
    expect(text).not.toContain("use-paired");
  });

  it("renders a result standalone when its call was capped out of the visible window", () => {
    const messages: RunMessage[] = [
      m(1, "tool_use", { id: "straddle-call", name: "Read", input: { file_path: "/x" } }),
    ];
    for (let seq = 2; seq <= 1001; seq++) messages.push(m(seq, "text", { text: `filler ${seq}` }));
    messages.push(m(1002, "tool_result", { tool_use_id: "straddle-call", content: "straddle result" }));

    const { container } = renderFeed(messages, { status: "completed" });
    const text = container.textContent ?? "";
    expect(text).toContain("earlier messages");
    expect(text).toContain("straddle result");
    expect(text).toContain("straddle-call");
  });

  it("renders the reconnecting banner only when disconnected, after ~3s", () => {
    const online = renderFeed([m(1, "text", { text: "hi" })], { status: "running", connected: true });
    expect(online.container.textContent).not.toContain("Reconnecting");
    online.unmount();

    vi.useFakeTimers();
    const { container } = renderFeed([m(1, "text", { text: "hi" })], {
      status: "running",
      connected: false,
    });
    expect(container.textContent).not.toContain("Reconnecting");
    act(() => {
      vi.advanceTimersByTime(3000);
    });
    expect(container.textContent).toContain("Reconnecting");
  });

  it("gathers consecutive tool rows into ONE rail, split by interleaved prose", () => {
    const twoTools = [
      m(1, "tool_use", { id: "a", name: "Read", input: { file_path: "/x" } }, "lead"),
      m(2, "tool_use", { id: "b", name: "Grep", input: { pattern: "y" } }, "lead"),
    ];
    const { container, unmount } = renderFeed(twoTools, { status: "completed" });
    expect(container.querySelectorAll('[class*="tool-rail"]')).toHaveLength(1);
    unmount();

    const split = [
      m(1, "tool_use", { id: "a", name: "Read", input: { file_path: "/x" } }, "lead"),
      m(2, "text", { text: "note between" }, "lead"),
      m(3, "tool_use", { id: "b", name: "Grep", input: { pattern: "y" } }, "lead"),
    ];
    const { container: c2 } = renderFeed(split, { status: "completed" });
    expect(c2.querySelectorAll('[class*="tool-rail"]')).toHaveLength(2);
  });
});

describe("ActivityFeed header + timestamps (preserved)", () => {
  it("renders a relative timestamp with the absolute ISO in the title", () => {
    const iso = new Date(Date.now() - 6 * 60 * 1000).toISOString();
    const { getByTitle } = renderFeed([m(1, "text", { text: "hi" }, "lead", iso)], { status: "running" });
    expect(getByTitle(iso).textContent).toBe("6m ago");
  });

  it("renders 'just now' for a very recent timestamp", () => {
    const iso = new Date().toISOString();
    const { getByTitle } = renderFeed([m(1, "text", { text: "hi" }, "lead", iso)], { status: "running" });
    expect(getByTitle(iso).textContent).toBe("just now");
  });

  it("shows a lane's LAST activity in the header, not when the lane opened", () => {
    // Regression (#193): the header rendered `startedAt` (the lane's FIRST message), so a
    // lane active a while but still emitting read e.g. "7m ago" instead of "just now".
    // Build ONE lane (same agent + agent_instance so the two frames coalesce) with an
    // old opener and a fresh newest message; the header must reflect the newest.
    const oldIso = new Date(Date.now() - 7 * 60_000).toISOString();
    const freshIso = new Date(Date.now() - 500).toISOString();
    const { getByTitle, queryByTitle } = renderFeed(
      [
        mi(1, "coder", "toolu_A", "lane work", { created_at: oldIso }),
        mi(2, "coder", "toolu_A", "lane work", { created_at: freshIso }),
      ],
      { status: "running", health: "ok" },
    );
    // Header timestamp reflects the LAST message ("just now"), not the first ("7m ago").
    expect(getByTitle(freshIso).textContent).toBe("just now");
    expect(queryByTitle(oldIso)).toBeNull();
  });

  it("renders status messages as hairline meta divider lines", () => {
    const { container } = renderFeed(
      [
        m(1, "status", { event: "init", model: "claude-opus-4-8" }, "lead"),
        m(2, "text", { text: "starting" }, "lead"),
      ],
      { status: "running" },
    );
    expect(container.textContent).toContain("agent started (claude-opus-4-8)");
    expect(container.querySelector(".h-px")).not.toBeNull();
  });
});

describe("ActivityFeed accessibility (preserved)", () => {
  it("routes only meaningful transitions to the live region, never tool frames", () => {
    const region = () => document.querySelector('[aria-live="polite"]') as HTMLElement;
    const base = [
      m(1, "status", { event: "init", model: "claude-opus-4-8" }, "lead"),
      m(2, "text", { text: "planning" }, "lead"),
      m(3, "tool_use", { id: "u1", name: "Read", input: { file_path: "/x" } }, "lead"),
    ];
    const { rerender } = renderFeed(base, { status: "running" });
    const afterMount = region().textContent;
    expect(afterMount).toContain("agent started (claude-opus-4-8)");

    const withTools = [
      ...base,
      m(4, "tool_result", { tool_use_id: "u1", content: "ok" }, "lead"),
      m(5, "tool_use", { id: "u2", name: "Bash", input: { command: "ls" } }, "lead"),
    ];
    rerender(
      <ActivityFeed
        messages={withTools}
        run={runFixture({ status: "running" })}
        runningLive={true}
        connected={true}
        terminal={false}
      />,
    );
    expect(region().textContent).toBe(afterMount);

    rerender(
      <ActivityFeed
        messages={[...withTools, m(6, "error", { text: "push failed" }, "lead")]}
        run={runFixture({ status: "running" })}
        runningLive={true}
        connected={true}
        terminal={false}
      />,
    );
    expect(region().textContent).toContain("push failed");
  });

  it("bounds a huge untrusted status announcement", () => {
    const region = () => document.querySelector('[aria-live="polite"]') as HTMLElement;
    const huge = "x".repeat(5000);
    renderFeed([m(1, "status", { text: huge }, "lead")], { status: "running" });
    const text = region().textContent ?? "";
    expect(text.length).toBeLessThanOrEqual(200);
    expect(text).toContain("xxx");
  });

  it("uses muted (not faint) for the empty-state text and the message counter", () => {
    const empty = renderFeed([], { status: "completed" });
    const emptyP = empty.getByText("No messages were recorded for this run.");
    expect(emptyP.className).toContain("text-muted");
    expect(emptyP.className).not.toContain("text-faint");
    empty.unmount();

    const withMsgs = renderFeed([m(1, "text", { text: "hi" })], { status: "completed" });
    const counter = withMsgs.getByText("1 messages");
    expect(counter.className).toContain("text-muted");
    expect(counter.className).not.toContain("text-faint");
  });

  it("mutes the scroll container's implicit live region to aria-live=off", () => {
    const { container } = renderFeed([m(1, "text", { text: "hi" })], { status: "running" });
    expect(container.querySelector('[role="log"]')?.getAttribute("aria-live")).toBe("off");
  });
});

// ── PRD #99 — instance lanes (M5) ─────────────────────────────────────────────
// Every test above builds messages with `m()`, which hardcodes agent_instance and
// agent_label to null — so the whole instance-keyed path was invisible to the suite:
// MEASURED at M5, making laneKeyOf ignore agent_instance (Problem 2 verbatim — two
// parallel coders merging into one lane) left all 816 tests green, and swapping the
// plain `{label}` render for <Markdown> left all 30 ActivityFeed tests green. Nothing
// below may use `m()`; a By-agent assertion that does not supply a non-null instance
// id is vacuous by construction.
function mi(
  seq: number,
  agent: string,
  agent_instance: string | null,
  agent_label: string | null,
  over: { kind?: string; payload?: unknown; created_at?: string } = {},
): RunMessage {
  const {
    kind = "text",
    payload = { text: `msg ${seq}` },
    created_at = "2026-07-04T00:00:00.000Z",
  } = over;
  return { seq, kind, agent, agent_instance, agent_label, payload, created_at };
}

// Two parallel coder invocations, NON-ADJACENT (a reviewer frame between them). The
// non-adjacency is load-bearing: two contiguous coder frames render as one block even
// under the pre-#99 consecutive-author grouping, so they cannot catch the merge bug.
function twoParallelCoders(): RunMessage[] {
  return [
    mi(1, "lead", null, null),
    mi(2, "coder", "toolu_A", "API wiring"),
    mi(3, "reviewer", "toolu_R", "audit unit A"),
    mi(4, "coder", "toolu_B", "web gate UX"),
    mi(5, "coder", "toolu_A", "API wiring"),
  ];
}

// Lane titles carry the Expand/Collapse verb, which flips with the auto-expand rule
// (terminal or single-actor). Match on the tail so a test states the LANE, not its
// expansion state.
const laneTitles = (r: { getAllByRole: (...a: never[]) => HTMLElement[] }): string[] =>
  (r.getAllByRole as unknown as (role: string, o: object) => HTMLElement[])("button", {
    name: /activity$/,
  }).map((b) => (b.getAttribute("aria-label") ?? "").replace(/^(Expand|Collapse) | activity$/g, ""));

describe("ActivityFeed instance lanes (PRD #99)", () => {
  it("splits two parallel same-role invocations into two lanes titled by their task", () => {
    const r = renderFeed(twoParallelCoders(), { status: "running", health: "ok" });
    // The whole point of the PRD: `coder` appears twice, distinctly labelled, never
    // merged into one block.
    expect(r.getByRole("button", { name: /coder · API wiring activity$/ })).toBeTruthy();
    expect(r.getByRole("button", { name: /coder · web gate UX activity$/ })).toBeTruthy();
    // Four actors → four lanes: lead, coder/A, reviewer, coder/B. A merge collapses
    // this to three, which is the mutation this test exists to fail.
    expect(laneTitles(r).sort()).toEqual([
      "coder · API wiring",
      "coder · web gate UX",
      "lead",
      "reviewer · audit unit A",
    ]);
  });

  it("coalesces an instance's NON-ADJACENT later turns back into its own lane", () => {
    // seq 2 and seq 5 are the same invocation with a reviewer frame between them, so
    // the lane holds both — the fix for Problem 1's repeated near-empty bars.
    const r = renderFeed(twoParallelCoders(), { status: "completed" });
    const lane = r.getByRole("button", { name: /coder · API wiring activity$/ }).closest("div")
      ?.parentElement;
    expect(lane?.textContent).toContain("msg 2");
    expect(lane?.textContent).toContain("msg 5");
    // …and the OTHER coder's message is not in it.
    expect(lane?.textContent).not.toContain("msg 4");
  });

  it("keys the lane with || not ?? — an empty-string instance falls back to the ROLE", () => {
    // "" cannot reach the browser (the API stores it as SQL NULL) but the type admits
    // it, and `??` would keep it as a key, splitting one role into two lanes for a
    // value that means absence. This is the only fixture in the suite that can tell
    // `||` from `??`.
    const r = renderFeed(
      [mi(1, "coder", "", null), mi(2, "coder", null, null)],
      { status: "running", health: "ok" },
    );
    expect(laneTitles(r)).toEqual(["coder"]);
  });

  it("titles a lane from its first NON-LEAD role, so a replay-shaped opener does not win", () => {
    // An SDK replay frame carries parent_tool_use_id but no subagent_type, and the
    // worker's `subagent_type ?? "lead"` stores the literal "lead" on it. A lane can
    // therefore OPEN lead-looking and hold a coder's work (Decision 8).
    const r = renderFeed(
      [mi(1, "lead", "toolu_C", null), mi(2, "coder", "toolu_C", "web gate UX")],
      { status: "running", health: "ok" },
    );
    expect(laneTitles(r)).toEqual(["coder · web gate UX"]);
    // Testing `agent != null` instead would NOT discriminate: the absent field is
    // already collapsed to "lead" upstream and never arrives as null.
    expect(r.queryByRole("button", { name: /^(Expand|Collapse) lead/ })).toBeNull();
  });

  it("keeps an all-`lead` lane titled lead — a repo may ship .claude/agents/lead.md", () => {
    // agent_instance != null does NOT imply agent != "lead": a repo-authored `lead`
    // registers as an ordinary invocable subagent (no lead filter in
    // subagentsFromTemplates), so two parallel invocations of it are two real lanes.
    // A "first non-lead role, else bust" rule breaks exactly here, and so does the
    // write-side guard that Decision 8 declined twice.
    const r = renderFeed(
      [
        mi(1, "lead", "toolu_L1", "shard 1"),
        mi(2, "lead", "toolu_L2", "shard 2"),
        mi(3, "lead", "toolu_L1", "shard 1"),
      ],
      { status: "running", health: "ok" },
    );
    expect(laneTitles(r).sort()).toEqual(["lead · shard 1", "lead · shard 2"]);
  });

  it("takes the label from the first frame carrying one, independently of the role", () => {
    // laneLabel is a SEPARATE scan from laneRole (Decision 1/3): agent_label can be
    // absent for reasons that have nothing to do with the role, so a labelless opening
    // frame must not cost the lane its title.
    const r = renderFeed(
      [mi(1, "coder", "toolu_A", null), mi(2, "coder", "toolu_A", "web gate UX")],
      { status: "running", health: "ok" },
    );
    expect(laneTitles(r)).toEqual(["coder · web gate UX"]);
  });

  it("flattens a multi-line label instead of silently dropping everything after line 1", () => {
    // The old rule was `label.split("\n")[0]`, which matches toolSummary's firstLine
    // idiom but drops the remainder with NO ellipsis when line 1 is short — nothing
    // on screen said text was missing. Truncation must be the only thing that removes
    // text, because truncation is the only thing that leaves a "…" saying so.
    const r = renderFeed(
      [mi(1, "coder", "toolu_A", "short first line\nSECOND LINE")],
      { status: "running", health: "ok" },
    );
    expect(laneTitles(r)).toEqual(["coder · short first line SECOND LINE"]);
  });

  it("collapses whitespace runs but keeps the ellipsis when a flattened label overflows", () => {
    const long = "first line of the label\nsecond line that pushes it past the clamp";
    const r = renderFeed([mi(1, "coder", "toolu_A", long)], { status: "running", health: "ok" });
    const title = laneTitles(r)[0];
    // Single line, clamped, and the clamp is visible.
    expect(title).not.toContain("\n");
    expect(title.endsWith("…")).toBe(true);
    // The dropped tail is genuinely gone, not merely off-screen.
    expect(title).not.toContain("past the clamp");
  });

  it("renders a labelless lane as the bare role — no `·` suffix, no placeholder", () => {
    const r = renderFeed([mi(1, "reviewer", "toolu_R", null)], { status: "running", health: "ok" });
    expect(laneTitles(r)).toEqual(["reviewer"]);
  });

  it("strips Unicode Cf (bidi override, zero-width) from the label before it reaches the DOM (#124)", () => {
    // agent_label is model-authored, attacker-influenceable free text. A U+202E RIGHT-TO-
    // LEFT OVERRIDE renders the lane title reading the opposite of its bytes (Trojan
    // Source, CVE-2021-42574); a zero-width U+200B hides text and defeats search. React
    // escapes HTML but does NOT strip Cf, so without the render-site strip these survive.
    const RLO = "‮"; // RIGHT-TO-LEFT OVERRIDE (category Cf, NOT Cc)
    const ZWSP = "​"; // ZERO WIDTH SPACE
    const r = renderFeed(
      [mi(1, "coder", "toolu_A", `web gate ${RLO}XU${ZWSP}`)],
      { status: "running", health: "ok" },
    );
    // laneTitles reads the header's aria-label — one of the three sinks fed by the label;
    // the whole container text covers the plain text child and title attribute too.
    const title = laneTitles(r)[0];
    expect(title).not.toMatch(/[\p{Cf}]/u);
    expect(r.container.textContent ?? "").not.toMatch(/[\p{Cf}]/u);
    // The visible glyphs are untouched — only the format controls are removed.
    expect(title).toBe("coder · web gate XU");
  });

  it("coalesces a legacy NULL-instance run into one lane per ROLE ([C3])", () => {
    // leadWorkerLead() is nine messages of lead/worker/lead built with `m()` — every
    // instance NULL, i.e. a pre-migration run. By-agent must show two lanes, not the
    // four blocks the pre-#99 consecutive-author grouping produced.
    const r = renderFeed(leadWorkerLead(), { status: "running", health: "ok" });
    expect(laneTitles(r).sort()).toEqual(["lead", "worker"]);
  });
});

describe("ActivityFeed lane dots + role rollup (PRD #99)", () => {
  it("pulses exactly ONE lane — the active INSTANCE, not the active role", () => {
    // Scoped to role="log" (ActivityFeed.tsx's only one) so the rollup strip's own
    // chips cannot be counted as lane dots. Keyed by role instead of lane, both coder
    // lanes would pulse.
    const { container } = renderFeed(twoParallelCoders(), { status: "running", health: "ok" });
    const log = container.querySelector('[role="log"]');
    expect(log).not.toBeNull();
    expect(log?.querySelectorAll(".animate-pulse").length).toBe(1);
    // …and it is the newest message's lane (seq 5 → toolu_A), not the other coder's.
    expect(container.querySelector('[title="coder · API wiring: working"]')).not.toBeNull();
    expect(container.querySelector('[title="coder · web gate UX: working"]')).toBeNull();
  });

  it("shows NO strip for a small By-agent crew — the collapsed lanes ARE the roster", () => {
    const { container } = renderFeed(
      [mi(1, "lead", null, null), mi(2, "coder", "toolu_A", "x"), mi(3, "reviewer", "toolu_R", "y")],
      { status: "running", health: "ok" },
    );
    expect(container.querySelector('[aria-label="Crew"]')).toBeNull();
  });

  it("shows the rollup once a role is DOUBLED, counting instances regardless of state", () => {
    // Corrected at M4: the trigger is the instance count, not liveness — a completed
    // run with two coder lanes still rolls up.
    const { container, getByRole } = renderFeed(twoParallelCoders(), { status: "completed" });
    expect(container.querySelector('[aria-label="Crew"]')).not.toBeNull();
    expect(getByRole("button", { name: "Jump to coder activity (2 instances, done)" })).toBeTruthy();
  });

  it("shows the rollup once lanes OVERFLOW the glance threshold, with no role doubled", () => {
    // Seven single-instance roles: no role is doubled, so only the >6 arm can fire.
    const roles = ["lead", "coder", "reviewer", "tester", "auditor", "architect", "documenter"];
    const { container } = renderFeed(
      roles.map((role, i) => mi(i + 1, role, `toolu_${i}`, null)),
      { status: "running", health: "ok" },
    );
    expect(container.querySelector('[aria-label="Crew"]')).not.toBeNull();
  });

  it("gives a doubled role the WORST state of its instances, not the first or the last", () => {
    // Lane order is A, B, C and the worst state sits in the MIDDLE, so "take the first"
    // and "take the last" both produce `idle` while worst-wins produces `stalled`.
    // Attention priority: stalled > waiting > working > idle > done.
    const now = Date.now();
    const old = new Date(now - 120_000).toISOString();
    const fresh = new Date(now - 500).toISOString();
    const { getByTitle, queryByTitle } = renderFeed(
      [
        mi(1, "coder", "toolu_A", "A", { created_at: old }),
        mi(2, "coder", "toolu_B", "B", { created_at: old }),
        mi(3, "coder", "toolu_C", "C", { created_at: old }),
        mi(4, "coder", "toolu_B", "B", { created_at: fresh }), // newest → B is the live lane
      ],
      { status: "running", health: "looping" },
    );
    expect(getByTitle("coder ×3: stalled")).toBeTruthy();
    expect(queryByTitle("coder ×3: idle")).toBeNull();
    expect(queryByTitle("coder ×3: done")).toBeNull();
  });

  it("rolls a doubled role up as `waiting` while one of its own lanes pulses `working`", () => {
    // The pairing nobody had on screen before the M6 fixtures. worstStateFor takes the
    // MIN of STATE_PRIORITY and `waiting`(1) outranks `working`(2), so a role with one
    // ACTIVE lane and one recently-spoken sibling summarises as `waiting` and its chip
    // does NOT pulse — while the active lane below it does. That is deliberate (the
    // chip is a worst-state summary, not a most-active one), but nothing on screen
    // says so and the no-legend decision removed the obvious place to say it.
    //
    // Pinned here so the behaviour is explicit rather than incidental: if the product
    // answer changes, this test is the thing that has to change with it.
    const now = Date.now();
    const recent = new Date(now - 24_000).toISOString(); // <45s -> waiting
    const fresh = new Date(now - 1_000).toISOString();
    const { container, getByTitle } = renderFeed(
      [
        mi(1, "tester", "toolu_Y", "unit", { created_at: recent }),
        mi(2, "tester", "toolu_X", "e2e", { created_at: fresh }), // newest -> active
      ],
      { status: "running", health: "ok" },
    );
    expect(getByTitle("tester ×2: waiting")).toBeTruthy();
    // The lane, meanwhile, reads working and pulses — exactly one, inside role="log".
    expect(getByTitle("tester · e2e: working")).toBeTruthy();
    expect(container.querySelector('[role="log"]')?.querySelectorAll(".animate-pulse").length).toBe(1);
    // And the rollup chip itself does not pulse, so "one pulse" is never a whole-pane
    // claim — it is scoped to the lane list.
    const crew = container.querySelector('[aria-label="Crew"]');
    expect(crew?.querySelectorAll(".animate-pulse").length).toBe(0);
  });

  it("orders rollup chips ATTENTION-FIRST, not first-seen", () => {
    // The mockup's caption is explicit: "the one stalled tester is the first thing you
    // see." Only the POSITION diverged — the dot colour was already worst-state-wins.
    // Priority: stalled > waiting > working > idle > done.
    const now = Date.now();
    const old = new Date(now - 120_000).toISOString(); // >45s -> idle
    const recent = new Date(now - 20_000).toISOString(); // <45s -> waiting
    const { container } = renderFeed(
      [
        // `coder` is seen FIRST and is doubled, but both its lanes are stale -> idle…
        mi(1, "coder", "toolu_c1", "a", { created_at: old }),
        mi(2, "coder", "toolu_c2", "b", { created_at: old }),
        // …while `tester` is seen SECOND and is doubled with a recent lane -> waiting,
        // which outranks idle and must therefore sort ahead of coder.
        mi(3, "tester", "toolu_t1", "x", { created_at: old }),
        mi(4, "tester", "toolu_t2", "y", { created_at: recent }),
        // A third role holds the ACTIVE slot so neither doubled role is the live lane —
        // otherwise `tester` would win on `working` and the waiting-vs-idle comparison
        // this test exists for would never be made. (A `waiting_worker` health would
        // flatten every lane to `waiting` and make it a tie, which is how the first
        // draft of this fixture passed for the wrong reason.)
        mi(5, "lead", null, null),
      ],
      { status: "running", health: "ok" },
    );
    const chips = [...(container.querySelectorAll('[aria-label="Crew"] button') ?? [])].map((b) =>
      b.getAttribute("title"),
    );
    // Pin the FULL ordering across three different states, not just the head: it
    // exercises waiting(1) > working(2) > idle(3) in one go. First-seen order would
    // read ["coder …", "tester …", "lead …"] and fails on the first element.
    expect(chips.map((c) => (c ?? "").split(" ")[0])).toEqual(["tester", "lead", "coder"]);
    expect(chips[0]).toMatch(/^tester ×2: waiting/);
    expect(chips[2]).toMatch(/^coder ×2: idle/);
  });

  it("sorts a STALLED role to the very front — the mockup's headline case", () => {
    // The other ordering test covers waiting > working > idle. `stalled` cannot appear
    // in that render: crewStateFor only returns it for the ACTIVE lane when run.health
    // is degraded, so it needs its own fixture — and it is priority 0, ahead of
    // everything. Together the two tests pin the whole ladder.
    const now = Date.now();
    const old = new Date(now - 120_000).toISOString(); // >45s -> idle
    const recent = new Date(now - 20_000).toISOString(); // <45s -> waiting
    const { container } = renderFeed(
      [
        mi(1, "coder", "toolu_c1", "a", { created_at: old }),
        mi(2, "coder", "toolu_c2", "b", { created_at: old }),
        mi(3, "reviewer", "toolu_r1", "r", { created_at: recent }),
        // Doubled `tester`, seen LAST, and its active lane is stalled by run health.
        mi(4, "tester", "toolu_t1", "x", { created_at: old }),
        mi(5, "tester", "toolu_t2", "y", { created_at: recent }),
      ],
      { status: "running", health: "looping" },
    );
    const chips = [...container.querySelectorAll('[aria-label="Crew"] button')].map(
      (b) => b.getAttribute("title") ?? "",
    );
    expect(chips[0]).toMatch(/^tester ×2: stalled/);
    // Seen first, but idle, so it sorts last.
    expect(chips[chips.length - 1]).toMatch(/^coder ×2: idle/);
  });

  it("orders the shipped run-busy demo fixture attention-first too", () => {
    // Against the REAL mock fixture rather than a synthetic one, so the demo everybody
    // looks at is the thing under test. run-busy has a doubled `tester` (one lane
    // active, one recent -> waiting) and a doubled `coder` (both stale -> idle), so
    // waiting must sort ahead of idle and `tester` leads the strip.
    //
    // TIME MUST BE PINNED. data.ts bakes its timestamps at MODULE LOAD via minsAgo(),
    // so they age in real time while the suite runs: the recent tester lane sits 24s
    // back, and once this file is reached more than ~21s after data.ts loads it falls
    // out of the 45s recency window, flips waiting -> idle, and the rollup reads
    // `tester ×2: working` instead. MEASURED as a real flake across repeated runs
    // (1 in 3), and it is a property of the FIXTURE's clock, not of the ordering under
    // test. Pinning to just after the newest frame makes it deterministic without
    // weakening the assertion.
    const newest = Math.max(...mockBusyMessages.map((m) => new Date(m.created_at).getTime()));
    vi.useFakeTimers();
    vi.setSystemTime(newest + 1_000);
    const { container } = renderFeed(mockBusyMessages, { status: "running", health: "ok" });
    const chips = [...container.querySelectorAll('[aria-label="Crew"] button')].map(
      (b) => b.getAttribute("title") ?? "",
    );
    expect(chips.length).toBeGreaterThan(1);
    expect(chips[0]).toMatch(/^tester ×2: waiting/);
    // …and `coder ×2`, seen earlier in the stream, is pushed behind it.
    const coderAt = chips.findIndex((c) => c.startsWith("coder"));
    expect(coderAt).toBeGreaterThan(0);
  });

  it("keeps the lane label SHRINKABLE, the single cause of the narrow-viewport overflow", () => {
    // jsdom does no layout, so this CANNOT prove the page stops scrolling — that was
    // measured in real Chrome (390px: scrollWidth 432 -> 390; 560px on the busy run:
    // 579 -> 560; 640/900/1440 unchanged). What it CAN pin is the structural cause, so
    // the fix is not silently undone: the label was `shrink-0`, and at up to 48 mono
    // characters (~300px) it alone overflowed a 390px viewport because it could not
    // yield while everything around it was also fixed.
    const r = renderFeed(
      [mi(1, "coder", "toolu_A", "a reasonably long task label for the lane header")],
      { status: "running", health: "ok" },
    );
    const header = r.getByRole("button", { name: /coder · a reasonably/ }).parentElement;
    const label = header?.querySelector(".font-mono");
    expect(label).not.toBeNull();
    expect(label?.className).not.toContain("shrink-0");
    expect(label?.className).toContain("truncate");
    expect(label?.className).toContain("min-w-0");
  });

  it("makes the one-liner yield BEFORE the label — identity outranks detail", () => {
    // Shrinkable was not enough. With the label and the one-liner both at the default
    // flex-shrink:1 they yielded at the same rate and the label lost: MEASURED in
    // Chrome at 390px it rendered 11px of an 86px `· web gate UX` — zero characters —
    // so two same-role lanes stopped being tellable apart, which is the one thing this
    // PRD exists to deliver. The label is the lane's IDENTITY; the one-liner is detail
    // about what it is doing right now, so detail yields first.
    //
    // jsdom does no layout, so this pins the PRIORITY RELATIONSHIP rather than the
    // widths: the one-liner carries an explicit larger shrink and the label does not.
    // Post-fix widths at 390px were 46-80px per label with zero starved; full labels
    // return by 768-900px.
    const r = renderFeed(
      [
        mi(1, "coder", "toolu_A", "web gate UX", {
          kind: "tool_use",
          payload: { id: "u1", name: "Bash", input: { command: "npm run build" } },
        }),
        mi(2, "reviewer", "toolu_R", "audit", {
          kind: "tool_use",
          payload: { id: "u2", name: "Read", input: { file_path: "/x" } },
        }),
      ],
      { status: "running", health: "ok" },
    );
    const header = r.getByRole("button", { name: /coder · web gate UX/ }).parentElement;
    const label = header?.querySelector(".font-mono");
    const oneLiner = header?.querySelector("span.truncate.text-xs.text-muted");
    expect(label).not.toBeNull();
    expect(oneLiner).not.toBeNull();
    // The one-liner shrinks faster; the label carries no explicit shrink override.
    expect(oneLiner?.className).toContain("shrink-[20]");
    expect(label?.className).not.toContain("shrink-[");
  });

  it("keeps the Timeline jump strip, which groups by ROLE and never mentions instances", () => {
    selectTimelineView();
    const { container, getByRole } = renderFeed(twoParallelCoders(), {
      status: "running",
      health: "ok",
    });
    expect(container.querySelector('[aria-label="Crew"]')).not.toBeNull();
    // Timeline's chip is per-role with no instance count — the pre-#99 shape.
    expect(getByRole("button", { name: /^Jump to coder activity \((working|waiting|idle)\)$/ })).toBeTruthy();
  });
});

describe("ActivityFeed lane label is untrusted-ish text (PRD #99 Decision 7)", () => {
  // The label is model-authored prose. It renders PLAIN — never through <Markdown> —
  // and the assertions below deliberately carry BOTH an HTML and a markdown vector: a
  // markdown renderer escapes the raw <img> while still parsing **bold** and the link,
  // so an angle-bracket-only check would pass against the very sink Decision 7 exists
  // to forbid. The `strong` and `a` assertions are the load-bearing ones.
  //
  // The payload is 43 UTF-16 code units, under the 48-code-unit layout clamp (LABEL_MAX
  // is `s.length`-based, NOT runes — see the note at its declaration; identical here
  // because this payload is pure ASCII). All three vectors therefore reach the DOM
  // intact. The lead's longer draft clamped mid-link, which would have made the `a`
  // assertion vacuous against the very sink it targets — MEASURED, hence the shortening.
  const HOSTILE = '<img src=x onerror=alert(1)> **b** [l](j:1)';

  // Rendered through the REAL By-agent view, not the block in isolation: isolation can
  // miss the actual sink. Scoped to the lane HEADER because the collapsed body is still
  // in the DOM and message text DOES render through <Markdown> (RunEvent.tsx:741), which
  // would otherwise supply a false-positive <strong>.
  function hostileHeader(): HTMLElement {
    const r = renderFeed(
      [
        mi(1, "coder", "toolu_A", HOSTILE, { payload: { text: "plain body" } }),
        mi(2, "reviewer", "toolu_R", "safe", { payload: { text: "plain body" } }),
      ],
      { status: "running", health: "ok" },
    );
    const header = r
      .getByRole("button", { name: new RegExp("coder · " + HOSTILE.replace(/[.*+?^${}()|[\]\\]/g, "\\$&") + " activity$") })
      .parentElement;
    if (!header) throw new Error("lane header not found");
    return header;
  }

  it("renders the label plain: no img, no strong, no anchor", () => {
    const header = hostileHeader();
    expect(header.querySelector("img")).toBeNull();
    expect(header.querySelector("strong")).toBeNull();
    expect(header.querySelector("a")).toBeNull();
  });

  it("keeps the raw markup as INERT TEXT", () => {
    const header = hostileHeader();
    expect(header.textContent).toContain("<img src=x");
    expect(header.textContent).toContain("**b**");
    expect(header.textContent).toContain("[l](j:1)");
  });

  it("puts the CLAMPED label — not the raw one — in the title and aria-label", () => {
    // A 65-code-unit label with a distinctive tail. The layout clamp (48 UTF-16 code
    // units) must apply to the accessible name and the tooltip too, or the a11y surface
    // leaks the unclamped model text that the visible one refuses to show.
    const LONG = "lane grouping and the conditional role rollup for PRD ninety-nine";
    const { container, getByRole } = renderFeed(
      [mi(1, "coder", "toolu_A", LONG), mi(2, "reviewer", "toolu_R", "safe")],
      { status: "running", health: "ok" },
    );
    const aria = getByRole("button", { name: /coder · lane grouping/ }).getAttribute("aria-label") ?? "";
    // The tail check comes FIRST deliberately: vitest truncates a long string in its
    // own failure output with an ellipsis, so a failing `toContain("…")` prints a
    // message that appears to contradict itself. The tail assertion fails legibly.
    expect(aria).not.toContain("ninety-nine");
    expect(aria).toContain("…");

    const dot = container.querySelector('[title^="coder · lane grouping"]');
    expect(dot).not.toBeNull();
    expect(dot?.getAttribute("title")).toContain("…");
    expect(dot?.getAttribute("title")).not.toContain("ninety-nine");

    // The visible label and the accessible name must agree — a disagreement between
    // them is the signal, so assert both carry the SAME clamped string.
    //
    // Scoped to the coder lane's own header rather than `querySelector(".font-mono")`:
    // that takes the FIRST match in the document and silently depends on the coder lane
    // sorting before the reviewer lane, so a lane-ordering change would make it assert
    // against the wrong element instead of failing.
    const header = getByRole("button", { name: /coder · lane grouping/ }).parentElement;
    const visible = header?.querySelector(".font-mono")?.textContent ?? "";
    expect(visible.endsWith("…")).toBe(true);
    expect(aria).toContain(visible);
  });
});

// PRD #35. The park is the event this feed most needs to narrate: the run goes quiet
// for hours and, without a line, the only signal is that nothing is happening.
describe("ActivityFeed — usage-limit park (PRD #35)", () => {
  const region = () => document.querySelector('[aria-live="polite"]') as HTMLElement;

  it("announces a park to the live region", () => {
    // Before this, `limit_wait` was not in the meaningful set, so a screen-reader user
    // got silence at the exact moment a sighted user got a warn-toned row.
    renderFeed(
      [m(1, "status", { event: "init", model: "claude-opus-4-8" }, "lead"), m(2, "limit_wait", { rate_limit_type: "five_hour" }, "worker")],
      { status: "limit_wait" },
    );
    expect(region().textContent).toContain("paused on an Anthropic usage limit");
  });

  it("announces a limit death distinctly from a park", () => {
    // Rendered NON-terminal on purpose, and this is the real sequence rather than a
    // convenience: the worker emits the feed line, the message is persisted and
    // broadcast, and only then does the state report land. Rendering this at
    // `failed` would assert nothing about the limit at all — the region's terminal
    // arm writes "Run finished" last and wins, which is existing behaviour and
    // correct, but it is not what this case is about.
    renderFeed([m(1, "limit_hit", { rate_limit_type: "five_hour" }, "worker")], { status: "running" });
    expect(region().textContent).toContain("hit an Anthropic usage limit");
    expect(region().textContent).not.toContain("paused");
  });

  it("announces a provider gateway limit death with provider wording, not an Anthropic usage limit", () => {
    renderFeed([m(1, "limit_hit", { rate_limit_type: "provider_gateway_limit" }, "worker")], { status: "running" });
    expect(region().textContent).toContain("hit a provider gateway rate limit");
    expect(region().textContent).not.toContain("Anthropic");
    expect(region().textContent).not.toContain("usage limit");
  });

  it("🔴 announces FIXED text — the payload is worker-authored and this is read aloud", () => {
    // The announcement is heard out of context, so it interpolates nothing. Also note
    // it does not announce the reset time: the region fires once, at the park, while
    // the run view's countdown is the surface that stays true as the clock moves.
    const hostile = "<img src=x onerror=alert(1)> five_hour";
    renderFeed([m(1, "limit_wait", { rate_limit_type: hostile, resets_at: "whenever" }, "worker")], {
      status: "limit_wait",
    });
    const text = region().textContent ?? "";
    expect(text).toBe("Run paused on an Anthropic usage limit");
    expect(text).not.toContain("onerror");
  });

  it("renders the park row in the pane, not as an 'unrenderable' line", () => {
    const { container } = renderFeed(
      [m(1, "limit_wait", { rate_limit_type: "five_hour", attempt: 2 }, "worker")],
      { status: "limit_wait" },
    );
    expect(container.textContent).toContain("Anthropic usage limit reached");
    expect(container.textContent).not.toContain("unrenderable");
  });
});

// PRD #634: a scope-cap finalization (steer_ack) is a quiet, consequential transition —
// the peer of a usage-limit park — so it must reach the polite live region.
describe("ActivityFeed — scope-cap steer_ack (PRD #634)", () => {
  const region = () => document.querySelector('[aria-live="polite"]') as HTMLElement;

  it("announces a steer_ack to the live region with FIXED text (payload is worker-authored)", () => {
    // Before this, `steer_ack` was not in the meaningful set, so a screen-reader user got
    // silence at the exact moment the run capped at the operator's ceiling. The phrase is
    // fixed and interpolates nothing from the worker-authored payload — it is read aloud
    // out of context, matching the limit_* treatment.
    const hostile = "<img src=x onerror=alert(1)> scope capped 2/4";
    renderFeed(
      [
        m(1, "status", { event: "init", model: "claude-opus-4-8" }, "lead"),
        m(2, "steer_ack", { text: hostile, directive: "scope", ceiling: 2, completed: 2 }, "worker"),
      ],
      { status: "running" },
    );
    const text = region().textContent ?? "";
    expect(text).toBe("Run finalized at the operator scope ceiling");
    expect(text).not.toContain("onerror");
  });
});

// Issue #4201: a token switch whose outcome could not be established parks the run as a
// plain owner pause. That park must reach the polite live region, with fixed text.
describe("ActivityFeed — unconfirmed token switch (issue #4201)", () => {
  const region = () => document.querySelector('[aria-live="polite"]') as HTMLElement;

  it("announces credential_switch_uncertain with FIXED text", () => {
    renderFeed(
      [
        m(1, "status", { event: "init", model: "claude-opus-4-8" }, "lead"),
        m(2, "credential_switch", { label: "console-key", select_reason: "override_pinned", secret_id: "s", ordinal: 1 }, "worker"),
        m(3, "credential_switch_uncertain", { text: "<img src=x onerror=alert(1)>" }, "worker"),
      ],
      { status: "paused" },
    );
    const text = region().textContent ?? "";
    expect(text).toBe("Run paused: the token switch could not be confirmed");
    expect(document.body.textContent).toContain("Switched in place to “console-key” (pinned by override)");
    expect(document.body.textContent).toContain("Could not confirm the token switch. The run is paused until you resume it.");
    expect(document.body.textContent).not.toContain("unrenderable");
    expect(document.body.textContent).not.toContain("onerror");
  });
});

// ── Lead context-window meter (PRD #516) ──────────────────────────────────────
// A lead assistant frame that co-carries `payload.context` (window FILL) alongside
// `payload.usage`, exactly as the agent attaches it. `agent_instance` stays null so the
// lane keys to LEAD (the lead lane); a subagent frame passes a distinct instance/agent.
type Ctx = { used: number; window: number; pct: number };
function leadCtx(seq: number, ctx: Ctx): RunMessage {
  return {
    seq,
    kind: "text",
    agent: "lead",
    agent_instance: null,
    agent_label: null,
    payload: { text: "working", usage: { input_tokens: 100, output_tokens: 10 }, context: ctx },
    created_at: "2026-07-04T00:00:00.000Z",
  };
}
// A distinct subagent instance (its own lane), to force the role rollup (a doubled role
// makes showRollup true) and to prove no subagent lane/chip ever carries a meter.
function workerInst(seq: number, id: string): RunMessage {
  return {
    seq,
    kind: "text",
    agent: "worker",
    agent_instance: id,
    agent_label: null,
    payload: { text: "implementing" },
    created_at: "2026-07-04T00:00:00.000Z",
  };
}

describe("ActivityFeed lead context-window meter", () => {
  it("renders no meter when no lead frame carries a context", () => {
    const { queryByTestId } = renderFeed(leadWorkerLead());
    expect(queryByTestId("lead-context-meter")).toBeNull();
    expect(queryByTestId("lead-context-micrometer")).toBeNull();
  });

  it("renders no meter when the parent passes leadContext={null} (sentinel suppresses the fallback derive)", () => {
    // issue #553: a null prop means "the parent already derived; there is no reading" —
    // the component MUST honor it and NOT fall back to deriving from `messages`, even
    // though these messages DO carry a derivable lead context frame.
    const { queryByTestId } = render(
      <ActivityFeed
        messages={[leadCtx(1, { used: 156_000, window: 200_000, pct: 78 })]}
        run={runFixture({ status: "running", health: "ok" })}
        runningLive
        connected
        terminal={false}
        leadContext={null}
      />,
    );
    expect(queryByTestId("lead-context-meter")).toBeNull();
    expect(queryByTestId("lead-context-micrometer")).toBeNull();
  });

  it("renders the lane meter on the LEAD lane with the true label", () => {
    const { getAllByTestId, container } = renderFeed([
      leadCtx(1, { used: 156_000, window: 200_000, pct: 78 }),
    ]);
    const meters = getAllByTestId("lead-context-meter");
    expect(meters).toHaveLength(1);
    // The accessible label carries the true percentage and the token detail.
    expect(meters[0].getAttribute("aria-label")).toBe(
      "lead context 78% — 156.0k/200.0k tokens",
    );
    expect(container.textContent).toContain("78%");
  });

  it("draws the meter on the LEAD lane ONLY — never on a subagent lane, chip, or lead", () => {
    // Lead lane carries context; two worker instances make a subagent lane AND double the
    // worker role so the crew rollup (and thus the lead chip) renders.
    const { getAllByTestId, queryAllByTestId } = renderFeed([
      leadCtx(1, { used: 156_000, window: 200_000, pct: 78 }),
      workerInst(2, "w-1"),
      workerInst(3, "w-2"),
    ]);
    // Exactly one lane meter (the lead lane), never one per subagent lane.
    expect(getAllByTestId("lead-context-meter")).toHaveLength(1);
    // Exactly one crew micro-meter (the lead chip), never on a worker chip.
    expect(getAllByTestId("lead-context-micrometer")).toHaveLength(1);
    // Sanity: the worker crew chip exists (rollup is showing) but carries no meter.
    expect(queryAllByTestId("lead-context-meter")).toHaveLength(1);
  });

  it("ignores a context attached only to a subagent frame (lead-only guard)", () => {
    // The subagent frame carries a synthetic context; deriveRunUsage drops it, so nothing
    // renders a meter — the real defense of lead-only scope, not just placement.
    const subWithCtx: RunMessage = {
      ...workerInst(1, "w-1"),
      payload: {
        text: "implementing",
        usage: { input_tokens: 500, output_tokens: 50 },
        context: { used: 190_000, window: 200_000, pct: 95 },
      },
    };
    const { queryByTestId } = renderFeed([subWithCtx, workerInst(2, "w-2")]);
    expect(queryByTestId("lead-context-meter")).toBeNull();
    expect(queryByTestId("lead-context-micrometer")).toBeNull();
  });

  it("ramps cool → molten → near across the three thresholds", () => {
    const cases: [number, string][] = [
      [40, "cool"],
      [69, "cool"],
      [70, "molten"],
      [94, "molten"],
      [95, "near"],
      [100, "near"],
      [110, "near"],
    ];
    for (const [pct, expected] of cases) {
      const { getAllByTestId, unmount } = renderFeed([
        leadCtx(1, { used: Math.round(2_000 * pct), window: 200_000, pct }),
      ]);
      const meter = getAllByTestId("lead-context-meter")[0];
      expect(meter.getAttribute("data-context-state"), `pct=${pct}`).toBe(expected);
      unmount();
    }
  });

  it("clamps the bar width to 100% while the label keeps the true over-100 number", () => {
    const { getAllByTestId, container } = renderFeed([
      leadCtx(1, { used: 220_000, window: 200_000, pct: 110 }),
    ]);
    const meter = getAllByTestId("lead-context-meter")[0];
    const fill = getAllByTestId("lead-context-meter-fill")[0] as HTMLElement;
    // Bar width clamps…
    expect(fill.style.width).toBe("100%");
    expect(meter.getAttribute("aria-valuenow")).toBe("100");
    // …while the label/aria still shows the TRUE unclamped number.
    expect(meter.getAttribute("aria-valuetext")).toBe("110%");
    expect(container.textContent).toContain("110%");
    // Over-100 is near-compaction (danger), the fill saturating the channel.
    expect(meter.getAttribute("data-context-state")).toBe("near");
  });
});

describe("M1 null-agent plan cross-check narration", () => {
  it.each(["timeline", "by_agent"])("renders and announces in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const message = { ...m(5, "cross_check", { stage: "plan", verdict: "failed", reason_class: "interrupted", findings: null }), agent: null };
    const r = render(<MemoryRouter><ActivityFeed run={runFixture()} messages={[message]} connected runningLive={false} terminal={false} /></MemoryRouter>);
    expect(r.container.querySelector('[aria-live="polite"]')?.textContent).toContain("Plan cross-check of checked candidate: Interrupted");
    expect(r.container.textContent).toContain("Plan cross-check of checked candidate: Interrupted");
    const buttons = Array.from(r.container.querySelectorAll("button"));
    const lane = buttons.find((b) => b.getAttribute("aria-controls")?.startsWith("agent-body"));
    if (lane?.getAttribute("aria-expanded") === "false") fireEvent.click(lane);
    expect(r.getByRole("region", { name: "Plan cross-check event" })).toBeTruthy();
  });
});

it("M1 historical cross-check announces earlier candidate evidence independently of the current gate", () => {
  const checker = "11111111-1111-4111-8111-111111111111";
  const message = { ...m(6, "cross_check", { stage: "plan", verdict: "approve", reason_class: "approve", checker_run_id: checker }), agent: null };
  const r = render(<MemoryRouter><ActivityFeed run={runFixture({
    plan_cross_check_gate_reason: "model_error",
    plan_cross_check_summary: { round: 1, verdict: "approve", reason_class: "approve", findings: null,
      checker_run_id: checker, checker_model: null, checker_effort: null, checker_model_source: null, checker_effort_source: null, usage: null, historical: true },
  })} messages={[message]} connected runningLive={false} terminal={false} /></MemoryRouter>);
  expect(r.container.querySelector('[aria-live="polite"]')?.textContent).toBe("Plan cross-check of earlier-plan candidate: Passed");
});

describe("usage-limit provider regression #2360", () => {
  it.each(["agent", "timeline"])("threads run context through %s rows and announcements", (view) => {
    window.localStorage.setItem("uzi.activity.view", JSON.stringify(view));
    const { container } = renderFeed([m(1, "limit_wait", { harness: "claude", rate_limit_type: "seven_day" }, "worker")], { status: "limit_wait", harness: "codex" });
    expect(document.querySelector('[aria-live="polite"]')?.textContent).toBe("Run paused on a Codex usage limit");
    expect(container.textContent).toContain("Codex usage limit reached — paused until it resets");
    expect(container.textContent).toContain("7-day window");
    expect(container.textContent).not.toContain("Anthropic usage limit");
  });
  it("uses neutral copy for unknown full-run context", () => {
    const { container } = renderFeed([m(1, "limit_hit", { provider: "payload-provider" }, "worker")], { harness: "unrecognized-provider" as Run["harness"] });
    expect(document.querySelector('[aria-live="polite"]')?.textContent).toBe("Run hit a usage limit");
    expect(container.textContent).toContain("Usage limit reached — the run failed here");
    expect(container.textContent).not.toContain("unrecognized-provider");
    expect(container.textContent).not.toContain("payload-provider");
  });
});

describe("m2 accounting presentation isolation", () => {
  const accounting = (seq: number, agent = "lead", instance: string | null = null) => ({
    ...m(seq, "status", { event: "codex_response_usage", usage_response_id: "11111111-1111-4111-8111-111111111111",
      usage: { input_tokens: 7, cache_read_input_tokens: 3, cache_creation_input_tokens: 0, output_tokens: 2 }, model: "gpt" },
      agent, "2026-07-04T00:10:00.000Z"),
    agent_instance: instance,
  });
  it.each(["agent", "timeline"])("isolates counts, summaries, recency, active speaker and announcements in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const original = [m(1, "text", { text: "lead summary" }), m(2, "text", { text: "worker summary" }, "worker")];
    const r = renderFeed(original);
    const before = r.container.textContent;
    const announcement = r.container.querySelector('[aria-live="polite"]')?.textContent;
    r.rerender(<ActivityFeed messages={[...original, accounting(3), accounting(4, "accountant", "child"), accounting(5, "worker")]}
      run={runFixture()} runningLive terminal={false} connected />);
    expect(r.container.textContent).toBe(before);
    expect(r.container.querySelector('[aria-live="polite"]')?.textContent).toBe(announcement);
    expect(r.getByTitle("worker: working")).toBeTruthy();
    expect(r.getByText("2 messages")).toBeTruthy();
    expect(r.queryByText("accountant")).toBeNull();
  });
  it.each(["agent", "timeline"])("filters before cap and keeps real opener in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const r = renderFeed([m(1, "text", { text: "real opener" }), ...Array.from({ length: 1001 }, (_, i) => accounting(i + 2, "accountant", "child"))]);
    expect(r.getAllByText("real opener").length).toBeGreaterThan(0);
    expect(r.getByText("1 messages")).toBeTruthy();
    expect(r.queryByRole("button", { name: /earlier messages/ })).toBeNull();
  });
  it.each(["agent", "timeline"])("creates no empty accounting group in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const r = renderFeed([accounting(1), accounting(2, "accountant", "child")], { status: "completed" });
    expect(r.getByText("0 messages")).toBeTruthy();
    expect(r.getByText("No messages were recorded for this run.")).toBeTruthy();
    expect(r.queryByText("accountant")).toBeNull();
  });
});

describe("progress_note exclusion (PRD #2603)", () => {
  it.each(["agent", "timeline"])("shows no row or count for a progress_note in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const messages = [m(1, "text", { text: "real one" }), m(2, "progress_note", { text: "ghost note", milestone_id: "m1" })];
    const r = renderFeed(messages, { status: "completed" });
    expect(r.getAllByText("real one").length).toBeGreaterThan(0);
    expect(r.queryByText("ghost note")).toBeNull();
    expect(r.queryByText(/unrenderable/i)).toBeNull();
  });
});

describe("summary_usage exclusion (issue #2686)", () => {
  it.each(["agent", "timeline"])("shows no row or count for a summary_usage in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const messages = [m(1, "text", { text: "real one" }), m(2, "summary_usage", { pass: "plan", model_usage: {} })];
    const r = renderFeed(messages, { status: "completed" });
    expect(r.getAllByText("real one").length).toBeGreaterThan(0);
    expect(r.queryByText(/unrenderable/i)).toBeNull();
    // The feed filter, not only RunEventRow, must drop it: it is not counted as a message.
    expect(r.getByText("1 messages")).toBeTruthy();
  });
});

describe("codex_usage_checkpoint exclusion", () => {
  it.each(["agent", "timeline"])("shows no row or count for a usage checkpoint in %s", (view) => {
    if (view === "timeline") selectTimelineView();
    const messages = [m(1, "text", { text: "real one" }), m(2, "status", { event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: {} }, "cross-checker")];
    const r = renderFeed(messages, { status: "completed" });
    expect(r.getAllByText("real one").length).toBeGreaterThan(0);
    expect(r.queryByText(/unrenderable/i)).toBeNull();
    expect(r.getByText("1 messages")).toBeTruthy();
  });
});

describe("m2 cap accounting exclusion", () => {
  it.each(["agent", "timeline"])("computes the real cap and hidden count in %s without mutating replay source", (view) => {
    if (view === "timeline") selectTimelineView();
    const messages = Array.from({ length: 1001 }, (_, i) => m(i + 1, "text", { text: `real ${i}` }));
    messages.push(m(1002, "status", { event: "codex_response_usage" }, "ghost"));
    const source = JSON.stringify(messages);
    const r = renderFeed(messages, { status: "completed" });
    expect(r.getByText("1001 messages")).toBeTruthy();
    expect(r.getByRole("button", { name: /Show 501 earlier messages/ })).toBeTruthy();
    expect(r.getAllByText("real 1000").length).toBeGreaterThan(0);
    expect(r.queryByText("real 500")).toBeNull();
    fireEvent.click(r.getByRole("button", { name: /Show 501 earlier messages/ }));
    expect(r.getAllByText("real 0").length).toBeGreaterThan(0);
    expect(r.queryByText("ghost")).toBeNull();
    expect(JSON.stringify(messages)).toBe(source);
  });
});


it("active crew waits calmly for positive account cooldown and does not infer it from advice on a wall warning", () => {
  const fields = { account_cooldown_class: "overload" as const, account_cooldown_eligible_at: new Date(Date.now() + 60_037).toISOString() };
  const first = renderFeed([m(1, "text", { text: "last output" }, "lead")], { health: "waiting_account_cooldown", ...fields });
  expect(first.getByTitle("lead: waiting")).toBeTruthy();
  expect(first.queryByTitle("lead: working")).toBeNull();
  first.unmount();
  const fault = renderFeed([m(1, "text", { text: "last output" }, "lead")], { health: "slow", ...fields });
  expect(fault.getByTitle("lead: working")).toBeTruthy();
});
