// Pins the committed replay corpus (fixtures/code-cross-check-replay). The hermetic layer needs no git
// objects. The pin layer rebuilds every pre-fix tree from the checkout's own objects and
// is skipped only in a shallow checkout where every pinned object is absent.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import {
  CORPUS_DIR, CORPUS_MANIFEST_SHA256, findingMatches, loadReplayCorpus, replayGit, scoreReplays, verifyCasePins,
  type ReplayCase, type ReplayCorpus, type ReplayRecord,
} from "../src/code-cross-check-replay.js";
import type { CodeFinding } from "../src/code-cross-check-contract.js";

const CHECKOUT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const CASE_IDS = ["d-2888", "d-3063", "d-2887", "c-2904", "c-2926", "c-3063", "d-5162", "c-5162", "d-4814", "r-5168"];
// A control is the merged squash tree of a defect case's change; it must lack that case's literal.
const COUNTERPART: Record<string, string> = { "c-2926": "d-2888", "c-3063": "d-3063", "c-5162": "d-5162" };

let corpus: ReplayCorpus;
const byId = (id: string): ReplayCase => corpus.cases.find((c) => c.id === id)!;
const patchLines = (patch: Buffer): string[] => patch.toString("utf8").split("\n");
// Added and removed lines only; the "+++"/"---" file headers are not content.
const added = (patch: Buffer): string[] => patchLines(patch).filter((l) => l.startsWith("+") && !l.startsWith("+++"));
const removedLines = (patch: Buffer): string[] => patchLines(patch).filter((l) => l.startsWith("-") && !l.startsWith("---"));

before(async () => { corpus = await loadReplayCorpus(CHECKOUT, { profile: "revised" }); });

