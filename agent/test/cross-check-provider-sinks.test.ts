// PRD #4322 D33 and D36 (M2b, unit 3b): the final sinks of a provider-bound cross-check, driven through CrossCheckRunner on BOTH
// checker engines and at BOTH stages: the verdict body, the batcher's frames, the usage checkpoints and the log.
//
// Why a final sink at all. The production redactors mask the forge PAT, the run variables and the other secrets with
// `***REDACTED***` and never rescan what they wrote. A provider key is any printable ASCII string of 16 to 4096 characters, so a
// key of the form `***REDACTED***<suffix>` is RECONSTRUCTED from `<PAT><suffix>`: every early scan (which sees `<PAT><suffix>`)
// passes, and the redaction itself writes the key. The tests with no seam run the real redactors and show that; the ones with the
// `redactorsForTest` seam take the production redaction out of the picture to show that each sink refuses on its own.
//
// Every key and token below is assembled from fragments at run time.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import path from "node:path";
import { CODEX_USAGE_CHECKPOINT_EVENT, type CodexCrossCheck } from "../src/codex/cross-check.js";
import { CrossCheckRunner } from "../src/cross-check-runner.js";
import { createLogger, type Logger } from "../src/log.js";
import { makeTextRedactor, providerKeyForms } from "../src/redact.js";
import type { WorkerClient } from "../src/client.js";
import type { GitCache } from "../src/git.js";
import type { ClaimResponse, OutgoingMessage } from "../src/protocol.js";
import { recordingLogger } from "./helpers.js";

const MASK = "***REDACTED***";
const PAT = ["forge", "pat", "fixture", "0001"].join("-");
// What production redaction makes of `<PAT><SUFFIX>`: the PAT is masked and nothing rescans the mask.
const SUFFIX = ["-reconstructed", "0123456789"].join("-");
const RECON_KEY = MASK + SUFFIX;
const RECON_FORMS = providerKeyForms(RECON_KEY);
// An ordinary gateway key, for the sinks that are shown without the production redaction.
const KEY = ["gw", "fixture", "key-9f3a1c7e", "x/y"].join("-");
const FORMS = providerKeyForms(KEY);
const NUL = String.fromCharCode(0);
const ZWSP = String.fromCharCode(0x200b);
const LOG_WITHHELD = "log record withheld: provider key form";
const escaped = (s: string): string => [...s].map((c) => "\\u" + c.charCodeAt(0).toString(16).padStart(4, "0")).join("");
const sleep = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));

const scratch = path.resolve(import.meta.dirname, "../../.uzi/scratch");
await fs.mkdir(scratch, { recursive: true });

type Engine = "codex" | "claude";
type Stage = "plan" | "code";
const ENGINES: readonly Engine[] = ["codex", "claude"];
const STAGES: readonly Stage[] = ["plan", "code"];
const COMBOS: ReadonlyArray<readonly [Engine, Stage]> = ENGINES.flatMap((e) => STAGES.map((s) => [e, s] as const));

const planText = JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] });
const codeText = JSON.stringify({ findings: [] });
const cleanText = (stage: Stage): string => (stage === "plan" ? planText : codeText);
/** A verdict of `stage` with one free-text field: the summary of a plan item, the title of a code finding. */
const verdictWith = (stage: Stage, value: string): string => stage === "plan"
  ? JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [{ file: "a.ts", severity: "info", summary: value, rationale: "r" }] })
  : JSON.stringify({ findings: [{ id: "F1", severity: "minor", path: "a.ts", line: 1, title: value, detail: "d" }] });
const bodyField = (stage: Stage, verdict: any): unknown => (stage === "plan" ? verdict.items[0].summary : verdict.findings[0].title);

