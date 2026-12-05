import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { SanitizedPrDescriptionFields, WorkerClient } from "../src/client.js";
import {
  BODY_CAP_CHARS,
  COMPLETION_END,
  COMPLETION_START,
  REGION_CAP_BYTES,
  REGION_END,
  REGION_START,
  STALENESS_END,
  STALENESS_START,
  capBody,
  mermaidRemovalReason,
  nonClosingTitle,
  closingDirectiveFor,
  codeCrossCheckFeedLine,
  codeSpan,
  composeBody,
  escapeInline,
  parseOwnedBlocks,
  regionSha256,
  renderBody,
  renderCompletionBlock,
  renderRegion,
  swapCodeCrossCheckSection,
  type OwnedBlocks,
} from "../src/pr-description.js";
import type { ClaimConfig, ClaimResponse, PrDescriptionStageRequest, RawPrDescriptionFields, RunKind } from "../src/protocol.js";
import { mrCompletionBlock } from "../src/runner.js";
import { makeClaim, nullLogger } from "./helpers.js";

// PRD #1798 M6a: the pure renderer of uzi's two owned PR-description blocks (pr-description.ts) and
// mrCompletionBlock on top of it (a new PR's body is renderBody(region, mrCompletionBlock(...))).

function codeSummary(overrides: Partial<import("../src/code-cross-check-contract.js").CodeCrossCheckRecord> = {}): import("../src/code-cross-check-contract.js").CodeCrossCheckRecord {
  return {
    stage: "code", round: 1, candidate_generation: 1, base_commit: "a".repeat(40), head_commit: "b".repeat(40),
    candidate_digest: "c".repeat(64), checker_run_id: "child", checker_harness: "codex", checker_model: "checker-model",
    checker_effort: "high", outcome: "completed", reason_class: null, findings: [
      { id: "ID_1", severity: "major", path: "src/a.ts", line: 4, title: "Guard missing", detail: "advice" },
      { id: "ID_2", severity: "minor", path: "src/b.ts", line: 8, title: "Duplicate check", detail: "advice" },
      { id: "ID_3", severity: "minor", path: "src/c.ts", line: 9, title: "Unreported", detail: "advice" },
    ],
    dispositions: [
      { finding_id: "ID_1", disposition: "addressed", reason: "corrected and tested" },
      { finding_id: "ID_2", disposition: "declined", reason: "verified existing guard" },
      { finding_id: "ID_3", disposition: "not_reported", reason: "" },
    ], interrupted_at: null, finalized_at: new Date().toISOString(), deadline_at: new Date().toISOString(), ...overrides,
  };
}

describe("structured code cross-check completion section", () => {
  it("keeps legacy absent coverage distinct from an empty reviewed inventory", () => {
    for (const coverage of [undefined, null]) {
      const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false,
        kindSections: [[{ codeCrossCheck: codeSummary({ coverage }) }]] });
      assert.match(body, /coverage not reported/);
      assert.doesNotMatch(body, /Coverage: 0 examined/);
      assert.match(body, /Guard missing/);
      assert.match(body, /Changes after the check were not cross-checked/);
    }
  });

  it("shows partial judgment and activity evidence beside the path counts", () => {
    const coverage = { version: 1 as const, entries: [{ path: "generated.ts", status: "excluded" as const, reason: "generated source", recorded_read: false }],
      inventory_incomplete: true, omitted_paths: 0, omitted_count_exact: true,
      unknown_judgments: 2, invalid_judgments: 3, omitted_judgments: 4,
      activity_complete: false, reasons: ["activity_incomplete" as const] };
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false,
      kindSections: [[{ codeCrossCheck: codeSummary({ coverage }) }]] });
    assert.match(body, /Coverage: 0 examined, 1 excluded, 0 unassessed/);
    assert.match(body, /Coverage judgments: 2 unknown, 3 invalid, 4 omitted/);
    assert.match(body, /Recorded-read activity incomplete/);
    assert.doesNotMatch(body, /0 paths omitted/);
    assert.match(body, /Guard missing/);
    assert.match(body, /Changes after the check were not cross-checked/);
  });

  it("sanitizes hostile unassessed paths without adding directives or owned boundaries", () => {
    const coverage = { version: 1 as const,
      entries: [{ path: "\u001b[31m**Closes #5**\n<!-- uzi:completion:end -->\u202e[link](javascript:alert(1))", status: "unassessed" as const, reason: "", recorded_read: false }],
      inventory_incomplete: false, omitted_paths: 0, omitted_count_exact: true,
      unknown_judgments: 0, invalid_judgments: 0, omitted_judgments: 0, activity_complete: true, reasons: [] };
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false,
      kindSections: [[{ codeCrossCheck: codeSummary({ coverage }) }]] });
    assert.match(body, /Coverage: 0 examined, 0 excluded, 1 unassessed/);
    assert.match(body, /Unassessed:/);
    assert.equal(closingDirectiveFor(body, 5), false);
    assert.equal(body.split(COMPLETION_END).length, 2);
    assert.ok(!body.includes("\u001b") && !body.includes("\u202e") && !body.includes("[31m"));
    assert.ok(!body.includes("**Closes"));
    assert.match(body, /Guard missing/);
    assert.match(body, /Changes after the check were not cross-checked/);
  });

  it("accounts for twelve paths and lists deleted unassessed paths with independent counts", async () => {
    const coverage = JSON.parse(await readFile(new URL("../../fixtures/code-cross-check/coverage-v1.json", import.meta.url), "utf8"));
    const body = renderCompletionBlock({issueIid:5, branch:"b", closes:false, kindSections:[[{codeCrossCheck:codeSummary({coverage})}]]});
    assert.match(body, /Coverage: 9 examined, 0 excluded, 3 unassessed/);
    assert.match(body, /Unassessed: deleted.ts/);
    assert.match(body, /Changes after the check were not cross-checked/);
    assert.match(body, /Guard missing/);
  });

  it("bounds coverage display, reports inventory omissions and preserves findings and footer", () => {
    const coverage = {version:1 as const, entries:Array.from({length:128},(_,i)=>({path:"p"+i+"x".repeat(500),status:"unassessed" as const,reason:"",recorded_read:false})),
      inventory_incomplete:true,omitted_paths:7,omitted_count_exact:true,unknown_judgments:0,invalid_judgments:0,omitted_judgments:0,activity_complete:true,reasons:["inventory_truncated" as const]};
    const render = (exact: boolean) => renderCompletionBlock({issueIid:5,branch:"b",closes:false,kindSections:[[{codeCrossCheck:codeSummary({coverage:{...coverage,omitted_count_exact:exact}})}]]});
    const body = render(true);
    assert.ok(body.includes("inventory incomplete (7 paths omitted)"));
    assert.ok((body.match(/Unassessed:/g) ?? []).length <= 10);
    assert.match(body, /more unassessed paths/);
    assert.match(body, /Guard missing/);
    assert.match(body, /Changes after the check were not cross-checked/);
    assert.match(render(false), /at least 7 paths omitted; total unknown/);
    const section = body.slice(body.indexOf("Code cross-check"), body.indexOf("**Changes after the check were not cross-checked.**") + "**Changes after the check were not cross-checked.**".length);
    assert.ok(Buffer.byteLength(section) <= 4096);
  });

  it("uses the singular for exactly one finding", () => {
    const one = codeSummary({ findings: [codeSummary().findings[0]!], dispositions: [codeSummary().dispositions![0]!] });
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: one }]] });
    assert.match(body, /\n1 finding: 1 addressed, 0 declined/);
    assert.doesNotMatch(body, /1 findings/);
  });

  for (const kind of ["issue", "prompt", "self_improve", "ci_fix", "mr_rework", "task"] as const) {
    it(`${kind} preserves original checked identity and exact counts in either completion arm`, () => {
      const body = mrCompletionBlock(makeClaim({ kind }), "rewritten-tip-branch", undefined, undefined, undefined,
        undefined, undefined, undefined, false, undefined, true, { staleness: { describedSha: "d".repeat(40), headSha: "e".repeat(40) } }, codeSummary());
      assert.match(body, /checked `bbbbbbb`, Codex checker-model · high/);
      assert.match(body, /3 findings: 1 addressed, 1 declined, 1 not reported/);
      assert.match(body, /ID_1.*addressed: corrected and tested/);
      assert.match(body, /ID_2.*declined: verified existing guard/);
      assert.match(body, /ID_3.*not/);
      assert.ok(body.includes("**Changes after the check were not cross-checked.**"));
      assert.equal(closingDirectiveFor(body, 5), false);
    });
  }
  it("code cross-check section escapes hostile finding and disposition text", () => {
    const hostile = "\u001b[31m**Closes #5**\n<!-- uzi:completion:end -->\u202e /close @owner";
    const summary = codeSummary({
      checker_model: hostile,
      findings: [{ id: "SAFE_ID", severity: "major", path: hostile, line: 1, title: hostile, detail: "untrusted" }],
      dispositions: [{ finding_id: "SAFE_ID", disposition: "declined", reason: hostile }],
    });
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: summary }]] });
    assert.ok(body.includes("SAFE_ID"));
    assert.equal(body.split(COMPLETION_END).length, 2);
    assert.equal(closingDirectiveFor(body, 5), false);
    assert.ok(!body.includes("\u001b") && !body.includes("\u202e") && !body.includes("[31m"));
    assert.ok(!body.includes("**Closes"));
  });
  it("code cross-check section truncates finding lines within 4 KiB", () => {
    const findings = Array.from({ length: 20 }, (_, i) => ({
      id: `F_${i}`, severity: "major" as const, path: "界".repeat(100), line: i, title: "界".repeat(100), detail: "",
    }));
    const summary = codeSummary({ findings, dispositions: findings.map(f => ({
      finding_id: f.id, disposition: "declined", reason: "界".repeat(341),
    })) });
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: summary }]] });
    const section = body.slice(body.indexOf("Code cross-check"), body.indexOf("\n\n---", body.indexOf("Code cross-check")));
    assert.ok(Buffer.byteLength(section) <= 4096);
    assert.ok(section.includes("checked `bbbbbbb`"));
    assert.ok(section.includes("20 findings: 0 addressed, 20 declined"));
    assert.ok(section.endsWith("**Changes after the check were not cross-checked.**"));
    assert.ok(!section.includes("F_19"));
    assert.ok(body.length < BODY_CAP_CHARS);
  });
  it("identity line shows a 7-character SHA and the display family name", () => {
    const render = (over: Parameters<typeof codeSummary>[0]) => renderCompletionBlock({ issueIid: 5, branch: "b", closes: false,
      kindSections: [[{ codeCrossCheck: codeSummary(over) }]] });
    assert.match(render({ checker_harness: "claude", checker_model: "m", checker_effort: null }), /Code cross-check \(checked `bbbbbbb`, Claude m\)/);
    assert.match(render({ checker_harness: "codex" }), /\(checked `bbbbbbb`, Codex checker-model · high\)/);
    assert.doesNotMatch(render({}), /bbbbbbbb/);
    // An unrecognised family is data: escaped, not trusted.
    assert.match(render({ checker_harness: "<b>x" }), /, \\<b\\>x checker-model/);
  });
  it("zero findings renders no findings and drops the counts line", () => {
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false,
      kindSections: [[{ codeCrossCheck: codeSummary({ findings: [], dispositions: null }) }]] });
    assert.match(body, /Code cross-check \(checked `bbbbbbb`, Codex checker-model · high\): no findings\n/);
    assert.doesNotMatch(body, /0 findings|findings:/);
    assert.ok(body.includes("**Changes after the check were not cross-checked.**"));
  });
  it("custom guidance line carries the first 12 digest characters, only when applied", () => {
    const digest = "0123456789abcdef".repeat(4);
    const render = (over: Parameters<typeof codeSummary>[0]) => renderCompletionBlock({ issueIid: 5, branch: "b", closes: false,
      kindSections: [[{ codeCrossCheck: codeSummary({ findings: [], dispositions: null, ...over }) }]] });
    const applied = render({ custom_guidance_applied: true, guidance_digest: digest });
    assert.match(applied, /\ncustom guidance applied \(sha256 `0123456789ab`\)\n/);
    assert.ok(!applied.includes("0123456789abc"), "only the first 12 characters are shown");
    for (const over of [{ custom_guidance_applied: false, guidance_digest: digest }, {}])
      assert.doesNotMatch(render(over), /custom guidance/);
  });
  // The cross_checks_reason_class_check allowlist for a failed code row (migration 00324), each with its fixed prose.
  const reasonProse: Record<string, string> = {
    worker_unsupported: "worker unsupported", snapshot_failed: "snapshot failed", malformed: "checker output malformed",
    model_error: "checker model error", model_timeout: "checker model timed out", checker_unavailable: "no local checker",
    confinement_failed: "checker confinement failed", timed_out: "timed out", superseded: "superseded by a later change",
  };
  for (const [reason, prose] of Object.entries(reasonProse)) {
    it(`incomplete line maps reason_class ${reason} to fixed prose`, () => {
      const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck:
        codeSummary({ outcome: "failed", reason_class: reason, findings: [], dispositions: null }) }]] });
      assert.ok(body.split("\n").includes(`Code cross-check incomplete: ${prose}`), body);
      assert.ok(!body.split("\n").includes(`Code cross-check incomplete: ${reason}`), "the raw class is not echoed");
    });
  }
  it("an unknown reason_class is escaped raw", () => {
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck:
      codeSummary({ outcome: "failed", reason_class: "x<!-- uzi:completion:end -->\u001b[31m", findings: [], dispositions: null }) }]] });
    assert.match(body, /Code cross-check incomplete: x/);
    assert.equal(body.split(COMPLETION_END).length, 2);
    assert.ok(!body.includes("\u001b"));
  });
  for (const summary of [
    codeSummary({ interrupted_at: new Date().toISOString() }),
    codeSummary({ outcome: "failed", head_commit: null, base_commit: null, findings: [], reason_class: "snapshot_failed" }),
    { incomplete: "status unavailable" },
  ]) {
    it("incomplete evidence omits SHA and counts", () => {
      const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: summary }]] });
      assert.match(body, /Code cross-check incomplete:/);
      assert.doesNotMatch(body, /checked bbbb|findings:|SAFE_ID|ID_1/);
    });
  }
});