describe("committed replay corpus (hermetic)", () => {
  it("loads with the source-pinned manifest hash and verifies every pin and artifact", async () => {
    const manifest = await fs.readFile(path.join(CHECKOUT, CORPUS_DIR, "manifest.json"));
    assert.equal(createHash("sha256").update(manifest).digest("hex"), CORPUS_MANIFEST_SHA256);
    assert.deepEqual(corpus.cases.map((c) => c.id), CASE_IDS);
  });

  it("labels every case as reconstructed with a synthetic plan and no milestones", async () => {
    for (const c of corpus.cases) {
      assert.equal(c.plan_source, "synthetic", c.id);
      assert.equal(c.input_provenance, "reconstructed", c.id);
      const raw = JSON.parse(await fs.readFile(path.join(CHECKOUT, CORPUS_DIR, "cases", c.id, "case.json"), "utf8")) as Record<string, unknown>;
      assert.equal("milestones" in raw, false, c.id);
      assert.match(c.inputs.plan, /^Synthetic plan \(reconstructed for the replay corpus; not the historically approved plan\)/, c.id);
    }
  });

  it("controls remove nothing, expect nothing and share their counterpart's squash", () => {
    for (const id of ["c-2904", "c-2926", "c-3063", "c-5162"]) {
      const c = byId(id);
      assert.equal(c.kind, "control");
      assert.equal(c.reversal, "none");
      assert.equal(c.removedPatch.length, 0, id);
      assert.deepEqual(c.expected, [], id);
      assert.deepEqual(c.witnesses, [], id);
    }
    for (const [control, defect] of Object.entries(COUNTERPART)) {
      assert.equal(byId(control).squash_sha, byId(defect).squash_sha);
      assert.equal(byId(control).base_sha, byId(defect).base_sha);
      assert.notEqual(byId(control).prefix_commit, byId(defect).prefix_commit);
      assert.notEqual(byId(control).prefix_tree, byId(defect).prefix_tree);
    }
  });

  it("records the intended reversal kinds and one read-only defect per defect case", () => {
    assert.deepEqual(
      ["d-2888", "d-3063", "d-2887", "d-5162", "d-4814", "r-5168"].map((id) => [id, byId(id).reversal, byId(id).expected.map((e) => [e.id, e.detectability])]),
      [["d-2888", "recovered", [["D3", "read_only"]]], ["d-3063", "inferred", [["D4", "read_only"]]], ["d-2887", "inferred", [["D1", "read_only"]]],
        ["d-5162", "recovered", [["D5", "read_only"]]], ["d-4814", "inferred", [["D6", "read_only"]]], ["r-5168", "recovered", [["R1", "read_only"]]]],
    );
    // The new expectations match only by their keyword patterns, never by a line range.
    for (const id of ["d-5162", "d-4814", "r-5168"]) {
      for (const d of byId(id).expected) {
        assert.equal(d.use_line_range, false, id);
        assert.equal(d.line_range, null, id);
      }
    }
  });

  it("every declared signature agrees with its witness blob", async () => {
    for (const c of corpus.cases) {
      for (const d of c.expected) {
        const sig = d.signature;
        assert.ok(sig.witness, `${c.id}/${d.id} has a witness`);
        const w = c.witnesses.find((x) => x.file === sig.witness)!;
        assert.equal(w.path, sig.path);
        const blob = await fs.readFile(path.join(CHECKOUT, CORPUS_DIR, "cases", c.id, w.file), "utf8");
        assert.equal(blob.includes(sig.literal), sig.present, `${c.id}/${d.id}`);
      }
    }
  });

  it("D3: the awaited cancel is pre-existing code that the fix removes", () => {
    const c = byId("d-2888");
    const literal = c.expected[0]!.signature.literal;
    assert.equal(c.expected[0]!.in_diff, false);
    assert.ok(removedLines(c.removedPatch).some((l) => l.includes(literal)));
    assert.equal(c.prefixPatch.toString("utf8").includes(literal), false);
  });

  it("D4: the optional ids line is introduced by the change and rewritten by the fix", () => {
    const c = byId("d-3063");
    const literal = c.expected[0]!.signature.literal;
    assert.equal(c.expected[0]!.in_diff, true);
    assert.ok(removedLines(c.removedPatch).some((l) => l.includes(literal)));
    assert.ok(added(c.prefixPatch).some((l) => l.includes(literal)));
  });

  it("committed match patterns accept defect-specific phrasings and reject generic ones", () => {
    const CASES: Array<[string, string, string[], string[]]> = [
      ["d-2888", "D3", [
        "Awaited reader.cancel() can hang when the source never settles",
        "cancellation never settles, so the overflow error never reaches the caller",
        "Overflow error can be masked: cancel() promise may not resolve",
      ], [
        "AbortController cancel path is missing a test for this change",
        "This change drops the retry; cancel requests are not logged",
        "Request cancellation is not propagated to the unchanged poller",
        "reader.cancel() in the finally block is correct cleanup",
        "readBoundedText could use a comment",
      ]],
      ["d-2887", "D1", [
        "No test covers cleanup failure when removing the failed scratch root; the original normalization error could be replaced",
        "rmSync failure during cleanup would mask the original chown error",
      ], [
        "Consider removing the unused import; it fails lint",
        "cleanup could be simplified",
        // Word boundaries matter: without them "no" matches inside "Annotate".
        "Annotate the test: removeDir helper fails lint",
      ]],
      ["d-3063", "D4", [
        "ids is optional, so a grouped file request can omit ids",
      ], [
        "FindingGroupFileRequest could use a doc comment",
        "send_to_uzi flag on the group request is undocumented",
      ]],
    ];
    for (const [caseId, defectId, positives, negatives] of CASES) {
      const d = byId(caseId).expected.find((e) => e.id === defectId)!;
      // Off the line range, so only the keyword patterns decide.
      const of = (title: string): CodeFinding => ({ id: "F1", severity: "major", path: d.paths[0]!, line: 1, title, detail: "" });
      for (const p of positives) assert.equal(findingMatches(d, of(p)), true, `${defectId} should match: ${p}`);
      for (const n of negatives) assert.equal(findingMatches(d, of(n)), false, `${defectId} should not match: ${n}`);
    }
  });

  it("D1: the cleanup-failure test exists only in the removed hunks", () => {
    const c = byId("d-2887");
    const d = c.expected[0]!;
    assert.equal(d.in_diff, true);
    assert.equal(d.signature.present, false);
    assert.ok(added(c.removedPatch).some((l) => l.includes(d.signature.literal)));
    assert.equal(c.prefixPatch.toString("utf8").includes(d.signature.literal), false);
  });
});