function bindingOf(engine: Engine, key: string): Record<string, unknown> {
  return engine === "codex"
    ? { provider_id: "gw-1", revision: 2, engine: "codex", protocol: "openai_responses", base_url: "https://gw.example.test/v1",
      auth_style: "bearer", credential: key, model_map: { default: { model: "gw/default-model" } } }
    : { provider_id: "c-1", revision: 1, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/anthropic",
      auth_style: "bearer", credential: key,
      model_map: { opus: { model: "corp-opus" }, sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku" } } };
}

function claimOf(stage: Stage, secrets: Record<string, unknown>, model = "sonnet"): ClaimResponse {
  const cross = stage === "code"
    ? { stage: "code", lead_run_id: "lead", round: 1, candidate_digest: "c".repeat(64), base_commit: "a".repeat(40), head_commit: "b".repeat(40),
      plan_md: "Approved plan DATA", guidance_snapshot: "", milestones: [], required_capabilities: [], required_tools: [], size_class: "small",
      code_context: { task: "context DATA" }, code_diff: "diff DATA", deadline_at: "2099-01-01T00:00:00Z" }
    : { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest", deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan",
      milestones: [], required_capabilities: [], required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" };
  return {
    kind: "cross_check", run_id: "child", claim_generation: 7, last_seq: 0, agents: [], issue_iid: null,
    issue_title: "Issue", issue_description: "Issue DATA",
    repo: { id: "repo", full_name: "owner/repo", url: "https://example.test/repo", clone_url: "https://example.test/repo.git", default_branch: "main" },
    config: { default_model: model, default_effort: "high" },
    secrets: { forge_pat: PAT, ...secrets },
    cross_check: cross,
  } as unknown as ClaimResponse;
}
const providerClaim = (engine: Engine, stage: Stage, key: string): ClaimResponse =>
  claimOf(stage, { provider: bindingOf(engine, key) }, engine === "codex" ? "gpt-6-astra" : "sonnet");
const vendorClaim = (stage: Stage): ClaimResponse =>
  claimOf(stage, { codex: { auth_mode: "api_key", access_token: "vendor-claim-token-1234", capability: "vendor-capability-1234" } }, "gpt-6-astra");

interface Wire {
  readonly root: string;
  readonly posted: OutgoingMessage[];
  readonly verdicts: any[];
  readonly states: any[];
  readonly client: WorkerClient;
  readonly git: GitCache;
  cleanup(): Promise<void>;
}
async function wire(getInputs?: () => Promise<unknown>): Promise<Wire> {
  const root = await fs.mkdtemp(path.join(scratch, "cross-check-sinks-"));
  const posted: OutgoingMessage[] = [];
  const verdicts: any[] = [];
  const states: any[] = [];
  const client = {
    reportState: async (_id: string, body: unknown) => { states.push(body); return { applied: true }; },
    getInputs: getInputs ?? (async () => ({ inputs: [] })),
    postMessages: async (_id: string, messages: OutgoingMessage[]) => { posted.push(...messages); },
    reportCrossCheckVerdict: async (_id: string, _gen: number, v: unknown) => { verdicts.push(v); },
    reportCodeCrossCheckVerdict: async (_id: string, _gen: number, v: unknown) => { verdicts.push(v); },
    getCodeSnapshotCleanup: async () => { throw new Error("unused"); },
  } as unknown as WorkerClient;
  const git = {
    ensureClone: async () => "/bare", barePathFor: () => "/bare", existingBarePathFor: async () => "/bare",
    runnerCloneAtCommit: async () => root, readBare: async () => ({ text: "diff", truncated: false }),
    removeRunnerClone: async () => {},
  } as unknown as GitCache;
  return { root, posted, verdicts, states, client, git, cleanup: () => fs.rm(root, { recursive: true, force: true }) };
}

interface Ctx {
  readonly claim: ClaimResponse;
  readonly postUsage: (payload: Record<string, unknown>) => Promise<void>;
  /** The logger the runner handed the checker: undefined for a vendor claim. */
  readonly log: Logger | undefined;
}
type Script = (ctx: Ctx) => Promise<string>;
/** An injected checker: it confirms its native cleanup (the code stage needs it) and runs `script`, as the engine's `run` would. */
const modelOf = (script: Script): Pick<CodexCrossCheck, "run"> => ({
  run: async (claim, _checkout, _home, _signal, postUsage, confirm, _activity, log) => { confirm?.(); return script({ claim, postUsage, log }); },
});
const identity = { payload: (p: Record<string, unknown>) => p, text: (s: string) => s };

interface Driven {
  readonly verdicts: any[];
  readonly states: any[];
  readonly posted: OutgoingMessage[];
  /** What the claim logger recorded (empty when `log` is given). */
  readonly lines: Array<Record<string, unknown>>;
  readonly ran: number;
}
interface Drive {
  engine?: Engine;
  stage: Stage;
  script: Script;
  claim?: ClaimResponse;
  /** The credential of the default provider claim. */
  key?: string;
  /** Replace the production redactors (the test seam). */
  isolated?: boolean;
  log?: Logger;
  getInputs?: () => Promise<unknown>;
  checkpointRetryMs?: number;
}
async function drive(d: Drive): Promise<Driven> {
  const engine = d.engine ?? "codex";
  const w = await wire(d.getInputs);
  const rec = recordingLogger();
  let ran = 0;
  const model = modelOf(async (ctx) => { ran++; return d.script(ctx); });
  const wrong = { run: async () => { assert.fail("wrong family"); } };
  const claim = d.claim ?? providerClaim(engine, d.stage, d.key ?? RECON_KEY);
  const runner = new CrossCheckRunner(w.client, w.git, d.log ?? rec.logger, {
    homeRoot: w.root, pollMs: 1, batchMs: 5, modelTimeoutMs: 5000,
    model: engine === "codex" ? model : wrong,
    claudeModel: engine === "claude" ? model : wrong,
    ...(d.isolated ? { redactorsForTest: () => identity } : {}),
    ...(d.checkpointRetryMs !== undefined ? { checkpointRetryMs: d.checkpointRetryMs } : {}),
  });
  try {
    await runner.execute(claim);
    return { verdicts: [...w.verdicts], states: [...w.states], posted: [...w.posted], lines: rec.lines as Array<Record<string, unknown>>, ran };
  } finally { await w.cleanup(); }
}

const failedBody = (stage: Stage, reason: string): unknown => stage === "plan"
  ? { verdict: "failed", reason_class: reason, summary: "The cross-check did not complete.", items: [] }
  : { outcome: "failed", reason_class: reason, findings: [] };
const logged = (d: Driven, msg: string): Array<Record<string, unknown>> => d.lines.filter((l) => l["msg"] === msg);
/** Whether `needle`, raw or JSON-escaped, is anywhere in what left the worker: the verdicts, the posted frames and the recorded log lines. */
const leaked = (d: Driven, needle: string): boolean => {
  const all = JSON.stringify([d.verdicts, d.posted, d.lines]);
  return all.includes(needle) || all.includes(JSON.stringify(needle).slice(1, -1));
};
/** A single failed verdict, never a success, and a run reported failed and never completed. */
function assertFailedOnly(d: Driven, stage: Stage): void {
  assert.deepEqual(d.verdicts, [failedBody(stage, "model_error")], "exactly one verdict, the failed one: no success was sent");
  assert.ok(d.states.some((s) => s.status === "failed"), "the run was reported failed");
  assert.equal(d.states.some((s) => s.status === "completed"), false, "and never completed");
}
/** The one fixed outcome of a sink refusal: the failed verdict above, with the guard's own code in the log. */
function assertRefused(d: Driven, stage: Stage, code = "provider_key_sink"): void {
  assertFailedOnly(d, stage);
  const incomplete = logged(d, "cross-check execution incomplete");
  assert.equal(incomplete.length, 1);
  assert.equal(incomplete[0]!["code"], code);
  assert.equal(incomplete[0]!["reason_class"], "model_error");
}
const resultUsage = (extra: Record<string, unknown> = {}): Record<string, unknown> =>
  ({ event: "result", subtype: "cross_check", is_error: false, modelUsage: { m: { inputTokens: 1, outputTokens: 1, ...extra } } });
const initUsage = (model = "m"): Record<string, unknown> => ({ event: "init", model, harness: "codex" });
const seqsOf = (d: Driven): number[] => d.posted.map((m) => m.seq).sort((a, b) => a - b);

/**
 * Capture what the real logger writes (its lines are JSON records that open with the `ts` member) to stdout and stderr for the duration
 * of `work`, and pass every other write on untouched. The test runner's own events travel over this process's stdout, and a mock that
 * swallowed all of it would lose the events of whatever test finished or began inside the window, a failure included.
 */
async function captured(work: () => Promise<void>): Promise<string> {
  const chunks: string[] = [];
  const originals = [process.stdout.write, process.stderr.write] as const;
  const intercept = (original: typeof process.stdout.write, stream: NodeJS.WriteStream): typeof process.stdout.write =>
    ((chunk: unknown, ...rest: unknown[]): boolean => {
      if (typeof chunk === "string" && chunk.startsWith('{"ts":"')) { chunks.push(chunk); return true; }
      return (original as (...a: unknown[]) => boolean).call(stream, chunk, ...rest);
    }) as typeof process.stdout.write;
  process.stdout.write = intercept(originals[0], process.stdout);
  process.stderr.write = intercept(originals[1], process.stderr);
  try { await work(); } finally { process.stdout.write = originals[0]; process.stderr.write = originals[1]; }
  return chunks.join("");
}

describe("the premise: production redaction writes the key itself", () => {
  it("`<PAT><suffix>` carries no form of the key, and the production text redactor turns it into one", () => {
    const attack = "see " + PAT + SUFFIX;
    assert.deepEqual(RECON_FORMS.filter((f) => attack.includes(f)), [], "every early scan passes it");
    const redacted = makeTextRedactor([PAT, ...RECON_FORMS])(attack);
    assert.ok(RECON_FORMS.some((f) => redacted.includes(f)), "the redaction wrote the key: " + redacted);
  });
});

describe("the verdict body is a final sink: finalize runs after the production redaction", () => {
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: <PAT><suffix> in a verdict string leaves the redaction as the key, and no success verdict is sent`, async () => {
      const text = verdictWith(stage, "see " + PAT + SUFFIX);
      const d = await drive({ engine, stage, script: async () => text });
      assertRefused(d, stage);
      assert.equal(leaked(d, RECON_KEY), false, "no verdict, frame or log record carries the key");
      assert.equal(d.ran, 1);
    });

    it(`${engine} ${stage}: a clean verdict is delivered as it was (control)`, async () => {
      const d = await drive({ engine, stage, script: async () => verdictWith(stage, "all fine") });
      assert.equal(d.verdicts.length, 1);
      assert.equal(stage === "plan" ? d.verdicts[0].verdict : d.verdicts[0].outcome, stage === "plan" ? "approve" : "completed");
      assert.equal(bodyField(stage, d.verdicts[0]), "all fine");
      assert.equal(d.states.some((s) => s.status === "completed"), true);
    });
  }

  // A key whose Go encoding spells it: the api stores the decoded string and writes it back with Go's encoding/json, which
  // writes `&` as a backslash, a u and 0026. The key holds that escape text, so the value `...&...` is not the key and its
  // serialization is not either; only the re-encoded serialization is.
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: a value whose Go-HTML-escaped serialization spells the key is refused (the key holds the escape text)`, async () => {
      const goKey = "gw-fixture" + String.fromCharCode(92) + "u0026key-9f3a1c7e";
      const value = "gw-fixture&key-9f3a1c7e";
      assert.equal(goKey, "gw-fixture\\u0026key-9f3a1c7e");
      const text = verdictWith(stage, value);
      assert.deepEqual(providerKeyForms(goKey).filter((f) => text.includes(f)), [], "control: the text carries no form of the key");
      const d = await drive({ engine, stage, key: goKey, isolated: true, script: async () => text });
      assertRefused(d, stage);
      assert.equal(JSON.stringify(d.verdicts).includes(value), false, "no verdict carries the value");
    });
  }
});

describe("the batcher is a final sink: a frame that carries the key is dropped with no seq, and the check fails", () => {
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: <PAT><suffix> in a usage result leaves the redaction as the key; the frame is never sent`, async () => {
      const d = await drive({ engine, stage, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await sleep(30);
        await postUsage(resultUsage({ note: "see " + PAT + SUFFIX }));
        await sleep(30);
        return cleanText(stage);
      } });
      assertRefused(d, stage);
      assert.equal(leaked(d, RECON_KEY), false, "no frame carries the key");
      assert.equal(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "result"), false, "the refused result frame was dropped");
      assert.ok(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "init"), "the clean init frame was delivered");
      const seqs = seqsOf(d);
      assert.deepEqual(seqs, seqs.map((_, i) => i + 1), "the stream stays gapless: the refused frame took no seq");
    });
  }

  it("a key reconstructed in a usage MEMBER NAME is dropped too", async () => {
    const d = await drive({ stage: "plan", script: async ({ postUsage }) => {
      await postUsage(initUsage());
      await postUsage({ event: "result", subtype: "cross_check", is_error: false, modelUsage: { [PAT + SUFFIX]: { inputTokens: 1 } } });
      await sleep(30);
      return planText;
    } });
    assertRefused(d, "plan");
    assert.equal(leaked(d, RECON_KEY), false);
  });
});

describe("the checkpoint check: an offer that cannot pass the final sink is never kept", () => {
  /** init is delivered, then `offer`, then the result: what the Codex engine sends. */
  const offered = (stage: Stage, offers: Array<Record<string, unknown>>, early = false): Script => async ({ postUsage }) => {
    // Early: the offers come and the result follows at once, with no init delivered in between: an offer kept pending is cleared by the result.
    if (early) { for (const offer of offers) await postUsage(offer); await postUsage(resultUsage()); await sleep(30); return cleanText(stage); }
    await postUsage(initUsage());
    await sleep(40);
    for (const offer of offers) { await postUsage(offer); await sleep(40); }
    await postUsage(resultUsage());
    await sleep(30);
    return cleanText(stage);
  };
  const checkpoint = (note: string): Record<string, unknown> =>
    ({ event: CODEX_USAGE_CHECKPOINT_EVENT, subtype: "cross_check", modelUsage: { m: { inputTokens: 1, note } } });
  const checkpoints = (d: Driven): Array<Record<string, unknown>> =>
    d.posted.map((m) => m.payload as Record<string, unknown>).filter((p) => p["event"] === CODEX_USAGE_CHECKPOINT_EVENT);

  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: an offer carrying a reconstructed key, made before init is delivered, is refused when offered: it is never retained, and it fails the check`, async () => {
      // Kept pending it would wait for init and be cleared by the result: the batcher would never see it.
      const d = await drive({ engine, stage, script: offered(stage, [checkpoint("see " + PAT + SUFFIX)], true), checkpointRetryMs: 5 });
      assertRefused(d, stage);
      assert.equal(leaked(d, RECON_KEY), false);
      assert.deepEqual(checkpoints(d), [], "no checkpoint was emitted");
    });

    it(`${engine} ${stage}: an offer carrying a reconstructed key, made once init is delivered, is refused: never emitted, and it fails the check`, async () => {
      const d = await drive({ engine, stage, script: offered(stage, [checkpoint("see " + PAT + SUFFIX)]) });
      assertRefused(d, stage);
      assert.equal(leaked(d, RECON_KEY), false);
      assert.deepEqual(checkpoints(d), []);
    });

    it(`${engine} ${stage}: a clean checkpoint is emitted as it is today (control)`, async () => {
      const d = await drive({ engine, stage, script: offered(stage, [checkpoint("fine")]) });
      assert.equal(d.verdicts.length, 1);
      assert.equal(stage === "plan" ? d.verdicts[0].verdict : d.verdicts[0].outcome, stage === "plan" ? "approve" : "completed");
      assert.equal(checkpoints(d).length, 1, "the clean checkpoint reached the wire");
    });
  }

  it("a refused offer does not replace the one already waiting: the clean one is the one emitted", async () => {
    // The first offer is held until init is delivered; the refused one arrives meanwhile and must leave the slot alone.
    const d = await drive({ stage: "plan", checkpointRetryMs: 5, script: async ({ postUsage }) => {
      await postUsage(checkpoint("clean-first"));
      await postUsage(checkpoint("see " + PAT + SUFFIX));
      await postUsage(initUsage());
      await sleep(80);
      await postUsage(resultUsage());
      await sleep(30);
      return planText;
    } });
    assertRefused(d, "plan");
    assert.equal(leaked(d, RECON_KEY), false);
    assert.deepEqual(checkpoints(d).map((p) => (p["modelUsage"] as any).m.note), ["clean-first"], "the offer that waited is the one emitted");
  });

  it("a vendor claim's checkpoint is not screened (the check is a provider-bound one)", async () => {
    const d = await drive({ stage: "plan", claim: vendorClaim("plan"), script: offered("plan", [checkpoint("see " + PAT + SUFFIX)]) });
    assert.equal(d.verdicts.length, 1);
    assert.equal(d.verdicts[0].verdict, "approve");
    assert.equal(checkpoints(d).length, 1);
    assert.ok(JSON.stringify(checkpoints(d)).includes(MASK + SUFFIX), "the vendor frame is masked as it always was");
  });
});