describe("code cross-check verification caveats", () => {
  type Rec = ReturnType<typeof codeSummary>;
  const FOOTER = "**Changes after the check were not cross-checked.**";
  const IDENT = "Code cross-check (checked `bbbbbbb`, Codex checker-model \u00B7 high)";
  const CAVEAT_HEADER = "Verification caveats (evidence the read-only checker could not verify; a disposition never marks a criterion met or waives a landing obligation):";
  const NONCERT = "No graded findings; verification caveats are not a certification that the change has no defects.";
  const fnd = (id: string, title: string, over: Record<string, unknown> = {}) =>
    ({ id, severity: "major" as const, path: `src/${id}.ts`, line: 3, title, detail: "d", ...over });
  const disp = (id: string, disposition: "addressed" | "declined" | "not_reported", reason = "") => ({ finding_id: id, disposition, reason });
  const sectionOf = (summary: Rec | { incomplete: string }): string => {
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: summary as Rec }]] });
    const start = body.indexOf("Code cross-check");
    const end = body.indexOf(FOOTER, start);
    return body.slice(start, end < 0 ? body.indexOf("\n\n", start) : end + FOOTER.length);
  };
  const noCoverage = (over: Partial<Rec>) => codeSummary({ coverage: null, ...over });

  it("groups an all-caveat result under the header with the non-certification line", () => {
    const findings = [fnd("C1", "Coverage uncertainty: unread module"), fnd("C2", "Coverage uncertainty: skipped dir", { severity: "minor" })];
    const s = sectionOf(noCoverage({ findings, dispositions: [disp("C1", "addressed", "checked it"), disp("C2", "declined", "out of scope")] }));
    assert.equal(s, [
      IDENT,
      "2 findings: 0 graded (0 addressed, 0 declined), 2 verification caveats (1 addressed, 1 declined)",
      NONCERT,
      "coverage not reported",
      CAVEAT_HEADER,
      "- `C1` \u00B7 major \u00B7 src/C1.ts:3 \u00B7 Coverage uncertainty: unread module \u2014 addressed: checked it",
      "- `C2` \u00B7 minor \u00B7 src/C2.ts:3 \u00B7 Coverage uncertainty: skipped dir \u2014 declined: out of scope",
      FOOTER,
    ].join("\n"));
    assert.doesNotMatch(s, /no findings/);
  });

  it("keeps criterion references in rendered titles and leaves stored details untouched", () => {
    const findings = [
      fnd("G1", "Requirement gap: AC3 omission count missing", { detail: "See acceptance criterion AC3." }),
      fnd("C1", "Coverage uncertainty: AC7 hosted CI not verifiable", { severity: "minor", detail: "Criterion AC7 needs exact-head CI." }),
    ];
    const summary = noCoverage({ findings, dispositions: [disp("C1", "declined", "landing obligation")] });
    const before = structuredClone(summary);
    const s = sectionOf(summary);
    assert.ok(s.includes("- `G1` \u00B7 major \u00B7 src/G1.ts:3 \u00B7 Requirement gap: AC3 omission count missing \u2014 not reported"));
    assert.ok(s.includes("- `C1` \u00B7 minor \u00B7 src/C1.ts:3 \u00B7 Coverage uncertainty: AC7 hosted CI not verifiable \u2014 declined: landing obligation"));
    assert.ok(s.indexOf("`G1`") < s.indexOf(CAVEAT_HEADER) && s.indexOf(CAVEAT_HEADER) < s.indexOf("`C1`"));
    // Detail is not rendered and no criterion mapping is derived from it.
    assert.doesNotMatch(s, /acceptance criterion AC3|Criterion AC7 needs/);
    assert.deepStrictEqual(summary, before);
  });

  it("puts graded lines before the caveat header and counts each group", () => {
    const findings = [fnd("C1", "Coverage uncertainty: x"), fnd("G1", "Real defect"), fnd("G2", "Another defect")];
    const s = sectionOf(noCoverage({ findings, dispositions: [disp("C1", "declined", "n/a"), disp("G1", "addressed", "patched")] }));
    assert.equal(s, [
      IDENT,
      "3 findings: 2 graded (1 addressed, 0 declined, 1 not reported), 1 verification caveat (0 addressed, 1 declined)",
      "coverage not reported",
      "- `G1` \u00B7 major \u00B7 src/G1.ts:3 \u00B7 Real defect \u2014 addressed: patched",
      "- `G2` \u00B7 major \u00B7 src/G2.ts:3 \u00B7 Another defect \u2014 not reported",
      CAVEAT_HEADER,
      "- `C1` \u00B7 major \u00B7 src/C1.ts:3 \u00B7 Coverage uncertainty: x \u2014 declined: n/a",
      FOOTER,
    ].join("\n"));
    assert.ok(!s.includes(NONCERT));
  });

  it("keeps a Requirement gap title graded", () => {
    const s = sectionOf(noCoverage({ findings: [fnd("R1", "Requirement gap: missing flag")], dispositions: [disp("R1", "addressed", "added")] }));
    assert.ok(!s.includes(CAVEAT_HEADER));
    assert.match(s, /\n1 finding: 1 addressed, 0 declined\n/);
  });

  it("reports missing dispositions as not reported in each group", () => {
    const findings = [fnd("C1", "Coverage uncertainty: a"), fnd("C2", "Coverage uncertainty: b"), fnd("G1", "Defect")];
    const s = sectionOf(noCoverage({ findings, dispositions: [disp("C2", "addressed", "ok")] }));
    assert.match(s, /3 findings: 1 graded \(0 addressed, 0 declined, 1 not reported\), 2 verification caveats \(1 addressed, 0 declined, 1 not reported\)/);
    assert.match(s, /`C1` .* \u2014 not reported$/m);
    assert.match(s, /`C2` .* \u2014 addressed: ok$/m);
    assert.match(s, /`G1` .* \u2014 not reported$/m);
    const none = sectionOf(noCoverage({ findings: [fnd("C1", "Coverage uncertainty: a")], dispositions: null }));
    assert.match(none, /1 verification caveat \(0 addressed, 0 declined, 1 not reported\)/);
    assert.match(none, /`C1` .* \u2014 not reported$/m);
    assert.doesNotMatch(none, /C1.*addressed/);
  });

  it("treats the prefix only in detail, mid-title or after a leading space as graded", () => {
    for (const f of [fnd("X1", "Plain", { detail: "Coverage uncertainty: in detail", path: "Coverage uncertainty: p" }),
      fnd("X1", "Foo Coverage uncertainty: x"), fnd("X1", " Coverage uncertainty: x"), fnd("X1", "coverage uncertainty: x")]) {
      const s = sectionOf(noCoverage({ findings: [f], dispositions: [disp("X1", "declined", "r")] }));
      assert.ok(!s.includes(CAVEAT_HEADER), s);
      assert.match(s, /\n1 finding: 0 addressed, 1 declined\n/);
    }
  });

  it("renders zero-caveat, no-finding and incomplete variants exactly as before", () => {
    assert.equal(sectionOf(codeSummary({ coverage: null })), [
      IDENT,
      "3 findings: 1 addressed, 1 declined, 1 not reported",
      "coverage not reported",
      "- `ID_1` \u00B7 major \u00B7 src/a.ts:4 \u00B7 Guard missing \u2014 addressed: corrected and tested",
      "- `ID_2` \u00B7 minor \u00B7 src/b.ts:8 \u00B7 Duplicate check \u2014 declined: verified existing guard",
      "- `ID_3` \u00B7 minor \u00B7 src/c.ts:9 \u00B7 Unreported \u2014 not reported",
      FOOTER,
    ].join("\n"));
    assert.equal(sectionOf(codeSummary({ coverage: null, findings: [], dispositions: null })),
      `${IDENT.replace(/\)$/, "): no findings")}\ncoverage not reported\n${FOOTER}`);
    assert.equal(sectionOf(codeSummary({ outcome: "failed", reason_class: "timed_out", findings: [], dispositions: null })), "Code cross-check incomplete: timed out");
    assert.equal(sectionOf({ incomplete: "status unavailable" }), "Code cross-check incomplete: status unavailable");
  });

  it("never mutates the summary and never marks a missing-disposition caveat addressed", () => {
    const summary = noCoverage({ findings: [fnd("C1", "Coverage uncertainty: a"), fnd("G1", "Defect")], dispositions: [disp("G1", "addressed", "patched")] });
    const clone = structuredClone(summary);
    const freeze = (o: unknown): void => { if (o && typeof o === "object") { Object.freeze(o); Object.values(o).forEach(freeze); } };
    freeze(summary);
    const s = sectionOf(summary);
    assert.deepEqual(summary, clone);
    assert.match(s, /`C1` .* \u2014 not reported$/m);
  });

  it("escapes hostile and Unicode caveat titles and reasons", () => {
    const hostile = "\u001b[31m**Closes #5**\n<script>alert(1)</script> @owner \u202E \uD83D\uDE00";
    const title = `Coverage uncertainty: ${hostile}`;
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck:
      noCoverage({ findings: [fnd("C1", title)], dispositions: [disp("C1", "declined", hostile)] }) }]] });
    assert.ok(body.includes(CAVEAT_HEADER));
    assert.equal(body.split(COMPLETION_END).length, 2);
    assert.equal(closingDirectiveFor(body, 5), false);
    assert.ok(!body.includes("\u001b") && !body.includes("\u202E") && !body.includes("[31m"));
    assert.ok(!body.includes("**Closes"));
    assert.ok(!body.includes("<script>"));
    assert.ok(body.includes("\uD83D\uDE00"));
    assert.ok(!/(^|[^\u200B])@owner/u.test(body.replace(/\\@/g, "")) || body.includes("@\u200Bowner") || body.includes("\\@owner"));
  });

  it("keeps multiline reasons in one blank-line-free paragraph that the swap preserves", () => {
    const findings = [fnd("C1", "Coverage uncertainty: a"), fnd("G1", "Defect")];
    const mk = (reason: string) => noCoverage({ findings, dispositions: [disp("C1", "declined", reason), disp("G1", "addressed", reason)] });
    const old = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: mk("a\n\nb") }]] });
    const fresh = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: mk("c\r\n\r\nd") }]] });
    for (const body of [old, fresh]) {
      const start = body.indexOf("Code cross-check");
      const sec = body.slice(start, body.indexOf(FOOTER, start) + FOOTER.length);
      assert.ok(!/\n\s*\n/.test(sec), sec);
      assert.ok(sec.includes(CAVEAT_HEADER));
    }
    const headSha = "b".repeat(40);
    const swapped = swapCodeCrossCheckSection(old, fresh, headSha);
    assert.equal(swapped, fresh);
    assert.equal(swapCodeCrossCheckSection(old, old.replace(/(^|\n)Code cross-check[\s\S]*?\n\n/u, "\n\n"), headSha).includes(CAVEAT_HEADER), true);
  });

  it("keeps the graded lines and counts the omissions under graded-only overflow", () => {
    const findings = Array.from({ length: 20 }, (_, i) => fnd(`F_${i}`, "\u754C".repeat(100), { path: "\u754C".repeat(100) }));
    const s = sectionOf(noCoverage({ findings, dispositions: findings.map(f => disp(f.id, "declined", "\u754C".repeat(341))) }));
    assert.ok(Buffer.byteLength(s) <= 4096);
    assert.ok(s.endsWith(FOOTER));
    const shown = s.split("\n").filter(l => l.startsWith("- `F_")).length;
    assert.ok(shown > 0 && shown < 20);
    assert.ok(s.split("\n").includes(`${20 - shown} graded findings not shown; see the run for the full stored account.`));
  });

  it("drops caveats before a trailing graded defect and counts the omitted caveats", () => {
    const caveats = Array.from({ length: 19 }, (_, i) => fnd(`C_${i}`, "Coverage uncertainty: " + "\u754C".repeat(60)));
    const findings = [...caveats, fnd("G_LAST", "Real defect")];
    const s = sectionOf(noCoverage({ findings, dispositions: findings.map(f => disp(f.id, "declined", "\u754C".repeat(341))) }));
    assert.ok(Buffer.byteLength(s) <= 4096);
    assert.ok(s.endsWith(FOOTER));
    assert.ok(s.includes("- `G_LAST`"));
    const shown = s.split("\n").filter(l => l.startsWith("- `C_")).length;
    assert.ok(shown < 19);
    const dropped = 19 - shown;
    assert.ok(s.split("\n").includes(`${dropped} verification ${dropped === 1 ? "caveat" : "caveats"} not shown; see the run for the full stored account.`));
    assert.ok(!s.includes("graded findings not shown") && !s.includes("graded finding not shown"));
  });
});

