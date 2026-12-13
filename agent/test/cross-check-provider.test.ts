import { describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import path from "node:path";
import { rootCertificates } from "node:tls";
import { PassThrough, Writable } from "node:stream";
import { CodexCrossCheck, CrossCheckMalformedError, validateCodeFindings, validateVerdict, type CrossCheckModelDeps } from "../src/codex/cross-check.js";
import { codexCustomProviderName } from "../src/codex/config.js";
import { captureExtraCa } from "../src/codex/extra-ca.js";
import { CrossCheckCheckerUnavailableError } from "../src/codex/model-rejection.js";
import { CrossCheckRunner } from "../src/cross-check-runner.js";
import type { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import { crossCheckDiagnostic } from "../src/cross-check-diagnostic.js";
import { createLogger, type Logger } from "../src/log.js";
import { providerKeyForms } from "../src/redact.js";
import { RequestError, type WorkerClient } from "../src/client.js";
import type { GitCache } from "../src/git.js";
import type { ClaimResponse } from "../src/protocol.js";
import type { CodexEffectLaunchSpec, CodexLaunchSpec, CodexRootHandle } from "../src/codex/launcher.js";
import { nullLogger, recordingLogger } from "./helpers.js";

// Issue #4574 M2: a provider-bound Codex cross-check (plan and code) on the frozen binding. The gateway
// key is assembled at runtime (no provider-token-shaped literal in source); it is made of characters
// that are also legal in a mapped model id so a test can plant it in a model field.
const KEY = ["gw", "fixture", "key-9f3a1c7e"].join("/");
const FORMS = providerKeyForms(KEY);
const MASK = "***REDACTED***";
const scratch = path.resolve(import.meta.dirname, "../../.uzi/scratch");
await fs.mkdir(scratch, { recursive: true });

const ASTRA = "gpt-6-astra";
const MAP = { default: { model: "gw/default-model" }, [ASTRA]: { model: "gw/astra-target", context_window: 32768 } };

type Map_ = Record<string, { model: string; context_window?: number }>;
const binding = (map: Map_ = MAP, over: Record<string, unknown> = {}) => ({
  provider_id: "gw-1", revision: 2, engine: "codex", protocol: "openai_responses",
  base_url: "https://gw.example.test/v1", auth_style: "bearer", credential: KEY, model_map: map, ...over,
});

function claimOf(stage: "plan" | "code", secrets: Record<string, unknown>, model: string | null = ASTRA): ClaimResponse {
  const base = {
    kind: "cross_check", run_id: "child", claim_generation: 7, last_seq: 0, agents: [], issue_iid: null,
    issue_title: "Issue", issue_description: "Issue DATA",
    repo: { id: "repo", full_name: "owner/repo", url: "https://example.test/repo",
      clone_url: "https://example.test/repo.git", default_branch: "main" },
    config: { ...(model !== null ? { default_model: model } : {}), default_effort: "high" },
    secrets: { forge_pat: "", ...secrets },
  };
  const cross_check = stage === "code"
    ? { stage: "code", lead_run_id: "lead", round: 1, candidate_digest: "c".repeat(64),
      base_commit: "a".repeat(40), head_commit: "b".repeat(40), plan_md: "Approved plan DATA",
      guidance_snapshot: "", milestones: [], required_capabilities: [], required_tools: [], size_class: "small",
      code_context: { task: "context DATA" }, code_diff: "diff DATA", deadline_at: "2099-01-01T00:00:00Z" }
    : { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest",
      deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan", milestones: [], required_capabilities: [],
      required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" };
  return { ...base, cross_check } as unknown as ClaimResponse;
}
const providerClaim = (stage: "plan" | "code" = "plan", map: Map_ = MAP, model: string | null = ASTRA): ClaimResponse =>
  claimOf(stage, { provider: binding(map) }, model);
const vendorClaim = (model = ASTRA): ClaimResponse =>
  claimOf("plan", { codex: { auth_mode: "api_key", access_token: "vendor-claim-token-1234", capability: "vendor-capability-1234" } }, model);

const planText = JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] });
const codeText = JSON.stringify({ findings: [] });

type Frame = { id?: number | string; method?: string; params?: Record<string, any> };
type Emit = (frame: unknown) => void;

/** A ref-counting logger fake: the shape of the real registry, observable by the test. */
function countingLogger(): { log: Logger; counts: Map<string, number> } {
  const counts = new Map<string, number>();
  const log = { ...nullLogger(),
    addSecret: (s: string) => { counts.set(s, (counts.get(s) ?? 0) + 1); },
    removeSecret: (s: string) => { const n = counts.get(s); if (n === undefined) return; if (n <= 1) counts.delete(s); else counts.set(s, n - 1); },
  } as unknown as Logger;
  return { log, counts };
}

/** CodexCrossCheck over two injected NDJSON roots (the shape of codex-cross-check.test.ts's rig). */
function rig(claim: ClaimResponse, opts: { log?: Logger; notes?: (emit: Emit) => void; extraCa?: ReturnType<typeof captureExtraCa> } = {}) {
  const requests: Frame[] = [];
  const specs: (CodexLaunchSpec | CodexEffectLaunchSpec)[] = [];
  const usage: Record<string, unknown>[] = [];
  const clientCalls: string[] = [];
  const roots = (onFrame: (frame: Frame, emit: Emit) => void): CodexRootHandle => {
    const stdout = new PassThrough();
    const emit: Emit = (frame) => stdout.write(JSON.stringify(frame) + "\n");
    let buffer = "";
    const stdin = new Writable({ write(chunk, _enc, done) {
      buffer += chunk.toString();
      let nl: number;
      while ((nl = buffer.indexOf("\n")) >= 0) { const line = buffer.slice(0, nl); buffer = buffer.slice(nl + 1); onFrame(JSON.parse(line), emit); }
      done();
    } });
    return { transport: { stdin, stdout, stderr: null }, whenFailed: new Promise<Error>(() => {}), failed: undefined,
      dispose: async () => { stdout.end(); return { clean: true }; } } as unknown as CodexRootHandle;
  };
  const terminal = (emit: Emit, text = claim.cross_check?.stage === "code" ? codeText : planText): void => {
    emit({ method: "item/completed", params: { threadId: "thread", turnId: "turn", item: { type: "agentMessage", id: "assistant", text } } });
    emit({ method: "turn/completed", params: { threadId: "thread", turn: { id: "turn", status: "completed" } } });
  };
  const provider = roots((frame, emit) => {
    requests.push(frame);
    if (frame.method === "initialize") emit({ id: frame.id, result: { userAgent: "fake", codexHome: "/owned", platformFamily: "unix", platformOs: "linux" } });
    else if (frame.method === "account/login/start") emit({ id: frame.id, result: { type: "apiKey" } });
    else if (frame.method === "thread/start") emit({ id: frame.id, result: { thread: { id: "thread" } } });
    else if (frame.method === "turn/start") {
      emit({ id: frame.id, result: { turn: { id: "turn" } } });
      queueMicrotask(() => (opts.notes ?? terminal)(emit));
    }
  });
  const fileop = roots((frame, emit) => {
    const op = frame as unknown as { id: number; op: string };
    emit({ id: op.id, ok: op.op === "stat" });
  });
  const deps: CrossCheckModelDeps = {
    prepareHome: async () => {},
    launchFileop: async (spec) => { specs.push(spec); return fileop; },
    launchProvider: async (spec) => { specs.push(spec); return provider; },
    ...(opts.extraCa ? { codexExtraCa: opts.extraCa } : {}),
  };
  // Any property read or call on the worker client is a vendor operation: a provider checker makes none.
  const client = claim.secrets.codex
    ? { releaseCodex: async () => ({ auth_mode: "api_key", access_token: "released-token-1234" }) } as unknown as WorkerClient
    : new Proxy({}, { get: (_t, prop) => { clientCalls.push(String(prop)); return undefined; } }) as unknown as WorkerClient;
  const checker = new CodexCrossCheck(client, opts.log ?? nullLogger(), deps);
  const launchedProvider = (): CodexLaunchSpec => specs.find(s => "useAppServerAuth" in s && s.useAppServerAuth === true) as CodexLaunchSpec;
  return { checker, requests, specs, usage, clientCalls, terminal, launchedProvider,
    run: () => checker.run(claim, "/checkout", "/owned", new AbortController().signal, async (p) => { usage.push(p); }, () => {}) };
}