describe("a refused usage frame records no seq: init and the usage tail are bookkept only for what was numbered", () => {
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: after a refused init, a clean checkpoint finds no init to wait on and is never emitted`, async () => {
      const d = await drive({ engine, stage, checkpointRetryMs: 5, script: async ({ postUsage }) => {
        await postUsage(initUsage("see " + PAT + SUFFIX)); // refused: no seq, so no initSeq
        await sleep(40);
        await postUsage({ event: CODEX_USAGE_CHECKPOINT_EVENT, subtype: "cross_check", modelUsage: { m: { inputTokens: 1 } } });
        await sleep(60);
        await postUsage(resultUsage());
        await sleep(30);
        return cleanText(stage);
      } });
      assertRefused(d, stage);
      assert.equal(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === CODEX_USAGE_CHECKPOINT_EVENT), false,
        "a checkpoint never follows an init that was refused");
    });
  }
});

describe("the counter is read at the end of the model's run, before the verdict is screened", () => {
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: a refused frame fails the check as the sink error even when the verdict text is malformed, and no verdict state probe is made`, async () => {
      const d = await drive({ engine, stage, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await postUsage(resultUsage({ note: "see " + PAT + SUFFIX })); // refused
        await sleep(30);
        return "{ this is not json";
      } });
      assertRefused(d, stage);
      assert.equal(logged(d, "cross-check verdict malformed").length, 0, "the verdict text was never screened");
      assert.equal(d.states.filter((s) => s.status === "running").length, 1, "only the opening report: no probe before a verdict that cannot be sent");
    });
  }
});

