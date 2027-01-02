// @vitest-environment jsdom
import { afterEach, describe, it, expect } from "vitest";
import { cleanup, fireEvent, render } from "@testing-library/react";
import type { RunMessage } from "../lib/api";
import {
  CommandBlock,
  RunEventRow,
  buildToolIndex,
  classifyResultState,
  describeError,
  describeStatus,
  formatDuration,
  highlightShell,
  resultToText,
  toolSummary,
  truncate,
} from "./RunEvent";

afterEach(cleanup);

function msg(partial: Partial<RunMessage> & { kind: string; seq: number }): RunMessage {
  return { agent: "lead", agent_instance: null, agent_label: null, payload: {}, created_at: "2026-07-04T00:00:00.000Z", ...partial };
}

describe("draft capture status card", () => {
  const capture = (over: Record<string, unknown> = {}) => msg({
    seq: 1, kind: "status", payload: {
      event: "draft_plan_capture", version: 1,
      label: "draft, unapproved, possibly incomplete",
      plan_md: "# Draft heading\n\n- first step\n- second step", truncated: false, ...over,
    },
  });

  it("renders Markdown with the literal advisory label and no approval controls", () => {
    const r = render(<RunEventRow msg={capture()} live={false} />);
    expect(r.getByTestId("draft-plan-capture")).toBeTruthy();
    expect(r.getByText("draft, unapproved, possibly incomplete")).toBeTruthy();
    expect(r.getByRole("heading", { name: "Draft heading" })).toBeTruthy();
    expect(r.getAllByRole("listitem").map((el) => el.textContent)).toEqual(["first step", "second step"]);
    expect(r.queryAllByRole("button")).toHaveLength(0);
    expect(r.queryByText(/truncated at/)).toBeNull();
  });

  it("shows the truncation notice without interpreting hostile HTML, bidi or controls", () => {
    const hostile = "# Safe\u202e\u0007 heading\n\n<script>alert(1)</script>\n\n<img src=x onerror=alert(1)>\n\n[bad](javascript:alert(1))";
    const r = render(<RunEventRow msg={capture({ plan_md: hostile, truncated: true })} live={false} />);
    const card = r.getByTestId("draft-plan-capture");
    expect(r.getByRole("heading", { name: "Safe heading" })).toBeTruthy();
    expect(r.getByText("Draft capture truncated at 32 KiB after redaction.")).toBeTruthy();
    expect(card.textContent).toContain("<script>alert(1)</script>");
    expect(card.querySelector("script, img, [onerror]")).toBeNull();
    expect(card.textContent).not.toContain("\u202e");
    expect(card.textContent).not.toContain("\u0007");
    for (const el of Array.from(card.querySelectorAll("*"))) {
      for (const attr of ["href", "src", "title", "aria-label", "style"]) {
        const value = el.getAttribute(attr) ?? "";
        expect(value).not.toMatch(/javascript:|alert\(1\)/);
        expect(value).not.toContain("\u202e");
        expect(value).not.toContain("\u0007");
      }
    }
  });

  it("strips entity-encoded bidi from the draft Markdown heading and link title", () => {
    const r = render(<RunEventRow msg={capture({
      plan_md: '# Report &#x202e;denied&#x202c;\n\n[details](https://example.com "review &#8238;denied&#8236;")',
    })} live={false} />);
    const card = r.getByTestId("draft-plan-capture");
    expect(r.getByRole("heading", { name: "Report denied" })).toBeTruthy();
    expect(card.querySelector("a")?.getAttribute("title")).toBe("review denied");
    expect(card.textContent).not.toMatch(/[\p{Cf}]/u);
  });

  it("does not treat a subagent capture as the lead's draft", () => {
    const r = render(<RunEventRow msg={{ ...capture(), agent: "coder", agent_instance: "child" }} live={false} />);
    expect(r.queryByTestId("draft-plan-capture")).toBeNull();
    expect(r.getByText("status: draft_plan_capture")).toBeTruthy();
  });

  it.each([
    { version: 2 }, { plan_md: 42 }, { truncated: "false" },
    { label: "approved" }, { event: "other" },
  ])("uses the ordinary status fallback for invalid payload %j", (over) => {
    const message = capture(over);
    const r = render(<RunEventRow msg={message} live={false} />);
    expect(r.queryByTestId("draft-plan-capture")).toBeNull();
    expect(r.container.textContent).toContain(describeStatus(message.payload));
  });
});

describe("toolSummary", () => {
  it("keeps the full multi-line command for Bash (no first-line truncation)", () => {
    // PRD #38 Decision 1: the full command is the source of truth; truncation is
    // a display concern handled by CommandBlock, never a lossy transform here.
    const cmd = "cat <<'EOF'\nline one\nline two && echo done\nEOF";
    expect(toolSummary("Bash", { command: cmd })).toBe(cmd);
  });

  it("summarizes known tools by their salient argument", () => {
    expect(toolSummary("Bash", { command: "ls -la\nsecond line" })).toBe("ls -la\nsecond line");
    expect(toolSummary("Read", { file_path: "/a/b.ts" })).toBe("/a/b.ts");
    expect(toolSummary("Edit", { file_path: "/a/b.ts", old_string: "x" })).toBe("/a/b.ts");
    expect(toolSummary("Grep", { pattern: "foo", path: "src" })).toBe("foo in src");
    expect(toolSummary("Glob", { pattern: "**/*.ts" })).toBe("**/*.ts");
    expect(toolSummary("WebFetch", { url: "https://x" })).toBe("https://x");
  });

  it("surfaces the subagent_type for Task spawns", () => {
    expect(toolSummary("Task", { subagent_type: "reviewer", description: "check the diff" })).toBe(
      "reviewer: check the diff",
    );
    expect(toolSummary("Task", { subagent_type: "coder" })).toBe("coder");
  });

  it("degrades an unknown tool to compact key: value pairs (no whole-frame JSON)", () => {
    expect(toolSummary("Frobnicate", { a: 1, b: "x", c: true })).toBe("a: 1, b: x, c: true");
    expect(toolSummary("Nested", { opts: { deep: 1 } })).toBe('opts: {"deep":1}');
  });
});

describe("resultToText", () => {
  it("passes a string through", () => {
    expect(resultToText("ok")).toEqual({ text: "ok", hadNonText: false });
  });
  it("walks a block array, joining text and flagging non-text blocks", () => {
    expect(
      resultToText([
        { type: "text", text: "first" },
        { type: "image", source: {} },
        { type: "text", text: "second" },
      ]),
    ).toEqual({ text: "first\nsecond", hadNonText: true });
  });
  it("returns empty for an unrecognized content shape", () => {
    expect(resultToText(undefined)).toEqual({ text: "", hadNonText: false });
  });
});

describe("formatDuration", () => {
  it("renders sub-minute spans in seconds and longer spans as m ss", () => {
    expect(formatDuration(800)).toBe("0.8s");
    expect(formatDuration(12400)).toBe("12.4s");
    expect(formatDuration(65000)).toBe("1m 05s");
    expect(formatDuration(-5)).toBe("0.0s");
  });
  it("rolls over to hours and never renders a 60-second field", () => {
    expect(formatDuration(90 * 60 * 1000)).toBe("1h 30m 00s");
    expect(formatDuration(120 * 60 * 1000)).toBe("2h 00m 00s");
    expect(formatDuration(60 * 60 * 1000)).toBe("1h 00m 00s");
    expect(formatDuration(59 * 60 * 1000 + 30 * 1000)).toBe("59m 30s");
    expect(formatDuration(119600)).toBe("2m 00s");
  });
});

describe("truncate", () => {
  it("keeps short strings and ellipsizes long ones", () => {
    expect(truncate("short", 10)).toBe("short");
    expect(truncate("abcdefghij", 5)).toBe("abcd…");
  });
});

describe("summary skipped note (#3248)", () => {
  const text = "Intent summary skipped: the run owner's vault is locked. The run continues.";
  const payload = { text, event: "summary_skipped", pass: "intent", reason: "vault_locked" };

  it("describeStatus shows the fixed worker text", () => {
    expect(describeStatus(payload)).toBe(text);
  });
  it("the status row renders the fixed text", () => {
    const r = render(<RunEventRow msg={msg({ seq: 3, kind: "status", agent: "worker", payload })} live={false} />);
    expect(r.container.textContent).toContain(text);
  });
});