describe("provider-bound Codex checker on the frozen binding", () => {
  for (const stage of ["plan", "code"] as const) {
    it(`${stage}: the mapped target reaches every RPC, the key is the only credential, and no vendor operation occurs`, async () => {
      const { log, counts } = countingLogger();
      const r = rig(providerClaim(stage), { log });
      assert.equal(await r.run(), stage === "code" ? codeText : planText);
      const spec = r.launchedProvider();
      assert.equal(spec.authMode, "provider");
      assert.equal(spec.model, ASTRA, "the launch carries the map slot, not the target");
      assert.equal(spec.crossCheckReadOnly, true);
      assert.equal(spec.useAppServerAuth, true);
      assert.equal(spec.provider, undefined, "no vendor provider block beside a provider binding");
      assert.equal(spec.providerBinding?.provider_id, "gw-1");
      assert.equal(spec.codexExtraCa, undefined, "no private CA unless one is configured");
      const login = r.requests.find(f => f.method === "account/login/start");
      assert.deepEqual(login?.params, { type: "apiKey", apiKey: KEY }, "the frozen key is delivered over the login RPC");
      const thread = r.requests.find(f => f.method === "thread/start")!.params!;
      const turn = r.requests.find(f => f.method === "turn/start")!.params!;
      assert.equal(thread.model, "gw/astra-target");
      assert.equal(turn.model, "gw/astra-target");
      assert.equal(thread.modelProvider, codexCustomProviderName({ provider_id: "gw-1", revision: 2 }));
      assert.equal(thread.config.model_context_window, 32768);
      assert.deepEqual(r.usage[0], { event: "init", model: "gw/astra-target", harness: "codex" });
      assert.deepEqual(r.clientCalls, [], "no vendor release, refresh or admission operation");
      assert.equal(counts.size, 0, "every form the checker registered is evicted");
    });
  }

  it("registers every key form while the checker runs", async () => {
    const { log, counts } = countingLogger();
    let during: string[] = [];
    const r = rig(providerClaim(), { log, notes: (emit) => { during = [...counts.keys()]; r.terminal(emit); } });
    await r.run();
    for (const form of FORMS) assert.ok(during.includes(form), "registered during the run: " + form);
  });

  it("an unmapped model uses the default slot; an unmapped explicit pin is a typed refusal before any launch", async () => {
    const r = rig(providerClaim("plan", MAP, "gpt-6-luna"));
    await r.run();
    assert.equal(r.launchedProvider().model, "default");
    assert.equal(r.requests.find(f => f.method === "thread/start")!.params!.model, "gw/default-model");
    const pinned = providerClaim("plan", MAP, "gpt-6-luna");
    pinned.cross_check!.model_source = "pin";
    const { log, counts } = countingLogger();
    const p = rig(pinned, { log });
    await assert.rejects(p.run(), (e: unknown) => e instanceof CrossCheckCheckerUnavailableError);
    assert.equal(p.specs.length, 0, "nothing launched");
    assert.equal(counts.size, 0);
  });

  it("a model-less provider claim resolves through the default slot", async () => {
    const r = rig(providerClaim("plan", MAP, null));
    await r.run();
    assert.equal(r.requests.find(f => f.method === "turn/start")!.params!.model, "gw/default-model");
  });

  describe("usage pricing", () => {
    // The accountant keys on the model sent; gpt-6-astra is non-promotional and table-priced.
    const SAME = { default: { model: ASTRA }, [ASTRA]: { model: ASTRA } };
    const bucket = { inputTokens: 1000, cachedInputTokens: 600, cacheWriteInputTokens: 100, outputTokens: 200, reasoningOutputTokens: 50, totalTokens: 1200 };
    const usageNotes = (r: { terminal: (e: Emit) => void }) => (emit: Emit) => {
      emit({ method: "thread/tokenUsage/updated", params: { threadId: "thread", turnId: "turn", tokenUsage: { total: bucket, last: bucket } } });
      r.terminal(emit);
    };
    async function resultUsage(claim: ClaimResponse): Promise<Record<string, unknown>> {
      const r = rig(claim, { notes: (emit) => usageNotes(r)(emit) });
      await r.run();
      const result = r.usage.at(-1)!;
      assert.equal(result.event, "result");
      assert.equal(result.is_error, false);
      return (result.modelUsage as Record<string, Record<string, unknown>>)[ASTRA]!;
    }

    it("a vendor api_key checker is metered; a provider checker reports the same tokens as unreported with no cost", async () => {
      const vendor = await resultUsage(vendorClaim(ASTRA));
      const provider = await resultUsage(providerClaim("plan", SAME, ASTRA));
      assert.equal(vendor.costStatus, "metered");
      assert.equal(typeof vendor.costUSD, "number");
      assert.ok((vendor.costUSD as number) > 0);
      assert.deepEqual({ ...provider }, { inputTokens: 300, cacheReadInputTokens: 600, cacheCreationInputTokens: 100,
        outputTokens: 200, reasoningOutputTokens: 50, costStatus: "unreported" }, "tokens are reported, cost is unreported");
      assert.equal("costUSD" in provider, false, "no dollar figure on a provider run");
      const { costStatus: _v, costUSD: _c, ...vendorTokens } = vendor;
      const { costStatus: _p, ...providerTokens } = provider;
      assert.deepEqual(providerTokens, vendorTokens, "identical token counts either way");
    });
  });

  describe("private CA bundle", () => {
    async function ca() {
      const file = path.join(await fs.mkdtemp(path.join(scratch, "cc-ca-")), "ca.pem");
      await fs.writeFile(file, rootCertificates[0]! + "\n");
      try { return captureExtraCa(file)!; } finally { await fs.rm(path.dirname(file), { recursive: true, force: true }); }
    }
    it("the provider launch carries the configured bundle; without one it is absent", async () => {
      const bundle = await ca();
      const withCa = rig(providerClaim(), { extraCa: bundle });
      await withCa.run();
      assert.equal(withCa.launchedProvider().codexExtraCa, bundle);
      const without = rig(providerClaim());
      await without.run();
      assert.equal("codexExtraCa" in without.launchedProvider(), false);
    });
    it("a vendor checker never carries the bundle", async () => {
      const bundle = await ca();
      const vendor = rig(vendorClaim(), { extraCa: bundle });
      await vendor.checker.run(vendorClaim(), "/checkout", "/owned", new AbortController().signal, async () => {}).catch(() => {});
      assert.ok(vendor.specs.length > 0, "control: the vendor checker launched, so the bundle check is not vacuous");
      assert.equal(vendor.specs.some(s => "codexExtraCa" in s), false);
    });
  });
});