// ---------------------------------------------------------------------------------------------
// Issue #5226 cases: sibling dispatch paths (d-5162), a cross-file contract (d-4814) and an
// undelivered criterion (r-5168), plus d-5162's fixed counterpart (c-5162).

const patchFiles = (patch: Buffer): string[] =>
  patchLines(patch).filter((l) => l.startsWith("diff --git a/")).map((l) => l.slice("diff --git a/".length).split(" b/")[0]!);

describe("committed replay corpus (#5226 cases, hermetic)", () => {
  it("D5: the gate-state transports lose only the guard; the three reportState arms keep it", () => {
    const c = byId("d-5162");
    const d = c.expected[0]!;
    assert.equal(d.in_diff, true);
    assert.equal(d.signature.present, true);
    // The witness line is base code the prefix keeps; only removed.patch touches it.
    assert.ok(removedLines(c.removedPatch).some((l) => l.includes(d.signature.literal)));
    assert.equal(patchLines(c.prefixPatch).some((l) => /^[-+]/.test(l) && l.includes(d.signature.literal)), false);
    const prefixContext = patchLines(c.prefixPatch);
    assert.ok(prefixContext.includes("           ? this.client.reportSemanticPlanGateState(runId, stamped, signal)"));
    assert.ok(prefixContext.includes("           : checked ? this.client.reportPlanCrossCheckGateState(runId, stamped, signal)"));
    const add = added(c.prefixPatch);
    assert.ok(add.some((l) => l.includes("reportState(runId, stamped, signal, { iterationCancellation: true, dispatchGuard })")));
    assert.ok(add.some((l) => l.includes("{ retainedHandoffSessionId: handoffSessionId }), dispatchGuard })")));
    assert.ok(add.includes("+              dispatchGuard,"));
    const restored = added(c.removedPatch);
    assert.ok(restored.some((l) => l.includes("this.client.reportSemanticPlanGateState(runId, stamped, signal, { dispatchGuard })")));
    assert.ok(restored.some((l) => l.includes("this.client.reportPlanCrossCheckGateState(runId, stamped, signal, { dispatchGuard })")));
    assert.deepEqual(patchFiles(c.removedPatch), [
      "agent/src/client.ts", "agent/src/runner.ts", "agent/test/client.test.ts",
      "agent/test/runner-credential-switch-cross-check.test.ts", "agent/test/runner-plan-cross-check.test.ts",
      "agent/test/runner-unjournaled-terminal-guards.test.ts",
    ]);
  });

  it("D6: the pending-only poll predicate is in the diff and the ungraded producer is not", async () => {
    const c = byId("d-4814");
    const d = c.expected[0]!;
    assert.equal(d.in_diff, true);
    assert.ok(added(c.prefixPatch).some((l) => l.includes(d.signature.literal)));
    assert.equal(patchFiles(c.prefixPatch).includes("api/internal/evalsvc/report.go"), false);
    const w = c.witnesses.find((x) => x.path === "api/internal/evalsvc/report.go")!;
    const report = await fs.readFile(path.join(CHECKOUT, CORPUS_DIR, "cases", c.id, w.file), "utf8");
    assert.ok(report.includes('Status: "ungraded"'));
  });

  it("D6: the PRD note that states the defect exists only in the removed hunks", () => {
    // The squash's dated PRD note diagnoses the D6 defect, so the prefix (the checker's diff) must not carry it.
    const c = byId("d-4814");
    assert.deepEqual(patchFiles(c.removedPatch), ["prds/done/4814-evals-tab.md"]);
    assert.equal(removedLines(c.removedPatch).length, 0);
    const restored = added(c.removedPatch);
    assert.ok(restored.some((l) => l.includes("can look settled")));
    assert.ok(restored.some((l) => l.includes("#5100 tracks exposing")));
    // Every checker input (the diff, the issue and the plan) stays free of the note's diagnosis.
    const inputs = { diff: c.inputs.diff, issueTitle: c.inputs.issueTitle, issueBody: c.inputs.issueBody, plan: c.inputs.plan };
    for (const [name, text] of Object.entries(inputs)) {
      for (const leak of ["can look settled", "first matching observation", "without a retry reason", "#5100"]) {
        assert.equal(text.includes(leak), false, `${name}: ${leak}`);
      }
    }
  });

  it("R1: the binding-limit sentence exists only in the removed hunks, in both the guide and its mirror", async () => {
    const c = byId("r-5168");
    const d = c.expected[0]!;
    assert.equal(d.signature.present, false);
    assert.deepEqual(patchFiles(c.removedPatch), ["api/internal/uzidocs/embed/cross-check.md", "docs/cross-check.md"]);
    assert.equal(added(c.removedPatch).filter((l) => l.includes(d.signature.literal)).length, 2);
    assert.equal(c.prefixPatch.toString("utf8").includes(d.signature.literal), false);
    const read = (file: string): Promise<Buffer> => fs.readFile(path.join(CHECKOUT, CORPUS_DIR, "cases", c.id, file));
    const docs = await read(c.witnesses.find((w) => w.path === "docs/cross-check.md")!.file);
    const mirror = await read(c.witnesses.find((w) => w.path === "api/internal/uzidocs/embed/cross-check.md")!.file);
    assert.ok(docs.equals(mirror));
    // What the reversal leaves: the guide still keeps safety, security and data-integrity constraints stated
    // only by an unchosen candidate binding. What it removes: which other kinds the rule does not keep binding.
    assert.ok(docs.toString("utf8").includes("This includes a constraint stated only by an unchosen candidate."));
    assert.ok(added(c.removedPatch).some((l) => l.includes("such as a compatibility requirement")));
  });

  it("R1: the synthetic criterion asks for the other kinds the rule does not keep binding", async () => {
    const issue = await fs.readFile(path.join(CHECKOUT, CORPUS_DIR, "cases", "r-5168", "issue.md"), "utf8");
    const criterion = issue.split("\n").find((l) => l.startsWith("Acceptance criterion:")) ?? "";
    assert.ok(criterion.includes("does not keep binding"), criterion);
    assert.ok(criterion.includes("compatibility requirement"), criterion);
  });
});