it("renders the exhausted REVISE outcome in the status feed", () => {
  const text = "Plan cross-check: the automatic plan revisions ran out and the checker did not approve the plan. The run proceeded with the last checked plan without approval.";
  const payload = { outcome: "proceeded_on_exhausted", round: 5, candidate_digest: "a".repeat(64), claim_generation: 2, text };
  const out = render(<RunEventRow msg={msg({ seq: 3, kind: "status", agent: null, payload })} live={false} />);
  expect(out.getByText(text)).toBeTruthy();
});

describe("describeStatus", () => {
  it("renders worker progress text as-is", () => {
    expect(describeStatus({ text: "worktree ready on agent/issue-7" })).toBe(
      "worktree ready on agent/issue-7",
    );
  });
  it("shows the validated activity line, not worker text, for an activity payload", () => {
    expect(
      describeStatus({ event: "check_activity", op: "read", outcome: "ok", path: "a.go", text: "worker says hi" }),
    ).toBe("read a.go · ok");
    expect(describeStatus({ event: "check_activity", op: "bogus", text: "worker says hi" })).toBe(
      "status: check_activity",
    );
    expect(describeStatus({ event: "init", text: "still worker text" })).toBe("still worker text");
  });
  it("renders the SDK init frame", () => {
    expect(describeStatus({ event: "init", model: "claude-fable-5" })).toBe(
      "agent started (claude-fable-5)",
    );
  });
  it("renders a success result from duration + turns (cost moved to the per-phase finish line, PRD #40)", () => {
    expect(
      describeStatus({
        event: "result",
        subtype: "success",
        duration_ms: 12400,
        num_turns: 3,
        // total_cost_usd is cumulative-across-resume (verdict b), so it is no longer
        // shown here — the per-phase delta cost rides the finish line's FinishTokens.
        total_cost_usd: 0.0731,
      }),
    ).toBe("agent finished (12.4s, 3 turns)");
  });
  it("discriminates a non-success result by subtype (not event)", () => {
    expect(describeStatus({ event: "result", subtype: "error_max_turns" })).toBe(
      "status: result/error_max_turns",
    );
  });

  // PRD #108 M3: the worker replaces a permanently-rejected message with a
  // tombstone under the SAME seq, because runStream.ts renders nothing past a seq
  // gap — a true drop would freeze the live run view for the rest of the run. That
  // only helps if the tombstone is VISIBLE, so this asserts the render rather than
  // the shape: a tombstone nobody sees is a silent hole by another mechanism.
  //
  // The payload is copied from what `tombstone()` in agent/src/batcher.ts actually
  // mints (kind "status", `text` first, original kind + bytes as data).
  it("renders a PRD #108 message tombstone visibly, verbatim and in the DOM", () => {
    const payload = {
      text: "message dropped: payload rejected by the api (kind tool_result, 25418 bytes)",
      event: "message_dropped",
      reason: "payload rejected by the api",
      kind: "tool_result",
      bytes: 25418,
    };
    expect(describeStatus(payload)).toBe(
      "message dropped: payload rejected by the api (kind tool_result, 25418 bytes)",
    );
    // And it survives all the way to the screen, not just out of the pure helper.
    const { container } = render(
      <RunEventRow msg={msg({ seq: 273, kind: "status", payload })} live={false} />,
    );
    expect(container.textContent).toContain("message dropped: payload rejected by the api");
    // The size marker (a 413 at size 1, or the emit-time cap) takes the same path.
    // Pinned as the whole string, not a substring: a partial match would still pass
    // if the renderer truncated or reordered the line.
    expect(
      describeStatus({
        text: "message too large to deliver: the api cannot accept a message this large (kind tool_result, 1048577 bytes)",
      }),
    ).toBe("message too large to deliver: the api cannot accept a message this large (kind tool_result, 1048577 bytes)");
    // Belt: even if a future worker mints the marker WITHOUT a text field, the
    // unknown-event fallback still renders something rather than nothing.
    expect(describeStatus({ event: "message_dropped" })).toBe("status: message_dropped");
  });
});

describe("describeError", () => {
  it("renders worker error text", () => {
    expect(describeError({ text: "push failed" })).toBe("push failed");
  });
  it("renders the SDK result subtype and joined errors", () => {
    expect(describeError({ subtype: "error_max_turns", errors: ["hit the cap"] })).toBe(
      "error_max_turns: hit the cap",
    );
    expect(describeError({ subtype: "error_during_execution", errors: [] })).toBe(
      "error_during_execution",
    );
  });
});

describe("buildToolIndex", () => {
  it("pairs each result with its own call by id — not by adjacency (parallel calls)", () => {
    const messages: RunMessage[] = [
      msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Read" } }),
      msg({ seq: 2, kind: "tool_use", payload: { id: "B", name: "Grep" } }),
      msg({ seq: 3, kind: "tool_result", payload: { tool_use_id: "A", content: "a" } }),
      msg({ seq: 4, kind: "tool_result", payload: { tool_use_id: "B", content: "b" } }),
    ];
    const idx = buildToolIndex(messages);
    expect(idx.resultByUseId.get("A")?.seq).toBe(3);
    expect(idx.resultByUseId.get("B")?.seq).toBe(4);
    expect(idx.toolUseIds.has("A")).toBe(true);
    expect(idx.toolUseIds.has("B")).toBe(true);
  });
  it("does not own a result whose tool_use_id has no matching call (orphan)", () => {
    const idx = buildToolIndex([
      msg({ seq: 1, kind: "tool_result", payload: { tool_use_id: "Z", content: "z" } }),
    ]);
    expect(idx.toolUseIds.has("Z")).toBe(false);
    expect(idx.resultByUseId.get("Z")?.seq).toBe(1);
  });
});