// ── CrossCheckRunner: registration order, scrubbers and the outer-log canaries ─────────────────────

type Harness = ReturnType<typeof harness>;
async function harness(opts: {
  reportState?: (...a: unknown[]) => Promise<unknown>;
  verdictPost?: (v: unknown, nth: number) => Promise<void>;
  codeVerdictPost?: (v: unknown, nth: number) => Promise<void>;
} = {}) {
  const root = await fs.mkdtemp(path.join(scratch, "cross-check-provider-"));
  const posted: unknown[] = [];
  const verdicts: unknown[] = [];
  let verdictCalls = 0;
  const client = {
    reportState: opts.reportState ?? (async () => ({ applied: true })),
    getInputs: async () => ({ inputs: [] }),
    postMessages: async (...args: unknown[]) => { posted.push(args); },
    reportCrossCheckVerdict: async (_id: string, _gen: number, v: unknown) => {
      verdictCalls++;
      if (opts.verdictPost) await opts.verdictPost(v, verdictCalls);
      verdicts.push(v);
    },
    reportCodeCrossCheckVerdict: async (_id: string, _gen: number, v: unknown) => {
      verdictCalls++;
      if (opts.codeVerdictPost) await opts.codeVerdictPost(v, verdictCalls);
      verdicts.push(v);
    },
    getCodeSnapshotCleanup: async () => { throw new Error("unused"); },
  } as unknown as WorkerClient;
  const git = {
    ensureClone: async () => "/bare", barePathFor: () => "/bare", existingBarePathFor: async () => "/bare",
    runnerCloneAtCommit: async () => root, readBare: async () => ({ text: "diff", truncated: false }),
    removeRunnerClone: async () => {},
  } as unknown as GitCache;
  return { root, posted, verdicts, client, git, cleanup: () => fs.rm(root, { recursive: true, force: true }) };
}
type Rig = Harness extends Promise<infer T> ? T : never;
const runnerOf = (h: Rig, log: Logger, model: Pick<CodexCrossCheck, "run">) =>
  new CrossCheckRunner(h.client, h.git, log, { homeRoot: h.root, pollMs: 1, batchMs: 5, modelTimeoutMs: 2000, model,
    claudeModel: { run: async () => { assert.fail("wrong family"); } } });
/** The same runner with the Claude checker injected instead (a Claude-engine provider binding, PRD #4322). */
const claudeRunnerOf = (h: Rig, log: Logger, claudeModel: Pick<ClaudeCrossCheck, "run">) =>
  new CrossCheckRunner(h.client, h.git, log, { homeRoot: h.root, pollMs: 1, batchMs: 5, modelTimeoutMs: 2000, claudeModel,
    model: { run: async () => { assert.fail("wrong family"); } } });
