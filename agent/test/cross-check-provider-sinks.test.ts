// PRD #4322 D33 and D36 (M2b, unit 3b): the final sinks of a provider-bound cross-check, driven through CrossCheckRunner on BOTH
// checker engines and at BOTH stages: the verdict body, the batcher's frames, the usage checkpoints and the log.
//
// Why a final sink at all. The production redactors mask the forge PAT, the run variables and the other secrets with
// `***REDACTED***` and never rescan what they wrote. A provider key is any printable ASCII string of 16 to 4096 characters, so a
// key of the form `***REDACTED***<suffix>` is RECONSTRUCTED from `<PAT><suffix>`: every early scan (which sees `<PAT><suffix>`)
// passes, and the redaction itself writes the key. The tests with no seam run the real redactors and show that; the ones with the
// `redactorsForTest` seam take the production redaction out of the picture to show that each sink refuses on its own.
//
// PRD #4322 D38 (the key-shape rule): the checks of those sinks read one string token at a time, so a provider binding whose key
// could be spelled across tokens is refused up front (providerKeyShapeRefusal), as checker_unavailable, before any model or gateway request.
// The fixtures that follow it are keys the rule ACCEPTS, spelled by one token only through the escape a serializer wrote: they are
// what the raw halves of the shared check are for, and each half is shown to be needed.
//
// Every key and token below is assembled from fragments at run time.
import { describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import path from "node:path";
import { MessageBatcher } from "../src/batcher.js";
import { PAYLOAD_WALK_LIMITS } from "../src/bounded-json.js";
import { CODEX_USAGE_CHECKPOINT_EVENT, type CodexCrossCheck } from "../src/codex/cross-check.js";
import { CrossCheckRunner } from "../src/cross-check-runner.js";
import { createLogger, type Logger } from "../src/log.js";
import { goHtmlEscaped, providerKeyShapeRefusal } from "../src/provider-verdict-guard.js";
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
// Two keys the key-shape rule ACCEPTS (no structural character, not a number), each spelled by ONE string token only through an
// escape a serializer wrote. The first starts in the tail of the escape Go's encoder writes for `&` (a backslash, a u and 0026): it
// holds no backslash itself. The second starts in the tail JSON.stringify writes for a line feed (a backslash and an n).
const AMP_KEY = ["u0026", "key-9f3a1c7e"].join("");
const AMP_VALUE = "gw-fixture&key-9f3a1c7e";
const LF = String.fromCharCode(10);
const LF_KEY = ["nkey", "9f3a1c7e", "xyz"].join("-");
const LF_VALUE = "gw" + LF + "key-9f3a1c7e-xyz";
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
/** Seams on the fake worker client: each runs BEFORE the default behaviour (a throw or a delay there is the client's). */
interface Hooks {
  getInputs?: () => Promise<unknown>;
  /** `nth` is the 1-based number of this report. */
  reportState?: (nth: number, body: unknown) => Promise<void>;
  /** `nth` is the 1-based number of this call. */
  postMessages?: (nth: number, messages: OutgoingMessage[]) => Promise<void>;
  ackInputs?: () => Promise<unknown>;
  applyInputs?: () => Promise<unknown>;
}
async function wire(hooks: Hooks = {}): Promise<Wire> {
  const root = await fs.mkdtemp(path.join(scratch, "cross-check-sinks-"));
  const posted: OutgoingMessage[] = [];
  const verdicts: any[] = [];
  const states: any[] = [];
  let postCalls = 0;
  const client = {
    reportState: async (_id: string, body: unknown) => { states.push(body); await hooks.reportState?.(states.length, body); return { applied: true }; },
    getInputs: hooks.getInputs ?? (async () => ({ inputs: [] })),
    ...(hooks.ackInputs ? { ackInputs: hooks.ackInputs } : {}),
    ...(hooks.applyInputs ? { applyInputs: hooks.applyInputs } : {}),
    postMessages: async (_id: string, messages: OutgoingMessage[]) => { await hooks.postMessages?.(++postCalls, messages); posted.push(...messages); },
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
  hooks?: Hooks;
  checkpointRetryMs?: number;
}
async function drive(d: Drive): Promise<Driven> {
  const engine = d.engine ?? "codex";
  const w = await wire({ ...d.hooks, ...(d.getInputs ? { getInputs: d.getInputs } : {}) });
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
/**
 * The one fixed outcome of a refused key shape (PRD #4322 D38): the checker never ran (no model or gateway request), the one verdict is
 * the failed one as an UNAVAILABLE checker, one warn line carries the fixed code, one fixed diagnostic frame was delivered, and none of
 * them carries the key. `key` is the credential the claim carried, checked for leaks when it is a non-empty string.
 */
function assertKeyShapeRefused(d: Driven, stage: Stage, key: unknown): void {
  assert.equal(d.ran, 0, "the checker never ran");
  assert.deepEqual(d.verdicts, [failedBody(stage, "checker_unavailable")], "exactly one verdict, the failed one, as an unavailable checker");
  assert.ok(d.states.some((s) => s.status === "failed"), "the run was reported failed");
  assert.equal(d.states.some((s) => s.status === "completed"), false, "and never completed");
  const refused = logged(d, "cross-check provider key shape refused");
  assert.equal(refused.length, 1, "one warn line");
  assert.equal(refused[0]!["level"], "warn");
  assert.equal(refused[0]!["code"], "provider_key_shape");
  assert.equal(refused[0]!["reason_class"], "checker_unavailable");
  assert.equal(logged(d, "cross-check execution incomplete").length, 0, "it is not a model error");
  const frames = d.posted.map((m) => m.payload as Record<string, unknown>);
  assert.deepEqual(frames.map((p) => p["event"]), ["cross_check_diagnostic"], "the one fixed diagnostic frame, and no activity frame");
  assert.equal(frames[0]!["code"], "provider_key_shape");
  assert.equal(frames[0]!["reason_class"], "checker_unavailable");
  assert.equal(frames[0]!["stage"], stage);
  if (typeof key === "string" && key !== "") assert.equal(leaked(d, key), false, "no verdict, frame or log record carries the key");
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

  // A key that holds Go's escape text WITH its backslash (the api stores the decoded string and writes it back with Go's
  // encoding/json, which writes `&` as a backslash, a u and 0026) is refused up front by the key-shape rule: the old fixture of this
  // file, now a pin of the rule's refusal. The two fixtures after it are keys the rule accepts.
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: a key that holds Go's escape text, with its backslash, is refused up front by the key-shape rule: no checker runs`, async () => {
      const goKey = "gw-fixture" + String.fromCharCode(92) + "u0026key-9f3a1c7e";
      assert.equal(goKey, "gw-fixture\\u0026key-9f3a1c7e");
      assert.equal(providerKeyShapeRefusal(goKey), "structural_character");
      const d = await drive({ engine, stage, key: goKey, isolated: true, script: async () => verdictWith(stage, AMP_VALUE) });
      assertKeyShapeRefused(d, stage, goKey);
    });

    // The Go-HTML half alone: the decoded value and JSON.stringify of it hold no form of the key; the serialization with Go's escape
    // written out does, and starts inside the escape's tail (`u0026key-...`).
    it(`${engine} ${stage}: a verdict value whose Go-HTML-escaped serialization spells a key that starts in the escape's tail is refused (the key holds no backslash)`, async () => {
      assert.equal(providerKeyShapeRefusal(AMP_KEY), undefined, "control: the key-shape rule accepts the key");
      const text = verdictWith(stage, AMP_VALUE);
      assert.deepEqual(providerKeyForms(AMP_KEY).filter((f) => text.includes(f)), [], "control: the text carries no form of the key");
      const d = await drive({ engine, stage, key: AMP_KEY, script: async () => text });
      assertRefused(d, stage);
      assert.equal(JSON.stringify(d.verdicts).includes(AMP_VALUE), false, "no verdict carries the value");
      assert.equal(d.ran, 1);
    });

    // The raw JSON half alone: the decoded value (a line feed inside) holds no form of the key; JSON.stringify writes the line feed as
    // a backslash and an n, and the key starts at that n. The verdict text spells the line feed as \u000a so that the text screening
    // (which reads the text as returned) sees no form either.
    it(`${engine} ${stage}: a verdict value whose JSON serialization spells a key that starts in a line feed's escape tail is refused`, async () => {
      assert.equal(providerKeyShapeRefusal(LF_KEY), undefined, "control: the key-shape rule accepts the key");
      const text = verdictWith(stage, "PLACEHOLDER").replace('"PLACEHOLDER"', '"gw\\u000akey-9f3a1c7e-xyz"');
      assert.ok(text.includes("\\u000a"), "control: the text spells the line feed as an escape");
      assert.deepEqual(providerKeyForms(LF_KEY).filter((f) => text.includes(f)), [], "control: the text carries no form of the key");
      const d = await drive({ engine, stage, key: LF_KEY, script: async () => text });
      assertRefused(d, stage);
      assert.equal(JSON.stringify(d.verdicts).includes("key-9f3a1c7e-xyz"), false, "no verdict carries the value");
      assert.equal(d.ran, 1);
    });
  }

  // The decoded half alone (PRD #4322 D36): `<PAT>` + NUL + suffix is, once the redaction has masked the PAT, a reconstructed key split
  // by a control character. JSON.stringify spells the NUL as a six-character escape, so neither raw half joins it.
  for (const [engine, stage] of COMBOS) {
    it(`${engine} ${stage}: a verdict value <PAT>, a NUL, then the suffix is a reconstructed key split by a NUL, and only the decoded half sees it`, async () => {
      const text = verdictWith(stage, "see " + PAT + NUL + SUFFIX);
      assert.ok(text.includes("\\u0000"), "control: the NUL is an escape in the text");
      const d = await drive({ engine, stage, script: async () => text });
      assertRefused(d, stage);
      assert.equal(leaked(d, RECON_KEY), false);
      assert.equal(d.ran, 1);
    });
  }
});