describe("RunEventRow rendering", () => {
  it("renders a text event as markdown (heading becomes an h1)", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 1, kind: "text", payload: { text: "# Title\n\nbody" } })} live={false} />,
    );
    expect(container.querySelector("h1")?.textContent).toBe("Title");
  });

  it("shows a running spinner for an in-flight tool_use (no result, live)", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Bash", input: { command: "sleep 60" } } })}
        live={true}
      />,
    );
    expect(container.textContent).toContain("Bash");
    expect(container.textContent).toContain("sleep 60");
    expect(container.textContent).toContain("running…");
  });

  it("shows a client-side duration once the result is paired", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", created_at: "2026-07-04T00:00:00.000Z", payload: { id: "A", name: "Bash", input: { command: "ls" } } })}
        result={msg({ seq: 2, kind: "tool_result", created_at: "2026-07-04T00:00:01.000Z", payload: { tool_use_id: "A", content: "ok" } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("1.0s");
    expect(container.textContent).not.toContain("running…");
  });

  it("auto-expands an errored tool_result with a ✗ marker", () => {
    const errorBody = Array.from({ length: 12 }, (_, i) => `err line ${i}`).join("\n");
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Bash", input: { command: "false" } } })}
        result={msg({ seq: 2, kind: "tool_result", payload: { tool_use_id: "A", content: errorBody, is_error: true } })}
        live={false}
      />,
    );
    // Auto-expanded: the full body is present without a click.
    expect(container.textContent).toContain("err line 11");
    expect(container.textContent).toContain("✗");
  });

  it("collapses a large non-error result into a chip with a mounted-but-hidden body", () => {
    const body = Array.from({ length: 20 }, (_, i) => `line ${i}`).join("\n");
    const { container, getByRole } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Read", input: { file_path: "/x" } } })}
        result={msg({ seq: 2, kind: "tool_result", payload: { tool_use_id: "A", content: body } })}
        live={false}
      />,
    );
    const chip = getByRole("button", { name: /show 20 lines of Read output/i });
    expect(chip.getAttribute("aria-expanded")).toBe("false");
    expect(chip.textContent).toContain("20 lines");
    // The body stays mounted (hidden) so its text is in the DOM while collapsed.
    const pre = container.querySelector("pre");
    expect(pre?.hasAttribute("hidden")).toBe(true);
    expect(pre?.textContent).toContain("line 19");
  });

  it("renders a plan event as a terse one-liner (never the body)", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 1, kind: "plan", payload: { plan_md: "# huge plan body" } })} live={false} />,
    );
    expect(container.textContent).toContain("plan submitted");
    expect(container.textContent).not.toContain("huge plan body");
  });

  it("renders a plan_revising event as a terse one-liner with the round (PRD #41)", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 1, kind: "plan_revising", payload: { round: 2 } })} live={false} />,
    );
    expect(container.textContent).toContain("revising plan");
    expect(container.textContent).toContain("round 2");
  });

  it("renders plan_feedback text ESCAPED, never as a live element (PRD #41)", () => {
    // The steering text is untrusted, so a <script>/<img onerror> payload must render
    // as inert text through the hardened <Markdown> — never injected as a real node.
    const feedback = "drop step 1 <script>alert(1)</script> <img src=x onerror=alert(2)>";
    const { container } = render(
      <RunEventRow msg={msg({ seq: 1, kind: "plan_feedback", payload: { feedback } })} live={false} />,
    );
    expect(container.querySelector("script")).toBeNull();
    expect(container.querySelector("img")).toBeNull();
    // The safe portion of the feedback still renders as text.
    expect(container.textContent).toContain("drop step 1");
  });

  it.each([1, 2, 4])("labels automatic feedback and revisions with cross-check round %s", (round) => {
    for (const kind of ["plan_feedback", "plan_revising"]) {
      const { container, unmount } = render(
        <RunEventRow msg={msg({ seq: 1, kind, payload: {
          automatic: true, cross_check_round: round, round: 99,
          feedback: '> quoted **advice** <script>alert(1)</script> <img src=x onerror=alert(2)>',
        } })} live={false} />,
      );
      expect(container.textContent).toContain(kind === "plan_feedback" ? "automated cross-check feedback" : "revising plan after automated cross-check");
      expect(container.textContent).toContain(`cross-check round ${round}`);
      expect(container.textContent).not.toContain("of 4"); // The immutable server budget is not in this event.
      expect(container.textContent).not.toContain("requested changes");
      expect(container.textContent).not.toContain("round 99");
      expect(container.querySelector("script, img, button, input")).toBeNull();
      if (kind === "plan_feedback") {
        expect(container.querySelector("blockquote")?.textContent).toContain("quoted advice");
        expect(container.querySelector("strong")?.textContent).toBe("advice");
      }
      unmount();
    }
  });

  it.each(["2", "<img src=x onerror=alert(1)>", 0, -1, Infinity, NaN, 5, 1.5, null])(
    "suppresses malformed automatic round %s",
    (cross_check_round) => {
      for (const kind of ["plan_feedback", "plan_revising"]) {
        const { container, unmount } = render(
          <RunEventRow msg={msg({ seq: 1, kind, payload: {
            automatic: true, cross_check_round, round: 99, feedback: "safe advice",
          } })} live={false} />,
        );
        expect(container.textContent).toContain("automated cross-check");
        expect(container.textContent).not.toContain("round");
        expect(container.querySelector("img, button, input")).toBeNull();
        unmount();
      }
    },
  );

  it.each([false, "true", 1, null])("keeps human event labels unless automatic is strict true (%s)", (automatic) => {
    const { container } = render(
      <>
        <RunEventRow msg={msg({ seq: 1, kind: "plan_feedback", payload: { automatic, feedback: "human request", cross_check_round: 2 } })} live={false} />
        <RunEventRow msg={msg({ seq: 2, kind: "plan_revising", payload: { automatic, round: 1, cross_check_round: 2 } })} live={false} />
      </>,
    );
    expect(container.textContent).toContain("requested changes");
    expect(container.textContent).toContain("revising plan (round 1)");
    expect(container.textContent).not.toContain("cross-check");
  });

  // ── PRD #88: the clarification round-trip in the feed ──────────────────────

  it("renders NO ordinal marker — a row cannot count what only the feed knows (D-R)", () => {
    // The `#N` marker used to read `generation` off the payload. That field is gone
    // (39cffd4c) because it was an inert display value carrying the name of a struck
    // mechanism. The replacement counts `question` messages, which a single row holds
    // none of, so the marker moved to the panel rather than being faked here. A stray
    // `generation` from an older worker must not resurrect it.
    const { container } = render(
      <RunEventRow
        msg={msg({
          seq: 1,
          kind: "question",
          payload: {
            question_id: "q-1",
            generation: 4,
            questions: [{ question: "Which backend?", header: "Storage" }],
          },
        })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("question for you");
    expect(container.textContent).not.toContain("#4");
    expect(container.textContent).not.toContain("4");
  });

  it("renders a question row with its header, prose and option labels", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({
          seq: 1,
          kind: "question",
          payload: {
            question_id: "q-1",
            questions: [
              {
                question: "Which storage backend?",
                header: "Storage",
                options: [
                  { label: "Postgres table", description: "one more migration" },
                  { label: "In-memory ring", description: "lost on restart" },
                ],
              },
            ],
          },
        })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("question for you");
    expect(container.textContent).toContain("Storage");
    expect(container.textContent).toContain("Which storage backend?");
    expect(container.textContent).toContain("Postgres table");
  });

  it("renders question TEXT escaped, never as a live element", () => {
    // Question text is model-authored from repo/issue content the agent read, so it is
    // attacker-influenceable — the same threat model as plan_feedback above, arriving
    // through a kind that did not exist when that test was written.
    const { container } = render(
      <RunEventRow
        msg={msg({
          seq: 1,
          kind: "question",
          payload: {
            question_id: "q-1",
            questions: [
              {
                question: "Use <script>alert(1)</script> or <img src=x onerror=alert(2)>?",
                header: "Header <script>alert(3)</script>",
              },
            ],
          },
        })}
        live={false}
      />,
    );
    expect(container.querySelector("script")).toBeNull();
    expect(container.querySelector("img")).toBeNull();
    expect(container.textContent).toContain("Use");
  });

  it("renders an option LABEL as a text child and never as an attribute", () => {
    // D-K: chips are the residual. A label routed into title/href/style would escape the
    // <Markdown> sink AND be invisible to every textContent assertion, so the check has
    // to be about attributes, not about text.
    const label = 'javascript:alert(1)" onmouseover="alert(2)';
    const { container } = render(
      <RunEventRow
        msg={msg({
          seq: 1,
          kind: "question",
          payload: {
            question_id: "q-1",
            questions: [{ question: "Pick?", header: "H", options: [{ label, description: "d" }] }],
          },
        })}
        live={false}
      />,
    );
    expect(container.textContent).toContain(label);
    expect(container.querySelector("a")).toBeNull();
    expect(container.querySelector("[title]")).toBeNull();
    expect(container.querySelector("[onmouseover]")).toBeNull();
  });

  it("STILL RENDERS a question that carries no question_id — a row shows, it does not answer", () => {
    // 🔴 THIS TEST ASSERTED THE OPPOSITE UNTIL THE SECOND BROWSER PASS, AND IT WAS PINNING
    // THE DEFECT. Its reasoning was: "an id-less question can be displayed but never
    // answered, so it must not masquerade as an actionable one." The first half is right
    // and the conclusion does not follow — it applies the PANEL's requirement to the ROW.
    // A feed row is not an actionable surface; it offers nothing to click. Refusing to
    // draw it discarded text the user could read, and left the unreadable card promising
    // "the raw question is in the activity log below" above a log that said only
    // "unrenderable question event".
    //
    // The panel's strict parse is unchanged — see the paired test in
    // mocks/unreadableQuestionPair.test.tsx, which is what keeps the two honest together.
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "question", payload: { questions: [{ question: "Which cache TTL?", header: "TTL" }] } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("Which cache TTL?");
    expect(container.textContent).not.toContain("unrenderable");
  });

  it("falls back to the unrenderable line only when NOTHING is renderable", () => {
    for (const payload of [{ questions: [] }, { questions: [{ question: "  ", header: "h" }] }, {}]) {
      const { container, unmount } = render(
        <RunEventRow msg={msg({ seq: 1, kind: "question", payload })} live={false} />,
      );
      expect(container.textContent).toContain("unrenderable question event");
      unmount();
    }
  });

  it("renders the answer echo escaped, and names an empty answer rather than hiding it", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 2, kind: "answer", payload: { answers: ["Postgres <script>alert(1)</script>", ""] } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("your answer");
    expect(container.textContent).toContain("Postgres");
    expect(container.querySelector("script")).toBeNull();
    expect(container.textContent).toContain("(no answer given)");
  });

  it("renders an answer with no answers at all as a stated absence", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 2, kind: "answer", payload: {} })} live={false} />,
    );
    expect(container.textContent).toContain("(no answer text)");
  });

  it("falls back for an unknown kind, surfacing any extractable text", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 1, kind: "mystery", payload: { text: "some detail" } })} live={false} />,
    );
    expect(container.textContent).toContain("unrenderable mystery event");
    expect(container.textContent).toContain("some detail");
  });

  it("renders a full multi-line Bash command through the code surface", () => {
    const command = "cat <<'EOF'\nfirst line\nsecond line && echo done\nEOF";
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Bash", input: { command } } })}
        live={false}
      />,
    );
    // No line is lost end-to-end (the bug PRD #38 fixes).
    expect(container.textContent).toContain("first line");
    expect(container.textContent).toContain("second line && echo done");
    expect(container.textContent).toContain("EOF");
    // Rendered on the code surface (❯ prompt) with the multi-line clamp toggle.
    expect(container.textContent).toContain("❯");
    expect(container.querySelector("button[aria-expanded='false']")?.textContent).toMatch(
      /show full command/i,
    );
  });
});