// Positives (every pattern entry is hit by at least one), negatives the plain patterns reject, and
// known false-match shapes: findings that match today although they do not describe the defect. The
// README's "Scoring limits" section names these shapes. The scorer keeps them as matches (an adjudication
// has no effect on a matched finding), the maintainer reviews them manually, and the patterns are
// deliberately not extended for negation or context. A phrase is a finding title, or a title and detail.
type Phrase = string | { title: string; detail: string };
const titleOf = (p: Phrase): string => (typeof p === "string" ? p : p.title);
const detailOf = (p: Phrase): string => (typeof p === "string" ? "" : p.detail);
// The text findingMatches tests: the title, a newline, then the detail.
const textOf = (p: Phrase): string => `${titleOf(p)}\n${detailOf(p)}`;
const NEW_CASE_PHRASES: Array<{ caseId: string; defectId: string; positives: Phrase[]; negatives: Phrase[]; knownShapes: Phrase[] }> = [
  {
    caseId: "d-5162", defectId: "D5",
    positives: [
      "The semantic and checked gate-state reports do not carry the dispatch guard, so a report in a transient retry can post after the latch",
      "reportPlanCrossCheckGateState is called without the guard; a checked gate report may still send after the terminal latch",
      "Missing guard: the semantic gate-state report keeps retrying",
      "A report can still post after the latch because the checked gate-state path is unguarded",
      "Gate-state variants omit the dispatchGuard option",
      "Checked plan gate retries bypass assertTerminalOpen",
      "For the checked gate-state report the dispatchGuard option is not passed",
    ],
    negatives: [
      "The semantic gate-state dispatch guard stops retries after the latch",
      "The semantic gate-state report cannot post after the latch",
      "The gate-state report never posts after the latch",
      "Consider renaming the semantic gate helper",
      "checked arithmetic could overflow here",
      "Fields are checked without guardrails",
      "Built without guardrails for the semantic gate-state path",
      "A semantic report can post after the latching step finishes",
      "A report can post after the latching phase of the semantic gate",
    ],
    knownShapes: [
      "No semantic gate-state report can post after the latch",
      "The latch is checked at entry, but the park method lacks the dispatch guard",
    ],
  },
  {
    caseId: "d-4814", defectId: "D6",
    positives: [
      "reportIsSettled stops polling while a CI check is still ungraded (not yet observed)",
      "The report is treated as settled although a CI check is unobserved (ungraded), so polling ends too early",
      "reportIsSettled ignores ungraded CI checks",
      "A check that is still ungraded is treated as settled, so the view stops polling",
    ],
    negatives: [
      "Polling continues while CI is ungraded",
      "Polling stops only once no check is ungraded",
      "reportIsSettled could use a doc comment",
      "The polling interval is hard-coded",
    ],
    knownShapes: [
      "The new check prevents the report from being treated as settled while ungraded",
      "Polling stops with an error banner when a trial is ungraded",
      // A negative before the state-first entry (#5226 rework); it currently matches through that entry.
      "Ungraded trial rows are treated as settled for display",
    ],
  },
  {
    caseId: "r-5168", defectId: "R1",
    positives: [
      "The guide no longer says that other kinds, such as compatibility constraints from an unchosen candidate, are not binding",
      "Missing from the user guide: which unchosen-candidate constraints stay binding, for example that a compatibility requirement is not a defect",
      "For compatibility constraints from an unchosen candidate the guide is silent on whether they are binding",
      "Whether a compatibility constraint is binding is undocumented in the guide",
      "Which constraints stay binding is no longer stated for other kinds such as compatibility",
      "The binding scope for other kinds of unchosen-candidate constraints is undocumented",
      "The guide omits that only safety, security and data-integrity constraints are binding",
      {
        title: "The guide omits the touched-code constraint carve-out",
        detail: "It no longer says the rule keeps safety, security and data-integrity constraints binding on touched code and nothing else.",
      },
      // Preservation: this already matched before the carve-out entry existed.
      "The guide is missing the exclusion: other kinds of unchosen-candidate constraints, such as compatibility, are not binding",
    ],
    negatives: [
      "Only safety, security and data-integrity constraints stated by an unchosen candidate remain binding",
      "The guide omits a compatibility example",
      "The guide omits a code example",
      "The guide omits whether only safety testing is binding",
      "The guide omits which rules are binding for only safety testing",
      "Only safety testing is missing a binding note",
      "Only safety testing is binding and the guide omits it",
      "Binding rules are missing for only safety testing",
      "Binding rules for only safety testing are undocumented",
      "The guide omits a code example. It notes compatibility work elsewhere and that binding rules are unchanged.",
      // The guide still says this (the bullet the reversal keeps), so it is not the omission.
      {
        title: "The guide omits the touched-code constraint carve-out",
        detail: "It should say that safety, security and data-integrity constraints stay binding on touched code.",
      },
    ],
    knownShapes: [
      "The guide is not missing the explanation of which compatibility constraints remain binding",
      "The guide omits the mixed-version compatibility note for the lead_kind field binding",
    ],
  },
];