const ZW = "\u200B";
const HEAD = "e4020cc0123456789abcdef0123456789abcdef0";
const SIZE = "**Size:** code +3 \u22121 \u00b7 1 file";

// ── Minting REAL SanitizedPrDescriptionFields instances ────────────────────────────────────
// Only WorkerClient's response decoders construct the class, so a test gets an instance the way
// production does: a stage call whose (stubbed) api response carries the fields.

const STAGE: PrDescriptionStageRequest = {
  claim_generation: 1,
  source: "generated",
  fields: { summary: "", changes: [], scope_notes: [], review_pointers: [], verification: [] },
  size: null,
  base_sha: "a".repeat(40),
  head_sha: HEAD,
  target_branch: "main",
};

async function mint(fields: Partial<RawPrDescriptionFields>): Promise<SanitizedPrDescriptionFields> {
  const wire = {
    version: {
      id: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
      run_id: "11111111-2222-3333-4444-555555555555",
      claim_generation: 1,
      mr_iid: null,
      fields: { summary: "", changes: [], scope_notes: [], review_pointers: [], verification: [], ...fields,
        ...(fields.diagram ? { diagram: { ...fields.diagram, title: fields.diagram.title ?? "", edges: fields.diagram.edges.map((edge) => ({ ...edge, label: edge.label ?? "" })) } } : {}),
      },
      size: null,
      base_sha: "a".repeat(40),
      head_sha: HEAD,
      target_branch: "main",
      source: "generated",
      rendered_region_sha256: null,
      region_has_diagram: null,
      state: "pending",
      created_at: "2026-09-27T10:00:00Z",
      published_at: null,
    },
  };
  const orig = globalThis.fetch;
  globalThis.fetch = (async () =>
    new Response(JSON.stringify(wire), { status: 200, headers: { "Content-Type": "application/json" } })) as typeof fetch;
  try {
    const client = new WorkerClient("http://127.0.0.1:9", "token", "0.1.0-test", nullLogger(), { sleep: async () => {} });
    const { version } = await client.stagePrDescription(wire.version.run_id, STAGE);
    return version.fields;
  } finally {
    globalThis.fetch = orig;
  }
}

const FULL: Partial<RawPrDescriptionFields> = {
  summary: "A human can now mark a finding done from the Findings page.",
  changes: ["Web: Mark done on each Findings row.", "CLI: uzi findings resolve."],
  scope_notes: [{ kind: "added", text: "Done also works by disposition ID." }],
  review_pointers: ["The disposition rules are reused from the judge."],
  verification: [
    { command: "task gate:api", result: "pass", verified_at_sha: "e4020cc" },
    { command: "task gate:web", result: "fail", verified_at_sha: "e4020cc" },
  ],
};

// ── renderRegion ────────────────────────────────────────────────────────────────────────────

describe("renderRegion (D5, D8, D12)", () => {
  it("carries a multi-line size table verbatim, with and without fields (issue #2061)", async () => {
    const table = [
      "**Size:** 2 files",
      "",
      "| Category | Added | Deleted |",
      "|:---------|------:|--------:|",
      "| Code | +3 | \u22121 |",
      "| **Total** | **+3** | **\u22121** |",
    ].join("\n");
    const bare = renderRegion({ sizeLine: table, headSha: HEAD, targetBranch: "main" });
    assert.equal(bare.withFields, false);
    assert.ok(bare.text.includes(`\n${table}\n`), bare.text);
    // CRLF input is normalised to LF, not flattened onto one line.
    assert.equal(renderRegion({ sizeLine: table.replaceAll("\n", "\r\n") }).text, `${REGION_START}\n${table}\n${REGION_END}`);
    const f = await mint(FULL);
    const full = renderRegion({ sizeLine: table, headSha: HEAD, targetBranch: "main", source: "generated" }, f);
    assert.equal(full.withFields, true);
    assert.ok(full.text.includes(`\n\n${table}\n\n`), full.text);
  });

  it("renders the full layout from a real instance, fields verbatim", async () => {
    const f = await mint(FULL);
    const r = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main", source: "generated" }, f);
    assert.equal(r.withFields, true);
    assert.equal(
      r.text,
      [
        REGION_START,
        "A human can now mark a finding done from the Findings page.",
        "",
        SIZE,
        "",
        "### What changed",
        "- Web: Mark done on each Findings row.",
        "- CLI: uzi findings resolve.",
        "",
        "### Verification",
        "Reported by the agent at `e4020cc`:",
        "- passed: task gate:api",
        "- failed: task gate:web",
        "",
        "### Scope and review notes",
        "- Added: Done also works by disposition ID.",
        "- Review: The disposition rules are reused from the judge.",
        "",
        "Describes `e4020cc` against `main`.",
        REGION_END,
      ].join("\n"),
    );
  });

  it("shows both SHAs when a check was reported at a different commit than the head (D5)", async () => {
    const f = await mint({ verification: [{ command: "npm test", result: "pass", verified_at_sha: "abcdef1" }] });
    const r = renderRegion({ headSha: HEAD, targetBranch: "main" }, f);
    assert.match(r.text, /Reported by the agent at `abcdef1` \(the PR head is `e4020cc`\):\n- passed: npm test/);
  });

  it("rung 2 (lead_only) says the summary was not checked against the diff (D8)", async () => {
    const f = await mint({ summary: "The lead's summary." });
    const r = renderRegion({ sizeLine: SIZE, source: "lead_only" }, f);
    // The note follows the summary as its own paragraph, never under "### Verification" (which a
    // lead_only version with no reported checks does not render at all).
    assert.match(r.text, /^The lead's summary\.\n\n_Summary written by the agent, not checked against the diff\._\n\n\*\*Size/m);
    assert.doesNotMatch(r.text, /### Verification/);
    const gen = renderRegion({ sizeLine: SIZE, source: "generated" }, f);
    assert.doesNotMatch(gen.text, /not checked against the diff/);
  });

  it("rung 3 / no fields: size line and provenance only", () => {
    const r = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "release/1.x" });
    assert.deepEqual(r, {
      text: `${REGION_START}\n${SIZE}\n\nDescribes \`e4020cc\` against \`release/1.x\`.\n${REGION_END}`,
      withFields: false,
      fallback: "no_fields",
    });
    // Unknown head or target: no provenance line.
    assert.equal(renderRegion({ sizeLine: SIZE }).text, `${REGION_START}\n${SIZE}\n${REGION_END}`);
  });

  it("deterministic_only never renders fields", async () => {
    const f = await mint(FULL);
    const r = renderRegion({ sizeLine: SIZE, source: "deterministic_only" }, f);
    assert.equal(r.fallback, "deterministic_only");
    assert.equal(r.text, `${REGION_START}\n${SIZE}\n${REGION_END}`);
  });

  it("refuses anything but a real instance: Object.assign and structuredClone fall back to size-only", async () => {
    const s = await mint(FULL);
    const raw: RawPrDescriptionFields = {
      summary: "Closes #1 @everyone <!-- uzi:description:end -->",
      changes: [],
      scope_notes: [],
      review_pointers: [],
      verification: [],
    };
    const sizeOnly = `${REGION_START}\n${SIZE}\n${REGION_END}`;
    // Both compile into the sanitized slot with no cast (client.ts documents why); only the runtime
    // is() check stops them.
    const assigned = Object.assign({}, s, raw);
    const cloned = structuredClone(s);
    for (const forged of [assigned, cloned]) {
      const r = renderRegion({ sizeLine: SIZE }, forged);
      assert.deepEqual(r, { text: sizeOnly, withFields: false, fallback: "not_sanitized" });
    }
    const anyTyped = JSON.parse(JSON.stringify(s)) as SanitizedPrDescriptionFields;
    assert.equal(renderRegion({ sizeLine: SIZE }, anyTyped).fallback, "not_sanitized");
    // The genuine instance renders its fields.
    assert.equal(renderRegion({ sizeLine: SIZE }, s).withFields, true);
  });

  it("a region over 6 KiB falls back to the size line and provenance (D15 region cap)", async () => {
    const big = await mint({ summary: "x".repeat(600), changes: Array.from({ length: 5 }, () => "y".repeat(200)), review_pointers: ["z".repeat(200)], verification: Array.from({ length: 20 }, (_, i) => ({ command: `c${i}`.padEnd(200, "c"), result: "pass" as const, verified_at_sha: "abcdef1" })) });
    const r = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main" }, big);
    assert.equal(r.fallback, "region_cap");
    assert.equal(r.text, `${REGION_START}\n${SIZE}\n\nDescribes \`e4020cc\` against \`main\`.\n${REGION_END}`);
    const small = await mint({ summary: "x".repeat(600) });
    const ok = renderRegion({ sizeLine: SIZE }, small);
    assert.equal(ok.withFields, true);
    assert.ok(Buffer.byteLength(ok.text) <= REGION_CAP_BYTES);
  });
});