describe("run_override_unavailable feed row (issue #3250)", () => {
  it("renders setting, value and harness as readable text, not an unrenderable row", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "run_override_unavailable", payload: { setting: "model", value: "opus-9", harness: "codex", note: "x" } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("Model choice unavailable");
    expect(container.textContent).toContain('model "opus-9" cannot run on the codex harness');
    expect(container.textContent).not.toContain("unrenderable");
  });

  it("renders markup as inert text and truncates a long value", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "run_override_unavailable", payload: { setting: "model", value: `<img src=x onerror=alert(1)>${"v".repeat(400)}`, harness: "claude" } })}
        live={false}
      />,
    );
    expect(container.querySelector("img")).toBeNull();
    expect(container.textContent).toContain("<img src=x");
    expect(container.textContent!.length).toBeLessThan(300);
  });
});

describe("highlightShell", () => {
  const renderCmd = (cmd: string) => render(<div data-testid="h">{highlightShell(cmd)}</div>);

  it("preserves the exact command text — no character dropped or added", () => {
    for (const cmd of [
      "ls -la",
      "cd api && go build ./...",
      "grep -rn 'foo bar' src | tee /tmp/out.log # note",
      'echo "a\\"b" || rm -rf /x',
      "env -i HOME=$HOME docker compose -p uzi run --rm api",
      "cat <<'EOF'\nline one\nline two\nEOF",
      "echo 'unclosed", // unterminated single quote — tail preserved, not dropped
      'echo "unclosed', // unterminated double quote
    ]) {
      const { getByTestId, unmount } = renderCmd(cmd);
      expect(getByTestId("h").textContent).toBe(cmd);
      unmount();
    }
  });

  it("caps DOM fan-out for a pathological command while preserving the text", () => {
    // ~200 KB of "a b a b …": uncapped this is ~100k DOM nodes and freezes the tab.
    const cmd = "a b ".repeat(50_000);
    const { getByTestId } = renderCmd(cmd);
    const host = getByTestId("h");
    expect(host.textContent).toBe(cmd); // every character still present
    expect(host.childNodes.length).toBeLessThanOrEqual(2001); // spans + remainder tail
    expect(host.querySelectorAll("span").length).toBeLessThanOrEqual(2000);
  });

  it("classifies command / flag / string / operator / comment tokens", () => {
    const { container } = renderCmd("git commit -m 'wip' && echo ok # done");
    expect(container.querySelector(".text-syn-cmd")?.textContent).toBe("git");
    expect(container.querySelector(".text-syn-flag")?.textContent).toBe("-m");
    expect(container.querySelector(".text-syn-str")?.textContent).toBe("'wip'");
    expect(container.querySelector(".text-syn-op")?.textContent).toBe("&&");
    expect(container.querySelector(".text-syn-comment")?.textContent).toBe("# done");
    // The word after a control operator is treated as a fresh command name.
    const cmds = Array.from(container.querySelectorAll(".text-syn-cmd")).map((e) => e.textContent);
    expect(cmds).toContain("echo");
  });

  it("renders a <script> payload inert as escaped text, not a real element", () => {
    const cmd = "echo <script>alert(1)</script>";
    const { container, getByTestId } = renderCmd(cmd);
    expect(container.querySelector("script")).toBeNull();
    expect(getByTestId("h").textContent).toBe(cmd);
  });
});

describe("CommandBlock", () => {
  it("renders every line of a multi-line command (full fidelity)", () => {
    const cmd = "cd web\nnpm run build\nnpm test";
    const { container } = render(<CommandBlock command={cmd} />);
    expect(container.textContent).toContain("cd");
    expect(container.textContent).toContain("npm run build");
    expect(container.textContent).toContain("npm test");
  });

  it("offers the clamp toggle for a multi-line OR long command (content heuristic)", () => {
    for (const cmd of ["echo one\necho two", `echo ${"x".repeat(200)}`]) {
      const { getByRole, unmount } = render(<CommandBlock command={cmd} />);
      const btn = getByRole("button", { name: /show full command/i });
      expect(btn.getAttribute("aria-expanded")).toBe("false");
      fireEvent.click(btn);
      expect(btn.getAttribute("aria-expanded")).toBe("true");
      expect(btn.textContent).toMatch(/show less/i);
      unmount();
    }
  });

  it("shows no clamp toggle for a short single-line command", () => {
    const { queryByRole } = render(<CommandBlock command="git status --short" />);
    expect(queryByRole("button")).toBeNull();
  });

  it("clamps via max-height with the ❯ prompt inline (not line-clamp), toggled off on expand", () => {
    const cmd = "echo one\necho two\necho three";
    const { container, getByRole } = render(<CommandBlock command={cmd} />);
    // Clamp is a max-height wrapper, never line-clamp (which would push ❯ to its
    // own line by forcing display:-webkit-box on the code).
    const clampEl = container.querySelector(".max-h-\\[3\\.25em\\]");
    expect(clampEl).not.toBeNull();
    expect(container.querySelector(".line-clamp-2")).toBeNull();
    // ❯ is an inline sibling INSIDE the clamped wrapper and never pollutes the
    // code's exact text.
    expect(clampEl?.querySelector("span[aria-hidden='true']")?.textContent).toBe("❯");
    expect(container.querySelector("code")?.textContent).toBe(cmd);
    // Expanding drops the clamp.
    fireEvent.click(getByRole("button", { name: /show full command/i }));
    expect(container.querySelector(".max-h-\\[3\\.25em\\]")).toBeNull();
  });
});

describe("result chips (PRD #38 Decision 13)", () => {
  const renderResult = (payload: Record<string, unknown>) =>
    render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Read", input: { file_path: "/x" } } })}
        result={msg({ seq: 2, kind: "tool_result", payload: { tool_use_id: "A", ...payload } })}
        live={false}
      />,
    );

  it("labels an error chip and auto-expands it with a danger body", () => {
    const { getByRole, container } = renderResult({ content: "boom\nstack", is_error: true });
    const chip = getByRole("button", { name: /hide Read error output/i });
    expect(chip.textContent).toContain("error");
    expect(chip.getAttribute("aria-expanded")).toBe("true");
    const pre = container.querySelector("pre");
    expect(pre?.hasAttribute("hidden")).toBe(false); // errors start open
    expect(pre?.getAttribute("aria-label")).toBe("Tool error output");
  });

  it("labels an empty or whitespace-only result 'ok'", () => {
    for (const content of ["", "   \n  \t"]) {
      const { getByRole, unmount } = renderResult({ content });
      const chip = getByRole("button", { name: /show Read output/i });
      expect(chip.textContent).toContain("ok");
      expect(chip.getAttribute("aria-expanded")).toBe("false");
      unmount();
    }
  });

  it("labels a multi-line result 'N lines' and a single-line result '1 line'", () => {
    const three = renderResult({ content: "a\nb\nc" });
    expect(three.getByRole("button", { name: /show 3 lines of Read output/i }).textContent).toContain(
      "3 lines",
    );
    three.unmount();
    const one = renderResult({ content: "only one line" });
    expect(one.getByRole("button", { name: /show 1 line of Read output/i }).textContent).toContain(
      "1 line",
    );
  });

  it("keeps the collapsed body mounted (hidden), then expands + focuses it", () => {
    const { container, getByRole } = renderResult({ content: "kept-in-dom" });
    const pre = container.querySelector("pre");
    expect(pre?.hasAttribute("hidden")).toBe(true);
    expect(pre?.textContent).toContain("kept-in-dom"); // still in the DOM
    fireEvent.click(getByRole("button"));
    expect(pre?.hasAttribute("hidden")).toBe(false);
    expect(document.activeElement).toBe(pre); // keyboard focus moves into it
  });

  it("surfaces a dropped non-text block as an '[image omitted]' first line", () => {
    const { container, getByRole } = renderResult({
      content: [
        { type: "text", text: "after image" },
        { type: "image", source: {} },
      ],
    });
    fireEvent.click(getByRole("button")); // expand
    const pre = container.querySelector("pre");
    expect(pre?.textContent?.startsWith("[image omitted]")).toBe(true);
    expect(pre?.textContent).toContain("after image");
  });
});