describe("the key-shape rule at the runner (PRD #4322 D38): a refused key is checker_unavailable before any model or gateway request", () => {
  const BS = String.fromCharCode(92);
  const SHAPES: ReadonlyArray<readonly [string, string]> = [
    ["a length of 15", "k".repeat(15)],
    ["a length of 4097", "k".repeat(4097)],
    ["a space", "gw-fixture key-9f3a1c7e"],
    ["a quote", 'gw-fixture-key"9f3a1c7e-xy'],
    ["a backslash", `gw-fixture-key${BS}9f3a1c7e-xy`],
    ["a comma", "gw-fixture-key,9f3a1c7e-xy"],
    ["a colon", "gw-fixture-key:9f3a1c7e-xy"],
    ["an opening bracket", "gw-fixture-key[9f3a1c7e-xy"],
    ["a closing bracket", "gw-fixture-key]9f3a1c7e-xy"],
    ["an opening brace", "gw-fixture-key{9f3a1c7e-xy"],
    ["a closing brace", "gw-fixture-key}9f3a1c7e-xy"],
    ["only digits", "1234567890123456"],
    ["only number characters, an exponent", "1.5e+10000000000"],
    ["only number characters, a sign", "-0000000000000001"],
  ];
  for (const [engine, stage] of COMBOS) {
    for (const [name, key] of SHAPES) {
      it(`${engine} ${stage}: a key with ${name} is refused as checker_unavailable; the checker never runs, and only the fixed code and diagnostic are written`, async () => {
        assert.notEqual(providerKeyShapeRefusal(key), undefined, "control: the rule refuses the key");
        const d = await drive({ engine, stage, key, script: async () => cleanText(stage) });
        assertKeyShapeRefused(d, stage, key);
      });
    }

    // Defense in depth: decodeProviderBinding (provider-binding.ts, called from client.ts) already refuses a claim whose credential is
    // empty, missing or not a string, so none of these reaches the runner in production; the runner still refuses an empty or missing one
    // on its own. (A truthy number or boolean, or a plain object, as the credential would throw in providerKeyForms, before the rule; a
    // falsy one (0, NaN, false) takes the empty-forms branch; an array or a String object would reach the rule and be refused as
    // not_a_string. None of these is driven here.)
    for (const [name, credential] of [["an empty credential", ""], ["a missing credential", undefined]] as const) {
      it(`${engine} ${stage}: a binding with ${name} is refused the same way (defense in depth: the trigger is the binding, not the key's forms)`, async () => {
        const binding = bindingOf(engine, KEY);
        if (credential === undefined) delete binding["credential"]; else binding["credential"] = credential;
        const claim = claimOf(stage, { provider: binding }, engine === "codex" ? "gpt-6-astra" : "sonnet");
        const d = await drive({ engine, stage, claim, script: async () => cleanText(stage) });
        assertKeyShapeRefused(d, stage, credential);
      });
    }

    it(`${engine} ${stage}: a key the rule accepts runs the checker, with no code and no diagnostic of it (control)`, async () => {
      const d = await drive({ engine, stage, key: KEY, script: async () => cleanText(stage) });
      assert.equal(d.ran, 1);
      assert.equal(logged(d, "cross-check provider key shape refused").length, 0);
      assert.equal(d.posted.some((m) => (m.payload as Record<string, unknown>)["code"] === "provider_key_shape"), false);
      assert.equal(stage === "plan" ? d.verdicts[0].verdict : d.verdicts[0].outcome, stage === "plan" ? "approve" : "completed");
    });
  }

  it("a vendor claim is not subject to the rule: no binding, no refusal", async () => {
    for (const stage of STAGES) {
      const d = await drive({ stage, claim: vendorClaim(stage), script: async () => cleanText(stage) });
      assert.equal(d.ran, 1, stage);
      assert.equal(logged(d, "cross-check provider key shape refused").length, 0, stage);
    }
  });

  it("the forms of a refused key are still registered with the logger before the first request, and evicted at the end", async () => {
    const key = 'gw-fixture-key"9f3a1c7e-xy';
    for (const engine of ENGINES) {
      let heldOnFirstReport: Set<string> | undefined;
      const held = new Map<string, number>();
      const rec = recordingLogger();
      const log: Logger = { ...rec.logger,
        addSecret: (s) => { held.set(s, (held.get(s) ?? 0) + 1); },
        removeSecret: (s) => { const n = held.get(s) ?? 0; if (n <= 1) held.delete(s); else held.set(s, n - 1); } };
      const d = await drive({ engine, stage: "plan", key, log, hooks: {
        reportState: async () => { heldOnFirstReport ??= new Set(held.keys()); },
      }, script: async () => planText });
      assert.equal(d.ran, 0, engine);
      assert.ok(heldOnFirstReport, engine + ": the worker reported state");
      for (const form of providerKeyForms(key)) assert.ok(heldOnFirstReport.has(form), engine + ": a provider form was missing at the first state report");
      assert.deepEqual([...held.keys()], [], engine + ": and every registration was evicted");
    }
  });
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

  // The two raw halves of the shared check, each alone, through the batcher: the keys are ones the key-shape rule accepts, and no
  // decoded string of the frame holds either. Deleting either half from makeProviderSerializationCheck lets its frame through.
  for (const [engine, stage] of COMBOS) {
    for (const [half, key, value] of [
      ["Go-HTML", AMP_KEY, AMP_VALUE],
      ["raw JSON", LF_KEY, LF_VALUE],
    ] as const) {
      it(`${engine} ${stage}: a usage value whose ${half} serialization spells a key that starts in an escape tail is dropped with no seq (the ${half} half alone)`, async () => {
        assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
        const d = await drive({ engine, stage, key, script: async ({ postUsage }) => {
          await postUsage(initUsage());
          await sleep(30);
          await postUsage(resultUsage({ note: value }));
          await sleep(30);
          return cleanText(stage);
        } });
        assertRefused(d, stage);
        assert.equal(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "result"), false, "the refused result frame was dropped");
        assert.ok(d.posted.some((m) => (m.payload as Record<string, unknown>)["event"] === "init"), "the clean init frame was delivered");
        const seqs = seqsOf(d);
        assert.deepEqual(seqs, seqs.map((_, i) => i + 1), "the stream stays gapless: the refused frame took no seq");
      });
    }
  }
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

    // Offered before init is delivered and cleared by the result frame that follows at once, an offer never reaches the batcher: only the
    // early check sees it, so what it refuses is counted there or nowhere.
    it(`${engine} ${stage}: an over-bound offer, cleared by the result before it could be emitted, is refused when offered and counted (the early walk)`, async () => {
      const big = { ...checkpoint("fine"), rows: Object.assign([], { length: PAYLOAD_WALK_LIMITS.maxNodes + 1 }) };
      const d = await drive({ engine, stage, script: offered(stage, [big], true), checkpointRetryMs: 5 });
      assertRefused(d, stage);
      assert.deepEqual(checkpoints(d), [], "no checkpoint was emitted");
    });

    it(`${engine} ${stage}: a key split by a NUL in an offer, cleared by the result before it could be emitted, is refused when offered and counted`, async () => {
      const d = await drive({ engine, stage, key: KEY, isolated: true, script: offered(stage, [checkpoint(KEY.slice(0, 9) + NUL + KEY.slice(9))], true), checkpointRetryMs: 5 });
      assertRefused(d, stage);
      assert.equal(leaked(d, KEY), false);
      assert.deepEqual(checkpoints(d), []);
    });

    // The early check reads the envelope the batcher would send, not the offer as it came: a lone surrogate is replaced before anything is
    // sent, so a key that begins in the escape JSON.stringify writes for one (a backslash, a u, d800) is not on the wire, and an offer that
    // would only look like one unsanitized must not fail the check.
    it(`${engine} ${stage}: an offer whose lone surrogate sanitation replaces holds no key: the early check is made on the sanitized envelope, and the checkpoint is emitted`, async () => {
      const key = ["ud800", "abcdefgh", "ijklmnop"].join("");
      const offer = checkpoint(String.fromCharCode(0xd800) + "abcdefghijklmnop");
      assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
      assert.ok(JSON.stringify(offer).includes(key), "control: the offer as it came spells the key in its JSON");
      const d = await drive({ engine, stage, key, isolated: true, script: offered(stage, [offer]) });
      assert.equal(d.verdicts.length, 1, "the check was not failed");
      assert.equal(stage === "plan" ? d.verdicts[0].verdict : d.verdicts[0].outcome, stage === "plan" ? "approve" : "completed");
      assert.equal(checkpoints(d).length, 1, "the checkpoint reached the wire, sanitized");
      assert.equal(JSON.stringify(checkpoints(d)).includes(key), false);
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

  for (const [engine, stage] of COMBOS) {
    for (const result of ["refusal", "cancel", "clean"] as const) {
      it(`${engine} ${stage}: a held steering poll settles before a verdict (${result})`, async () => {
        let startPoll!: () => void;
        const polling = new Promise<void>((resolve) => { startPoll = resolve; });
        let finishPoll!: () => void;
        const release = new Promise<void>((resolve) => { finishPoll = resolve; });
        let finishSummary!: () => void;
        const summarized = new Promise<void>((resolve) => { finishSummary = resolve; });
        const input = { id: 17, kind: "cancel" };
        const receipt = async () => ({ active: true, inputs: [input] });
        const log = realLogger();
        let d: Driven | undefined;
        const out = await captured(async () => {
          const run = drive({
            engine, stage, log, script: async () => { await polling; return cleanText(stage); },
            getInputs: async () => {
              startPoll();
              await release;
              if (result === "refusal") throw new Error("poll failed: " + PAT + SUFFIX);
              return result === "cancel" ? { inputs: [input], receipts: true } : { inputs: [] };
            },
            hooks: {
              ackInputs: receipt,
              applyInputs: receipt,
              postMessages: async (_nth, messages) => {
                if (messages.some((message) => message.payload["event"] === "check_activity_summary")) finishSummary();
              },
            },
          });
          try {
            await summarized;
            // Let the runner continue after its summary flush, with the input request still held.
            await new Promise<void>((resolve) => { setImmediate(resolve); });
          } finally {
            finishPoll();
            d = await run;
          }
        });
        if (result === "refusal") {
          assert.equal(out.includes(RECON_KEY), false);
          assert.ok(out.includes(LOG_WITHHELD));
          assertFailedOnly(d!, stage);
        } else if (result === "cancel") {
          assert.deepEqual(d!.verdicts, [], "a cancellation delivered during the drain wins without a verdict");
          assert.equal(d!.states.some((state) => state.status === "completed"), false);
        } else {
          assert.equal(d!.verdicts.length, 1);
          assert.equal(d!.states.some((state) => state.status === "completed"), true);
        }
      });
    }

    // P3: the batcher writes through the claim's logger.
    it(`${engine} ${stage}: the batcher's own log line is the claim logger's: a failed post whose error text is <PAT><suffix> is withheld and counted`, async () => {
      const log = realLogger();
      let d: Driven | undefined;
      const out = await captured(async () => {
        d = await drive({ engine, stage, log, hooks: { postMessages: async (nth) => { if (nth === 1) throw new Error("post failed: " + PAT + SUFFIX); } },
          script: async ({ postUsage }) => { await postUsage(initUsage()); await sleep(40); return cleanText(stage); } });
      });
      assert.equal(out.includes(RECON_KEY), false, "the written output carries no key");
      assert.ok(out.includes(LOG_WITHHELD));
      assert.ok(out.includes('"code":"provider_key_sink"'), "the failure is logged, with its own code");
      assertFailedOnly(d!, stage);
    });

    it(`${engine} ${stage}: the batcher-close error line is the claim logger's: a close that rejects with <PAT><suffix> is withheld and counted`, async () => {
      const log = realLogger();
      const original = MessageBatcher.prototype.close;
      const closing = mock.method(MessageBatcher.prototype, "close", async function (this: MessageBatcher, ...args: Parameters<MessageBatcher["close"]>) {
        await original.apply(this, args);
        throw new Error("close failed: " + PAT + SUFFIX);
      });
      let d: Driven | undefined;
      let out: string;
      try {
        out = await captured(async () => { d = await drive({ engine, stage, log, script: async () => cleanText(stage) }); });
      } finally { closing.mock.restore(); }
      assert.ok(closing.mock.callCount() >= 1, "the batcher was closed through the rejecting close");
      assert.equal(out.includes(RECON_KEY), false, "the written output carries no key");
      assert.ok(out.includes(LOG_WITHHELD));
      assert.ok(out.includes('"code":"provider_key_sink"'), "the failure is logged, with its own code");
      assertFailedOnly(d!, stage);
    });
  }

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

    // W: the fields are read ONCE, into a snapshot, and the snapshot is what is checked and what is written. A getter that answers the
    // check with a clean value and the write with the key (or the other way round) is the attack; which read of the getter the check
    // makes, and which the write, is the logger's business, so the probe sweeps the number of reads before the answer changes.
    it("a getter that changes its answer between reads never gets the key written: top level, nested and a child's, in both directions", async () => {
      const rec = recordingLogger();
      const log: Logger = { ...rec.logger };
      const answers = (first: string, then: string, reads: number): (() => string) => { let n = 0; return () => (n++ < reads ? first : then); };
      const probes: string[] = [];
      const d = await drive({ stage: "plan", key: KEY, log, script: async ({ log: claimLog }) => {
        for (const [direction, first, then] of [["clean-then-key", "clean", KEY], ["key-then-clean", KEY, "clean"]] as const) {
          for (let reads = 0; reads <= 7; reads++) {
            const next = answers(first, then, reads);
            claimLog!.warn(`top ${direction} ${reads}`, { get v() { return next(); } });
            const nextNested = answers(first, then, reads);
            claimLog!.warn(`nested ${direction} ${reads}`, { outer: { get v() { return nextNested(); } } });
            const nextChild = answers(first, then, reads);
            claimLog!.child({ get at() { return nextChild(); } }).warn(`child ${direction} ${reads}`);
            probes.push(`top ${direction} ${reads}`, `nested ${direction} ${reads}`, `child ${direction} ${reads}`);
          }
        }
        return planText;
      } });
      assert.equal(JSON.stringify(rec.lines).includes(KEY), false, "no recorded line carries the key, however the getter answers");
      const lines = rec.lines as Array<Record<string, unknown>>;
      const written = new Set(lines.map((l) => l["msg"]));
      const withheld = probes.filter((p) => !written.has(p));
      assert.equal(lines.filter((l) => l["msg"] === LOG_WITHHELD).length, withheld.length, "each probe was written whole or replaced by exactly one fixed record");
      assert.ok(withheld.length > 0, "and a getter that answers with the key is withheld, not written");
      const probed = (line: Record<string, unknown>): unknown => line["v"] ?? (line["outer"] as Record<string, unknown> | undefined)?.["v"] ?? line["at"];
      for (const p of probes.filter((q) => written.has(q))) {
        assert.equal(probed(lines.find((l) => l["msg"] === p)!), "clean", `${p} was written as the clean value it was checked as`);
      }
      assertFailedOnly(d, "plan");
    });

    // A `toJSON` that is not enumerable is not seen by the walk, and the JSON round trip of the fields answers with what it returns: here a
    // string, which is not a snapshot (spread into a record it is one character per member, so a check of that record finds nothing
    // while the base logger would be handed the whole string). Only a plain, non-array object is a snapshot; anything else is withheld.
    for (const where of ["top level", "child()"] as const) {
      it(`fields whose non-enumerable toJSON answers with the key are withheld and counted, at ${where}`, async () => {
        const rec = recordingLogger();
        const log: Logger = { ...rec.logger };
        const fields = (): Record<string, unknown> => Object.defineProperty({ run_id: "r" }, "toJSON", { value: () => KEY, enumerable: false });
        assert.equal(JSON.stringify(fields()), JSON.stringify(KEY), "control: the round trip of the fields is the key, not an object");
        const d = await drive({ stage: "plan", key: KEY, log, script: async ({ log: claimLog }) => {
          if (where === "top level") claimLog!.warn("with toJSON", fields());
          else {
            const child = claimLog!.child(fields());
            child.warn("with toJSON");
            child.info("with toJSON, clean fields");
          }
          return planText;
        } });
        const written = rec.lines.map((l) => (l as Record<string, unknown>)["msg"]);
        assert.equal(written.includes("with toJSON"), false, "the record was not written");
        assert.equal(written.includes("with toJSON, clean fields"), false, "nor was any record of a child whose fields could not be bounded");
        assert.equal(written.filter((m) => m === LOG_WITHHELD).length, where === "top level" ? 1 : 2, "each refused record was replaced by the fixed one");
        assertFailedOnly(d, "plan");
      });
    }
  });

  it("a held steering poll cannot outlive the verdict deadline", async (t) => {
    t.mock.timers.enable({ apis: ["setTimeout"] });
    let startPoll!: () => void;
    const polling = new Promise<void>((resolve) => { startPoll = resolve; });
    let releasePoll!: () => void;
    const release = new Promise<void>((resolve) => { releasePoll = resolve; });
    let flushed!: () => void;
    const summary = new Promise<void>((resolve) => { flushed = resolve; });
    let failedBeforeRelease = false;
    const run = drive({
      stage: "plan",
      script: async () => { await polling; return planText; },
      getInputs: async () => { startPoll(); await release; return { inputs: [] }; },
      hooks: {
        postMessages: async (_nth, messages) => {
          if (messages.some((message) => message.payload["event"] === "check_activity_summary")) flushed();
        },
        reportState: async (_nth, body) => {
          if ((body as { status?: string }).status === "failed") failedBeforeRelease = true;
        },
      },
    });
    let result: Driven;
    try {
      await summary;
      await new Promise<void>((resolve) => { setImmediate(resolve); });
      t.mock.timers.tick(5001);
      await new Promise<void>((resolve) => { setImmediate(resolve); });
      assert.equal(failedBeforeRelease, true, "the failed check is reported without waiting for the held poll");
    } finally {
      releasePoll();
      result = await run;
    }
    assert.deepEqual(result.verdicts, [failedBody("plan", "model_timeout")]);
    assert.equal(result.states.some((state) => state.status === "completed"), false);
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

  // Keys one the key forms spell differently (a slash) or Go's encoder escapes (&): the key-shape rule accepts both, so the frame is
  // the batcher's to refuse, in every spelling it could be sent.
  for (const [engine, stage] of COMBOS) for (const [name, ch] of [["slash", "/"], ["ampersands", "&segment&"]] as const) {
    it(`${engine} ${stage}: a key containing a ${name} in a usage frame is refused, in every spelling it could be sent`, async () => {
      const key = `gw-fixture-key${ch}9f3a1c7e-xy`;
      assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
      const d = await drive({ engine, stage, key, isolated: true, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await sleep(30);
        await postUsage(resultUsage({ note: "x " + key + " y" }));
        await sleep(30);
        return cleanText(stage);
      } });
      assertRefused(d, stage);
      assert.equal(leaked(d, key), false);
      assert.equal(goHtmlEscaped(JSON.stringify(d.posted)).includes(goHtmlEscaped(key)), false, "nor as the api would write it");
    });
  }

  // A quote or a backslash in the key: spelled in the serialization by an escape, so the old fixtures of this file asserted the
  // batcher's refusal of the frame. The key-shape rule now refuses such a key before the checker runs (the batcher alone is covered in
  // batcher-provider-guard.test.ts, driven directly, as unit coverage).
  for (const [engine, stage] of COMBOS) for (const [name, ch] of [["quote", "\""], ["backslash", "\\"]] as const) {
    it(`${engine} ${stage}: a key containing a ${name} is refused up front by the key-shape rule, so no usage frame is ever produced`, async () => {
      const key = `gw-fixture-key${ch}9f3a1c7e-xy`;
      assert.equal(providerKeyShapeRefusal(key), "structural_character");
      const d = await drive({ engine, stage, key, isolated: true, script: async ({ postUsage }) => {
        await postUsage(initUsage());
        await postUsage(resultUsage({ note: "x " + key + " y" }));
        return cleanText(stage);
      } });
      assertKeyShapeRefused(d, stage, key);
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