describe("the claim's logger is a final sink: a record that carries the key is withheld, and the check fails", () => {
  /** A real logger with the PAT registered, as the worker registers it for every claim. */
  const realLogger = (): Logger => { const log = createLogger("debug"); log.addSecret(PAT); return log; };

  it("control: the unguarded real logger writes `<PAT><suffix>` as the key, and a NUL-split key as the six characters of the escape", async () => {
    const log = realLogger();
    const out = await captured(async () => {
      log.warn("checker note", { text: "see " + PAT + SUFFIX });
      log.warn("checker note", { text: KEY.slice(0, 9) + NUL + KEY.slice(9) });
    });
    assert.ok(out.includes(RECON_KEY), "the registry's scrub wrote the key");
    assert.ok(out.includes(KEY.slice(0, 9) + "\\u0000" + KEY.slice(9)), "the NUL-split key is spelled with its escape: no exact-match scrub reads it");
  });

  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: a record whose field is <PAT><suffix> is withheld; nothing carries the key and no success is reported`, async () => {
      const log = realLogger();
      let d: Driven | undefined;
      const out = await captured(async () => {
        d = await drive({ engine, stage, log, script: async ({ log: claimLog }) => {
          claimLog!.warn("checker note", { text: "see " + PAT + SUFFIX });
          await sleep(10);
          return cleanText(stage);
        } });
      });
      assert.equal(out.includes(RECON_KEY), false, "the written output carries no key");
      assert.ok(out.includes(LOG_WITHHELD), "the fixed record was written in its place");
      assert.ok(out.includes('"code":"provider_key_sink"'), "the failure is logged, with its own code");
      assertFailedOnly(d!, stage);
    });

    it(`${engine} ${stage}: a pre-verdict key split by a NUL, spelled as the six-character escape in the written line, is withheld by the decoded-token check`, async () => {
      const log = realLogger();
      log.addSecret(KEY);
      let d: Driven | undefined;
      const out = await captured(async () => {
        d = await drive({ engine, stage, log, key: KEY, script: async ({ log: claimLog }) => {
          claimLog!.warn("checker note", { text: KEY.slice(0, 9) + NUL + KEY.slice(9) });
          await sleep(10);
          return cleanText(stage);
        } });
      });
      assert.equal(out.includes(KEY.slice(0, 9) + "\\u0000" + KEY.slice(9)), false, "the split key was not written");
      assert.ok(out.includes(LOG_WITHHELD));
      assertFailedOnly(d!, stage);
    });
  }

  it("the runner's own steering line is a guarded line too: a failed input poll whose error text is <PAT><suffix> is withheld and fails the check", async () => {
    const log = realLogger();
    let d: Driven | undefined;
    const out = await captured(async () => {
      d = await drive({ stage: "plan", log, getInputs: async () => { throw new Error("poll failed: " + PAT + SUFFIX); }, script: async () => {
        await sleep(60);
        return planText;
      } });
    });
    assert.equal(out.includes(RECON_KEY), false, "the written output carries no key");
    assert.ok(out.includes(LOG_WITHHELD));
    assertFailedOnly(d!, "plan");
  });

  describe("a logger with no `guarded` of its own is still guarded, by its fields", () => {
    it("a key in a field, a name, or a child's fields is withheld and counted; a clean record and a plain frozen object pass", async () => {
      const rec = recordingLogger();
      const log: Logger = { ...rec.logger };
      assert.equal(log.guarded, undefined, "control: the fake has no guarded()");
      const d = await drive({ stage: "plan", key: KEY, log, script: async ({ log: claimLog }) => {
        assert.notEqual(claimLog, log, "the checker was handed a wrapper, not the bare logger");
        claimLog!.warn("clean", { run_id: "r", n: 1, ok: true, nested: Object.freeze({ a: "b" }) });
        claimLog!.warn("value", { text: "x " + KEY });
        claimLog!.warn("name", { [KEY]: 1 });
        claimLog!.child({ at: KEY }).warn("child");
        claimLog!.warn("instance", { when: new Date(0) });
        claimLog!.warn("error object", { error: new Error("plain") });
        return planText;
      } });
      assertFailedOnly(d, "plan");
      const written = rec.lines.map((l) => (l as Record<string, unknown>)["msg"]);
      assert.ok(written.includes("clean"), "a clean record passes through");
      for (const refused of ["value", "name", "child", "instance", "error object"]) assert.equal(written.includes(refused), false, refused + " was not written");
      assert.equal(written.filter((m) => m === LOG_WITHHELD).length, 5, "each refused record was replaced by the fixed one");
      assert.equal(JSON.stringify(rec.lines).includes(KEY), false, "no recorded line carries the key, the child's base fields included");
    });
  });
});

describe("the sinks refuse on their own, with the production redaction taken out (the redactorsForTest seam)", () => {
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: a verdict value spelled with \\u escapes is the fixed residual error; no validator saw it`, async () => {
      const text = verdictWith(stage, "x").replace('"x"', `"${escaped(KEY)}"`);
      assert.equal(FORMS.some((f) => text.includes(f)), false, "control: the raw text carries no form of the key");
      assert.ok(text.includes(escaped(KEY)));
      const d = await drive({ engine, stage, key: KEY, isolated: true, script: async () => text });
      assertRefused(d, stage, "provider_key_residual");
      assert.equal(JSON.stringify(d.verdicts).includes(KEY), false);
    });

    it(`${engine} ${stage}: a NUL-split key in a usage frame is whole again once sanitized, and the batcher refuses it`, async () => {
      const d = await drive({ engine, stage, key: KEY, isolated: true, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await sleep(30);
        await postUsage(resultUsage({ note: KEY.slice(0, 9) + NUL + KEY.slice(9) }));
        await sleep(30);
        return cleanText(stage);
      } });
      assertRefused(d, stage);
      assert.equal(leaked(d, KEY), false, "no frame carries the rejoined key");
      assert.equal(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "result"), false);
    });

    it(`${engine} ${stage}: a U+200B-split key in a usage frame is refused`, async () => {
      const d = await drive({ engine, stage, key: KEY, isolated: true, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await sleep(30);
        await postUsage(resultUsage({ note: KEY.slice(0, 9) + ZWSP + KEY.slice(9) }));
        await sleep(30);
        return cleanText(stage);
      } });
      assertRefused(d, stage);
      assert.equal(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "result"), false);
    });
  }

  // Keys with a character JSON escapes (a quote, a backslash), one the key forms spell differently (a slash) or Go's encoder escapes (&).
  for (const [engine, stage] of COMBOS) for (const [name, ch] of [["slash", "/"], ["quote", "\""], ["backslash", "\\"], ["ampersand", "&"]] as const) {
    it(`${engine} ${stage}: a key containing a ${name} in a usage frame is refused, in every spelling it could be sent`, async () => {
      const key = `gw-fixture-key${ch}9f3a1c7e-xy`;
      const d = await drive({ engine, stage, key, isolated: true, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await sleep(30);
        await postUsage(resultUsage({ note: "x " + key + " y" }));
        await sleep(30);
        return cleanText(stage);
      } });
      assertRefused(d, stage);
      assert.equal(leaked(d, key), false);
      assert.equal(JSON.stringify(d.posted).includes(key.replace("&", "\\u0026")), false, "nor as the api would write it");
    });
  }
});