describe("guardrail-deny 'blocked' chip (PRD #116)", () => {
  // The live #115 reason: the lead tried to spawn the SDK built-in `Explore`
  // subagent and the subagent guard denied it (REASON_UNKNOWN_SUBAGENT).
  const DENY = "denied by guardrail: only the run's assembled subagents may be invoked";

  // The two shapes that made a whole-text `.includes` unsafe. Both are the output of
  // a command that GENUINELY failed (is_error true) and merely QUOTES the phrase
  // mid-line — exactly the "under-alarming a real problem" risk PRD #116 named.
  // `node --test` echoes every test title, so a red `npm test` in agent/ prints the
  // phrase back at us; likewise any failing command that greps guardrails.ts.
  const FAILING_TEST_LOG = [
    "TAP version 13",
    "# Subtest: deny reasons carry the user-facing phrase (PRD #116)",
    'ok 14 - the ".git access" deny reason starts with "denied by guardrail"',
    "not ok 15 - covers all 15 deny reasons, and each case reaches a DISTINCT one",
    "# fail 1",
  ].join("\n");
  const GREP_OUTPUT = [
    'agent/src/guardrails.ts:92:const REASON_PUSH = "denied by guardrail: git push is not permitted";',
    'agent/src/guardrails.ts:93:const REASON_REMOTE = "denied by guardrail: git remote mutation is not permitted";',
  ].join("\n");

  const renderResult = (payload: Record<string, unknown>) =>
    render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Agent", input: { subagent_type: "Explore", description: "map the feed" } } })}
        result={msg({ seq: 2, kind: "tool_result", payload: { tool_use_id: "A", ...payload } })}
        live={false}
      />,
    );

  it("classifies the three states, anchoring the phrase to the START of a line", () => {
    expect(classifyResultState(false, "all good")).toBe("ok");
    expect(classifyResultState(true, "boom\nstack")).toBe("error");
    expect(classifyResultState(true, DENY)).toBe("blocked");
    // Colon-less fallback (guardrails.ts:539/:786) — there is no colon to anchor on,
    // which is why this is not an exact-match or "phrase + colon" test.
    expect(classifyResultState(true, "denied by guardrail")).toBe("blocked");
    // A <tool_use_error> SDK wrapper: the open tag is stripped before the anchor test.
    expect(classifyResultState(true, "<tool_use_error>denied by guardrail: x</tool_use_error>")).toBe(
      "blocked",
    );
    // The SDK builds a `<hook> hook error: <reason>` form of the same denial and
    // yields it just BEFORE the raw-reason one; the bare reason wins only because the
    // consumer keeps the last yield. One reordering away, so the preamble is stripped.
    expect(classifyResultState(true, `PreToolUse:Bash hook error: ${DENY}`)).toBe("blocked");
    // The strip is narrow — it needs the literal "hook error: ", which no incidental
    // mention of the phrase carries. A bare "error: " preamble is NOT a denial.
    expect(classifyResultState(true, `error: ${DENY}`)).toBe("error");
    // Per LINE, not per whole text: resultToText joins content blocks with "\n", so
    // the denial can land anywhere in that join, and may be indented.
    expect(classifyResultState(true, `ran the tool\n${DENY}`)).toBe("blocked");
    expect(classifyResultState(true, `${DENY}\nthe agent recovered`)).toBe("blocked");
    expect(classifyResultState(true, `   ${DENY}`)).toBe("blocked");
    // …but a MID-line mention in a genuinely failing command's output must NOT
    // disarm the red chip.
    expect(classifyResultState(true, FAILING_TEST_LOG)).toBe("error");
    expect(classifyResultState(true, GREP_OUTPUT)).toBe("error");
    expect(classifyResultState(true, `note: ${DENY}`)).toBe("error");
    // Gated on is_error: a SUCCESSFUL result that merely quotes the phrase is not
    // reclassified.
    expect(classifyResultState(false, DENY)).toBe("ok");
  });

  it("labels a guardrail denial 'blocked', never 'error'", () => {
    const { getByRole } = renderResult({ content: DENY, is_error: true });
    const chip = getByRole("button", { name: /show Agent blocked output/i });
    expect(chip.textContent).toContain("blocked");
    expect(chip.textContent).not.toContain("error");
    expect(chip.textContent).toContain("⊘");
  });

  it("starts COLLAPSED (unlike a genuine error) and expands on click", () => {
    const { container, getByRole } = renderResult({ content: DENY, is_error: true });
    const chip = getByRole("button", { name: /show Agent blocked output/i });
    expect(chip.getAttribute("aria-expanded")).toBe("false");
    const pre = container.querySelector("pre");
    expect(pre?.hasAttribute("hidden")).toBe(true);
    fireEvent.click(chip);
    expect(chip.getAttribute("aria-expanded")).toBe("true");
    expect(pre?.hasAttribute("hidden")).toBe(false);
    // …and it re-labels for the open state, like any normal collapsible result.
    expect(chip.getAttribute("aria-label")).toBe("Hide Agent blocked output");
  });

  it("uses a NON-danger tone: neutral chip + body, warn only on the ⊘ glyph", () => {
    const { container, getByRole } = renderResult({ content: DENY, is_error: true });
    const chip = getByRole("button", { name: /show Agent blocked output/i });
    const pre = container.querySelector("pre");
    // Nothing in the row carries a danger colour (border-/bg-/text-danger).
    for (const el of Array.from(container.querySelectorAll("*"))) {
      expect(el.className.toString()).not.toMatch(/(border|bg|text)-danger/);
    }
    // The chip reuses the neutral success frame verbatim…
    expect(chip.className).toContain("border-edge bg-raised/50 text-muted hover:border-edge-strong");
    expect(pre?.className).toContain("border-edge bg-ink");
    // NEUTRAL_BODY carries the `console` scope so the pane stays dark on light themes.
    expect(pre?.className).toContain("console");
    // …and only the glyph is warn-tinted (Decision 4: no full warn chip). Assert the
    // glyph EXISTS first, so a regression that drops it reports that rather than
    // "the given combination of arguments (undefined and string) is invalid".
    const glyph = Array.from(chip.querySelectorAll("span")).find((s) => s.textContent === "⊘");
    expect(glyph, "expected a ⊘ glyph span inside the blocked chip").toBeTruthy();
    expect(glyph!.className).toContain("text-warn");
    // /-warn/ and not just "text-warn": a regression to a fully warn-tinted chip
    // (border-warn/40 bg-warn/10) is exactly what Decision 4 forbids, and a
    // "text-warn" token check would sail straight past bg-warn/10. The glyph is a
    // CHILD span, so its own warn tint does not reach this className.
    expect(chip.className).not.toMatch(/-warn/);
  });

  it("keeps the ⊘ glyph NON-bold (bold closes its counter at 11px)", () => {
    const { getByRole } = renderResult({ content: DENY, is_error: true });
    const chip = getByRole("button", { name: /show Agent blocked output/i });
    const glyph = Array.from(chip.querySelectorAll("span")).find((s) => s.textContent === "⊘");
    expect(glyph, "expected a ⊘ glyph span inside the blocked chip").toBeTruthy();
    expect(glyph!.className).toBe("text-warn text-[13px] leading-none");
  });

  it("preserves the raw deny reason verbatim in the body", () => {
    const { container } = renderResult({ content: DENY, is_error: true });
    const pre = container.querySelector("pre");
    expect(pre?.textContent).toBe(DENY);
    expect(pre?.getAttribute("aria-label")).toBe("Tool blocked output");
  });

  // Every shape a REAL denial ships in must stay blocked. The array cases go through
  // resultToText, which joins text blocks with "\n" — so they also pin that the match
  // is per line rather than "the text starts with the phrase".
  const BLOCKED_SHAPES: Array<{ name: string; content: unknown }> = [
    { name: "the plain reason", content: DENY },
    { name: "the colon-less fallback", content: "denied by guardrail" },
    {
      name: "a <tool_use_error> wrapper",
      content: "<tool_use_error>denied by guardrail: reading /proc is not permitted</tool_use_error>",
    },
    {
      name: "the LAST of several content blocks",
      content: [
        { type: "text", text: "Attempted 2 tool calls." },
        { type: "text", text: "The second was refused:" },
        { type: "text", text: DENY },
      ],
    },
    {
      name: "the FIRST of several content blocks",
      content: [
        { type: "text", text: DENY },
        { type: "text", text: "The agent retried with an assembled subagent." },
      ],
    },
    { name: "an indented reason line", content: `Tool call refused.\n    ${DENY}` },
  ];

  for (const { name, content } of BLOCKED_SHAPES) {
    it(`stays blocked for ${name}`, () => {
      const { getByRole, unmount } = renderResult({ content, is_error: true });
      const chip = getByRole("button", { name: /show Agent blocked output/i });
      expect(chip.textContent).toContain("blocked");
      expect(chip.textContent).not.toContain("error");
      expect(chip.getAttribute("aria-expanded")).toBe("false");
      expect(chip.className).not.toMatch(/-danger/);
      unmount();
    });
  }

  // The other direction, which is the half with no coverage before: a command that
  // genuinely FAILED and merely quotes the phrase mid-line must keep the red chip.
  for (const { name, content } of [
    { name: "a failing `npm test` log echoing a test title", content: FAILING_TEST_LOG },
    { name: "a failing command's grep of guardrails.ts", content: GREP_OUTPUT },
  ]) {
    it(`stays a RED error for ${name}`, () => {
      const { container, getByRole, unmount } = renderResult({ content, is_error: true });
      // Auto-expanded ⇒ the a11y label is the "Hide …" form.
      const chip = getByRole("button", { name: /hide Agent error output/i });
      expect(chip.textContent).toContain("error");
      expect(chip.textContent).toContain("✗");
      expect(chip.textContent).not.toContain("blocked");
      expect(chip.getAttribute("aria-expanded")).toBe("true");
      expect(chip.className).toContain("border-danger/40 bg-danger/10 text-danger");
      expect(container.querySelector("pre")?.hasAttribute("hidden")).toBe(false);
      unmount();
    });
  }

  it("leaves a NON-guardrail error unchanged: red ✗ error, auto-expanded", () => {
    const { container, getByRole } = renderResult({ content: "boom\nstack", is_error: true });
    const chip = getByRole("button", { name: /hide Agent error output/i });
    expect(chip.textContent).toContain("error");
    expect(chip.textContent).toContain("✗");
    expect(chip.getAttribute("aria-expanded")).toBe("true");
    expect(chip.className).toContain("border-danger/40 bg-danger/10 text-danger");
    // Byte-for-byte on the glyph too: moving `font-bold` into the per-state
    // glyphClass (so only ⊘ could drop it) must leave ✗ emitting what it always did.
    const glyph = Array.from(chip.querySelectorAll("span")).find((s) => s.textContent === "✗");
    expect(glyph, "expected a ✗ glyph span inside the error chip").toBeTruthy();
    expect(glyph!.className).toBe("font-bold text-danger");
    const pre = container.querySelector("pre");
    expect(pre?.hasAttribute("hidden")).toBe(false);
    expect(pre?.className).toContain("border-danger/40 bg-danger/[0.08]");
    expect(pre?.getAttribute("aria-label")).toBe("Tool error output");
  });

  it("leaves a SUCCESS chip unchanged: bold ✓ on the neutral frame", () => {
    const { getByRole } = renderResult({ content: "line one\nline two" });
    const chip = getByRole("button", { name: /show 2 lines of Agent output/i });
    const glyph = Array.from(chip.querySelectorAll("span")).find((s) => s.textContent === "✓");
    expect(glyph, "expected a ✓ glyph span inside the ok chip").toBeTruthy();
    expect(glyph!.className).toBe("font-bold text-ok");
    expect(chip.className).toContain("border-edge bg-raised/50 text-muted hover:border-edge-strong");
  });

  it("does not reclassify a SUCCESS result that merely mentions the phrase", () => {
    const { getByRole } = renderResult({ content: `note: ${DENY}` });
    const chip = getByRole("button", { name: /show 1 line of Agent output/i });
    expect(chip.textContent).toContain("1 line");
    expect(chip.textContent).toContain("✓");
    expect(chip.textContent).not.toContain("blocked");
  });
});