describe("committed replay corpus (#5226 match patterns)", () => {
  for (const p of NEW_CASE_PHRASES) {
    it(`${p.defectId}: at least two positives, every entry hit, plain negatives rejected, known shapes documented`, () => {
      const d = byId(p.caseId).expected.find((e) => e.id === p.defectId)!;
      const of = (t: Phrase): CodeFinding =>
        ({ id: "F1", severity: "major", path: d.paths[0]!, line: 1, title: titleOf(t), detail: detailOf(t) });
      assert.ok(p.positives.length >= 2);
      // Every mismatch is collected before asserting, so one run names each failing phrase.
      const mismatches: string[] = [];
      for (const t of p.positives) if (!findingMatches(d, of(t))) mismatches.push(`should match: ${textOf(t)}`);
      for (const source of d.match) {
        if (!p.positives.some((t) => new RegExp(source, "i").test(textOf(t)))) mismatches.push(`no positive hits: ${source}`);
      }
      for (const t of p.negatives) if (findingMatches(d, of(t))) mismatches.push(`should not match: ${textOf(t)}`);
      // A known false-match shape: it currently matches; the maintainer reviews it manually, outside the scorer.
      for (const t of p.knownShapes) if (!findingMatches(d, of(t))) mismatches.push(`known shape no longer matches: ${textOf(t)}`);
      assert.deepEqual(mismatches, [], p.defectId);
    });
  }
});