describe("a vendor claim is unchanged: no key, no guard, no screened verdict", () => {
  for (const stage of STAGES) {
    it(`${stage}: the checker gets no guarded logger, usage frames are masked and delivered, and the verdict is delivered`, async () => {
      let handed: unknown = "unset";
      const d = await drive({ stage, claim: vendorClaim(stage), script: async ({ postUsage, log }) => {
        handed = log;
        await postUsage(initUsage());
        await sleep(30);
        await postUsage(resultUsage({ note: "see " + PAT + SUFFIX }));
        await sleep(30);
        return verdictWith(stage, "see " + PAT + SUFFIX);
      } });
      assert.equal(handed, undefined, "a vendor checker is handed no per-claim logger");
      assert.equal(d.verdicts.length, 1);
      assert.equal(stage === "plan" ? d.verdicts[0].verdict : d.verdicts[0].outcome, stage === "plan" ? "approve" : "completed");
      assert.equal(bodyField(stage, d.verdicts[0]), "see " + MASK + SUFFIX, "masked as it always was, and delivered");
      assert.ok(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "result"), "the usage result frame was delivered");
    });
  }
});

describe("a gateway limit stays a model error through the existing error-result path", () => {
  const initFrame = { type: "system", subtype: "init", session_id: "s", model: "sonnet", tools: ["Read", "Grep", "Glob"],
    mcp_servers: [], plugins: [], agents: ["claude", "general-purpose", "statusline-setup"], skills: ["doctor"] };
  for (const [name, frames, code] of [
    ["a 429 as an assistant rate_limit error", [initFrame, { type: "assistant", parent_tool_use_id: null, error: "rate_limit", message: { content: [{ type: "text", text: "limit" }] } }], "provider_error"],
    ["a 529 as an error result", [initFrame, { type: "result", subtype: "error_during_execution", is_error: true, api_error_status: 529, num_turns: 1 }], "checker_error_result"],
    ["a 429 as an error result", [initFrame, { type: "result", subtype: "error_during_execution", is_error: true, api_error_status: 429, num_turns: 1 }], "checker_error_result"],
  ] as const) {
    for (const stage of STAGES) {
      it(`${stage}: ${name} fails the check as model_error: no park, no cooldown, no second query`, async () => {
        const w = await wire();
        const rec = recordingLogger();
        let queries = 0;
        const runner = new CrossCheckRunner(w.client, w.git, rec.logger, {
          homeRoot: w.root, pollMs: 1, batchMs: 5, modelTimeoutMs: 5000,
          claudeQueryFn: (() => { queries++; return (async function* () { yield* frames; })(); }) as never,
          model: { run: async () => { assert.fail("wrong family"); } },
        });
        try {
          await runner.execute(providerClaim("claude", stage, KEY));
          assert.equal(queries, 1, "one query: no retry and no fallback checker");
          assert.deepEqual(w.verdicts, [failedBody(stage, "model_error")]);
          const incomplete = rec.lines.filter((l) => (l as Record<string, unknown>)["msg"] === "cross-check execution incomplete") as Array<Record<string, unknown>>;
          assert.equal(incomplete.length, 1);
          assert.equal(incomplete[0]!["code"], code);
          assert.deepEqual([...new Set(w.states.map((s) => s.status))].sort(), ["failed", "running"], "no park or cooldown state was reported");
        } finally { await w.cleanup(); }
      });
    }
  }
});