describe("tool durations (PRD #38 Decision 6)", () => {
  const withSpan = (msAt: string, resAt: string) =>
    render(
      <RunEventRow
        msg={msg({
          seq: 1,
          kind: "tool_use",
          created_at: msAt,
          payload: { id: "A", name: "Bash", input: { command: "x" } },
        })}
        result={msg({
          seq: 2,
          kind: "tool_result",
          created_at: resAt,
          payload: { tool_use_id: "A", content: "ok" },
        })}
        live={false}
      />,
    );

  it("renders sub-100ms as 'instant' (raw value in the title), never '0.0s'", () => {
    const { container } = withSpan("2026-07-04T00:00:00.000Z", "2026-07-04T00:00:00.040Z");
    const dur = Array.from(container.querySelectorAll("span")).find((s) => s.textContent === "instant");
    expect(dur).toBeTruthy();
    expect(dur?.getAttribute("title")).toBe("40ms");
    expect(container.textContent).not.toContain("0.0s");
  });

  it("renders a normal span via formatDuration and tints a >1m span --warn", () => {
    const normal = withSpan("2026-07-04T00:00:00.000Z", "2026-07-04T00:00:04.100Z");
    expect(normal.container.textContent).toContain("4.1s");
    normal.unmount();
    const slow = withSpan("2026-07-04T00:00:00.000Z", "2026-07-04T00:01:12.000Z");
    const dur = Array.from(slow.container.querySelectorAll("span")).find((s) =>
      /1m 12s/.test(s.textContent ?? ""),
    );
    expect(dur?.className).toContain("text-warn");
  });

  it("keeps the >160-char 'more' affordance for a long non-Bash arg", () => {
    const pattern = "x".repeat(200);
    const { getByRole, container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Grep", input: { pattern } } })}
        live={false}
      />,
    );
    const more = getByRole("button", { name: "more" });
    expect(more).toBeTruthy();
    // M4: the interactive label clears contrast (--muted, not --faint) and gets a
    // ≥24px hit target.
    expect(more.className).toContain("text-muted");
    expect(more.className).toContain("min-h-[24px]");
    expect(container.textContent).not.toContain(pattern); // truncated while collapsed
    fireEvent.click(more);
    expect(container.textContent).toContain(pattern); // full arg revealed
  });
});

describe("accessibility (PRD #38 M4)", () => {
  it("renders a status event as a hairline meta divider (single source of truth)", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "status", payload: { event: "init", model: "claude-fable-5" } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("agent started (claude-fable-5)");
    expect(container.querySelector(".h-px")).not.toBeNull();
  });

  it("gives the thinking expander a muted ≥24px target", () => {
    const { getByRole } = render(
      <RunEventRow msg={msg({ seq: 1, kind: "thinking", payload: { text: "deliberating" } })} live={false} />,
    );
    const btn = getByRole("button", { name: "show" });
    expect(btn.className).toContain("text-muted");
    expect(btn.className).toContain("min-h-[24px]");
  });

  it("renders the meta divider two-tone: mono text-fg key + muted detail", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "status", payload: { event: "init", model: "claude-fable-5" } })}
        live={false}
      />,
    );
    // The event-type key is the mono, text-fg anchor…
    const key = container.querySelector(".font-mono.text-fg");
    expect(key?.textContent).toBe("agent started");
    // …and the parenthetical detail stays in the (italic muted) line, not the key.
    expect(key?.textContent).not.toContain("claude-fable-5");
    expect(container.textContent).toContain("agent started (claude-fable-5)");
  });

  it("names the tool in a paired result-chip aria-label, tool-agnostic for orphans", () => {
    const paired = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "tool_use", payload: { id: "A", name: "Bash", input: { command: "ls" } } })}
        result={msg({ seq: 2, kind: "tool_result", payload: { tool_use_id: "A", content: "a\nb\nc" } })}
        live={false}
      />,
    );
    expect(paired.getByRole("button", { name: "Show 3 lines of Bash output" })).toBeTruthy();
    paired.unmount();

    // An orphan result (no matching call) has no tool name — falls back.
    const orphan = render(
      <RunEventRow msg={msg({ seq: 1, kind: "tool_result", payload: { tool_use_id: "Z", content: "a\nb" } })} live={false} />,
    );
    expect(orphan.getByRole("button", { name: "Show 2 lines of output" })).toBeTruthy();
  });
});