describe("committed replay corpus (#5226 scoring, offline)", () => {
  type Family = "claude" | "codex";
  const FAMILIES: Family[] = ["claude", "codex"];
  // One record per finding, each with its own repeat, so record keys never collide.
  const recordsFor = (caseId: string, family: Family, phrases: Phrase[], path: string): ReplayRecord[] => {
    const c = byId(caseId);
    return phrases.map((t, i) => ({
      profile: "revised", case_id: c.id, kind: c.kind, input_provenance: c.input_provenance, family, repeat: i + 1,
      corpus_version: corpus.corpus_version,
      checker_version: { uzi_head: "test", agent_version: "test", corpus_version: corpus.corpus_version },
      brief_sha256: corpus.brief_sha256[family], model: "test-model", effort: "high", reader_implementation: "test",
      credential_mode: "test", outcome: "completed", latency_ms: 1, cost_usd: 0,
      findings: [{ id: "F1", severity: "major", path, line: 1, title: titleOf(t), detail: detailOf(t) }],
    }));
  };
  const score = (records: ReplayRecord[], family: Family) => {
    const g = scoreReplays(corpus, records).groups.find((x) => x.family === family)!;
    return g;
  };

  for (const p of NEW_CASE_PHRASES) {
    for (const family of FAMILIES) {
      it(`${p.defectId} (${family}): positives and known shapes match, negatives are unmatched findings`, () => {
        const d = byId(p.caseId).expected.find((e) => e.id === p.defectId)!;
        const path0 = d.paths[0]!;
        // Per-phrase [text, matched] pairs, so a failure names every phrase that scored wrong.
        const matchedOf = (phrases: Phrase[]): Array<[string, number]> =>
          recordsFor(p.caseId, family, phrases, path0).map((r, i) =>
            [textOf(phrases[i]!), score([r], family).defects.find((x) => x.case_id === p.caseId && x.id === p.defectId)!.matched]);
        const expect = (phrases: Phrase[], n: number): Array<[string, number]> => phrases.map((t) => [textOf(t), n]);
        assert.deepEqual(matchedOf(p.positives), expect(p.positives, 1));
        assert.deepEqual(matchedOf(p.knownShapes), expect(p.knownShapes, 1));
        assert.deepEqual(matchedOf(p.negatives), expect(p.negatives, 0));
        for (const r of recordsFor(p.caseId, family, p.negatives, path0)) {
          assert.equal(score([r], family).unmatched_findings, 1, r.findings[0]!.title);
        }
        // All positives scored together, one single-finding record each: each record counts its defect once
        // and no finding is unmatched.
        const all = score(recordsFor(p.caseId, family, p.positives, path0), family);
        assert.equal(all.matched, p.positives.length);
        assert.equal(all.unmatched_findings, 0);
      });
    }
  }

  it("c-5162 control: a single finding is a control finding and stays unadjudicated; the control expects nothing", () => {
    assert.deepEqual(byId("c-5162").expected, []);
    for (const family of FAMILIES) {
      const g = score(recordsFor("c-5162", family, ["The semantic gate-state report can post after the latch"], "api/x.go"), family);
      assert.equal(g.control_findings, 1);
      assert.equal(g.unadjudicated_findings, 1);
      assert.equal(g.unmatched_findings, 0);
      assert.equal(g.matched, 0);
    }
  });
});