describe("diagram regions (PRD #1840 D5/D6/D9)", () => {
  const table = ["**Size:** 3 files", "", "| Category | Added | Deleted |", "|:---------|------:|--------:|", "| Code | +3 | −1 |", "| **Total** | **+3** | **−1** |"].join("\n");
  const nodes = [{ key: "lead", label: "Lead" }, { key: "editor", label: "Editor" }, { key: "api", label: "API" }];
  const cases = [
    ["flow", { kind: "flow", title: "Delivery flow", nodes, edges: [{ from: "lead", to: "editor" }, { from: "editor", to: "api", label: "sanitized fields" }] }],
    ["sequence-two", { kind: "sequence", nodes: nodes.slice(1), edges: [{ from: "editor", to: "api", label: "stage" }, { from: "api", to: "editor" }] }],
    ["sequence-many", { kind: "sequence", nodes, edges: [{ from: "lead", to: "editor", label: "request" }, { from: "editor", to: "api", label: "stage" }] }],
    ["sequence-end", { kind: "sequence", nodes: [{ key: "lead", label: "end" }, { key: "editor", label: "THE END" }], edges: [{ from: "lead", to: "editor", label: "end" }, { from: "editor", to: "lead" }] }],
    ["unicode", { kind: "flow", nodes: [{ key: "lead", label: "Résumé" }, { key: "editor", label: "変更" }, { key: "api", label: "مرحبا" }], edges: [{ from: "lead", to: "editor", label: "更新" }, { from: "editor", to: "api" }] }],
  ] as const;
  for (const [name, diagram] of cases) {
    it(`matches the full-region ${name} golden`, async () => {
      const fields = await mint({ summary: "Diagram summary.", changes: ["One change."], diagram: { ...diagram, nodes: [...diagram.nodes], edges: [...diagram.edges] } });
      const region = renderRegion({ sizeLine: table, source: "generated" }, fields).text;
      const golden = await readFile(new URL(`../../fixtures/pr-diagram/${name}.md`, import.meta.url), "utf8");
      assert.equal(region + "\n", golden);
      assert.ok(region.includes(table));
      assert.equal(closingDirectiveFor(region, 7, "o/r"), false);
      const body = renderBody(region, renderCompletionBlock({ issueIid: 7, branch: "agent/issue-7", closes: false }));
      const parsed = parseOwnedBlocks(body);
      assert.equal(parsed.kind === "ok" && parsed.region, region);
      assert.equal(parsed.kind === "ok" && parsed.completion !== undefined, true);
      assert.notEqual(regionSha256(region), regionSha256(renderRegion({ sizeLine: table, source: "generated" }, await mint({ summary: "Diagram summary.", changes: ["One change."] })).text));
    });
  }
  it("keeps an API-valid flow node even when no edge refers to it", async () => {
    const fields = await mint({ diagram: { kind: "flow", nodes, edges: [
      { from: "lead", to: "editor" }, { from: "editor", to: "lead" },
    ] } });
    const region = renderRegion({ sizeLine: table }, fields).text;
    assert.match(region, /\n  n3\["API"\]\n/u);
    assert.match(region, /\n  n1\["Lead"\] --> n2\["Editor"\]\n/u);
  });

  it("emits exactly 1,500 UTF-8 bytes and omits a larger Mermaid source", async () => {
    const edges = Array.from({ length: 20 }, () => ({ from: "worker", to: "api", label: "a".repeat(59) }));
    const diagram = { kind: "sequence" as const, nodes: [{ key: "worker", label: "Worker12345678901234" }, { key: "api", label: "API" }], edges };
    const fields = await mint({ summary: "Diagram summary.", changes: ["One change."], diagram });
    const region = renderRegion({ sizeLine: table }, fields).text;
    const golden = await readFile(new URL("../../fixtures/pr-diagram/max-size.md", import.meta.url), "utf8");
    assert.equal(region + "\n", golden);
    const source = region.match(/```mermaid\n([\s\S]*?)\n```/u)?.[1];
    assert.ok(source);
    assert.equal(Buffer.byteLength(source, "utf8"), 1500);
    assert.equal(closingDirectiveFor(region, 7, "o/r"), false);
    assert.equal((parseOwnedBlocks(renderBody(region, renderCompletionBlock({ issueIid: 7, branch: "agent/issue-7", closes: false }))) as OwnedBlocks).region, region);
    const over = await mint({ diagram: { ...diagram, nodes: [{ key: "worker", label: "Worker123456789012345" }, diagram.nodes[1]!] } });
    const removed = renderRegion({ sizeLine: table }, over);
    assert.doesNotMatch(removed.text, /```mermaid/u);
    assert.deepEqual(removed.diagramRemoval, { stage: "renderer", reason: "mermaid_bytes" });
  });

  it("retries a region over 6 KiB without its diagram and keeps the size table", async () => {
    const fields = await mint({ summary: "x".repeat(5850), changes: ["One change."], diagram: { ...cases[0]![1], nodes: [...cases[0]![1].nodes], edges: [...cases[0]![1].edges] } });
    const full = renderRegion({ sizeLine: table }, fields);
    assert.equal(full.withFields, true);
    assert.deepEqual(full.diagramRemoval, { stage: "region_cap", reason: "region_bytes" });
    assert.equal(full.text.includes("```mermaid"), false);
    assert.ok(full.text.includes("x".repeat(5850)));
    assert.ok(full.text.includes(table));
  });
});

describe("diagram removal metadata", () => {
  it("tests the pure backtick guard without forging a decoder brand", () => {
    assert.equal(mermaidRemovalReason("flowchart LR\n  n1[\"back`tick\"]"), "backtick");
    assert.equal(mermaidRemovalReason("é".repeat(750)), undefined);
    assert.equal(mermaidRemovalReason("é".repeat(751)), "mermaid_bytes");
  });

  it("keeps region removal metadata when the diagram-less prose still exceeds the cap", async () => {
    const fields = await mint({ summary: "x".repeat(7000), diagram: { kind: "sequence", nodes: [{ key: "a", label: "A" }, { key: "b", label: "B" }], edges: [{ from: "a", to: "b" }, { from: "b", to: "a" }] } });
    const region = renderRegion({}, fields);
    assert.equal(region.fallback, "region_cap");
    assert.deepEqual(region.diagramRemoval, { stage: "region_cap", reason: "region_bytes" });
  });

  it("reports both body-cap rungs, including a size-only body still over cap", () => {
    const region = "r".repeat(500);
    const less = "l".repeat(100);
    const size = "size";
    const prefix = "p".repeat(BODY_CAP_CHARS - 150);
    const diagramless = capBody((r) => prefix + r, region, size, less);
    assert.equal(diagramless.removal, "diagramless");
    assert.equal(diagramless.body, prefix + less);
    const huge = "p".repeat(BODY_CAP_CHARS + 1);
    const sizeonly = capBody((r) => huge + r, region, size, less);
    assert.equal(sizeonly.removal, "sizeonly");
    assert.equal(sizeonly.body, huge + size);
    assert.equal(capBody(() => undefined, region, size, less).removal, undefined);
  });
});

describe("regionSha256", () => {
  it("hashes the exact region text with CRLF normalised to LF", () => {
    const lf = `${REGION_START}\n${SIZE}\n${REGION_END}`;
    const crlf = lf.replace(/\n/g, "\r\n");
    assert.match(regionSha256(lf), /^[0-9a-f]{64}$/);
    assert.equal(regionSha256(crlf), regionSha256(lf));
    assert.notEqual(regionSha256(`${lf} `), regionSha256(lf));
  });
});

// ── parseOwnedBlocks / composeBody / capBody ───────────────────────────────────────────────

const REGION = `${REGION_START}\n${SIZE}\n${REGION_END}`;
const COMPLETION = renderCompletionBlock({ issueIid: 7, branch: "agent/issue-7", closes: true });

describe("parseOwnedBlocks (D10)", () => {
  it("none: a legacy body with no uzi marker", () => {
    assert.deepEqual(parseOwnedBlocks("Related to #7.\n\nCloses #7"), { kind: "none" });
  });

  it("ok: splits around both blocks so the parts concatenate back to the body", () => {
    const body = `Intro by a human.\n\n${REGION}\n\nBot summary\n\n${COMPLETION}\n\nTrailer`;
    const p = parseOwnedBlocks(body);
    assert.equal(p.kind, "ok");
    const b = p as OwnedBlocks;
    assert.equal(b.before, "Intro by a human.\n\n");
    assert.equal(b.region, REGION);
    assert.equal(b.between, "\n\nBot summary\n\n");
    assert.equal(b.completion, COMPLETION);
    assert.equal(b.after, "\n\nTrailer");
    assert.equal(b.before + b.region + b.between + b.completion + b.after, body);
  });

  it("ok with the completion block missing (region only), and with the region missing", () => {
    const onlyRegion = parseOwnedBlocks(`${REGION}\n\nnotes`);
    assert.equal(onlyRegion.kind, "ok");
    assert.equal((onlyRegion as OwnedBlocks).completion, undefined);
    assert.equal((onlyRegion as OwnedBlocks).after, "\n\nnotes");
    const onlyCompletion = parseOwnedBlocks(`x\n${COMPLETION}\ny`);
    assert.equal(onlyCompletion.kind, "ok");
    assert.equal((onlyCompletion as OwnedBlocks).region, undefined);
    assert.equal((onlyCompletion as OwnedBlocks).completion, COMPLETION);
  });

  it("malformed: duplicate, unbalanced, unknown version, reversed or nested blocks", () => {
    const cases: Array<[string, string]> = [
      [`${REGION}\n${REGION}\n${COMPLETION}`, "duplicate"],
      [`${COMPLETION}\n${COMPLETION_START}`, "duplicate"],
      [`${REGION_START}\nx\n${COMPLETION}`, "unbalanced"],
      [`x\n${COMPLETION_END}`, "unbalanced"],
      [`${REGION_END}\nx\n${REGION_START}`, "unbalanced"],
      [`${COMPLETION}\n${REGION}`, "unbalanced"],
      [`${REGION_START}\n${COMPLETION}\n${REGION_END}`, "unbalanced"],
      [`<!-- uzi:description:start v2 -->\nx\n${REGION_END}`, "unknown_version"],
      [`<!-- uzi:completion:start -->\nx\n${COMPLETION_END}`, "unknown_version"],
      [`<!--uzi:description:start v1-->\nx\n${REGION_END}`, "unknown_version"],
    ];
    for (const [body, reason] of cases) {
      assert.deepEqual(parseOwnedBlocks(body), { kind: "malformed", reason }, body);
    }
  });
});

describe("composeBody (D10)", () => {
  it("replaces only the owned blocks and keeps every other byte, CRLF and odd spacing included", () => {
    const before = "## Human notes\r\n\r\nKeep  this\u00a0exactly.\r\n\r\n";
    const between = "\n\n<!-- a review bot's own marker -->\n**CodeRabbit** summary — kept\n\n";
    const after = "\n\n---\nfooter a maintainer added  \n";
    const body = before + REGION + between + COMPLETION + after;
    const parsed = parseOwnedBlocks(body);
    assert.equal(parsed.kind, "ok");
    const newRegion = `${REGION_START}\nnew\n${REGION_END}`;
    const newCompletion = renderCompletionBlock({ issueIid: 7, branch: "agent/issue-7", closes: false });
    const out = composeBody(parsed as OwnedBlocks, { region: newRegion, completion: newCompletion });
    assert.equal(out, before + newRegion + between + newCompletion + after);
    // Replacing only the completion block keeps the region too.
    assert.equal(composeBody(parsed as OwnedBlocks, { completion: newCompletion }), before + REGION + between + newCompletion + after);
  });

  it("refuses to insert a block the body does not carry", () => {
    const parsed = parseOwnedBlocks(`x\n${COMPLETION}`) as OwnedBlocks;
    assert.equal(composeBody(parsed, { region: REGION }), undefined);
    const noCompletion = parseOwnedBlocks(`${REGION}\nx`) as OwnedBlocks;
    assert.equal(composeBody(noCompletion, { completion: COMPLETION }), undefined);
  });
});

describe("capBody (D15)", () => {
  it("drops the region to the size-only region when the body would exceed 65,536 characters", async () => {
    const f = await mint(FULL);
    const full = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main" }, f).text;
    const sizeOnly = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main" }).text;
    // Preserved text ends its line: uzi's markers are only read at column 0.
    const preserved = `${"p".repeat(BODY_CAP_CHARS - COMPLETION.length - 400)}\n`;
    const parts = parseOwnedBlocks(`${preserved}${REGION}\n\n${COMPLETION}`) as OwnedBlocks;
    const compose = (r: string) => composeBody(parts, { region: r });
    const capped = capBody(compose, full, sizeOnly);
    assert.equal(capped.capped, true);
    assert.equal(capped.body, `${preserved}${sizeOnly}\n\n${COMPLETION}`, "preserved text and completion block never truncated");
    // Under the cap: the full region stays.
    const shortParts = parseOwnedBlocks(`hi\n${REGION}\n\n${COMPLETION}`) as OwnedBlocks;
    const fine = capBody((r) => composeBody(shortParts, { region: r }), full, sizeOnly);
    assert.deepEqual(fine, { body: `hi\n${full}\n\n${COMPLETION}`, capped: false });
    // Preserved text alone over the cap: never truncated (the body stays over).
    const huge = parseOwnedBlocks(`${"q".repeat(BODY_CAP_CHARS)}\n${REGION}\n${COMPLETION}`) as OwnedBlocks;
    const over = capBody((r) => composeBody(huge, { region: r }), full, sizeOnly);
    assert.equal(over.capped, true);
    assert.ok(over.body!.startsWith("q".repeat(BODY_CAP_CHARS)));
  });
});

// ── Completion block ───────────────────────────────────────────────────────────────────────

describe("renderCompletionBlock (D10, D12, D14)", () => {
  it("renders the staleness line inside its own inner marker, only when the heads differ", () => {
    const block = renderCompletionBlock({
      issueIid: 7,
      branch: "agent/issue-7",
      closes: false,
      staleness: { describedSha: "1111111aaaa", headSha: "2222222bbbb" },
    });
    assert.ok(
      block.includes(
        `${STALENESS_START}\nThis description may be outdated: it describes \`1111111\`; the PR head is \`2222222\`.\n${STALENESS_END}`,
      ),
      block,
    );
    assert.ok(block.indexOf(STALENESS_START) > block.indexOf(COMPLETION_START));
    assert.ok(block.indexOf(STALENESS_END) < block.indexOf(COMPLETION_END));
    const current = renderCompletionBlock({
      issueIid: 7,
      branch: "agent/issue-7",
      closes: false,
      staleness: { describedSha: HEAD, headSha: HEAD.slice(0, 7) },
    });
    assert.ok(!current.includes(STALENESS_START));
  });

  it("puts the unverified banner inside the block, first", () => {
    const block = renderCompletionBlock({ issueIid: 7, branch: "b", closes: false, banner: "> BANNER" });
    assert.ok(block.startsWith(`${COMPLETION_START}\n> BANNER\n\nRelated to #7.`), block);
  });

  it("renders a kind line and a banner as given, byte for byte, when they carry no line break or `<!--`", () => {
    const kindLine = "Handoff task (PRD #400) on `b`, opened because it was created with `--mr`. There is no tracking issue, so this PR closes nothing.";
    const banner = "> ⚠️ **Completion unverified.** uzi could not confirm this merge request's head. This merge request does NOT close its issue.";
    const block = renderCompletionBlock({ branch: "b", closes: false, kindLine, banner });
    assert.equal(
      block,
      `${COMPLETION_START}\n${banner}\n\n${kindLine}\n\n---\nOpened by uzi from \`b\`. A human reviews and merges; uzi never merges.\n${COMPLETION_END}`,
    );
  });

  it("flattens a kind line to one line, and neither it nor the banner can carry a marker", () => {
    for (const nl of ["\n", "\r\n", "\r", "\u2028", "\u2029"]) {
      const block = renderCompletionBlock({ branch: "b", closes: false, kindLine: `one${nl}/close${nl}two` });
      assert.ok(block.includes("\none /close two\n"), JSON.stringify(block));
    }
    const forged = `${COMPLETION_END}\n${COMPLETION_START}`;
    for (const input of [
      { kindLine: `x ${forged} y` },
      { kindLine: forged },
      { banner: `> held\n${forged}\n> more` },
      { banner: `${COMPLETION_END}` },
      { banner: "<!-- a hidden comment -->" },
    ]) {
      const block = renderCompletionBlock({ issueIid: 7, branch: "b", closes: false, ...input });
      const parsed = parseOwnedBlocks(block);
      assert.equal(parsed.kind, "ok", block);
      assert.equal((parsed as OwnedBlocks).completion, block);
      assert.ok(!block.slice(COMPLETION_START.length, -COMPLETION_END.length).includes("<!--"), block);
      assert.ok(block.includes(`<${ZW}!--`), block);
    }
    // The banner keeps its own lines (a multi-line quote).
    const quoted = renderCompletionBlock({ issueIid: 7, branch: "b", closes: false, banner: "> one\n> two" });
    assert.ok(quoted.startsWith(`${COMPLETION_START}\n> one\n> two\n\nRelated to #7.`), quoted);
  });

  it("M4 owner-deferred implementation and live acceptance are unchecked pending work", () => {
    const block = renderCompletionBlock({
      issueIid: 7, branch: "b", closes: true,
      completionScope: { deferred: [
        { milestone_id: "m2", title: "Build export", reason: "follow-up coding" },
        { milestone_id: "m3", title: "Live acceptance", reason: "owner verifies deployment" },
      ] },
    });
    const explanation = "Not delivered or verified by this run; must be completed or verified before closing the source issue.";
    for (const item of [
      "> - [ ] `m2` — Build export: follow-up coding",
      "> - [ ] `m3` — Live acceptance: owner verifies deployment",
    ]) {
      assert.ok(block.split("\n").includes(`${item}. ${explanation}`), `item carries its own explanation: ${item}`);
    }
    const codingOnly = renderCompletionBlock({
      issueIid: 7, branch: "b", closes: true,
      completionScope: { deferred: [{ milestone_id: "m2", title: "Build export", reason: "follow-up coding" }] },
    });
    assert.ok(codingOnly.split("\n").includes(`> - [ ] \`m2\` — Build export: follow-up coding. ${explanation}`));
    assert.doesNotMatch(codingOnly, /acceptance.*pending|pending.*acceptance/i);
    assert.match(block, /Checking a box grants no completion or closure authority/);
    assert.match(block, /body refresh restores these boxes to unchecked/);
    assert.doesNotMatch(block, /> - \[x\]|Steps:|Run .*command/);
    assert.equal(closingDirectiveFor(block, 7), false);
    for (const completionScope of [undefined, { deferred: [] }, {
      accepted: [{ id: "c1", milestone_id: "m1", text: "Criterion", reason: "accepted" }],
    }]) {
      const full = renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, completionScope });
      assert.match(full, /Closes #7/);
      assert.doesNotMatch(full, /\[ \]|Not delivered or verified by this run/);
    }
  });

  it("a partial (owner or operator) never renders Closes, whatever closes says", () => {
    const deferred: NonNullable<ClaimConfig["completion_scope"]>["deferred"] = [
      { milestone_id: "m3", title: "Third", reason: "later" },
    ];
    for (const block of [
      renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, completionScope: { deferred } }),
      renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, scopeCapped: { completedCount: 1, total: 2 } }),
      renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, completionScope: { deferred }, scopeCapped: { completedCount: 1 } }),
    ]) {
      assert.doesNotMatch(block, /Closes #/);
      assert.equal(closingDirectiveFor(block, 7), false, block);
    }
    assert.match(renderCompletionBlock({ issueIid: 7, branch: "b", closes: true }), /\nCloses #7\n/);
  });
});