describe("RunEventRow finish-line usage (PRD #40)", () => {
  const phaseUsage = {
    seq: 5,
    label: "Implement · iteration 2",
    turns: 18,
    durationMs: 492_000,
    fresh: 34_100,
    cached: 371_200,
    out: 13_400,
    costUsd: 0.61,
    isError: false,
  };

  it("appends the phase's delta tokens + cost to a success result finish line", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({
          seq: 5,
          kind: "status",
          payload: { event: "result", subtype: "success", duration_ms: 492_000, num_turns: 18, total_cost_usd: 1.87 },
        })}
        live={false}
        phaseUsage={phaseUsage}
      />,
    );
    // describeStatus keeps duration + turns; the cumulative $1.87 is NOT shown here.
    expect(container.textContent).toContain("agent finished (8m 12s, 18 turns)");
    expect(container.textContent).not.toContain("$1.87");
    // FinishTokens shows the per-phase delta + per-phase cost.
    expect(container.textContent).toContain("34.1k in · 371.2k cached · 13.4k out");
    expect(container.textContent).toContain("$0.61");
  });

  it("shows tokens on an error result finish line too (success AND error)", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 6, kind: "error", payload: { event: "result", subtype: "error_max_turns", errors: ["cap"] } })}
        live={false}
        phaseUsage={{ ...phaseUsage, isError: true, fresh: 500, cached: 0, out: 120, costUsd: 0.03 }}
      />,
    );
    expect(container.textContent).toContain("500 in · 0 cached · 120 out");
    expect(container.textContent).toContain("$0.03");
  });

  it("renders the plain finish line when no phase usage is supplied (pre-feature)", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 7, kind: "status", payload: { event: "result", subtype: "success", num_turns: 3 } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("agent finished");
    expect(container.textContent).not.toContain(" in · ");
  });
});

describe("FinishTokens $0 cost (Decision 8)", () => {
  it("unchanged control: finish lines omit zero deltas without inferring credential mode", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 8, kind: "status", payload: { event: "result", subtype: "success", duration_ms: 1000, num_turns: 2 } })}
        live={false}
        phaseUsage={{ seq: 8, label: "Plan", turns: 2, durationMs: 1000, fresh: 1000, cached: 0, out: 200, costUsd: 0, isError: false }}
      />,
    );
    expect(container.textContent).toContain("1.0k in · 0 cached · 200 out");
    // Nonzero tokens, zero cost → no "$" figure at all, never "$0.00".
    expect(container.textContent).not.toContain("$");
  });
});

// PRD #35. The two rows share a component and differ in tone and wording, so each
// case here names which of the two it is pinning.
describe("RunEventRow — limit_wait / limit_hit (PRD #35)", () => {
  const RESETS = Date.UTC(2026, 6, 27, 21, 0, 0);
  const ISO = new Date(RESETS).toISOString();

  it("renders a limit_wait row as a warn-toned PAUSE, never as breakage", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 1, kind: "limit_wait", payload: { rate_limit_type: "five_hour", resets_at: ISO } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("Usage limit reached");
    expect(container.textContent).toContain("paused until it resets");
    expect(container.textContent).toContain("5-hour window");
    // Warn, not danger: nothing failed and the run comes back on its own.
    expect(container.querySelector(".text-warn")).not.toBeNull();
    expect(container.querySelector(".text-danger")).toBeNull();
  });

  it("renders a provider gateway-limit park as a gateway pause, not a usage limit or a reset", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 5, kind: "limit_wait", payload: { rate_limit_type: "provider_gateway_limit" } })} live={false} />,
    );
    expect(container.textContent).toContain("Provider gateway rate limit reached");
    // From the fourth park retry_not_before is NULL and the run waits for its owner, so the row never
    // promises an automatic retry on its own.
    expect(container.textContent).not.toContain("retrying automatically");
    expect(container.textContent).toContain("waiting for you to resume");
    expect(container.textContent).not.toContain("Usage limit");
    expect(container.textContent).not.toContain("resets");
    expect(container.querySelector(".text-warn")).not.toBeNull();
  });

  it("renders a limit_hit row as a DANGER-toned death, with no 'paused' wording", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 2, kind: "limit_hit", payload: { rate_limit_type: "seven_day_opus", resets_at: ISO } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain("Usage limit reached");
    expect(container.textContent).not.toContain("paused");
    expect(container.textContent).toContain("7-day Opus window");
    expect(container.querySelector(".text-danger")).not.toBeNull();
  });

  it("🔴 states the death in TEXT — its predicate is not a prefix of the park's", () => {
    // web-ux F3. The death row used to read "Anthropic usage limit reached" against
    // the park's "…reached — paused until it resets", so the death text was a strict
    // PREFIX of the park's and the terminal outcome was carried entirely by a MISSING
    // clause, plus colour, plus a glyph that is aria-hidden.
    //
    // Grayscale was fine (⏸ vs ✗ carries it), so this was never a colourblindness
    // problem — it was a screen-reader one, and in the worst direction: the MORE
    // severe of the two events announced as the LESS marked one.
    const hit = render(
      <RunEventRow msg={msg({ seq: 20, kind: "limit_hit", payload: { rate_limit_type: "five_hour" } })} live={false} />,
    );
    const hitText = hit.container.textContent ?? "";
    cleanup();
    const wait = render(
      <RunEventRow msg={msg({ seq: 21, kind: "limit_wait", payload: { rate_limit_type: "five_hour" } })} live={false} />,
    );
    const waitText = wait.container.textContent ?? "";

    // The load-bearing property, asserted structurally rather than by matching a
    // sentence: neither row's text may be a prefix of the other's, or the difference
    // is again carried by absence.
    expect(waitText.startsWith(hitText)).toBe(false);
    expect(hitText.startsWith(waitText)).toBe(false);
    // And the death states its outcome positively.
    expect(hitText).toMatch(/the run failed here/i);
  });

  it("words the death by OUTCOME, not by cause", () => {
    // "waiting is off for this run" would be accurate today — runner.ts's opted-out
    // branch is limit_hit's only emitter. It is not accurate by construction:
    // judge-runner.ts already reports the same structured facts on its own failure
    // path, and gaining a feed line there is a one-line change. The outcome holds for
    // any emitter; the cause holds only for the current one.
    const { container } = render(
      <RunEventRow msg={msg({ seq: 22, kind: "limit_hit", payload: {} })} live={false} />,
    );
    expect(container.textContent).not.toMatch(/waiting is off|opted out/i);
  });

  it("🔴 does NOT echo an unrecognised rate_limit_type — the server's allowlist cannot reach this field", () => {
    // The `rate_limit_type` on a run_message payload is arbitrary worker-authored
    // text: payloads are worker JSON and the only server-side processing is a NUL
    // strip and a rune cap. The enum allowlist people reach for when reviewing this
    // guards the run ROW's column, on a different write path entirely.
    //
    // So the assertion is stronger than "it is escaped": the value must not appear in
    // the output at all, and the sentence must still read correctly without it.
    const hostile = "<img src=x onerror=alert(1)>";
    const { container } = render(
      <RunEventRow msg={msg({ seq: 3, kind: "limit_wait", payload: { rate_limit_type: hostile } })} live={false} />,
    );
    expect(container.querySelector("img")).toBeNull();
    expect(container.textContent).not.toContain("onerror");
    expect(container.textContent).not.toContain("img src");
    // The row is still useful without the clause.
    expect(container.textContent).toContain("Usage limit reached");
  });

  it("drops a malformed resets_at rather than rendering a plausible-looking wrong date", () => {
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 4, kind: "limit_wait", payload: { rate_limit_type: "five_hour", resets_at: "whenever" } })}
        live={false}
      />,
    );
    // Not a bare `not.toContain("resets")` — the row's own sentence ends "…until it
    // resets", so that would pass for the wrong reason and fail for the right one.
    // The clause under test is "resets <date>".
    expect(container.textContent).not.toMatch(/resets \S/);
    expect(container.textContent).not.toContain("Invalid");
    expect(container.textContent).not.toContain("NaN");
    // The window still renders — one unusable field must not blank the other.
    expect(container.textContent).toContain("5-hour window");
  });

  it("guards against a NUMERIC resets_at, which the contract forbids and the field cannot", () => {
    // The worker emits an ISO string. But this payload reaches the database through
    // nothing but a NUL strip and a rune cap, so "the emitter promises a string" is a
    // statement about the worker we ship, not about the bytes that can arrive. A
    // seconds-valued number falling through would render an authoritative-looking
    // 1970 — worse than no clause. This is a guard, not the contract, and the case
    // exists so nobody deletes the arm as dead code.
    const { container } = render(
      <RunEventRow
        msg={msg({ seq: 5, kind: "limit_wait", payload: { rate_limit_type: "five_hour", resets_at: RESETS / 1000 } })}
        live={false}
      />,
    );
    expect(container.textContent).toContain(new Date(RESETS).toLocaleString());
    expect(container.textContent).not.toContain("1970");
  });

  it("🔴 never renders an 'attempt' clause, even when a payload carries one", () => {
    // The key was in PRD Decision 10 and was DROPPED: limit_wait_count is incremented
    // by the server after this message is written, so any worker-supplied value is a
    // stale N-1 that disagrees with the run row. The live count renders in the
    // run-view strip, off the DTO.
    //
    // Asserted against a payload that HAS the key, because that is the only version
    // of this test that fails against a renderer which quietly reads it again.
    const { container } = render(
      <RunEventRow msg={msg({ seq: 6, kind: "limit_wait", payload: { rate_limit_type: "five_hour", attempt: 7 } })} live={false} />,
    );
    expect(container.textContent).not.toContain("attempt");
    expect(container.textContent).not.toContain("7");
    expect(container.textContent).toContain("5-hour window");
  });

  it("renders the OMITTED-key payload without inventing detail", () => {
    // Both keys are left out rather than sent as null when the SDK frame carried
    // neither, so this is what "unknown" actually looks like on the wire. The row
    // still has to say the one thing it is for.
    for (const payload of [{}, null]) {
      cleanup();
      const { container } = render(<RunEventRow msg={msg({ seq: 8, kind: "limit_wait", payload })} live={false} />);
      expect(container.textContent).toContain("Usage limit reached");
      expect(container.textContent).not.toContain("(");
    }
  });

  it("no longer falls through to the 'unrenderable' arm", () => {
    // What both kinds rendered as before this change: a muted "unrenderable
    // limit_wait event" line. Pinned so a future refactor that drops the cases fails
    // here rather than quietly regressing to it.
    for (const kind of ["limit_wait", "limit_hit"]) {
      cleanup();
      const { container } = render(<RunEventRow msg={msg({ seq: 9, kind, payload: {} })} live={false} />);
      expect(container.textContent).not.toContain("unrenderable");
    }
  });
});