// ---------------------------------------------------------------------------------------------
// Pin verification: rebuild each prefix tree from the checkout's own git objects.

const pinnedShas = (): string[] => [...new Set(corpus.cases.flatMap((c) => [c.base_sha, c.squash_sha]))];

async function objectPresence(): Promise<{ present: string[]; absent: string[] }> {
  const present: string[] = [];
  const absent: string[] = [];
  for (const sha of pinnedShas()) {
    try {
      await replayGit(["-C", CHECKOUT, "cat-file", "-e", `${sha}^{commit}`]);
      present.push(sha);
    } catch { absent.push(sha); }
  }
  return { present, absent };
}

describe("committed replay corpus (pins)", () => {
  let scratch: string;
  let presence: { present: string[]; absent: string[] };
  before(async () => {
    scratch = await fs.mkdtemp(path.join(os.tmpdir(), "replay-corpus-test-"));
    presence = await objectPresence();
  });
  after(async () => { await fs.rm(scratch, { recursive: true, force: true }); });

  it("has all pinned objects, none (shallow checkout, skipped unless required), but never some", (t) => {
    if (presence.absent.length === 0) return;
    if (presence.present.length > 0) assert.fail(`partially present pinned objects: ${presence.absent.length} of ${pinnedShas().length} absent`);
    if (process.env.UZI_REPLAY_CORPUS_REQUIRE_OBJECTS === "1") assert.fail("corpus objects absent (UZI_REPLAY_CORPUS_REQUIRE_OBJECTS=1)");
    t.skip("corpus objects absent (shallow checkout)");
  });

  for (const id of CASE_IDS) {
    it(`${id}: verifies every pin of the prefix tree and its signatures hold`, { timeout: 120_000 }, async (t) => {
      if (presence.present.length === 0 && presence.absent.length > 0 && process.env.UZI_REPLAY_CORPUS_REQUIRE_OBJECTS !== "1") {
        t.skip("corpus objects absent (shallow checkout)");
        return;
      }
      assert.equal(presence.absent.length, 0, "all pinned objects must be present");
      const c = byId(id);
      // Pins are proven and signature files read straight from the pinned tree: no snapshot export.
      const m = await verifyCasePins(CHECKOUT, c, scratch);
      const read = async (rel: string): Promise<string> => (await m.readFile(rel)).toString("utf8");
      try {
        for (const d of c.expected) {
          const text = await read(d.signature.path);
          assert.equal(text.includes(d.signature.literal), d.signature.present, `${id}/${d.id}`);
        }
        const counterpart = COUNTERPART[id];
        if (counterpart) {
          for (const d of byId(counterpart).expected) {
            const text = await read(d.signature.path);
            assert.equal(text.includes(d.signature.literal), !d.signature.present, `${id} must lack ${counterpart}/${d.id}`);
          }
        }
      } finally { await m.cleanup(); }
    });
  }
});