const claudeBinding = (over: Record<string, unknown> = {}) => ({ provider_id: "c-1", revision: 1, engine: "claude", protocol: "anthropic_messages",
  base_url: "https://gw.example.test/anthropic", auth_style: "bearer", credential: KEY,
  model_map: { opus: { model: "corp-opus" }, sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku" } }, ...over });
const claudeProviderClaim = (stage: "plan" | "code" = "plan"): ClaimResponse => claimOf(stage, { provider: claudeBinding() }, "sonnet");

function strings(value: unknown, out: string[] = []): string[] {
  if (typeof value === "string") out.push(value);
  else if (Array.isArray(value)) for (const v of value) strings(v, out);
  else if (value !== null && typeof value === "object") for (const [k, v] of Object.entries(value)) { out.push(k); strings(v, out); }
  return out;
}
const leaks = (value: unknown): string[] => strings(value).filter(s => FORMS.some(f => s.includes(f)));

/** Capture the real logger's stdout and stderr for the duration of `work`. */
async function captured(work: () => Promise<void>): Promise<string> {
  const chunks: string[] = [];
  const sink = (chunk: unknown): boolean => { chunks.push(String(chunk)); return true; };
  const err = mock.method(process.stderr, "write", sink as never);
  const out = mock.method(process.stdout, "write", sink as never);
  try { await work(); } finally { err.mock.restore(); out.mock.restore(); }
  return chunks.join("");
}

describe("CrossCheckRunner on a provider-bound Codex claim", () => {
  const keyEcho = (stage: "plan" | "code"): string => stage === "code"
    ? JSON.stringify({ findings: [{ id: "F_1", severity: "major", path: "anchor.ts", line: 1, title: `raw ${KEY}`,
      detail: `json ${FORMS[1]} pct ${FORMS.at(-1)}` }] })
    : JSON.stringify({ verdict: "approve", summary: `raw ${KEY}`, items: [
      { file: "a.ts", severity: "info", summary: `json ${FORMS[1]}`, rationale: `pct ${FORMS.at(-1)}` }] });

  for (const stage of ["plan", "code"] as const) {
    it(`${stage}: a verdict whose parsed fields echo the key is delivered with every key form masked`, async () => {
      const h = await harness();
      const text = keyEcho(stage);
      // Positive control: the model's own output really carries each form, so a clean body is not vacuous.
      assert.ok(leaks(JSON.parse(text)).length > 0, "control: the raw verdict carries the key");
      try {
        await runnerOf(h, nullLogger(), { run: async (_c, _co, _h, _s, _postUsage, confirm) => { confirm?.(); return text; } })
          .execute(providerClaim(stage));
        assert.equal(h.verdicts.length, 1);
        assert.deepEqual(leaks(h.verdicts[0]), [], "the delivered body carries no key form");
        assert.ok(strings(h.verdicts[0]).some(s => s.includes(MASK)), "the text is kept with the key masked");
      } finally { await h.cleanup(); }
    });
  }

  it("a key form in the usage init frame's model field is masked in the delivered frame", async () => {
    const h = await harness();
    try {
      await runnerOf(h, nullLogger(), { run: async (_c, _co, _h, _s, postUsage) => {
        await postUsage({ event: "init", model: `team/${KEY}`, harness: "codex" });
        await postUsage({ event: "result", subtype: "cross_check", is_error: false, modelUsage: { [`team/${KEY}`]: { inputTokens: 1 } } });
        return planText;
      } }).execute(providerClaim("plan"));
      assert.equal(h.verdicts.length, 1, "the check completed");
      assert.ok(h.posted.length > 0, "frames were delivered");
      assert.deepEqual(leaks(h.posted), [], "no delivered frame carries a key form");
      assert.ok(strings(h.posted).some(s => s.includes(MASK)), "the frame is kept with the key masked");
    } finally { await h.cleanup(); }
  });

  it("the key is evicted once per holder: a registration another lane holds survives", async () => {
    const { log, counts } = countingLogger();
    for (const f of FORMS) log.addSecret(f); // a chat or judge run holding the same key
    const h = await harness();
    try {
      await runnerOf(h, log, { run: async () => planText }).execute(providerClaim("plan"));
      assert.equal(h.verdicts.length, 1);
      for (const f of FORMS) assert.equal(counts.get(f), 1, "only this check's own registration was removed: " + f);
      // The startup-failure path evicts too.
      const failing = await harness({ reportState: async () => { throw new Error("boom"); } });
      try {
        await runnerOf(failing, log, { run: async () => planText }).execute(providerClaim("plan"));
      } finally { await failing.cleanup(); }
      for (const f of FORMS) assert.equal(counts.get(f), 1, "a failed start evicts its own registration only: " + f);
    } finally { await h.cleanup(); }
  });

  it("a Claude-engine provider binding runs on the Claude checker, and nothing else does: the check is delivered", async () => {
    for (const stage of ["plan", "code"] as const) {
      const h = await harness();
      const seen: { token?: unknown; provider?: unknown; loggerPassed?: boolean } = {};
      try {
        await claudeRunnerOf(h, nullLogger(), { run: async (c, _co, _h, _s, _postUsage, confirm, _activity, log) => {
          confirm?.();
          seen.token = c.secrets.anthropic_oauth_token;
          seen.provider = c.secrets.provider;
          seen.loggerPassed = log !== undefined;
          return stage === "code" ? codeText : planText;
        } }).execute(claudeProviderClaim(stage));
        assert.equal(seen.token, undefined, "no OAuth token beside the binding");
        assert.ok(seen.provider, "the checker was handed the binding");
        assert.equal(seen.loggerPassed, true, "a provider-bound claim hands the checker its own (guarded) logger");
        assert.equal(h.verdicts.length, 1);
        assert.deepEqual(h.verdicts[0], stage === "code" ? { outcome: "completed", findings: [] }
          : { verdict: "approve", reason_class: "approve", summary: "Anchors checked", items: [] });
      } finally { await h.cleanup(); }
    }
  });

  it("a binding next to an OAuth token, or a Codex block next to a Claude binding, is an invalid claim: reported failed, never run", async () => {
    const withToken = claimOf("plan", { anthropic_oauth_token: "oauth-fixture-0002", provider: claudeBinding() }, "sonnet");
    const withCodex = claimOf("plan", { provider: claudeBinding(), codex: { auth_mode: "api_key", access_token: "vendor-claim-token-1234", capability: "vendor-capability-1234" } }, "sonnet");
    const codexWithToken = claimOf("plan", { anthropic_oauth_token: "oauth-fixture-0002", provider: binding() }, ASTRA);
    for (const [name, claim] of [["a token", withToken], ["a Codex block", withCodex], ["a Codex binding and a token", codexWithToken]] as const) {
      const h = await harness();
      let ran = 0;
      try {
        await new CrossCheckRunner(h.client, h.git, nullLogger(), { homeRoot: h.root, pollMs: 1, batchMs: 5, modelTimeoutMs: 2000,
          model: { run: async () => { ran++; return planText; } }, claudeModel: { run: async () => { ran++; return planText; } } }).execute(claim);
        assert.equal(ran, 0, name + ": no checker ran");
        assert.equal(h.verdicts.length, 1);
        assert.deepEqual(h.verdicts[0], { verdict: "failed", reason_class: "checker_unavailable",
          summary: "The cross-check did not complete.", items: [] }, name);
      } finally { await h.cleanup(); }
    }
  });

  it("an unmapped explicit pin through the real checker is reported checker_unavailable, not model_error", async () => {
    const h = await harness();
    const pinned = providerClaim("plan", MAP, "gpt-6-luna");
    pinned.cross_check!.model_source = "pin";
    const r = rig(pinned);
    try {
      await runnerOf(h, nullLogger(), r.checker).execute(pinned);
      assert.equal(r.specs.length, 0, "nothing launched");
      assert.equal(h.verdicts.length, 1);
      assert.deepEqual(h.verdicts[0], { verdict: "failed", reason_class: "checker_unavailable",
        summary: "The cross-check did not complete.", items: [] });
    } finally { await h.cleanup(); }
  });

  it("a key the key-shape rule refuses is checker_unavailable through the real Codex checker, and nothing is launched: no login RPC, no gateway request", async () => {
    const claim = claimOf("plan", { provider: binding(MAP, { credential: 'gw-fixture-key"9f3a1c7e' }) }, ASTRA);
    const h = await harness();
    const r = rig(claim);
    try {
      await runnerOf(h, nullLogger(), r.checker).execute(claim);
      assert.equal(r.specs.length, 0, "nothing launched");
      assert.equal(r.requests.length, 0, "no RPC reached a provider root");
      assert.deepEqual(h.verdicts, [{ verdict: "failed", reason_class: "checker_unavailable", summary: "The cross-check did not complete.", items: [] }]);
    } finally { await h.cleanup(); }
  });

  it("a key the key-shape rule refuses is checker_unavailable through the real Claude checker, and no query is made", async () => {
    for (const stage of ["plan", "code"] as const) {
      const h = await harness();
      let queries = 0;
      const claim = claimOf(stage, { provider: claudeBinding({ credential: "1234567890123456" }) }, "sonnet");
      try {
        await new CrossCheckRunner(h.client, h.git, nullLogger(), { homeRoot: h.root, pollMs: 1, batchMs: 5, modelTimeoutMs: 2000,
          claudeQueryFn: (() => { queries++; return (async function* () {})(); }) as never,
          model: { run: async () => { assert.fail("wrong family"); } } }).execute(claim);
        assert.equal(queries, 0, stage + ": no SDK query was made");
        assert.deepEqual(h.verdicts, [stage === "plan"
          ? { verdict: "failed", reason_class: "checker_unavailable", summary: "The cross-check did not complete.", items: [] }
          : { outcome: "failed", reason_class: "checker_unavailable", findings: [] }]);
      } finally { await h.cleanup(); }
    }
  });

  // The two canaries use the REAL logger: a stub logger's addSecret is a no-op, so only the real
  // registry can show whether a log record leaks.
  it("canary (startup): the key is registered before the first await, so a failed start cannot log it", async () => {
    const delivery = new Error(`gateway said no for ${FORMS.join(" | ")}`);
    const h = await harness({
      reportState: async () => { throw new Error("connection refused"); },
      verdictPost: async () => { throw delivery; },
    });
    const log = createLogger("debug");
    try {
      const output = await captured(() => runnerOf(h, log, { run: async () => { assert.fail("must not run"); } }).execute(providerClaim("plan")));
      const record = output.split("\n").find(l => l.includes("cross-check failed verdict delivery failed"));
      assert.ok(record, "the failed-verdict delivery record is emitted");
      assert.deepEqual(FORMS.filter(f => output.includes(f)), [], "no log line carries a key form");
      // Positive control: with nothing registered the same record WOULD carry the key.
      const control = await captured(async () => { createLogger("debug").warn("cross-check failed verdict delivery failed", { error: delivery.message }); });
      assert.ok(FORMS.some(f => control.includes(f)), "control: an unregistered logger leaks");
    } finally { await h.cleanup(); }
  });

  it("canary (post-model): the outer registration still scrubs after the checker's own eviction", async () => {
    const delivery = new Error(`gateway said no for ${FORMS.join(" | ")}`);
    const h = await harness({
      // The success-path POST fails after the model finished, then the failed-verdict POST fails too.
      verdictPost: async () => { throw delivery; },
    });
    const log = createLogger("debug");
    const { checker } = rig(providerClaim("plan"), { log });
    try {
      const output = await captured(() => runnerOf(h, log, checker).execute(providerClaim("plan")));
      assert.ok(output.includes("cross-check failed verdict delivery failed"), "the failed-verdict delivery record is emitted");
      assert.deepEqual(FORMS.filter(f => output.includes(f)), [], "no log line carries a key form after the inner eviction");
    } finally { await h.cleanup(); }
  });
});

it("a RequestError 409 stale-claim on the initial report returns silently (the canary's non-409 requirement)", async () => {
  // Pins why the startup canary must reject with a plain error: a stale claim never reaches the catch.
  const h = await harness({ reportState: async () => { throw new RequestError("POST", "/x", 409, JSON.stringify({ disposition: "stale_claim" })); } });
  try {
    await runnerOf(h, nullLogger(), { run: async () => planText }).execute(providerClaim("plan"));
    assert.equal(h.verdicts.length, 0);
  } finally { await h.cleanup(); }
});

// ── PRD #4322 M2b: the pre-parse verdict guard on the provider-bound Codex lane ─────────────────────
// Each pin runs for BOTH stages. The order the guard fixes is observable: a duplicate member in the
// ORIGINAL text is `malformed` (invalid_json), a key spelled with \u escapes in a unique name or value is
// the guard's own model_error code, and neither verdict validator ran before either: a verdict shape that
// is malformed for the validators still yields the guard's answer, and a duplicate the last-wins parse
// would swallow is still refused.
describe("provider-bound Codex checker: the pre-parse verdict guard", () => {
  type Stage = "plan" | "code";
  const esc = [...KEY].map(c => "\\u" + c.charCodeAt(0).toString(16).padStart(4, "0")).join("");
  const PCT = FORMS.find(f => f.includes("%2F"))!;
  const SLASH = FORMS.find(f => f.includes("\\/"))!;
  /** A verdict with one nested object: `value` is a string member of it, `extraMembers` more members of it. */
  const textOf = (stage: Stage, o: { value?: string; extraMembers?: string; malformed?: boolean }): string => {
    const value = o.value ?? "ok";
    const more = o.extraMembers ?? "";
    return stage === "plan"
      ? `{"verdict":"${o.malformed ? "maybe" : "approve"}","summary":"s","items":[{"file":"a.ts","severity":"info","summary":"${value}","rationale":"r"${more}}]}`
      : `{"findings":[{"id":"F1","severity":"${o.malformed ? "bad" : "minor"}","path":"a.ts","line":1,"title":"${value}","detail":"d"${more}}]}`;
  };
  const nestedOf = (stage: Stage, text: string): Record<string, unknown> => {
    const parsed = JSON.parse(text) as { items?: Array<Record<string, unknown>>; findings?: Array<Record<string, unknown>> };
    return (stage === "plan" ? parsed.items : parsed.findings)![0]!;
  };
  const validate = (stage: Stage, text: string): void => { if (stage === "plan") validateVerdict(text); else validateCodeFindings(text); };
  /** Raw-text redaction cannot see the key, a JSON decode can: the whole point of the escaped spelling. */
  const hiddenFromRawRedaction = (text: string): void => {
    assert.deepEqual(FORMS.filter(f => text.includes(f)), [], "control: the raw text carries no key form");
    assert.ok(leaks(JSON.parse(text)).length > 0, "control: a JSON decode of the text yields the key");
  };

  async function drive(stage: Stage, text: string, claim: ClaimResponse = providerClaim(stage)): Promise<{ text?: string; error?: unknown; usage: Record<string, unknown>[] }> {
    const r = rig(claim, { notes: (emit) => r.terminal(emit, text) });
    try { return { text: await r.run(), usage: r.usage }; } catch (error) { return { error, usage: r.usage }; }
  }
  type Outcome = Awaited<ReturnType<typeof drive>>;
  const malformed = (o: Outcome, subreason: string): CrossCheckMalformedError => {
    assert.equal(o.text, undefined, "no verdict text is returned");
    assert.ok(o.error instanceof CrossCheckMalformedError, "a CrossCheckMalformedError, got " + String(o.error));
    assert.equal(o.error.subreason, subreason);
    assert.deepEqual(leaks([o.error.message]), []);
    return o.error;
  };
  const modelError = (o: Outcome, stage: Stage, code: string): void => {
    assert.equal(o.text, undefined, "no verdict text is returned");
    assert.ok(o.error instanceof Error && !(o.error instanceof CrossCheckMalformedError), "a worker execution error, not a malformed verdict: " + String(o.error));
    const diagnostic = crossCheckDiagnostic(o.error, stage, "codex");
    assert.equal(diagnostic.code, code);
    assert.equal(diagnostic.reason_class, "model_error");
    assert.deepEqual(leaks([o.error.message, diagnostic.text]), []);
    assert.equal(o.usage.at(-1)?.is_error, true, "the check is reported as failed");
  };

  for (const stage of ["plan", "code"] as const) {
    describe(stage, () => {
      it("(a) a literal key in a value, in every form, is returned masked: the check succeeds on the masked text", async () => {
        const text = textOf(stage, { value: `raw ${KEY} json ${SLASH} pct ${PCT}` });
        assert.ok(leaks([text]).length > 0, "control: the verdict carries the key");
        validate(stage, text);
        const o = await drive(stage, text);
        assert.equal(o.error, undefined, String(o.error));
        assert.ok(typeof o.text === "string");
        assert.deepEqual(leaks([o.text]), [], "the returned text carries no key form");
        validate(stage, o.text);
        assert.equal(nestedOf(stage, o.text)[stage === "plan" ? "summary" : "title"], `raw ${MASK} json ${MASK} pct ${MASK}`);
      });

      it("(b) an earlier duplicate VALUE carrying the key in \\u escapes is malformed invalid_json", async () => {
        const text = stage === "plan"
          ? `{"verdict":"approve","summary":"${esc}","summary":"clean","items":[]}`
          : `{"findings":[{"id":"F1","severity":"minor","path":"a.ts","line":1,"title":"${esc}","title":"clean","detail":"d"}]}`;
        assert.deepEqual(FORMS.filter(f => text.includes(f)), [], "control: the raw text carries no key form");
        validate(stage, text); // the last value wins, so a validator-first order accepts this text
        const error = malformed(await drive(stage, text), "invalid_json");
        if (stage === "plan") {
          assert.deepEqual(error.finalTextShape, { final_text_bytes: Buffer.byteLength(text), final_text_empty: false, final_text_starts_with_code_fence: false });
        } else assert.equal(error.finalTextShape, undefined, "a code verdict carries no final-text shape");
      });

      for (const [label, members] of [
        ["literal then \\u-escaped", `,"${KEY}":1,"${esc}":2`],
        ["\\u-escaped then literal", `,"${esc}":1,"${KEY}":2`],
        ["\\u-escaped twice", `,"${esc}":1,"${esc}":2`],
      ] as const) {
        it(`(c) a nested duplicate NAME, ${label}, is malformed invalid_json`, async () => {
          const text = textOf(stage, { extraMembers: members });
          assert.ok(leaks(JSON.parse(text)).length > 0, "control: the decoded name is the key");
          malformed(await drive(stage, text), "invalid_json");
        });
      }

      it("(d) names that collide only after masking are malformed invalid_json", async () => {
        const text = textOf(stage, { extraMembers: `,"n${KEY}":1,"n${PCT}":2` });
        assert.deepEqual(Object.keys(nestedOf(stage, text)).filter(k => k.startsWith("n")).length, 2, "control: the original has two distinct names");
        malformed(await drive(stage, text), "invalid_json");
      });

      for (const shape of ["well-formed", "malformed"] as const) {
        it(`(f) a UNIQUE \\u-escaped key in a string VALUE (${shape} shape) is the guard's fixed model_error, and no validator ran`, async () => {
          const text = textOf(stage, { value: esc, malformed: shape === "malformed" });
          hiddenFromRawRedaction(text);
          if (shape === "malformed") assert.throws(() => validate(stage, text), CrossCheckMalformedError, "control: a validator-first order would call this malformed");
          else validate(stage, text);
          modelError(await drive(stage, text), stage, "provider_key_residual");
        });

        it(`(g) a UNIQUE \\u-escaped key in a MEMBER NAME (${shape} shape) is the guard's fixed model_error, and no validator ran`, async () => {
          const text = textOf(stage, { extraMembers: `,"${esc}":1`, malformed: shape === "malformed" });
          hiddenFromRawRedaction(text);
          // The extra member alone makes the shape invalid for either validator: validator-first would say `malformed`.
          assert.throws(() => validate(stage, text), CrossCheckMalformedError, "control: a validator-first order would call this malformed");
          modelError(await drive(stage, text), stage, "provider_key_residual");
        });
      }

      it("(h) the validators parse the GUARDED text: a field over its cap only before the mask is accepted, and it is returned masked", async () => {
        // The mask is shorter than the key, so a field sized to its cap with the mask is over the cap with the key.
        // A validator that parsed the original text would refuse it (verdict_schema / code_findings).
        let raw: string;
        let masked: string;
        if (stage === "plan") {
          const pad = "a".repeat(4096 - MASK.length);
          raw = `{"verdict":"approve","summary":${JSON.stringify(pad + KEY)},"items":[]}`;
          masked = `{"verdict":"approve","summary":${JSON.stringify(pad + MASK)},"items":[]}`;
          assert.equal(Buffer.byteLength((JSON.parse(masked) as { summary: string }).summary), 4096, "control: the masked summary is exactly at the 4096-byte cap");
          assert.ok(Buffer.byteLength((JSON.parse(raw) as { summary: string }).summary) > 4096, "control: the raw summary is over it");
        } else {
          const finding = (detail: string): Record<string, unknown> => ({ id: "F1", severity: "minor", path: "a.ts", line: 1, title: "t", detail });
          const pad = "a".repeat(2048 - Buffer.byteLength(JSON.stringify(finding(MASK))));
          raw = `{"findings":[${JSON.stringify(finding(pad + KEY))}]}`;
          masked = `{"findings":[${JSON.stringify(finding(pad + MASK))}]}`;
          assert.equal(Buffer.byteLength(JSON.stringify(finding(pad + MASK))), 2048, "control: the masked finding is exactly at the 2048-byte cap");
          assert.ok(Buffer.byteLength(JSON.stringify(finding(pad + KEY))) > 2048, "control: the raw finding is over it");
        }
        validate(stage, masked);
        assert.throws(() => validate(stage, raw), CrossCheckMalformedError, "control: a validator on the original text refuses it");
        assert.ok(leaks([raw]).length > 0, "control: the original text carries the key");
        const o = await drive(stage, raw);
        assert.equal(o.error, undefined, String(o.error));
        assert.equal(o.text, masked);
      });

      it("a verdict nested past the verdict bound is malformed result_cap, from the original text", async () => {
        const deep = "[".repeat(17) + "]".repeat(17);
        const text = stage === "plan"
          ? `{"verdict":"approve","summary":"s","items":[],"z":${deep}}`
          : `{"findings":[],"coverage":${deep}}`;
        malformed(await drive(stage, text), "result_cap");
      });
    });
  }

  it("a redaction that exceeds its work budget is the guard's fixed withheld model_error, not a delivered text", async () => {
    const long = "a".repeat(4096);
    const text = `{"findings":[],"coverage":"${"a".repeat(250_000)}"}`;
    validateCodeFindings(text); // the vendor path accepts this text
    modelError(await drive("code", text, claimOf("code", { provider: binding(MAP, { credential: long }) })), "code", "provider_redaction_withheld");
  });

  // The runner screens a provider-bound verdict text with the same guard before ANY validator or JSON.parse, whatever the engine did:
  // each pin below injects a model that returns the text raw, as a checker without its own guard (or one the guard missed) would.
  describe("through the runner: its own pre-parse guard, on both engines", () => {
    type Engine = "codex" | "claude";
    const ENGINES: readonly Engine[] = ["codex", "claude"];
    interface Driven { verdicts: any[]; lines: Array<Record<string, unknown>>; ran: number }
    async function viaRunner(engine: Engine, stage: Stage, text: string): Promise<Driven> {
      const h = await harness();
      const { logger, lines } = recordingLogger();
      let ran = 0;
      const model = { run: async (_c: unknown, _co: unknown, _h: unknown, _s: unknown, _u: unknown, confirm?: () => void) => { ran++; confirm?.(); return text; } };
      try {
        await (engine === "codex" ? runnerOf(h, logger, model as never) : claudeRunnerOf(h, logger, model as never))
          .execute(engine === "codex" ? providerClaim(stage) : claudeProviderClaim(stage));
        return { verdicts: [...h.verdicts], lines: lines as Array<Record<string, unknown>>, ran };
      } finally { await h.cleanup(); }
    }
    const failedBody = (stage: Stage, reason: string): unknown => stage === "plan"
      ? { verdict: "failed", reason_class: reason, summary: "The cross-check did not complete.", items: [] }
      : { outcome: "failed", reason_class: reason, findings: [] };
    const logged = (d: Driven, msg: string): Array<Record<string, unknown>> => d.lines.filter((l) => l["msg"] === msg);
    const nestedBody = (stage: Stage, verdict: any): Record<string, unknown> => (stage === "plan" ? verdict.items : verdict.findings)[0];
    const malformedRunner = (d: Driven, stage: Stage): void => {
      assert.equal(d.ran, 1, "the model ran");
      assert.deepEqual(d.verdicts, [failedBody(stage, "malformed")], "exactly one verdict, the failed one");
      const warned = logged(d, "cross-check verdict malformed");
      assert.equal(warned.length, 1);
      assert.equal(warned[0]!["subreason"], "invalid_json");
    };
    const residualRunner = (d: Driven, stage: Stage): void => {
      assert.equal(d.ran, 1, "the model ran");
      assert.deepEqual(d.verdicts, [failedBody(stage, "model_error")], "exactly one verdict, the failed one: no success was sent");
      const incomplete = logged(d, "cross-check execution incomplete");
      assert.equal(incomplete.length, 1);
      assert.equal(incomplete[0]!["code"], "provider_key_residual");
      assert.equal(incomplete[0]!["reason_class"], "model_error");
      assert.deepEqual(leaks([d.verdicts, d.lines]), [], "no verdict or log record carries a key form");
    };

    for (const engine of ENGINES) for (const stage of ["plan", "code"] as const) {
      describe(`${engine} ${stage}`, () => {
        it("(a) a literal key in every form is delivered masked", async () => {
          const text = textOf(stage, { value: `raw ${KEY} json ${SLASH} pct ${PCT}` });
          assert.ok(leaks([text]).length > 0, "control: the verdict carries the key");
          const d = await viaRunner(engine, stage, text);
          assert.equal(d.verdicts.length, 1);
          assert.equal(stage === "plan" ? d.verdicts[0].verdict : d.verdicts[0].outcome, stage === "plan" ? "approve" : "completed");
          assert.deepEqual(leaks([d.verdicts, d.lines]), []);
          assert.equal(nestedBody(stage, d.verdicts[0])[stage === "plan" ? "summary" : "title"], `raw ${MASK} json ${MASK} pct ${MASK}`);
        });

        it("(b) an earlier duplicate VALUE carrying the key in \\u escapes is malformed", async () => {
          const text = stage === "plan"
            ? `{"verdict":"approve","summary":"${esc}","summary":"clean","items":[]}`
            : `{"findings":[{"id":"F1","severity":"minor","path":"a.ts","line":1,"title":"${esc}","title":"clean","detail":"d"}]}`;
          validate(stage, text); // the last value wins: a validator-first order accepts this text
          malformedRunner(await viaRunner(engine, stage, text), stage);
        });

        for (const [label, members] of [["literal then \\u-escaped", `,"${KEY}":1,"${esc}":2`], ["\\u-escaped twice", `,"${esc}":1,"${esc}":2`]] as const) {
          it(`(c) a nested duplicate NAME, ${label}, is malformed`, async () => {
            malformedRunner(await viaRunner(engine, stage, textOf(stage, { extraMembers: members })), stage);
          });
        }

        it("(d) names that collide only after masking are malformed", async () => {
          malformedRunner(await viaRunner(engine, stage, textOf(stage, { extraMembers: `,"n${KEY}":1,"n${PCT}":2` })), stage);
        });

        for (const shape of ["well-formed", "malformed"] as const) {
          it(`(f) a UNIQUE \\u-escaped key in a string VALUE (${shape} shape) is the fixed model error provider_key_residual`, async () => {
            const text = textOf(stage, { value: esc, malformed: shape === "malformed" });
            hiddenFromRawRedaction(text);
            residualRunner(await viaRunner(engine, stage, text), stage);
          });
          it(`(g) a UNIQUE \\u-escaped key in a MEMBER NAME (${shape} shape) is the fixed model error provider_key_residual`, async () => {
            const text = textOf(stage, { extraMembers: `,"${esc}":1`, malformed: shape === "malformed" });
            hiddenFromRawRedaction(text);
            residualRunner(await viaRunner(engine, stage, text), stage);
          });
        }
      });
    }

    it("a vendor claim is not screened by the runner: the same \\u-escaped value is delivered", async () => {
      const h = await harness();
      try {
        await runnerOf(h, nullLogger(), { run: async (_c, _co, _h, _s, _u, confirm) => { confirm?.(); return textOf("plan", { value: esc }); } })
          .execute(vendorClaim());
        assert.equal(h.verdicts.length, 1);
        const submitted = h.verdicts[0] as { verdict: string; items: { summary: string }[] };
        assert.equal(submitted.verdict, "approve");
        assert.equal(submitted.items[0]?.summary, KEY);
      } finally { await h.cleanup(); }
    });
  });

  describe("a provider-bound GRADE is not guarded: eval grading keeps its own validator", () => {
    const CRITERIA = ["solves_issue", "acceptance_criteria", "correctness", "tests", "scope_discipline", "maintainability"];
    /** A well-formed grade body; `evidence` is the first criterion's evidence, `extraVerdict` an extra top-level member text. */
    const gradeText = (o: { evidence?: string; extraVerdict?: string } = {}): string => {
      const criteria = CRITERIA.map((name, i) => `"${name}":{"score":null,"evidence":"${i === 0 ? o.evidence ?? "No evidence in the diff" : "No evidence in the diff"}"}`).join(",");
      return `{"rubric_version":1,"criteria":{${criteria}},"verdict":"pass"${o.extraVerdict ?? ""},"findings":[]}`;
    };
    const gradeClaim = (): ClaimResponse => ({
      ...providerClaim("plan", MAP, "default"), kind: "eval_grade", cross_check: undefined,
      eval_grade: { mode: "single", harness: "codex", wall_deadline_at: new Date(Date.now() + 10_000).toISOString() },
    }) as unknown as ClaimResponse;
    async function grade(text: string): Promise<{ text?: string; error?: unknown }> {
      const claim = gradeClaim();
      const r = rig(claim, { notes: (emit) => r.terminal(emit, text) });
      try {
        return { text: await r.checker.runGrade(claim as never, "Frozen proposal", "/checkout", "/owned", new AbortController().signal, async () => {}, () => {}) };
      } catch (error) { return { error }; }
    }

    it("a duplicate member the provider guard would refuse (invalid_json) is accepted by the grade validator and returned once", async () => {
      const text = gradeText({ extraVerdict: `,"verdict":"fail"` });
      assert.equal((text.match(/"verdict"/g) ?? []).length, 2, "control: the text repeats a member");
      const o = await grade(text);
      assert.equal(o.error, undefined, String(o.error));
      const returned = JSON.parse(o.text!) as { verdict: string };
      assert.equal(returned.verdict, "fail", "the validated grade is the parsed one, last member winning");
      assert.equal((o.text!.match(/"verdict"/g) ?? []).length, 1, "the returned grade carries each member once");
    });

    it("a key in the grade text is refused by the grade's own rule, never masked and returned", async () => {
      const o = await grade(gradeText({ evidence: `see ${KEY}` }));
      assert.equal(o.text, undefined, "no grade text, masked or not, is returned");
      assert.ok(o.error instanceof Error && o.error.message === "malformed eval grade result", String(o.error));
    });
  });

  describe("a vendor (non-provider) checker is unchanged", () => {
    const vendorDrive = async (stage: Stage, text: string): Promise<{ text?: string; error?: unknown }> => {
      const claim = stage === "code"
        ? claimOf("code", { codex: { auth_mode: "api_key", access_token: "vendor-claim-token-1234", capability: "vendor-capability-1234" } }, ASTRA)
        : vendorClaim();
      const r = rig(claim, { notes: (emit) => r.terminal(emit, text) });
      try { return { text: await r.run() }; } catch (error) { return { error }; }
    };
    for (const stage of ["plan", "code"] as const) {
      it(`${stage}: a \\u-escaped key-looking string is NOT refused when no provider is bound, and the text is returned verbatim`, async () => {
        const text = textOf(stage, { value: esc });
        const o = await vendorDrive(stage, text);
        assert.equal(o.error, undefined, String(o.error));
        assert.equal(o.text, text);
      });
      it(`${stage}: a duplicate member and a literal key-looking string are not refused or masked either`, async () => {
        const text = stage === "plan"
          ? `{"verdict":"approve","summary":"a","summary":"${KEY}","items":[]}`
          : `{"findings":[{"id":"F1","severity":"minor","path":"a.ts","line":1,"title":"${KEY}","title":"t","detail":"d"}]}`;
        const o = await vendorDrive(stage, text);
        assert.equal(o.error, undefined, String(o.error));
        assert.equal(o.text, text);
      });
    }
    it("code: a coverage value nested past the provider's verdict bound is accepted, the validator's own rule", async () => {
      const text = `{"findings":[],"coverage":${"[".repeat(17) + "]".repeat(17)}}`;
      const o = await vendorDrive("code", text);
      assert.equal(o.error, undefined, String(o.error));
      assert.equal(o.text, text);
    });
  });
});

// Issue #5115: the checker's turn/start effort follows the frozen map entry of the slot it resolved: an entry
// mapped with effort off sends none whatever the claim's pinned level, any other entry sends the claim's level.
describe("provider checker effort off (issue #5115)", () => {
  for (const [label, entry, expected] of [
    ["an off entry", { model: "gw/astra-target", effort: "off" }, undefined],
    ["a level entry", { model: "gw/astra-target", effort: "high" }, "high"],
    ["an entry with no effort", { model: "gw/astra-target" }, "high"],
  ] as const) {
    for (const stage of ["plan", "code"] as const) {
      it(`${stage}: ${label}`, async () => {
        const r = rig(providerClaim(stage, { ...MAP, [ASTRA]: entry } as Map_));
        await r.run();
        const turn = r.requests.find(f => f.method === "turn/start")!;
        assert.equal(turn.params!.model, "gw/astra-target");
        assert.equal(Object.hasOwn(turn.params!, "effort"), expected !== undefined);
        if (expected !== undefined) assert.equal(turn.params!.effort, expected);
      });
    }
  }
});

// Issue #5115 (D4b): the Claude checker's provider-effort notice is a worker `status` message on the check's own
// run stream, once per gateway model, and never travels through the usage callback.
describe("CrossCheckRunner: the Claude checker's provider-effort notice (issue #5115)", () => {
  const NOTICE = { model: "corp-sonnet", text: 'provider model "corp-sonnet" maps effort low: it replaces medium (uzi default)' };
  for (const stage of ["plan", "code"] as const) {
    it(`${stage}: told twice by the checker, posted once as a worker status, with no usage frame for it`, async () => {
      const h = await harness();
      const usage: Record<string, unknown>[] = [];
      try {
        await claudeRunnerOf(h, nullLogger(), { run: async (_c, _co, _h, _s, postUsage, confirm, _activity, _log, onNotice) => {
          confirm?.();
          assert.equal(typeof onNotice, "function", "the runner hands the Claude checker a notice sink");
          onNotice!(NOTICE);
          onNotice!(NOTICE);
          await postUsage({ event: "result", subtype: "cross_check", is_error: false, modelUsage: {} });
          return stage === "code" ? codeText : planText;
        } }).execute(claudeProviderClaim(stage));
        const frames = h.posted.flatMap((args) => (args as unknown[])[1] as { kind: string; agent: string; payload: Record<string, unknown> }[]);
        const told = frames.filter((f) => f.payload?.text === NOTICE.text);
        assert.deepEqual(told.map((f) => [f.kind, f.agent]), [["status", "worker"]]);
        usage.push(...frames.filter((f) => f.payload?.event === "result").map((f) => f.payload));
        assert.equal(usage.length, 1, "control: the usage frame still posts, on its own");
        assert.equal(h.verdicts.length, 1, "the check still delivers its verdict");
      } finally { await h.cleanup(); }
    });
  }
});

// The Codex checker takes the same notice sink as the Claude one: a worker `status` message on the check's own run
// stream, once per gateway model, and never through the usage callback.
describe("CrossCheckRunner: the Codex checker's provider-effort notice (issue #5115)", () => {
  const NOTICE = { model: "corp-reasoner", text: 'provider model "corp-reasoner" maps effort low: it replaces medium (uzi default)' };
  for (const stage of ["plan", "code"] as const) {
    it(`${stage}: told twice by the checker, posted once as a worker status, with no usage frame for it`, async () => {
      const h = await harness();
      try {
        await runnerOf(h, nullLogger(), { run: async (_c, _co, _h, _s, postUsage, confirm, _activity, _log, onNotice) => {
          confirm?.();
          assert.equal(typeof onNotice, "function", "the runner hands the Codex checker a notice sink");
          onNotice!(NOTICE);
          onNotice!(NOTICE);
          await postUsage({ event: "result", subtype: "cross_check", is_error: false, modelUsage: {} });
          return stage === "code" ? codeText : planText;
        } }).execute(providerClaim(stage));
        const frames = h.posted.flatMap((args) => (args as unknown[])[1] as { kind: string; agent: string; payload: Record<string, unknown> }[]);
        const told = frames.filter((f) => f.payload?.text === NOTICE.text);
        assert.deepEqual(told.map((f) => [f.kind, f.agent]), [["status", "worker"]]);
        assert.equal(frames.filter((f) => f.payload?.event === "result").length, 1, "control: the usage frame still posts, on its own");
        assert.equal(h.verdicts.length, 1, "the check still delivers its verdict");
      } finally { await h.cleanup(); }
    });
  }
});