// PRD #634 M5: a scope-capped run emits a `steer_ack` message when the worker finalizes
// its committed slice at the operator's scope ceiling. Before this unit the web feed had
// no consumer for it, so it fell through to "unrenderable steer_ack event".
describe("RunEventRow — steer_ack (PRD #634)", () => {
  const payload = {
    text: "scope capped: finalized 3 of 5 milestones at the ceiling",
    directive: "scope",
    ceiling: 3,
    completed: 3,
  };

  it("renders the worker-authored text as a status-style line", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 30, kind: "steer_ack", payload })} live={false} />,
    );
    expect(container.textContent).toContain("scope capped: finalized 3 of 5 milestones at the ceiling");
  });

  it("no longer falls through to the 'unrenderable steer_ack event' fallback (m4 regression)", () => {
    const { container } = render(
      <RunEventRow msg={msg({ seq: 31, kind: "steer_ack", payload })} live={false} />,
    );
    expect(container.textContent).not.toContain("unrenderable");
  });
});

// PRD #1247 M9 / issue #4201: the server's token-switch messages. Both used to fall through to
// "unrenderable credential_switch event".
describe("RunEventRow — token switch (issue #4201)", () => {
  it("reads 'switched in place' for a switch with an ordinal", () => {
    const { container } = render(<RunEventRow msg={msg({ seq: 40, agent: null, kind: "credential_switch",
      payload: { label: "console-key", select_reason: "override_pinned", secret_id: "sec-1", ordinal: 2 } })} live={false} />);
    expect(container.textContent).toContain("Switched in place to “console-key” (pinned by override)");
    expect(container.textContent).not.toContain("unrenderable");
  });

  it("a claim-time switch (no ordinal) does not claim to be in place", () => {
    const { container } = render(<RunEventRow msg={msg({ seq: 41, agent: null, kind: "credential_switch",
      payload: { label: null, select_reason: "auto", secret_id: "sec-1" } })} live={false} />);
    expect(container.textContent).toContain("Switched to an unlabelled token (auto-selected)");
    expect(container.textContent).not.toMatch(/in place/);
  });

  it("strips a bidi override from the user-authored label", () => {
    const { container } = render(<RunEventRow msg={msg({ seq: 42, agent: null, kind: "credential_switch",
      payload: { label: "\u202Eyek-elosnoc", select_reason: "pinned", secret_id: "sec-1", ordinal: 1 } })} live={false} />);
    expect(container.textContent).toContain("Switched in place to “yek-elosnoc” (pinned token)");
    expect(container.textContent).not.toContain("\u202E");
  });

  it("renders an unconfirmed switch as fixed owner-pause copy, interpolating nothing", () => {
    const { container, getByTestId } = render(<RunEventRow msg={msg({ seq: 43, agent: null, kind: "credential_switch_uncertain",
      payload: { text: "hostile <b>text</b>" } })} live={false} />);
    expect(getByTestId("credential-switch-uncertain").textContent).toBe(
      "Could not confirm the token switch. The run is paused until you resume it.");
    expect(container.textContent).not.toContain("hostile");
    expect(container.textContent).not.toContain("unrenderable");
  });
});

describe("usage-limit provider regression #2360", () => {
  it.each([
    ["codex", "Codex usage limit"],
    ["claude", "Anthropic usage limit"],
    [undefined, "Usage limit"],
    ["unrecognized-provider", "Usage limit"],
  ])("uses closed run context %s for both outcomes", (harness, label) => {
    for (const kind of ["limit_wait", "limit_hit"]) {
      cleanup();
      const { container } = render(<RunEventRow
        msg={msg({ seq: 1, kind, payload: { harness: "payload-provider", provider: "payload-provider", rate_limit_type: "five_hour" } })}
        live={false} harness={harness}
      />);
      expect(container.textContent).toContain(`${label} reached — ${kind === "limit_wait" ? "paused until it resets" : "the run failed here"}`);
      expect(container.textContent).toContain("5-hour window");
      expect(container.textContent).not.toContain("payload-provider");
      expect(container.textContent).not.toContain("unrecognized-provider");
    }
  });
});

it("usage-limit provider regression #2360: memo rows respond to context", () => {
  const event = msg({ seq: 1, kind: "limit_wait", payload: {} });
  const { container, rerender } = render(<RunEventRow msg={event} live={false} harness="claude" />);
  expect(container.textContent).toContain("Anthropic usage limit reached");
  rerender(<RunEventRow msg={event} live={false} harness="codex" />);
  expect(container.textContent).toContain("Codex usage limit reached");
});

describe("m2 accounting-only status", () => {
  it("defensively renders no row even for malformed accounting payloads", () => {
    const r = render(<RunEventRow msg={msg({ seq: 1, kind: "status", payload: { event: "codex_response_usage", usage_response_id: "bad" } })} live />);
    expect(r.container.firstChild).toBeNull();
  });
  it("renders no row for a progress_note message (PRD #2603)", () => {
    const r = render(<RunEventRow msg={msg({ seq: 1, kind: "progress_note", payload: { text: "Running tests", milestone_id: "m1" } })} live />);
    expect(r.container.firstChild).toBeNull();
  });
  it("renders no row for a summary_usage message (issue #2686)", () => {
    const r = render(<RunEventRow msg={msg({ seq: 1, kind: "summary_usage", payload: { pass: "plan", model_usage: {} } })} live />);
    expect(r.container.firstChild).toBeNull();
  });
  it("renders no row for a codex_usage_checkpoint status", () => {
    const r = render(<RunEventRow msg={msg({ seq: 1, kind: "status", agent: "cross-checker", payload: { event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: {} } })} live />);
    expect(r.container.firstChild).toBeNull();
  });
  it("keeps text carrying the same event name", () => {
    const r = render(<RunEventRow msg={msg({ seq: 1, kind: "text", payload: { event: "codex_response_usage", text: "visible prose" } })} live />);
    expect(r.getByText("visible prose")).toBeTruthy();
  });
});