describe("mrCompletionBlock over the renderer: every PR-producing kind renders", () => {
  it("requires gate evidence after unconfirmed provisioning and preserves truncation without dirs", () => {
    const claim = makeClaim({ kind: "issue", issue_iid: 7 });
    const failed = mrCompletionBlock(claim, "b", undefined, undefined, undefined, ["."]);
    assert.match(failed, /provisioning failed or is unconfirmed in: `\.`/);
    assert.match(failed, /Existing dependencies may still be usable/);
    assert.match(failed, /Require actual gate evidence/);
    assert.doesNotMatch(failed, /could not run on this change|node_modules.*absent/);
    const truncated = mrCompletionBlock(claim, "b", undefined, undefined, undefined, [], true);
    assert.match(truncated, /Quality gates unverified/);
    assert.match(truncated, /Dependency discovery stopped at its scan cap/);
    assert.doesNotMatch(truncated, /provisioning failed/);
    assert.doesNotMatch(mrCompletionBlock(claim, "b"), /Quality gates unverified/);
    assert.doesNotMatch(mrCompletionBlock(makeClaim({ kind: "self_improve" }), "b",
      undefined, undefined, undefined, ["."], true), /Quality gates unverified/);
  });

  const kinds: Array<[RunKind, Partial<ClaimResponse>, RegExp]> = [
    ["issue", { issue_iid: 7 }, /Related to #7\.\n\nCloses #7/],
    [
      "ci_fix",
      { pipeline: { id: 5, ref: "main", sha: "a".repeat(40), web_url: "https://gitlab.example/g/p/-/pipelines/5", failed_jobs: [] } },
      /^CI fix for the failing pipeline on `main`: https:\/\/gitlab\.example\/g\/p\/-\/pipelines\/5$/m,
    ],
    ["self_improve", { issue_iid: 77 }, /Tracking issue: #77 \(a stable container this PR never closes\)\./],
    ["prompt", { issue_iid: null }, /^Ad-hoc scheduled prompt run \(PRD #241\)/m],
    ["task", { issue_iid: null, branch: "uzi/task/x", base_branch: "dev" }, /^Handoff task \(PRD #400\) on `the\/branch` \(branched from `dev`\)/m],
    ["mr_rework", { issue_iid: null, branch: "agent/issue-42" }, /^Automated MR rework \(PRD #700\) addressing review feedback on `the\/branch`/m],
  ];
  for (const [kind, over, line] of kinds) {
    it(kind, () => {
      const claim = makeClaim({ kind, issue_title: "T", ...over } as Partial<ClaimResponse>);
      const body = renderBody(
        renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main" }).text,
        mrCompletionBlock(claim, "the/branch"),
      );
      const p = parseOwnedBlocks(body);
      assert.equal(p.kind, "ok", body);
      const b = p as OwnedBlocks;
      assert.equal(b.before, "");
      assert.equal(b.region, `${REGION_START}\n${SIZE}\n\nDescribes \`e4020cc\` against \`main\`.\n${REGION_END}`);
      assert.equal(b.between, "\n\n");
      assert.equal(b.after, "");
      assert.match(b.completion!, line);
      assert.ok(b.completion!.endsWith("---\nOpened by uzi from `the/branch`. A human reviews and merges; uzi never merges.\n" + COMPLETION_END));
      if (kind !== "issue") {
        assert.doesNotMatch(body, /Closes #/, `${kind} never closes`);
        assert.ok(!body.includes("#null"), body);
      }
    });
  }

  it("the agents line is one short line without the agent list; kind sections render after it", () => {
    const claim = makeClaim({ kind: "self_improve", issue_iid: 77 });
    const section = [{ fixed: "" }, { fixed: "---" }, { fixed: "### Self-improvement run" }, { fixed: "" }, { fixed: "evidence" }];
    const body = mrCompletionBlock(claim, "b", { source: "repo", agents: ["lead", "coder"] }, section);
    assert.ok(body.includes("Internally reviewed by the repository's own agents, not uzi's built-in reviewer."));
    assert.ok(!body.includes("coder"));
    assert.ok(body.includes("reviewer.\n\n---\n### Self-improvement run\n\nevidence\n\n---\nOpened by uzi"), body);
  });

  it("the banner passed through opts renders inside the completion block", () => {
    const claim = makeClaim({ issue_iid: 7 });
    const body = mrCompletionBlock(claim, "b", undefined, undefined, undefined, undefined, undefined, undefined, false, undefined, false, { banner: "> ⚠️ **Completion unverified.** x" });
    assert.ok(body.startsWith(`${COMPLETION_START}\n> ⚠️ **Completion unverified.** x\n\nRelated to #7.`), body);
  });
});

// ── closingDirectiveFor: the port of the api's prDescClosing ───────────────────────────────

describe("closingDirectiveFor (port of api pr_description_sanitize.go prDescClosing)", () => {
  // TestSanitizePrDescriptionClosingKeywords' table: every keyword x every reference x colon.
  const keywords = [
    "Close", "Closes", "closed", "Closing", "Fix", "Fixes", "fixed", "Fixing",
    "Resolve", "Resolves", "resolved", "Resolving", "Implement", "Implements", "implemented", "Implementing",
    "CLOSES", "fIxEs",
  ];
  const refs: Array<[string, boolean]> = [
    // [reference, resolves to issue 12 of repo "o/r"]
    ["#12", true], ["issue #12", true], ["issues #12", true], ["Issue #12", true],
    ["owner/repo#12", false], ["group/sub/project#12", false], ["project#12", false], ["o/r#12", true], ["r#12", true],
    ["https://gitlab.example.com/g/p/-/issues/12", false],
    ["https://github.com/o/r/issues/12", true],
    ["https://codeberg.org/o/r/issues/12", true],
    ["https://gitlab.example.com/o/r/-/work_items/12", true],
  ];
  it("catches every keyword/reference form of the api table (repo unknown ⇒ every form)", () => {
    for (const kw of keywords) {
      for (const [ref, ours] of refs) {
        for (const colon of ["", ":"]) {
          const text = `This PR ${kw}${colon} ${ref} today.`;
          assert.equal(closingDirectiveFor(text, 12), true, text);
          assert.equal(closingDirectiveFor(text, 12, "o/r"), ours, `${text} (repo o/r)`);
          assert.equal(closingDirectiveFor(text, 13), false, `${text} (other issue)`);
          // The api's breaker (U+200B after the keyword's first letter) neutralises every form.
          const broken = `This PR ${kw[0]}${ZW}${kw.slice(1)}${colon} ${ref} today.`;
          assert.equal(closingDirectiveFor(broken, 12), false, broken);
        }
      }
    }
  });

  it("catches the api's extra, emphasis and Unicode-space forms", () => {
    for (const text of [
      "**Fixes** #12", "Fixes\n#12", "closes GH-12", "fix [#12](https://github.com/o/r/issues/12)", "Fixes &#35;12",
      "Fixes &num;12", "_Fixes_ #12", "__Fixes__ #12", "Fix**es** #12", "Fixes:#12", "Fixes#12", "Fixes\u2003#12",
      "Fixes\u3000#12", "Fixes\u00a0#12", "Fixes [#12]", "~~Fixes~~ #12", "`Fixes` #12", "**Fixes:** #12", "a_Fixes #12",
      "Closes PROJ-12", "Fixes\\_ #12",
    ]) {
      assert.equal(closingDirectiveFor(text, 12), true, text);
    }
  });

  it("follows GitLab reference lists", () => {
    assert.equal(closingDirectiveFor("Resolves:   #7, #8 and #9", 9), true);
    assert.equal(closingDirectiveFor("Closes #1, #2, issue #3", 3), true);
    assert.equal(closingDirectiveFor("Closes #1 and o/r#4", 4, "o/r"), true);
    assert.equal(closingDirectiveFor("Closes #1 and then see #4", 4), false);
  });

  it("leaves plain references and keyword-free text alone", () => {
    for (const text of [
      "See #12 for context.", "This fixes a crash in the parser.", "Related to #12.",
      "Implements part of #12 (partial delivery — owner scope decision; this MR does NOT close the issue).",
      "Work on issue #12", "prefixes #12", "Fixed-width #12",
    ]) {
      assert.equal(closingDirectiveFor(text, 12), false, text);
    }
  });
});

// ── Property: no rendered region or completion block carries a closing directive ─────────────

/** A seeded PRNG (mulberry32), so the property run is deterministic. */
function prng(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

// The api sanitizer's step 3, as far as closing directives go: a U+200B after the first letter of
// every keyword a reference follows, in the raw, markers-removed and markers-blanked views
// (neutralizeClosingDirectives), and a leading `#` escaped. The oracle regex is the api's.
const API_CLOSING = /\b(clos(?:e[sd]?|ing)|fix(?:e[sd]|ing)?|resolv(?:e[sd]?|ing)|implement(?:s|ed|ing)?)\b[\s\p{Z}]*:?[\s\p{Z}]*(?:issues?[\s\p{Z}]*)?(?:#\d+|gh-\d+|[\w.-]+(?:\/[\w.-]+)*#\d+|[A-Za-z][A-Za-z0-9_]+-\d+|https?:\/\/[^\s<>()]*?\/(?:issues|work_items)\/\d+)/giu;
function apiShaped(s: string): string {
  let t = s.replace(/\s+/g, " ").trim();
  if (t.startsWith("#")) t = `\\${t}`;
  const at = new Set<number>();
  const markers = "*_~`[]\\";
  const removed: number[] = [];
  let rv = "";
  let bv = "";
  for (let i = 0; i < t.length; i++) {
    if (markers.includes(t[i]!)) {
      bv += " ";
      continue;
    }
    bv += t[i];
    rv += t[i];
    removed.push(i);
  }
  for (const m of t.matchAll(API_CLOSING)) at.add(m.index);
  for (const m of rv.matchAll(API_CLOSING)) at.add(removed[m.index]!);
  for (const m of bv.matchAll(API_CLOSING)) at.add(m.index);
  let out = "";
  for (let i = 0; i < t.length; i++) out += t[i] + (at.has(i) ? ZW : "");
  return out;
}

describe("property: rendered blocks never carry a closing directive", () => {
  const WORDS = [
    "Closes", "fixes", "Resolved", "implementing", "closing:", "**Fixes**", "_fix_", "`closes`", "issue", "issues",
    "#7", "#12", "o/r#7", "gh-7", "PROJ-7", "https://github.com/o/r/issues/7", "and", ",", "the", "parser", "@alice", "[#7]", "~~",
  ];
  it("sanitizer-shaped fields (U+200B breakers) render into a region no forge reads as closing", async () => {
    const rnd = prng(1798);
    const pick = () => WORDS[Math.floor(rnd() * WORDS.length)]!;
    const phrase = () => Array.from({ length: 1 + Math.floor(rnd() * 6) }, pick).join(" ");
    for (let i = 0; i < 150; i++) {
      const f = await mint({
        summary: apiShaped(phrase()),
        changes: Array.from({ length: Math.floor(rnd() * 4) }, () => apiShaped(phrase())),
        scope_notes: [{ kind: "deferred", text: apiShaped(phrase()) }],
        review_pointers: [apiShaped(phrase())],
        verification: [{ command: apiShaped(phrase()), result: "pass", verified_at_sha: "abcdef1" }],
      });
      const r = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main", source: rnd() < 0.5 ? "lead_only" : "generated" }, f);
      assert.equal(r.withFields, true);
      for (const n of [7, 12]) {
        assert.equal(closingDirectiveFor(r.text, n), false, `iteration ${i} closes #${n}:\n${r.text}`);
      }
    }
  });

  it("positive control: the same fields WITHOUT the breakers are caught", async () => {
    const f = await mint({ summary: "This work fixes o/r#7 today." });
    assert.equal(closingDirectiveFor(renderRegion({ sizeLine: SIZE }, f).text, 7, "o/r"), true);
  });

  it("deterministic interpolations are escaped: milestone titles, reasons, criteria, branches, gate dirs", () => {
    const hostile = ["Closes #1", "Fixes: o/r#1", "_Resolves_ #1", "@user please", "/merge", "fixes", "implements https://github.com/o/r/issues/1"];
    const rnd = prng(46);
    for (let i = 0; i < 100; i++) {
      const h = () => hostile[Math.floor(rnd() * hostile.length)]!;
      const deferred = [{ milestone_id: h(), title: h(), reason: h() }];
      const accepted = [{ id: h(), milestone_id: "m1", text: h(), reason: h() }];
      const branch = `x/${h().replace(/\s+/g, "")}`;
      const variants = [
        renderCompletionBlock({ issueIid: 1, branch, closes: true, completionScope: { deferred, accepted }, gatesUnverified: [h(), "#1"] }),
        renderCompletionBlock({ issueIid: 1, branch, closes: false, completionScope: { accepted }, gatesUnverified: [h()], banner: "> held" }),
        renderCompletionBlock({ issueIid: 1, branch, closes: true, scopeCapped: { completedCount: 1 } }),
        renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: branch }).text,
      ];
      for (const text of variants) {
        assert.equal(closingDirectiveFor(text, 1, "o/r"), false, text);
        assert.doesNotMatch(text, /(^|[^A-Za-z0-9])@(?!\u200B)user/u, text);
      }
    }
    // A closing completion still carries exactly its own `Closes #1`.
    assert.equal(closingDirectiveFor(renderCompletionBlock({ issueIid: 1, branch: "b", closes: true }), 1), true);
  });

  it("escapeInline / codeSpan neutralise keywords, mentions, markdown and a leading slash", () => {
    assert.equal(escapeInline("/merge"), "\\/merge");
    assert.equal(escapeInline("Closes #1"), `C${ZW}loses #1`);
    assert.equal(escapeInline("ping @user"), `ping @${ZW}user`);
    assert.equal(escapeInline("a@b.c"), "a@b.c");
    assert.equal(escapeInline("# Title\n\n- item"), "\\# Title - item");
    assert.equal(escapeInline("[x](http://e) <b>*y*</b>"), "\\[x\\](http://e) \\<b\\>\\*y\\*\\</b\\>");
    assert.equal(escapeInline("1. first"), "1\\. first");
    assert.equal(escapeInline("Third milestone"), "Third milestone");
    assert.equal(codeSpan("fix/login"), "`fix/login`", "a keyword with no reference stays copyable");
    assert.equal(codeSpan("x/Closes#1"), `\`x/C${ZW}loses#1\``);
    assert.equal(codeSpan("a`b"), "``a`b``");
    assert.equal(codeSpan("`a"), "`` `a ``");
  });
});

describe("renderBody", () => {
  it("region, blank line, completion block; no region ⇒ the completion block alone", () => {
    assert.equal(renderBody(REGION, COMPLETION), `${REGION}\n\n${COMPLETION}`);
    assert.equal(renderBody(undefined, COMPLETION), COMPLETION);
  });
});


describe("m2 non-closing deterministic rendering", () => {
  for (const reason of ["Approved follow-up remains", "Fixes #7\n@owner <!-- uzi:completion:start -->", "\u202E\u2066"]) {
    it(`m2 non-closing renderer reason ${JSON.stringify(reason)}`, () => {
      const input = { issueIid: 7, branch: "b", closes: true, nonClosing: { reason } };
      const block = renderCompletionBlock(input);
      assert.equal(closingDirectiveFor(block, 7, "org/repo"), false, "declaration structurally prevents closing");
      assert.match(block, /Issue remains open/);
      if (reason === "\u202E\u2066") assert.match(block, /U\+202E U\+2066/);
      else if (reason.startsWith("Fixes")) {
        assert.ok(!block.includes("@owner"));
        assert.ok(!block.includes("<!-- uzi:completion:start -->"));
        assert.equal(block.split(COMPLETION_START).length, 2);
      } else assert.match(block, /Approved follow-up remains/);
    });
  }
  describe("issue #3721 owner acceptance outside the milestones", () => {
    const REASON = "Owner acceptance pending: live dev-cluster rollout check";
    const NOTE = "Owner acceptance: live dev-cluster rollout check";

    it("a deferred scope note renders as `- Deferred: <text>` under the scope and review notes heading", async () => {
      const fields = await mint({ summary: "Adds the thing.", scope_notes: [{ kind: "deferred", text: NOTE }] });
      const { text, withFields } = renderRegion({ sizeLine: SIZE, source: "lead_only" }, fields);
      assert.equal(withFields, true);
      assert.ok(text.includes(`### Scope and review notes\n- Deferred: ${NOTE}`), text);
    });

    it("renders every kind with its own label, in order, and a long note in full (the 200-byte item cap is the api sanitizer's, not the renderer's)", async () => {
      const long = "Owner acceptance: " + "w".repeat(282); // 300 bytes, over the api's PrDescItemMaxBytes (200)
      const fields = await mint({
        summary: "Adds the thing.",
        scope_notes: [
          { kind: "added", text: "a note" },
          { kind: "deferred", text: NOTE },
          { kind: "dropped", text: "d note" },
          { kind: "changed", text: "c note" },
          { kind: "deferred", text: long },
        ],
      });
      const { text } = renderRegion({ sizeLine: SIZE, source: "lead_only" }, fields);
      const lines = text.split("\n").filter(l => l.startsWith("- "));
      assert.deepEqual(lines, ["- Added: a note", `- Deferred: ${NOTE}`, "- Dropped: d note", "- Changed: c note", `- Deferred: ${long}`]);
    });

    it("a region over the cap drops the deferred notes, yet the completion block keeps the reason and never closes", async () => {
      const big = await mint({
        summary: "x".repeat(600),
        changes: Array.from({ length: 5 }, () => "y".repeat(200)),
        scope_notes: [{ kind: "deferred", text: NOTE }],
        review_pointers: ["z".repeat(200)],
        verification: Array.from({ length: 20 }, (_, i) => ({ command: `c${i}`.padEnd(200, "c"), result: "pass" as const, verified_at_sha: "abcdef1" })),
      });
      const region = renderRegion({ sizeLine: SIZE, headSha: HEAD, targetBranch: "main", source: "lead_only" }, big);
      assert.equal(region.fallback, "region_cap");
      assert.ok(!region.text.includes("Deferred"), "the prose, notes included, is dropped by the cap");
      const body = renderBody(region.text, renderCompletionBlock({ issueIid: 3721, branch: "agent/issue-3721", closes: true, nonClosing: { reason: REASON } }));
      assert.ok(body.includes(`> **Issue remains open.** ${REASON}`), body);
      assert.equal(closingDirectiveFor(body, 3721, "org/repo"), false);
      assert.doesNotMatch(body, /Closes #3721/);
      const parsed = parseOwnedBlocks(body);
      assert.ok(parsed.kind === "ok" && parsed.completion?.includes(REASON));
    });
  });

  it("m2 non-closing mrCompletionBlock guards ci_fix issue-arm fallback", () => {
    const issue = makeClaim({ kind: "issue", issue_iid: 7 });
    const args = [issue, "b", undefined, undefined, undefined, undefined, undefined, undefined, true, undefined, false, undefined, undefined, { reason: "Follow-up remains" }];
    const body = Reflect.apply(mrCompletionBlock, undefined, args) as string;
    assert.match(body, /Follow-up remains/);
    assert.equal(closingDirectiveFor(body, 7, "org/repo"), false);
    args[0] = makeClaim({ kind: "ci_fix", issue_iid: 7 });
    const ci = Reflect.apply(mrCompletionBlock, undefined, args) as string;
    assert.match(ci, /Closes #7/);
    assert.ok(!ci.includes("Follow-up remains"));
  });
});

describe("nonClosingTitle", () => {
  const closing = [
    "Fixes #2172",
    "closes: #2172",
    "Resolves org/repo#2172",
    "Fi&#120;es #2172",
    "Fi<b></b>xes #2172",
    "Fix<!-- x --> #2172",
    "Fixes **#2172**",
    "Implements the widget, fixes #2172 too",
  ];
  for (const title of closing) {
    it(`never closes issue 2172: ${JSON.stringify(title)}`, () => {
      assert.strictEqual(closingDirectiveFor(title, 2172, "org/repo"), true, "fixture is closing");
      const out = nonClosingTitle(title, 2172, "org/repo");
      assert.strictEqual(closingDirectiveFor(out, 2172, "org/repo"), false, out);
      assert.ok(out.length > 0);
    });
  }

  it("returns a non-closing title byte-identical", () => {
    for (const t of ["Add a widget", "Refs #2172", "Fixes #9999", "closes org/other#2172", ""]) {
      assert.strictEqual(nonClosingTitle(t, 2172, "org/repo"), t);
    }
  });

  it("keeps a reference to another issue unchanged", () => {
    const t = "Fixes #9999 and tidy";
    assert.strictEqual(nonClosingTitle(t, 2172, "org/repo"), t);
  });

  it("breaks the keyword and keeps the rest of the title when that suffices", () => {
    const out = nonClosingTitle("Fixes #2172", 2172, "org/repo");
    assert.ok(out.includes("#2172"));
    assert.strictEqual(closingDirectiveFor(out, 2172, "org/repo"), false);
    // Pins the middle tier: neither the unchanged title nor the fixed fallback, only the keyword broken.
    assert.notStrictEqual(out, "Work on issue #2172");
    assert.notStrictEqual(out, "Fixes #2172");
    assert.strictEqual(out.replace(/\u200b/g, ""), "Fixes #2172");
  });

  it("uses the fixed fallback when breaking keywords cannot neutralise a markup-split form", () => {
    assert.strictEqual(nonClosingTitle("Fi<b></b>xes #2172", 2172, "org/repo"), "Work on issue #2172");
  });

  it("falls back to a fixed non-closing title for an invalid iid (scanner fails closed)", () => {
    const out = nonClosingTitle("Fixes #1", Number.NaN, "org/repo");
    assert.strictEqual(out, "Work on issue #NaN");
  });

  it("the fixed fallback title itself does not close", () => {
    assert.strictEqual(closingDirectiveFor("Work on issue #2172", 2172, "org/repo"), false);
  });
});

// PRD #1230 M4: server-sourced maintainer-pending criteria render as an unchecked checklist inside
// the same completion block, escaped, never closing, and never double-counted with a deferral.
describe("maintainer-pending completion rendering", () => {
  const A = "00000000-0000-4000-8000-0000000000a1";
  const B = "00000000-0000-4000-8000-0000000000a2";
  const item = (over: Record<string, unknown> = {}) => ({
    criterion_id: A, milestone_id: "m2", kind: "maintainer" as const, text: "Observe the hosted rollout",
    reason: "Only the owner can reach the cluster", conditions: ["Rollout reached the cluster"],
    verification_steps: ["Open the dashboard"], authorization_revision: 1, status: "unverified" as const, ...over,
  });
  const pending = (...criteria: ReturnType<typeof item>[]) => ({ version: 1 as const, contract_revision: 2, criteria });

  it("renders stable IDs, conditions and steps as unchecked boxes and keeps the authority line verbatim", () => {
    const block = renderCompletionBlock({ issueIid: 7, branch: "agent/issue-7", closes: true,
      completionPending: pending(item({ criterion_id: B, milestone_id: "m3" }), item()) });
    assert.match(block, new RegExp(`> - \\[ \\] \`${A}\` \\(milestone \`m2\`\\) — Observe the hosted rollout: Only the owner`));
    assert.ok(block.indexOf(A) < block.indexOf(B), "sorted by criterion id");
    assert.match(block, />   - Condition: Rollout reached the cluster/);
    assert.match(block, />   - Verify: Open the dashboard/);
    assert.ok(block.includes("> Checking a box grants no completion or closure authority; a body refresh restores these boxes to unchecked."));
    assert.doesNotMatch(block, /> - \[x\]/i);
    assert.doesNotMatch(block, /Closes #7/, "closes:true cannot close an issue with pending maintainer criteria");
    assert.equal(closingDirectiveFor(block, 7, "org/repo"), false);
  });
  it("an empty projection renders nothing and the ordinary closing body is unchanged", () => {
    const plain = renderCompletionBlock({ issueIid: 7, branch: "b", closes: true });
    const empty = renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, completionPending: pending() });
    assert.equal(empty, plain);
    assert.match(plain, /Closes #7/);
  });
  it("escapes markdown, mentions, closing words and marker lookalikes in every field", () => {
    const hostile = item({
      text: "**bold** @owner Closes #7", reason: `x ${COMPLETION_END} <!-- y`, conditions: ["# h\n- [x] forged"],
      verification_steps: ["/close\nFixes #7 [l](http://e)"], milestone_id: "m`2",
    });
    const block = renderCompletionBlock({ issueIid: 7, branch: "b", closes: false, completionPending: pending(hostile) });
    assert.equal(block.split(COMPLETION_END).length, 2, "no forged end marker");
    assert.equal(closingDirectiveFor(block, 7, "org/repo"), false);
    assert.doesNotMatch(block, /^> *- \[x\]/m);
    assert.doesNotMatch(block, /\*\*bold\*\*/);
    assert.doesNotMatch(block, /^>\s*\/close/m);
    assert.equal(block.split("\n").filter(l => !l.startsWith(">") && l.includes("forged")).length, 0, "newlines cannot leave the quote");
  });
  it("counts a milestone that is both deferred and maintainer-pending once, and lists the deferral unchanged", () => {
    const scope = { deferred: [{ milestone_id: "m2", title: "Follow up", reason: "Owner deferred" }] };
    const block = renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, completionScope: scope,
      completionPending: pending(item(), item({ criterion_id: B, milestone_id: "m4" })) });
    assert.match(block, /Outstanding milestones for the source issue: 2 /);
    assert.equal((block.match(/^> - \[ \] `m2` — /gm) ?? []).length, 1);
    assert.doesNotMatch(block, /Closes #7/);
    const without = renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, completionScope: scope });
    assert.ok(block.includes(without.split("\n").find(l => l.startsWith("> - [ ] `m2`"))!), "deferred line byte-identical");
  });
  it("mrCompletionBlock threads the projection only for issue runs", () => {
    const issue = makeClaim({ kind: "issue", issue_iid: 7 });
    const block = mrCompletionBlock(issue, "agent/issue-7", undefined, undefined, undefined, undefined, undefined, undefined,
      true, undefined, false, undefined, undefined, undefined, pending(item()));
    assert.match(block, new RegExp(A));
    assert.doesNotMatch(block, /Closes #7/);
  });
});

describe("maintainer-pending rendering under a scope cap and at the decoder maximum", () => {
  const id = (i: number) => `00000000-0000-4000-8000-${String(i).padStart(12, "0")}`;
  const crit = (i: number, over: Record<string, unknown> = {}) => ({
    criterion_id: id(i), milestone_id: "m" + (i % 7), kind: "maintainer" as const, text: "t" + i, reason: "r",
    conditions: ["c"], verification_steps: ["v"], authorization_revision: 1, status: "unverified" as const, ...over,
  });
  it("prints no outstanding total next to a scope-cap count, and keeps the items", () => {
    const block = renderCompletionBlock({ issueIid: 7, branch: "b", closes: true, scopeCapped: { completedCount: 1, total: 3 },
      completionPending: { version: 1, contract_revision: 1, criteria: [crit(1)] } });
    assert.match(block, /1 of 3 approved milestone/);
    assert.doesNotMatch(block, /Outstanding milestones/);
    assert.match(block, new RegExp(id(1)));
    assert.doesNotMatch(block, /Closes #7/);
  });
  it("256 maximal criteria keep the whole body under BODY_CAP_CHARS and every id present", () => {
    const criteria = Array.from({ length: 256 }, (_, i) => crit(i, {
      text: "x".repeat(2048), reason: "y".repeat(2048),
      conditions: Array(8).fill("c".repeat(512)), verification_steps: Array(8).fill("v".repeat(512)),
    }));
    const completion = renderCompletionBlock({ issueIid: 7, branch: "b", closes: false,
      completionPending: { version: 1, contract_revision: 1, criteria } });
    const body = renderBody(undefined, completion);
    assert.ok(body.length <= BODY_CAP_CHARS, String(body.length));
    for (const c of criteria) assert.ok(body.includes(c.criterion_id), c.criterion_id);
    assert.match(body, /more criteria are shown in brief; their full text is on the run page for the run owner/);
    assert.equal(body.split(COMPLETION_END).length, 2);
  });
});

describe("codeCrossCheckFeedLine", () => {
  const P = "Code cross-check incomplete: ";
  const mrSection = (summary: ReturnType<typeof codeSummary> | { incomplete: string }): string => {
    const body = renderCompletionBlock({ issueIid: 5, branch: "b", closes: false, kindSections: [[{ codeCrossCheck: summary as ReturnType<typeof codeSummary> }]] });
    const start = body.indexOf("Code cross-check");
    return body.slice(start, body.indexOf("\n", start));
  };
  const known: Record<string, string> = {
    worker_unsupported: "worker unsupported", snapshot_failed: "snapshot failed", malformed: "checker output malformed",
    model_error: "checker model error", model_timeout: "checker model timed out", checker_unavailable: "no local checker",
    confinement_failed: "checker confinement failed", timed_out: "timed out", superseded: "superseded by a later change",
  };

  it("names an unreadable status", () => {
    assert.equal(codeCrossCheckFeedLine(undefined), `${P}status unavailable`);
  });
  it("passes allowlisted worker reasons and replaces unlisted ones", () => {
    for (const t of ["status unavailable", "interrupted", "skipped: report_only was declared"])
      assert.equal(codeCrossCheckFeedLine({ incomplete: t }), `${P}${t}`);
    assert.equal(codeCrossCheckFeedLine({ incomplete: "something else" }), `${P}unrecognized reason`);
  });
  it("reads interrupted for a completed row with an interrupted_at stamp, like the MR section", () => {
    const row = codeSummary({ outcome: "completed", interrupted_at: new Date().toISOString() });
    assert.equal(codeCrossCheckFeedLine(row), `${P}interrupted`);
    assert.equal(mrSection(row), `${P}interrupted`);
  });
  it("reads not finished for a pending row without a reason", () => {
    assert.equal(codeCrossCheckFeedLine(codeSummary({ outcome: "pending", reason_class: null, findings: [], dispositions: null })), `${P}not finished`);
  });
  for (const [reason, prose] of Object.entries(known)) {
    it(`maps reason_class ${reason} to its prose`, () => {
      assert.equal(codeCrossCheckFeedLine(codeSummary({ outcome: "failed", reason_class: reason, findings: [], dispositions: null })), `${P}${prose}`);
    });
  }
  it("reads snapshot failed when a completed row lacks a commit", () => {
    assert.equal(codeCrossCheckFeedLine(codeSummary({ head_commit: null })), `${P}snapshot failed`);
  });
  it("reads advisory result for a completed, uninterrupted row with both commits", () => {
    assert.equal(codeCrossCheckFeedLine(codeSummary()), "Code cross-check advisory result");
  });
  it("trusts the worker status text only, never a server reason_class", () => {
    assert.equal(codeCrossCheckFeedLine({ incomplete: "status unavailable" }), `${P}status unavailable`);
    assert.equal(codeCrossCheckFeedLine(codeSummary({ outcome: "failed", reason_class: "status unavailable", findings: [], dispositions: null })), `${P}unrecognized reason`);
  });
  it("never echoes a hostile unknown reason_class", () => {
    const marker = "MARK" + "ER-" + "4242";
    const hostile = `${marker}\u001b[31m\u0007\u202E **bold** <b>x</b> [l](http://x) \`c\` @owner`;
    const line = codeCrossCheckFeedLine(codeSummary({ outcome: "failed", reason_class: hostile, findings: [], dispositions: null }));
    assert.equal(line, `${P}unrecognized reason`);
    assert.ok(!line.includes(marker));
  });
});
