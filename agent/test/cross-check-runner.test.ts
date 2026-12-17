import { it, mock } from "node:test";
import assert from "node:assert/strict";
import { PassThrough, Writable } from "node:stream";
import { CodexCrossCheck, CrossCheckMalformedError, type CrossCheckModelDeps } from "../src/codex/cross-check.js";
import type { CodexRootHandle, CodexLaunchSpec, CodexEffectLaunchSpec } from "../src/codex/launcher.js";
import type { ClaimResponse } from "../src/protocol.js";
import { WorkerClient, RequestError } from "../src/client.js";
import type { Logger } from "../src/log.js";
import { MessageBatcher } from "../src/batcher.js";
import { CrossCheckCheckerUnavailableError } from "../src/codex/model-rejection.js";

const verdict = JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] });
const claim = (subscription = false): ClaimResponse => ({
 kind: "cross_check", run_id: "check", issue_iid: null, issue_title: "Issue",
 repo: { id: "repo", full_name: "owner/repo", url: "https://example.test/owner/repo", clone_url: "https://example.test/owner/repo.git", default_branch: "main" },
 last_seq: 0, agents: [],
 issue_description: "Untrusted issue", config: { default_model: "unknown-check-model", default_effort: "high" },
 secrets: { forge_pat: "", codex: subscription
  ? { auth_mode: "subscription", access_token: "claim-token", capability: "cap", generation: 7,
      chatgpt_account_id: "account", chatgpt_plan_type: null }
  : { auth_mode: "api_key", access_token: "claim-token", capability: "cap" } },
 cross_check: { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest",
  deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan", milestones: [], required_capabilities: [],
  required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" },
} as ClaimResponse);

type Frame = { id?: number | string; method?: string; params?: Record<string, any>; result?: any };
type Emit = (frame: unknown) => void;

// Both injected roots speak the real NDJSON contracts. The fileop stand-in exposes
// only its dictionary root. This proves functional wiring, not kernel isolation.
function rig(options: {
 notes?: (emit: Emit) => void;
 beforeResponse?: (frame: Frame, emit: Emit) => void;
 onToolReply?: (frame: Frame, emit: Emit) => void;
 clean?: boolean;
 failDispose?: boolean;
 subscription?: boolean;
 holdTurn?: boolean;
 holdStat?: boolean;
 refresh?: boolean;
 /** Ordered event log: the root disposals append "dispose:<name>". */
 events?: string[];
 deps?: Partial<CrossCheckModelDeps>;
} = {}) {
 const requests: Frame[] = [];
 const ops: string[] = [];
 const specs: (CodexLaunchSpec | CodexEffectLaunchSpec)[] = [];
 const disposed: string[] = [];
 const secrets = new Set<string>();
 const usage: Record<string, unknown>[] = [];
 const refreshes: unknown[] = [];
 let failProvider!: (error: Error) => void;
 const roots = (name: string, onFrame: (frame: Frame, emit: Emit) => void): CodexRootHandle => {
  const stdout = new PassThrough();
  const emit: Emit = (frame) => stdout.write(JSON.stringify(frame) + "\n");
  let buffer = "";
  const stdin = new Writable({ write(chunk, _encoding, done) {
   buffer += chunk.toString();
   let newline: number;
   while ((newline = buffer.indexOf("\n")) >= 0) {
    const line = buffer.slice(0, newline);
    buffer = buffer.slice(newline + 1);
    onFrame(JSON.parse(line), emit);
   }
   done();
  } });
  const whenFailed = new Promise<Error>((resolve) => { if (name === "provider") failProvider = resolve; });
  return { transport: { stdin, stdout, stderr: null }, whenFailed, failed: undefined,
   dispose: async () => {
    disposed.push(name);
    options.events?.push("dispose:" + name);
    stdout.end();
    if (options.failDispose && name === "provider") throw new Error("dispose");
    return { clean: options.clean !== false };
   },
  } as unknown as CodexRootHandle;
 };
 const terminal = (emit: Emit, text = verdict): void => {
  emit({ method: "item/completed", params: { threadId: "thread", turnId: "turn",
   item: { type: "agentMessage", id: "assistant", text } } });
  emit({ method: "turn/completed", params: { threadId: "thread", turn: { id: "turn", status: "completed" } } });
 };
 const provider = roots("provider", (frame, emit) => {
  requests.push(frame);
  options.beforeResponse?.(frame, emit);
  if (frame.method === "initialize") emit({ id: frame.id, result: { userAgent: "fake", codexHome: "/owned", platformFamily: "unix", platformOs: "linux" } });
  else if (frame.method === "account/login/start") emit({ id: frame.id, result: { type: options.subscription ? "chatgptAuthTokens" : "apiKey" } });
  else if (frame.method === "thread/start") emit({ id: frame.id, result: { thread: { id: "thread" } } });
  else if (frame.method === "turn/start") {
   emit({ id: frame.id, result: { turn: { id: "turn" } } });
   queueMicrotask(() => { if (!options.holdTurn) (options.notes ?? terminal)(emit); });
  } else if (!frame.method && frame.id !== undefined) options.onToolReply?.(frame, emit);
 });
 const fileop = roots("fileop", (frame, emit) => {
  const op = frame as unknown as { id: number; op: string; path: string };
  ops.push(op.op);
  if (op.op === "stat" && options.holdStat) return;
  if (op.op === "list") { emit({ id: op.id, ok: true, entries: [] }); return; }
  emit({ id: op.id, ok: op.op === "stat" || (op.op === "read" && op.path === "anchor.ts"),
   data: Buffer.from("export const anchor = true;").toString("base64"), size: Buffer.byteLength("export const anchor = true;") });
 });
 const deps: CrossCheckModelDeps = {
  ...options.deps,
  prepareHome: async () => {},
  launchFileop: async (spec) => { specs.push(spec); return fileop; },
  launchProvider: async (spec) => { specs.push(spec); return provider; },
 };
 const client: Pick<WorkerClient, "releaseCodex" | "refreshCodex"> = {
  releaseCodex: async () => options.subscription
   ? { auth_mode: "subscription", access_token: "released-token", generation: 7, chatgpt_account_id: "account", chatgpt_plan_type: null }
   : { auth_mode: "api_key", access_token: "released-token" },
  refreshCodex: async (_run, request, expected) => {
   if (!options.refresh) throw new Error("unused");
   refreshes.push({ request, expected });
   return { auth_mode: "subscription", access_token: "refreshed-token", generation: 8,
    chatgpt_account_id: "account", chatgpt_plan_type: null, outcome: "advanced" };
  },
 };
 const log = { addSecret: (s: string) => secrets.add(s), removeSecret: (s: string) => secrets.delete(s) } as unknown as Logger;
 const checker = new CodexCrossCheck(client, log, deps);
 return { deps, log, requests, ops, specs, disposed, secrets, usage, refreshes, terminal,
  end: () => (provider.transport.stdout as PassThrough).end(), fail: () => failProvider(new Error("root failed")),
  run: (signal = new AbortController().signal) => checker.run(claim(options.subscription), "/checkout", "/owned", signal,
   async (payload) => { usage.push(payload); }) };
}

import http from "node:http";
import fs from "node:fs/promises";
import path from "node:path";
import { CrossCheckRunner } from "../src/cross-check-runner.js";
import { GitCache } from "../src/git.js";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { ActiveRunRegistry } from "../src/active-run-registry.js";
import { Outbox } from "../src/outbox.js";
import { nullLogger, recordingLogger } from "./helpers.js";

await fs.mkdir(path.resolve(import.meta.dirname, "../../.uzi/scratch"), { recursive: true });

for (const round of [1, 2]) for (const mode of ["approve", "approve-round2", "approve-pinned", "invalidfinding", "rejection", "terminal-rejection", "legacy-rejection", "default-rejection", "unrelated-rejection", "activity-rejection", "cleanup-rejection", "invalid-effort"] as const) {
 if (round === 2 && mode === "approve-round2") continue;
it("outer checker uses real Read broker, actual HTTP verdict delivery and journaled child completion: " + mode + " round " + (mode === "approve-round2" ? 2 : round), async () => {
 const approves = mode === "approve" || mode === "approve-round2" || mode === "approve-pinned";
 const expectedVerdict = approves ? "approve" : "failed";
 const expectedReason = approves ? "approve" : mode === "invalidfinding" ? "malformed"
  : ["legacy-rejection", "default-rejection", "unrelated-rejection", "activity-rejection"].includes(mode) ? "model_error"
  : mode === "cleanup-rejection" ? "confinement_failed" : "checker_unavailable";
 const modelRejection = {
  message: JSON.stringify({ error: { message: "SYNTHETIC model rejection marker B",
   type: "invalid_request_error", param: "model", code: "model_not_found" } }),
  codexErrorInfo: "other", additionalDetails: null, misalignment: null,
 };
 const rejected = !approves && mode !== "invalidfinding";
 const expectedStatus = approves ? "completed" : "failed";
 const assistantText = approves ? verdict : JSON.stringify({
  verdict: "approve", summary: "Anchors checked",
  items: [{ file: "anchor.ts", severity: "invalid", summary: "Finding", rationale: "Read anchor" }],
 });
 const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "cross-check-test-"));
 const outbox = new Outbox({ root: path.join(root, "outbox"), log: nullLogger(),
  runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 86400000 });
 await outbox.init();
 const registry = new ActiveRunRegistry();
 const posts: { url: string; body: any }[] = [];
 const r = rig({
  failDispose: mode === "cleanup-rejection",
  notes: (emit) => {
   if (rejected) {
    if (mode === "activity-rejection") emit({ method: "item/reasoning/textDelta", params: {
     threadId: "thread", turnId: "turn", itemId: "reasoning", delta: "Checking anchors" } });
    const error = mode === "unrelated-rejection" ? { ...modelRejection, codexErrorInfo: "unauthorized" } : modelRejection;
    if (mode === "terminal-rejection") emit({ method: "turn/completed", params: {
     threadId: "thread", turn: { id: "turn", items: [], status: "failed", error: modelRejection } } });
    else emit({ method: "error", params: { threadId: "thread", turnId: "turn", willRetry: false, error } });
    return;
   }
   emit({ id: 90, method: "item/tool/call", params: {
   threadId: "thread", turnId: "turn", callId: "read", tool: "Read", arguments: { path: "anchor.ts" } } }); },
  onToolReply: (frame, emit) => {
   assert.equal(frame.result.success, true);
   const excerpt = /^<(repository_excerpt_[a-f0-9]{32})>\n([\s\S]*)\n<\/\1>$/.exec(frame.result.contentItems[0].text);
   assert.ok(excerpt, "Read output remains inside its untrusted repository fence");
   assert.deepEqual(JSON.parse(excerpt[2]!), {
    size: Buffer.byteLength("export const anchor = true;"), content: "export const anchor = true;", offset: 1,
    linesReturned: 1, partialLastLine: false, truncated: false,
   });
   r.terminal(emit, assistantText);
  },
 });
 const c = { ...claim(), claim_generation: 7 };
 c.cross_check!.round = mode === "approve-round2" ? 2 : round;
 assert.equal("automatic_revision_limit" in c.cross_check!, false);
 assert.equal("automatic_rounds_enabled" in c.cross_check!, false);
 if (rejected || mode === "approve-pinned") {
  c.config = { default_model: "gpt-6-astra", default_effort: (mode === "invalid-effort" ? "xhigh " : "xhigh") as NonNullable<ClaimResponse["config"]>["default_effort"] };
  if (mode !== "legacy-rejection") c.cross_check!.model_source = mode === "default-rejection" ? "worker default" : "pin";
  c.cross_check!.effort_source = "pin";
 }
 // Only the selected child integration test accepts the regression injection.
 const injection = mode === "approve" && round === 1 ? process.env.UZI_CROSS_CHECK_HANDLER_FAILURE : undefined;
 const injected: string[] = [];
 let hasHandlerError = false;
 let handlerError: unknown;
 const retainHandlerError = (error: unknown) => {
  if (!hasHandlerError) { hasHandlerError = true; handlerError = error; }
 };
 const server = http.createServer(async (req, res) => {
  let response = "{}";
  try {
   let raw = "";
   for await (const chunk of req) raw += chunk;
   const body = raw ? JSON.parse(raw) : {};
   if (req.method === "POST") posts.push({ url: req.url!, body });
   if (req.url?.endsWith("/messages")) assert.equal(req.headers.authorization, "Bearer join-fixture");
   res.setHeader("Content-Type", "application/json");
   if (req.url?.endsWith("/codex/release")) response = JSON.stringify({ auth_mode: "api_key", access_token: "released-token" });
   else if (req.url?.endsWith("/inputs")) response = JSON.stringify({ inputs: [] });
   else if (req.url?.endsWith("/cross-check-verdict")) {
    if (injection === "verdict" || injection === "both") {
     injected.push("verdict");
     assert.fail("cross-check handler injected verdict assertion");
    }
    assert.equal(req.url, "/api/worker/runs/check/cross-check-verdict");
    assert.equal(body.claim_generation, 7);
    assert.equal(body.verdict, expectedVerdict);
    assert.equal(body.reason_class, expectedReason);
   } else if (req.url?.endsWith("/state")) {
    response = JSON.stringify({ applied: true, status: body.status });
    if (body.status === "completed" || body.status === "failed") {
     if (injection === "state" || injection === "both") {
      injected.push("state");
      assert.fail("cross-check handler injected state assertion");
     }
     assert.equal(body.status, expectedStatus);
     assert.equal(outbox.hasPendingTerminal(c.run_id, 7), true);
     const journal = await outbox.readTerminalJournal(c.run_id, 7);
     assert.equal(journal?.body.status, expectedStatus);
     assert.equal(journal?.body.claim_generation, 7);
     // marker, init, result and summary all ride the batcher; the fence is its closed tail. The modes
     // whose model reaches the real Read broker also record one check_activity row (PRD #3166).
     assert.equal(journal?.messagesThroughSeq, mode === "invalid-effort" ? 2 : rejected ? (expectedReason === "model_error" ? 5 : 4) : 5);
    }
   }
  } catch (error) {
   retainHandlerError(error);
  } finally {
   try { res.end(response); } catch (error) {
    retainHandlerError(error);
    // An unusable response must not leave its socket waiting for a reply.
    try { res.destroy(); } catch (destroyError) { retainHandlerError(destroyError); }
   }
  }
 });
 await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
 const address = server.address() as { port: number };
 const client = new WorkerClient("http://127.0.0.1:" + address.port, "join-fixture", "test", nullLogger());
 const clones: unknown[][] = [];
 const removed: string[] = [];
 const git = {
  ensureClone: async () => "/bare",
  runnerCloneAtCommit: async (...args: unknown[]) => {
   assert.equal(registry.has(c.run_id), true);
   clones.push(args); return "/checkout";
  },
  removeRunnerClone: async (checkout: string) => { removed.push(checkout); },
 } as unknown as GitCache;
 let hasTestError = false;
 let testError: unknown;
 try {
  let hasExecutionError = false;
  let executionError: unknown;
  try {
   await new CrossCheckRunner(client, git, nullLogger(), { homeRoot: root, pollMs: 1,
    activeRuns: registry, outbox, model: new CodexCrossCheck(client, r.log, r.deps) }).execute(c);
  } catch (error) { hasExecutionError = true; executionError = error; }
  if (injection) console.log("CROSS_CHECK_HANDLER_OBSERVATION " + JSON.stringify({
   injected, executionSettled: true, executionFailed: hasExecutionError,
   verdictPosts: posts.filter((p) => p.url.endsWith("/cross-check-verdict")).length,
   terminalPosts: posts.filter((p) => p.url.endsWith("/state") && ["completed", "failed"].includes(p.body.status)).length,
   journalCleared: !outbox.hasPendingTerminal(c.run_id, 7),
   registryRemoved: registry.size === 0, checkoutRemoved: removed.length === 1 && removed[0] === "/checkout",
  }));
  if (hasHandlerError) throw handlerError;
  if (hasExecutionError) throw executionError;
  assert.deepEqual(clones, [["/bare", c.cross_check!.base_commit, c.run_id]]);
  assert.deepEqual(r.ops, mode === "invalid-effort" ? [] : rejected ? ["stat"] : ["stat", "read"]);
  assert.deepEqual(r.disposed, mode === "invalid-effort" ? [] : ["provider", "fileop"]);
  const delivered = posts.filter((p) => p.url.endsWith("/messages")).flatMap((p) => p.body.messages as any[]);
  // A mode whose model reaches the real Read broker also records that read as one check_activity row.
  const events = mode === "invalid-effort" ? ["check_activity_start", "check_activity_summary"]
   : rejected ? ["check_activity_start", "init", "result", ...(expectedReason === "model_error" ? ["cross_check_diagnostic"] : []), "check_activity_summary"]
   : ["check_activity_start", "init", "check_activity", "result", "check_activity_summary"];
  assert.deepEqual(delivered.map((m) => m.seq), events.map((_e, i) => i + 1));
  assert.deepEqual(delivered.map((m) => m.payload.event), events);
  assert.deepEqual(delivered.filter(m => m.payload.event === "cross_check_diagnostic").map(m => m.payload),
   expectedReason === "model_error" ? [{
    event: "cross_check_diagnostic", stage: "plan", harness: "codex", reason_class: "model_error",
    code: "provider_error", text: "Cross-check incomplete: provider reported an error.",
   }] : []);
  if (mode !== "invalid-effort") assert.equal(delivered.find((m) => m.payload.event === "result")!.payload.is_error, !approves);
  if (!rejected) {
   const read = delivered.find((m) => m.payload.event === "check_activity")!.payload;
   assert.equal(read.op, "read");
   assert.equal(read.outcome, "ok");
  }
  // A pinned effort the checker refuses throws before the provider launches, so capture is incomplete.
  assert.equal(delivered.at(-1)!.payload.complete, mode !== "invalid-effort");
  assert.equal(delivered.at(-1)!.payload.generation, 7);
  if (mode !== "invalid-effort") {
   const start = r.requests.find((f) => f.method === "turn/start")!;
   const candidate = JSON.parse(/<candidate_[a-f0-9]{32}>\n([\s\S]*?)\n<\/candidate_[a-f0-9]{32}>/.exec(start.params!.input[0].text)![1]!);
   assert.equal(candidate.round, c.cross_check!.round);
   assert.equal(candidate.model_source, c.cross_check!.model_source);
   assert.equal(candidate.effort_source, c.cross_check!.effort_source);
  }
  if (rejected || mode === "approve-pinned") {
   const starts = r.requests.filter((f) => f.method === "turn/start");
   assert.equal(starts.length, mode === "invalid-effort" ? 0 : 1);
   assert.equal(r.specs.filter((s) => "kind" in s && s.kind === "provider").length, mode === "invalid-effort" ? 0 : 1);
   if (starts.length) {
    assert.equal(starts[0]!.params!.model, "gpt-6-astra");
    assert.equal(starts[0]!.params!.effort, "xhigh");
   }
   assert.equal(JSON.stringify(posts).includes("SYNTHETIC"), false);
  }
  assert.equal(r.secrets.size, 0);
  assert.ok(posts.every((p) => p.url.includes("/runs/check/")));
  const verdictIndex = posts.findIndex((p) => p.url.endsWith("/cross-check-verdict"));
  assert.ok(verdictIndex > 0);
  assert.ok(posts.slice(verdictIndex).every((p) => !p.url.endsWith("/messages")), "every row is delivered before the verdict");
  assert.equal(posts.filter((p) => p.url.endsWith("/cross-check-verdict")).length, 1);
  assert.equal(posts.some((p) => p.url.includes("/cross-checks/plan")), false, "the child never submits an automatic revision");
  assert.equal(posts[verdictIndex]!.body.verdict, expectedVerdict);
  assert.equal(posts[verdictIndex]!.body.reason_class, expectedReason);
  assert.equal(posts[verdictIndex + 1]!.body.status, expectedStatus);
  if (expectedStatus === "failed") assert.equal(posts[verdictIndex + 1]!.body.failure_reason,
   expectedReason === "checker_unavailable"
    ? "plan cross-check: checker unavailable" : "The cross-check did not complete.");
  assert.equal(outbox.hasPendingTerminal(c.run_id, 7), false);
  assert.equal(registry.size, 0);
  assert.deepEqual(removed, ["/checkout"]);
 } catch (error) { hasTestError = true; testError = error; }
 finally {
  try {
   try {
    server.closeAllConnections();
    await new Promise<void>((resolve, reject) => server.close((err) => err ? reject(err) : resolve()));
   } finally { await fs.rm(root, { recursive: true, force: true }); }
  } catch (error) {
   if (!hasTestError) { hasTestError = true; testError = error; }
  }
 }
 if (hasHandlerError) throw handlerError;
 if (hasTestError) throw testError;
});
}

for (const mode of ["stale-running", "stale-verdict", "malformed", "delivery", "timeout", "cancel", "lost-ack", "lost-terminal-ack", "cancel-probe", "timeout-probe", "finding-schema", "refused-abort"] as const) {
 it("outer checker fails closed or abandons: " + mode, async () => {
  const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "checker-failure-"));
  const states: string[] = [];
  const decisions: any[] = [];
  const posted: any[] = [];
  let modelCalls = 0;
  let clones = 0;
  let removals = 0;
  const cancel = new AbortController();
  const c = { ...claim(), claim_generation: 7 };
  const recorded = recordingLogger();
  const client = {
   reportState: async (_id: string, body: any) => {
    states.push(body.status);
    if (states.length === 2 && mode === "cancel-probe") cancel.abort();
    // Issue #4897: the abort lands during the custody recheck after a 409 refusal, not before the failure.
    if (states.length === 3 && mode === "refused-abort") cancel.abort();
    if (states.length === 2 && mode === "timeout-probe") await new Promise((resolve) => setTimeout(resolve, 2000));
    if (mode === "lost-terminal-ack" && body.status === "completed") throw new Error("terminal ACK lost");
    return mode === "stale-running" || (mode === "stale-verdict" && states.length >= 3) ? { staleClaim: true } : { applied: true };
   },
   getInputs: async () => ({ inputs: [] }),
   postMessages: async (_id: string, batch: any[]) => { posted.push(...batch); },
   reportCrossCheckVerdict: async (_id: string, _generation: number, value: any) => {
    decisions.push(value);
    if (mode === "stale-verdict") throw new RequestError("POST", "/cross-check-verdict", 409,
      '{"reason":"cross_check_refused"}');
    if (mode === "lost-ack") {
     if (value.verdict !== "failed") throw new Error("verdict ACK lost");
     throw new RequestError("POST", "/cross-check-verdict", 409, '{"reason":"cross_check_refused"}');
    }
    if (mode === "delivery" && value.verdict !== "failed") throw new Error("delivery failed");
    if (mode === "refused-abort" && value.verdict !== "failed") throw new RequestError("POST", "/cross-check-verdict", 409,
      '{"reason":"cross_check_refused"}');
   },
  } as unknown as WorkerClient;
  const git = {
   ensureClone: async () => "/bare",
   runnerCloneAtCommit: async () => { clones++; return "/checkout"; },
   removeRunnerClone: async () => { removals++; },
  } as unknown as GitCache;
  try {
   await new CrossCheckRunner(client, git, recorded.logger, { homeRoot: root, pollMs: 1,
    modelTimeoutMs: mode === "timeout" ? 5 : 1000,
    model: { run: async (_claim, _checkout, _home, signal) => {
     modelCalls++;
     if (mode === "finding-schema") throw new CrossCheckMalformedError("cross-check invalid finding schema");
     if (mode === "cancel") cancel.abort();
     if (mode === "timeout" || mode === "cancel") {
      await new Promise<void>((resolve) => {
       if (signal.aborted) resolve();
       else signal.addEventListener("abort", () => resolve(), { once: true });
      });
      signal.throwIfAborted();
     }
     return mode === "malformed" ? "prefix " + verdict : verdict;
    } },
   }).execute(c, cancel.signal);
   if (mode === "timeout" || mode === "timeout-probe") {
    assert.ok(!JSON.stringify(recorded.lines).includes("cross-check verdict malformed"));
   }
   if (mode === "stale-running") {
    assert.deepEqual(states, ["running"]);
    assert.equal(modelCalls, 0);
    assert.equal(clones, 0);
    assert.equal(decisions.length, 0);
   } else {
    assert.equal(removals, 1);
    if (mode === "cancel-probe" || mode === "timeout-probe") {
     assert.ok(decisions.every((decision) => decision.verdict !== "approve"), "aborted custody probe cannot approve");
     assert.ok(!states.includes("completed"));
    }
    if (mode === "stale-verdict") {
     assert.deepEqual(states, ["running", "running", "running"]);
     assert.equal(decisions.length, 1);
    } else if (mode === "lost-terminal-ack") {
     assert.equal(states.at(-1), "failed");
     assert.equal(decisions.length, 1, "a delivered verdict is never overwritten");
     assert.equal(decisions[0].verdict, "approve");
    } else {
     assert.equal(states.at(-1), "failed");
     assert.equal(decisions.at(-1).verdict, "failed");
     assert.equal(decisions.at(-1).reason_class, mode === "timeout" || mode === "timeout-probe" ? "model_timeout"
      : mode === "malformed" || mode === "finding-schema" ? "malformed" : "model_error");
    }
    if (mode === "refused-abort") {
     // local_abort is sampled at catch entry: an abort during the custody recheck does not relabel the failure.
     const incomplete = recorded.lines.filter((l: any) => l.msg === "cross-check execution incomplete");
     assert.equal(incomplete.length, 1);
     assert.equal((incomplete[0] as any).local_abort, false);
     assert.equal((incomplete[0] as any).error_name, "RequestError");
     assert.equal((incomplete[0] as any).http_status, 409);
    }
    if (mode === "cancel") {
     // Issue #4897: a worker-side abort is recorded as local_abort and never as a persisted diagnostic field.
     const incomplete = recorded.lines.filter((l: any) => l.msg === "cross-check execution incomplete");
     assert.equal(incomplete.length, 1);
     assert.equal((incomplete[0] as any).local_abort, true);
     for (const p of posted.map((m) => m.payload).filter((p) => p.event === "cross_check_diagnostic")) {
      assert.deepEqual(p, exactDiagnostic("plan", "codex", "unknown_execution_error"));
      assert.equal("local_abort" in p, false);
     }
    }
   }
  } finally { await fs.rm(root, { recursive: true, force: true }); }
 });
}

class SentinelXyzError extends Error {}
class DiagnosticSyntaxError extends SyntaxError {}

const diagnosticRunnerModes = [
 "typed explicit", "typed structured retries", "typed unannotated", "plain JSON error", "returned invalid JSON", "returned invalid keys",
 "exact SyntaxError", "exact TypeError", "exact RangeError", "exact Error",
 "custom alphabetic class", "built-in subclass", "name spoof", "constructor-name spoof",
] as const;

for (const stage of ["plan", "code"] as const) {
 for (const mode of diagnosticRunnerModes) for (const extras of [false, true]) {
  // Compatibility rows (typed and returned-invalid verdicts) pass on the base revision too; their
  // candidate-only identity extras live in a separate "malformed identity extras" test.
  const compat = mode.startsWith("typed ") || mode.startsWith("returned ");
  if (extras && !compat) continue;
  it((extras ? "malformed identity extras " : "malformed diagnostic runner ") + stage + " " + mode, async () => {
   const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "malformed-diagnostic-"));
   const recorded = recordingLogger();
   const sentinel = "SENTINEL-malformed-provider-output-3432";
   const classSentinel = "SentinelXyzError";
   const states: Record<string, unknown>[] = [];
   const decisions: unknown[] = [];
   const messages: unknown[] = [];
   const c = { ...claim(), claim_generation: 7 };
   if (stage === "code") c.cross_check = {
    ...c.cross_check!, stage: "code", round: 1, head_commit: "b".repeat(40),
    candidate_digest: "c".repeat(64), code_context: { task: "Inspect committed code" }, guidance_snapshot: "",
   };
   let modelCalls = 0;
   let diffReads = 0;
   let removals = 0;
   const client = {
    reportState: async (_id: string, body: Record<string, unknown>) => { states.push(body); return { applied: true }; },
    getInputs: async () => ({ inputs: [] }),
    postMessages: async (_id: string, batch: unknown[]) => { messages.push(...batch); },
    reportCrossCheckVerdict: async (_id: string, _generation: number, body: unknown) => {
     assert.equal(stage, "plan"); decisions.push(body);
    },
    reportCodeCrossCheckVerdict: async (_id: string, _generation: number, body: unknown) => {
     assert.equal(stage, "code"); decisions.push(body);
    },
    getCodeSnapshotCleanup: async () => ({ row_present: false }),
   } as unknown as WorkerClient;
   const git = {
    ensureClone: async () => { assert.equal(stage, "plan"); return "/bare"; },
    existingBarePathFor: async () => "/bare",
    runnerCloneAtCommit: async () => "/checkout",
    readBare: async () => { diffReads++; return { text: "committed patch", truncated: false }; },
    removeRunnerClone: async () => { removals++; },
   } as unknown as GitCache;
   try {
    await new CrossCheckRunner(client, git, recorded.logger, { homeRoot: root, pollMs: 1, modelTimeoutMs: 1000,
     model: { run: async (_claim, _checkout, _home, _signal, _usage, cleanupConfirmed) => {
      modelCalls++;
      if (stage === "code") { assert.equal(typeof cleanupConfirmed, "function"); cleanupConfirmed!(); }
      if (mode === "typed explicit") throw new CrossCheckMalformedError(sentinel, "finding_schema");
      if (mode === "typed structured retries") throw new CrossCheckMalformedError(sentinel, "structured_output_retries");
      if (mode === "typed unannotated") throw new CrossCheckMalformedError(sentinel);
      const message = "JSON invalid code cross-check " + sentinel;
      if (mode === "plain JSON error") throw new Error("JSON " + sentinel);
      if (mode === "exact Error") throw new Error(message);
      if (mode === "exact SyntaxError") throw new SyntaxError(message);
      if (mode === "exact TypeError") throw new TypeError(message);
      if (mode === "exact RangeError") throw new RangeError(message);
      if (mode === "custom alphabetic class") throw new SentinelXyzError(message);
      if (mode === "built-in subclass") throw new DiagnosticSyntaxError(message);
      if (mode === "name spoof") {
       const error = new SentinelXyzError(message);
       error.name = "SyntaxError";
       throw error;
      }
      if (mode === "constructor-name spoof") {
       const error = new SentinelXyzError(message);
       Object.defineProperty(error, "constructor", { value: { name: "SyntaxError" } });
       throw error;
      }
      if (mode === "returned invalid keys") return JSON.stringify({ verdict: "approve", summary: sentinel, items: [], extra: true });
      return "{invalid JSON " + sentinel;
     } },
    }).execute(c);
    assert.equal(modelCalls, 1);
    assert.equal(diffReads, stage === "code" ? 2 : 0);
    assert.equal(removals, 1);
    assert.deepEqual(states, [
     { status: "running", claim_generation: 7 },
     { status: "failed", failure_reason: "The cross-check did not complete.", claim_generation: 7 },
    ]);
    const typed = mode === "typed explicit" || mode === "typed structured retries" || mode === "typed unannotated";
    const returned = mode === "returned invalid JSON" || mode === "returned invalid keys";
    const modelThrown = !typed && !returned;
    const codeFindings = returned && stage === "code";
    // Issue #4897: an error the model threw before any verdict parsed is an execution failure, never malformed.
    assert.deepEqual(decisions, [stage === "plan"
     ? { verdict: "failed", reason_class: modelThrown ? "model_error" : "malformed", summary: "The cross-check did not complete.", items: [] }
     : { outcome: "failed", reason_class: modelThrown ? "model_error" : "malformed", findings: [] }]);
    const serialized = JSON.stringify({ logs: recorded.lines, messages, decisions, states });
    for (const forbidden of [sentinel, classSentinel]) {
     assert.equal(serialized.includes(forbidden), false, "diagnostics must not expose " + forbidden);
    }
    const warnings = recorded.lines.filter((line) => (line as { level?: string }).level === "warn") as Record<string, unknown>[];
    assert.equal(warnings.length, 1);
    const persisted = messages.map((m) => (m as { payload: unknown }).payload)
     .filter((p) => (p as { event?: string }).event === "cross_check_diagnostic");
    if (modelThrown) {
     const fixedName = mode === "exact SyntaxError" ? "SyntaxError" : mode === "exact TypeError" ? "TypeError"
      : mode === "exact RangeError" ? "RangeError" : mode === "exact Error" || mode === "plain JSON error" ? "Error" : "other";
     assert.deepEqual(persisted, [exactDiagnostic(stage, "codex", "unknown_execution_error")]);
     assert.deepEqual(warnings, [{ level: "warn", msg: "cross-check execution incomplete", run_id: "check",
      ...exactDiagnostic(stage, "codex", "unknown_execution_error"), error_name: fixedName, local_abort: false }]);
     return;
    }
    // Compat rows: the fields the previous implementation also logged come first.
    const baseHasName = !typed && !codeFindings;
    const baseName = mode === "returned invalid JSON" && stage === "plan" ? "SyntaxError" : "Error";
    const baseExpected = {
     level: "warn", msg: "cross-check verdict malformed", run_id: "check", stage,
     subreason: mode === "typed explicit" ? "finding_schema" : mode === "typed structured retries" ? "structured_output_retries" : typed ? "unknown"
      : codeFindings ? "code_findings" : "unclassified_error",
     ...(baseHasName ? { error_name: baseName } : {}),
    };
    const warning = warnings[0]!;
    const baseKeys = ["level", "msg", "run_id", "stage", "subreason", ...(baseHasName ? ["error_name"] : [])];
    assert.deepEqual(Object.fromEntries(baseKeys.map((k) => [k, warning[k]])), baseExpected);
    if (!extras) return;
    // Candidate-only: the safe identity extras, and no persisted execution diagnostic for a malformed verdict.
    assert.deepEqual(warning, { ...baseExpected, error_name: baseHasName ? baseName : "CrossCheckMalformedError", local_abort: false });
    assert.deepEqual(persisted, []);
   } finally { await fs.rm(root, { recursive: true, force: true }); }
  });
 }
}

for (const family of ["codex", "claude"] as const) {
 it("M2 actual checker error reaches runner warning with only Codex Plan shape: " + family, async () => {
  const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "plan-shape-runner-"));
  const recorded = recordingLogger();
  const sentinel = "SENTINEL-final-shape-4103";
  const text = "```json\n" + JSON.stringify({ verdict: "approve", summary: sentinel, items: [] }) + "\n```";
  const r = rig({ notes: emit => r.terminal(emit, text) });
  const states: unknown[] = [];
  const decisions: unknown[] = [];
  const messages: unknown[] = [];
  let calls = 0;
  let original: CrossCheckMalformedError | undefined;
  const c = { ...claim(), claim_generation: 7 };
  if (family === "claude") c.secrets = { forge_pat: "", anthropic_oauth_token: "synthetic-key" };
  const client = {
   reportState: async (_id: string, body: unknown) => { states.push(body); return { applied: true }; },
   getInputs: async () => ({ inputs: [] }),
   postMessages: async (_id: string, batch: unknown[]) => { messages.push(...batch); },
   reportCrossCheckVerdict: async (_id: string, _generation: number, body: unknown) => { decisions.push(body); },
  } as unknown as WorkerClient;
  const git = { ensureClone: async () => "/bare", runnerCloneAtCommit: async () => "/checkout", removeRunnerClone: async () => {} } as unknown as GitCache;
  try {
   await new CrossCheckRunner(client, git, recorded.logger, { homeRoot: root, pollMs: 1, modelTimeoutMs: 1000,
    [family === "codex" ? "model" : "claudeModel"]: { run: async (_claim: ClaimResponse, _checkout: string, _home: string, signal: AbortSignal) => {
     calls++;
     try { return await r.run(signal); }
     catch (error) {
      assert.ok(error instanceof CrossCheckMalformedError);
      original = error;
      // Inject an unrelated metadata key to prove the warning projects explicitly.
      Object.assign(error.finalTextShape!, { unrelated: sentinel });
      throw error;
     }
    } },
   }).execute(c);
   assert.equal(calls, 1);
   assert.ok(original instanceof CrossCheckMalformedError);
   assert.equal(original.message, "cross-check invalid verdict JSON");
   assert.equal(original.subreason, "invalid_json");
   assert.deepEqual(recorded.lines.filter((line: any) => line.level === "warn"), [{
    level: "warn", msg: "cross-check verdict malformed", run_id: "check", stage: "plan", subreason: "invalid_json",
    error_name: "CrossCheckMalformedError", local_abort: false,
    ...(family === "codex" ? { final_text_bytes: Buffer.byteLength(text, "utf8"),
     final_text_empty: false, final_text_starts_with_code_fence: true } : {}),
   }]);
   assert.deepEqual(decisions, [{ verdict: "failed", reason_class: "malformed", summary: "The cross-check did not complete.", items: [] }]);
   assert.deepEqual(states, [{ status: "running", claim_generation: 7 },
    { status: "failed", failure_reason: "The cross-check did not complete.", claim_generation: 7 }]);
   assert.equal(JSON.stringify({ logs: recorded.lines, messages, decisions, states }).includes(sentinel), false);
   assert.equal(r.requests.filter(frame => frame.method === "turn/start").length, 1);
  } finally { await fs.rm(root, { recursive: true, force: true }); }
 });
}

it("exact-commit clone stays on immutable base after default and tracking refs advance", async () => {
 const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "exact-check-"));
 const exec = promisify(execFile);
 const origin = path.join(root, "origin");
 const git = async (...args: string[]) => (await exec("git", ["-C", origin, ...args],
  { env: { ...process.env, GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null" } })).stdout.trim();
 let checkout: string | undefined;
 try {
  await fs.mkdir(origin);
  await git("init", "-b", "main");
  await git("config", "user.name", "Fixture");
  await git("config", "user.email", "fixture@example.test");
  await fs.writeFile(path.join(origin, "anchor.ts"), "base");
  await git("add", "anchor.ts");
  await git("commit", "-m", "base");
  const base = await git("rev-parse", "HEAD");
  await fs.writeFile(path.join(origin, "anchor.ts"), "advanced");
  await git("commit", "-am", "advance");
  const cache = new GitCache(path.join(root, "cache"), nullLogger());
  const bare = await cache.ensureClone(origin);
  await exec("git", ["-C", bare, "update-ref", "refs/uzi-runner/agent/issue-1", await git("rev-parse", "HEAD")]);
  checkout = await cache.runnerCloneAtCommit(bare, base, "child-id");
  assert.match(path.basename(checkout), /^cross-check-child-id-/);
  assert.equal((await exec("git", ["-C", checkout, "rev-parse", "HEAD"])).stdout.trim(), base);
  assert.equal(await fs.readFile(path.join(checkout, "anchor.ts"), "utf8"), "base");
  await assert.rejects(fs.stat(path.join(checkout, ".git/objects/info/alternates")), { code: "ENOENT" });
  await assert.rejects(cache.runnerCloneAtCommit(bare, "f".repeat(40), "child-id"));
 } finally { await fs.rm(root, { recursive: true, force: true }); }
});

// ---- Delivery contract (PRD #3166): activity and usage ride one batcher; close-then-fence ----

interface Scenario {
 checker: (ctx: { signal: AbortSignal; usage: (p: Record<string, unknown>) => Promise<void>;
  activity: import("../src/cross-check-activity.js").CheckActivityRecorder | undefined; landed: any[] }) => Promise<string>;
 post?: (msgs: any[], index: number, signal?: AbortSignal) => void | Promise<void>;
 modelTimeoutMs?: number;
 preModelFailure?: boolean;
 /** Put the claim's deadline_at this many ms ahead (default: the fixture's far-future deadline). */
 deadlineInMs?: number;
 forgePat?: string;
 /** Override the reportState(running) ack; `n` counts the running calls (0 is the first). */
 running?: (n: number) => Record<string, unknown>;
 /** Issue #4842: run the batcher without an outbox (an outage past `transientTripMs` then trips, never spills). */
 noOutbox?: boolean;
 transientTripMs?: number;
 /** Issue #4842: the pending-checkpoint retry interval (the runner's `checkpointRetryMs`). */
 checkpointRetryMs?: number;
 /** The claim's last_seq: a later generation of the same check starts its seq space here. */
 lastSeq?: number;
}

async function scenario(s: Scenario) {
 const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "checker-delivery-"));
 const outbox = new Outbox({ root: path.join(root, "outbox"), log: nullLogger(),
  runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 86400000 });
 await outbox.init();
 const c = { ...claim(), claim_generation: 7, ...(s.lastSeq !== undefined ? { last_seq: s.lastSeq } : {}) };
 if (s.forgePat) c.secrets.forge_pat = s.forgePat;
 if (s.deadlineInMs !== undefined) (c.cross_check as any).deadline_at = new Date(Date.now() + s.deadlineInMs).toISOString();
 const calls: string[] = [];
 const landed: any[] = [];
 const verdicts: any[] = [];
 const terminals: { status: string; fence: number | undefined }[] = [];
 let postIndex = 0;
 let runningIndex = 0;
 const client = new WorkerClient("http://127.0.0.1:1", "join-fixture", "test", nullLogger()) as any;
 client.reportState = async (_id: string, body: any) => {
  if (body.status === "completed" || body.status === "failed") {
   calls.push("terminal:" + body.status);
   terminals.push({ status: body.status, fence: (await outbox.readTerminalJournal(c.run_id, 7))?.messagesThroughSeq });
  }
  if (body.status === "running" && s.running) return s.running(runningIndex++);
  return { applied: true };
 };
 client.getInputs = async () => ({ inputs: [] });
 client.postMessages = async (_run: string, msgs: any[], _gen: number, signal?: AbortSignal) => {
  const index = postIndex++;
  signal?.throwIfAborted();
  await s.post?.(msgs, index, signal);
  calls.push("messages");
  landed.push(...msgs);
 };
 client.reportCrossCheckVerdict = async (_id: string, _g: number, value: any) => {
  calls.push("verdict:" + value.verdict + (value.reason_class === "approve" ? "" : ":" + value.reason_class));
  verdicts.push(value);
 };
 const git = { ensureClone: async () => "/bare", runnerCloneAtCommit: async () => "/checkout",
  removeRunnerClone: async () => {} } as unknown as GitCache;
 try {
  await new CrossCheckRunner(client, git, nullLogger(), { homeRoot: root, pollMs: 1, batchMs: 5,
   ...(s.noOutbox ? {} : { outbox }), ...(s.transientTripMs !== undefined ? { transientTripMs: s.transientTripMs } : {}),
   ...(s.checkpointRetryMs !== undefined ? { checkpointRetryMs: s.checkpointRetryMs } : {}),
   modelTimeoutMs: s.modelTimeoutMs ?? 5000,
   model: { run: async (_c, _co, _h, signal, usage, _confirm, activity) => {
    // The fake checker crosses into the model unless a test says it failed first.
    if (s.preModelFailure !== true) activity?.modelStarted();
    return s.checker({ signal, usage, activity, landed });
   } },
  }).execute(c);
 } finally { await fs.rm(root, { recursive: true, force: true }); }
 return { calls, landed, verdicts, terminals, events: landed.map((m) => m.payload.event as string) };
}

const settleRead = (a: any, id: string, p: string) => { a.begin(id, "read", p); a.settle(id, { outcome: "ok", lines: [1, 3] }); };
const initFrame = { event: "init", text: "init" };
const resultFrame = { event: "result", is_error: false };

function assertClosedThenFenced(r: Awaited<ReturnType<typeof scenario>>, status: string) {
 const terminal = r.calls.indexOf("terminal:" + status);
 assert.ok(terminal > 0, "terminal reported");
 assert.ok(r.calls.slice(terminal).every((x) => x !== "messages"), "no row is posted after the terminal report");
 assert.equal(r.terminals.length, 1);
 assert.equal(r.terminals[0]!.fence, r.landed.at(-1)!.seq, "fence is the batcher's closed tail");
 assert.deepEqual(r.landed.map((m) => m.seq), r.landed.map((_m, i) => i + 1), "stream is contiguous");
}

// Issue #4676: the model timer can abort before a fake checker reaches its wait, and an
// "abort" listener added after the abort never fires, so a bare listener wait hangs.
const untilAborted = (signal: AbortSignal) => new Promise<void>((resolve) => {
 if (signal.aborted) resolve();
 else signal.addEventListener("abort", () => resolve(), { once: true });
});
const settlesWithin = async (p: Promise<void>, ms: number) => {
 let t: ReturnType<typeof setTimeout> | undefined;
 try {
  return await Promise.race([p.then(() => true), new Promise<boolean>((r) => { t = setTimeout(() => r(false), ms); })]);
 } finally { clearTimeout(t); }
};

it("untilAborted settles for a signal aborted before the call, and waits for a later abort", async () => {
 const early = new AbortController();
 early.abort();
 assert.equal(await settlesWithin(untilAborted(early.signal), 2000), true, "already-aborted signal settled (not the watchdog)");
 const late = new AbortController();
 let settled = false;
 const pending = untilAborted(late.signal).then(() => { settled = true; });
 await new Promise<void>((r) => setTimeout(r, 0));
 assert.equal(settled, false, "live signal stays pending until abort()");
 late.abort();
 assert.equal(await settlesWithin(pending, 2000), true, "live signal settled after abort() (not the watchdog)");
});

it("checker delivery: marker, activity, usage and summary go through the batcher with redaction before verdict and terminal", async () => {
 const pat = "forge-pat-secret-0123456789";
 const r = await scenario({ forgePat: pat, checker: async ({ usage, activity }) => {
  await usage({ ...initFrame, text: "token " + pat });
  settleRead(activity, "a", "api/x.go");
  settleRead(activity, "b", "web/y.ts");
  await usage(resultFrame);
  return verdict;
 } });
 assert.deepEqual(r.events, ["check_activity_start", "init", "check_activity", "check_activity", "result", "check_activity_summary"]);
 assert.equal(JSON.stringify(r.landed).includes(pat), false);
 assert.ok(JSON.stringify(r.landed).includes("***REDACTED***"), "the secret was replaced, not dropped");
 assert.equal(r.landed.at(-1)!.payload.complete, true);
 assert.equal(r.landed.at(-1)!.payload.generation, 7);
 assert.ok(r.landed.every((m) => m.agent === "cross-checker" && m.kind === "status"));
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.ok(r.calls.lastIndexOf("messages") < r.calls.indexOf("verdict:approve"));
 assertClosedThenFenced(r, "completed");
});

it("checker delivery: a failed check still persists the summary and the result frame", async () => {
 const r = await scenario({ checker: async ({ usage, activity }) => {
  await usage(initFrame);
  settleRead(activity, "a", "api/x.go");
  await usage({ event: "result", is_error: true });
  throw new Error("boom");
 } });
 assert.deepEqual(r.events, ["check_activity_start", "init", "check_activity", "result", "cross_check_diagnostic", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
 assert.ok(r.calls.lastIndexOf("messages") < r.calls.indexOf("verdict:failed:model_error"));
 assertClosedThenFenced(r, "failed");
});

it("checker delivery: a model timeout closes the batcher before its terminal report", async () => {
 const r = await scenario({ modelTimeoutMs: 30, checker: async ({ signal, usage, activity }) => {
  await usage(initFrame);
  activity!.begin("pending", "read", "a.ts");
  await untilAborted(signal);
  signal.throwIfAborted();
  return verdict;
 } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_timeout", "terminal:failed"]);
 assert.equal(r.landed.at(-1)!.payload.complete, false);
 assert.equal(r.landed.at(-1)!.payload.unsettled, 1);
 assertClosedThenFenced(r, "failed");
});

it("checker delivery: a transient post rejection that close later delivers leaves the verdict standing", async () => {
 const r = await scenario({ post: (_m, index) => {
  if (index === 0) throw new RequestError("POST", "/messages", 503, "{}");
 }, checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.deepEqual(r.events, ["check_activity_start", "init", "result", "check_activity_summary"]);
 assertClosedThenFenced(r, "completed");
});

it("checker delivery: persistent rejection leaves usage undelivered, so the check fails model_error but the terminal is delivered", async () => {
 const r = await scenario({ post: () => { throw new RequestError("POST", "/messages", 503, "{}"); },
  checker: async ({ usage }) => { await usage(initFrame); return verdict; } });
 assert.deepEqual(r.calls, ["verdict:failed:model_error", "terminal:failed"]);
 assert.equal(r.terminals[0]!.fence, 3, "marker, init and summary were emitted; the fence is the batcher's tail");
});

it("checker delivery: a tombstoned usage frame fails the check model_error", async () => {
 const r = await scenario({ post: (msgs) => {
  if (msgs.some((m) => m.payload.event === "init")) throw new RequestError("POST", "/messages", 400, "{}");
 }, checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
 assert.ok(r.landed.some((m) => m.payload.event === "message_dropped"));
 assertClosedThenFenced(r, "failed");
});

it("checker delivery: a tombstoned activity row with usage delivered leaves the verdict standing", async () => {
 const r = await scenario({ post: (msgs) => {
  if (msgs.some((m) => m.payload.event === "check_activity")) throw new RequestError("POST", "/messages", 400, "{}");
 }, checker: async ({ usage, activity }) => {
  await usage(initFrame);
  settleRead(activity, "a", "api/x.go");
  await usage(resultFrame);
  return verdict;
 } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.ok(r.landed.some((m) => m.payload.event === "message_dropped"));
 assertClosedThenFenced(r, "completed");
});

it("checker delivery: a tripped batcher (fatal 401) turns a would-be success into model_error and still reports terminal", async () => {
 const r = await scenario({ post: () => { throw new RequestError("POST", "/messages", 401, "{}"); },
  checker: async ({ usage }) => {
   await usage(initFrame);
   await new Promise((resolve) => setTimeout(resolve, 80));
   return verdict;
  } });
 assert.deepEqual(r.calls, ["verdict:failed:model_error", "terminal:failed"]);
});

it("checker delivery: 250 tool calls emit 200 activity rows plus the summary, dropped 50", async () => {
 const r = await scenario({ checker: async ({ usage, activity }) => {
  await usage(initFrame);
  for (let i = 0; i < 250; i++) settleRead(activity, "id" + i, "f" + i + ".ts");
  await usage(resultFrame);
  return verdict;
 } });
 assert.equal(r.events.filter((e) => e === "check_activity").length, 200);
 assert.equal(r.landed.at(-1)!.payload.dropped, 50);
 assert.equal(r.landed.at(-1)!.payload.complete, true);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assertClosedThenFenced(r, "completed");
});

const summaryPost = (msgs: any[]) => msgs.some((m) => m.payload.event === "check_activity_summary");
const sleepMs = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

it("checker delivery: a 413 on a single usage frame is a tombstone and fails the check model_error", async () => {
 const r = await scenario({ post: (msgs) => {
  if (msgs.some((m) => m.payload.event === "init")) throw new RequestError("POST", "/messages", 413, "{}");
 }, checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
 assert.ok(r.landed.some((m) => m.payload.event === "message_truncated"));
 assertClosedThenFenced(r, "failed");
});

it("checker delivery: a slow summary post cannot turn a finished verdict into a model timeout", async () => {
 const r = await scenario({ modelTimeoutMs: 300,
  post: async (msgs) => { if (summaryPost(msgs)) await sleepMs(400); },
  checker: async ({ usage }) => { await usage(initFrame); await sleepMs(100); await usage(resultFrame); return verdict; } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assertClosedThenFenced(r, "completed");
});

it("checker delivery: an expired deadline stops the runner before the checker runs and reports incomplete capture, not 0 reads complete", async () => {
 let invoked = false;
 const r = await scenario({ deadlineInMs: -1000, checker: async () => { invoked = true; return verdict; } });
 assert.equal(invoked, false);
 assert.deepEqual(r.events, ["check_activity_start", "check_activity_summary"]);
 assert.equal(r.landed.at(-1)!.payload.complete, false);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_timeout", "terminal:failed"]);
});

it("checker delivery: a checker that throws unavailable before the model starts reports incomplete capture", async () => {
 const r = await scenario({ preModelFailure: true, checker: async () => { throw new CrossCheckCheckerUnavailableError(); } });
 assert.equal(r.events.at(-1), "check_activity_summary");
 assert.equal(r.landed.at(-1)!.payload.complete, false);
 assert.deepEqual(r.landed.at(-1)!.payload.reads, { ok: 0, denied: 0, oversize: 0, limit: 0, error: 0 });
});

it("checker delivery: the paused model timer never re-arms past deadline_at", async () => {
 const r = await scenario({ modelTimeoutMs: 5000, deadlineInMs: 300,
  post: async (msgs) => { if (summaryPost(msgs)) await sleepMs(400); },
  checker: async ({ usage }) => { await usage(initFrame); await sleepMs(100); await usage(resultFrame); return verdict; } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_timeout", "terminal:failed"]);
 assertClosedThenFenced(r, "failed");
});

it("checker delivery: a checker_unavailable failure keeps its reason when the close is slow", async () => {
 const r = await scenario({ modelTimeoutMs: 150,
  post: async (msgs) => { if (summaryPost(msgs)) await sleepMs(300); },
  checker: async ({ usage }) => { await usage(initFrame); await sleepMs(20); throw new CrossCheckCheckerUnavailableError(); } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:checker_unavailable", "terminal:failed"]);
});

it("checker delivery: a stale-claim return closes the batcher, posts its rows and sends no terminal state", async () => {
 const r = await scenario({ running: (n) => (n >= 1 ? { applied: false, staleClaim: true } : { applied: true }),
  checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
 assert.deepEqual(r.events, ["check_activity_start", "init", "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), []);
});

it("checker delivery: a stale refusal inside the checker returns from catch, and finally still closes the batcher", async () => {
 const r = await scenario({ checker: async ({ usage, activity }) => {
  await usage(initFrame);
  settleRead(activity, "r1", "a.ts");
  await usage(resultFrame);
  throw new RequestError("POST", "/messages", 409, JSON.stringify({ disposition: "stale_claim" }));
 } });
 assert.deepEqual(r.events, ["check_activity_start", "init", "check_activity", "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), []);
});

it("checker delivery: a tripped batcher alone, with every usage frame delivered, fails the check model_error", async () => {
 // Only the summary post is fatal: usage seqs are delivered, so only isTripped() can reject it.
 const r = await scenario({ post: (msgs) => {
  if (summaryPost(msgs)) throw new RequestError("POST", "/messages", 401, "{}");
 }, checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); await sleepMs(80); return verdict; } });
 assert.deepEqual(r.landed.map((m) => m.payload.event), ["check_activity_start", "init", "result"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
});

it("checker delivery: a usage frame only journaled to the outbox fails the check model_error", async () => {
 // Seqs: 1 marker, 2 init, 3 result. The init frame's only delivery evidence is the journal.
 const spy = mock.method(MessageBatcher.prototype, "journalOnlySeqs", () => ({ seqs: new Set<number>([2]), overflow: false }));
 try {
  const r = await scenario({ checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
  assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
 } finally { spy.mock.restore(); }
});

it("checker delivery: a journal-only activity row with usage delivered leaves the verdict standing", async () => {
 const spy = mock.method(MessageBatcher.prototype, "journalOnlySeqs", () => ({ seqs: new Set<number>([1]), overflow: false }));
 try {
  const r = await scenario({ checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
  assert.equal(r.calls.filter((x) => x !== "messages")[0]?.startsWith("verdict:failed"), false);
 } finally { spy.mock.restore(); }
});

it("checker delivery: a journal-only overflow alone fails the check model_error", async () => {
 const spy = mock.method(MessageBatcher.prototype, "journalOnlySeqs", () => ({ seqs: new Set<number>(), overflow: true }));
 try {
  const r = await scenario({ checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
  assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
 } finally { spy.mock.restore(); }
});

it("checker delivery: a tombstone-set overflow alone fails the check model_error", async () => {
 const spy = mock.method(MessageBatcher.prototype, "tombstonedSeqs", () => ({ seqs: new Set<number>(), overflow: true }));
 try {
  const r = await scenario({ checker: async ({ usage }) => { await usage(initFrame); await usage(resultFrame); return verdict; } });
  assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
 } finally { spy.mock.restore(); }
});

for (const cancel of [false, true]) {
 it(`M3 actual checker runner ${cancel ? "cancels" : "admits"} a required subscription wait`, async () => {
  const fs = await import("node:fs/promises");
  const { fileURLToPath } = await import("node:url");
  const { CrossCheckRunner } = await import("../src/cross-check-runner.js");
  const { ActiveRunRegistry } = await import("../src/active-run-registry.js");
  const { acquireCodexOperationScope, codexOperationAuthorityIdentity } = await import("../src/codex-operation-scope.js");
  const { AdmissionClock } = await import("./operation-admission-clock.js");
  await fs.mkdir(new URL("../../.uzi/scratch/", import.meta.url), { recursive: true });
  const root = await fs.mkdtemp(fileURLToPath(new URL("../../.uzi/scratch/m3-checker-", import.meta.url)));
  const clock = new AdmissionClock();
  let enteredWait!: () => void;
  const waiting = new Promise<void>(resolve => { enteredWait = resolve; });
  const registry = new ActiveRunRegistry();
  const c = claim(true); c.claim_generation = 7;
  const owner = new AbortController();
  const r = rig({ subscription: true });
  let reads = 0;
  const client = {
   hasFeature: () => true, codexOperationNegotiation: 1,
   checkCodexOperationAdmission: async (_id: string, request: import("../src/protocol.js").CodexOperationRequest) => {
    reads++;
    return reads === 1 ? { decision: "wait", ...request, class: "overload",
     episode_id: "00000000-0000-4000-8000-000000000091",
     server_now: new Date(0).toISOString(), eligible_at: new Date(1000).toISOString() }
     : { decision: "admit", operation_id: request.operation_id, claim_generation: request.claim_generation };
   },
   releaseCodex: async () => ({ auth_mode: "subscription", access_token: "released-token", generation: 7, chatgpt_account_id: "account", chatgpt_plan_type: null }),
   reportState: async () => ({ applied: true }), getInputs: async () => ({ inputs: [] }),
   postMessages: async () => {}, reportCrossCheckVerdict: async () => {},
  } as unknown as WorkerClient;
  const scope = acquireCodexOperationScope(client, c.run_id, 7, { now: () => clock.now, sleep: (ms, signal) => {
   const slept = clock.sleep(ms, signal);
   enteredWait();
   return slept;
  } }, undefined, undefined, undefined, codexOperationAuthorityIdentity(c.secrets.codex!.capability));
  const git = { ensureClone: async () => "bare", runnerCloneAtCommit: async () => "checkout", removeRunnerClone: async () => {} } as never;
  const runner = new CrossCheckRunner(client, git, { ...r.log, warn() {}, info() {}, error() {}, debug() {} } as Logger,
   { homeRoot: root, activeRuns: registry, pollMs: 1000, model: new CodexCrossCheck(client, r.log, r.deps) });
  const done = runner.execute(c, owner.signal);
  let waitDeadline: ReturnType<typeof setTimeout> | undefined;
  try {
   await Promise.race([waiting,
    done.then(() => { throw new Error("checker ended before entering its admission wait"); }),
    new Promise<never>((_resolve, reject) => {
     waitDeadline = setTimeout(() => reject(new Error("checker admission wait did not start")), 1000);
    })]);
   clearTimeout(waitDeadline);
   assert.equal(clock.sleepers.size, 1);
   assert.equal(registry.build().active[0]?.account_cooldown?.kind, "checker");
   assert.equal(r.requests.some(f => f.method === "turn/start"), false);
   if (cancel) owner.abort(); else clock.advance(1000);
   await done;
   assert.equal(r.requests.filter(f => f.method === "turn/start").length, cancel ? 0 : 1);
   assert.equal(reads, cancel ? 1 : 2);
   assert.equal(registry.size, 0);
   assert.deepEqual(r.disposed.sort(), ["fileop", "provider"]);
  } finally { clearTimeout(waitDeadline); owner.abort(); await done; scope.close(); await fs.rm(root, { recursive: true, force: true }); }
 });
}


import * as r1fs from "node:fs/promises";
import * as r1os from "node:os";
import * as r1path from "node:path";
import { makeScratchRoot } from "./fixture-repo.js";

const r1Modes = ["empty", "other-policy", "other-unknown", "same-policy", "same-unknown"] as const;
async function r1DisabledStore(mode: typeof r1Modes[number]) {
  const root = makeScratchRoot("r1-producer-", await r1fs.realpath(r1os.tmpdir()));
  const storeRoot = r1path.join(root, "outbox");
  const options = { root: storeRoot, log: nullLogger(), runMaxBytes: mode.endsWith("unknown") ? 1 : 1e6,
    maxBytes: mode.endsWith("unknown") ? 1 : 1e6, retentionMs: 86400000 };
  await new Outbox(options).init();
  await r1fs.writeFile(r1path.join(storeRoot, ".key"), "invalid");
  const outbox = new Outbox(options);
  await outbox.init();
  assert.equal(outbox.isDisabled(), true);
  assert.deepEqual(outbox.listPendingTerminals(), [], "construct the runner with an empty disabled store");
  return { root, outbox };
}
async function r1LateEvidence(outbox: Outbox, mode: typeof r1Modes[number], current: string) {
  if (mode === "empty") return;
  const result = await outbox.journalPolicyHold(mode.startsWith("same") ? current : "cccccccc-cccc-4ccc-8ccc-cccccccccccc", {
    outcome_id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", source_generation: 1, claim_generation: 1,
    detail: "refused", cause: "refused", continuation_mode: "same_conversation", published: false,
    tag: "cyberPolicy", phase: "implementation", correlation_id: "pr-" + "a".repeat(32) + "-1",
  });
  assert.equal(result.journaled, false);
  assert.equal(outbox.listPendingTerminals()[0]?.outcome_kind, mode.endsWith("unknown") ? "unknown" : "policy_hold");
}

for (const mode of r1Modes) it("R1 disabled cross-check-runner cached empty then " + mode, async () => {
  const { root, outbox } = await r1DisabledStore(mode);
  const current = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
  const expected = mode.startsWith("same") ? 0 : 1;
  try {

  let sends = 0;
  const client = {
    reportState: async (_id: string, body: { status: string }) => {
      if (body.status === "completed" || body.status === "failed") sends++;
      return { applied: true };
    },
    postMessages: async () => {}, getInputs: async () => ({ inputs: [] }),
    reportCrossCheckVerdict: async () => {}, hasFeature: () => false,
  } as unknown as WorkerClient;
  const git = { ensureClone: async () => "/bare", runnerCloneAtCommit: async () => "/checkout",
    removeRunnerClone: async () => {} } as unknown as GitCache;
  let models = 0;
  const actual = new CrossCheckRunner(client, git, nullLogger(), { homeRoot: root, pollMs: 1,
    outbox, batchMs: 5, modelTimeoutMs: 5000, model: { run: async () => { models++; return verdict; } } });
  await r1LateEvidence(outbox, mode, current);
  await actual.execute({ ...claim(), run_id: current, claim_generation: 8 });
  assert.equal(models, 1, "the actual checker completes its model turn");
  assert.equal(sends, expected);

  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

// M1 diagnostics: assert actual posted payloads as well as the closed fence.
import { crossCheckDiagnostic, crossCheckExecutionError } from "../src/cross-check-diagnostic.js";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";

const diagnosticPairs = {
 provider_error: "Cross-check incomplete: provider reported an error.",
 checker_error_result: "Cross-check incomplete: checker returned an unsuccessful result.",
 transport_ended: "Cross-check incomplete: checker event stream ended without a terminal result.",
 no_complete_verdict: "Cross-check incomplete: terminal result contained no complete verdict.",
 tool_budget_exceeded: "Cross-check incomplete: Codex checker exceeded its tool-call budget.",
 unknown_execution_error: "Cross-check incomplete: execution error; specific cause not recorded.",
} as const;
for (const stage of ["plan", "code"] as const) {
 for (const error of ["authentication_failed", "oauth_org_not_allowed", "account_on_hold", "verification_required",
  "billing_error", "rate_limit", "overloaded", "invalid_request", "model_not_found",
  "server_error", "unknown", "max_output_tokens", "cloud_credential_error"]) {
  it("M1 supported Claude assistant error " + stage + " " + error, async () => {
   const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
    secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () {
     yield sdkInit; yield { type: "assistant", parent_tool_use_id: null, error };
    })()) as unknown as SdkQueryFn,
   }) });
   assertDiagnostic(r, stage, "claude", "provider_error", true, undefined, error);
  });
 }
 for (const subtype of ["error_during_execution", "error_max_turns", "error_max_budget_usd", "error_max_structured_output_retries"]) {
  for (const is_error of [true, false, undefined, "true"]) {
   it("M1 recognized Claude result requires boolean error " + stage + " " + subtype + " " + is_error, async () => {
    const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
     secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () {
      yield sdkInit; yield { type: "result", subtype, is_error };
     })()) as unknown as SdkQueryFn,
    }) });
    if (subtype === "error_max_structured_output_retries" && typeof is_error === "boolean") {
     // Retry exhaustion is the checker's malformed verdict, not an execution incomplete.
     assert.deepEqual(r.diagnostics, []);
     assert.equal(r.decisions.at(-1).reason_class, "malformed");
     assert.deepEqual(r.logs.filter((line: any) => line.msg === "cross-check verdict malformed"), [{
      level: "warn", msg: "cross-check verdict malformed", run_id: "check", stage, subreason: "structured_output_retries",
      error_name: "CrossCheckMalformedError", local_abort: false }]);
     return;
    }
    assertDiagnostic(r, stage, "claude", typeof is_error === "boolean" ? "checker_error_result" : "unknown_execution_error");
   });
  }
 }
}
for (const stage of ["plan", "code"] as const) for (const is_error of [false, undefined, "future"]) {
 it("M1 existing Claude success outcome " + stage + " " + is_error, async () => {
  const result = stage === "code" ? '{"findings":[]}' : verdict;
  const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
   secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () {
    yield sdkInit; yield { type: "result", subtype: "success", is_error, result };
   })()) as unknown as SdkQueryFn,
  }) });
  assert.deepEqual(r.diagnostics, []);
  assert.deepEqual(r.warnings, []);
  assert.equal(r.decisions[0][stage === "code" ? "outcome" : "verdict"], stage === "code" ? "completed" : "approve");
 });
}
for (const mode of ["transient", "fatal", "no-progress"] as const) {
 it("M1 original open batcher diagnostic delivery " + mode, async () => {
  const r = await diagnosticScenario("plan", "codex", {
   error: crossCheckExecutionError("provider_error"),
   post: (_messages, index) => {
    if (mode === "fatal") throw new RequestError("POST", "/messages", 401, "{}");
    if (mode === "no-progress" || index === 0) throw new RequestError("POST", "/messages", 503, "{}");
   },
  });
  if (mode === "transient") assertDiagnostic(r, "plan", "codex", "provider_error");
  else {
   assert.deepEqual(r.messages, []);
   assert.deepEqual(r.warnings, [{ level: "warn", msg: "cross-check execution incomplete", run_id: "check",
    ...exactDiagnostic("plan", "codex", "provider_error"), error_name: "Error", local_abort: false }]);
   assert.equal(r.terminals[0].fence, 14, "failed delivery does not reopen the original batcher");
  }
 });
}
for (const stage of ["plan", "code"] as const) {
 it("M1 stale checker emits no diagnostic " + stage, async () => {
  const r = await diagnosticScenario(stage, "codex", {
   error: new RequestError("POST", "/messages", 409, '{"disposition":"stale_claim"}'),
  });
  assert.deepEqual(r.diagnostics, []); assert.deepEqual(r.warnings, []);
  assert.deepEqual(r.decisions, []); assert.deepEqual(r.terminals, []);
 });
 it("M1 arbitrary Claude transport exception remains unknown " + stage, async () => {
  const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
   secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () {
    yield sdkInit; throw Object.assign(new Error("private excerpt"), { code: "provider_error" });
   })()) as unknown as SdkQueryFn,
  }) });
  assertDiagnostic(r, stage, "claude", "unknown_execution_error");
  assert.equal(JSON.stringify(r).includes("private excerpt"), false);
 });
}

type DiagnosticCode = keyof typeof diagnosticPairs;
type Checker = Pick<CodexCrossCheck, "run">;

async function diagnosticRequestBody(chunks: AsyncIterable<Buffer | string>): Promise<string> {
 let raw = "", bytes = 0;
 for await (const chunk of chunks) {
  bytes += Buffer.byteLength(chunk);
  assert.ok(bytes <= 64 * 1024, "diagnostic fixture request exceeds 64 KiB");
  raw += chunk;
 }
 return raw;
}

it("diagnostic fixture request body enforces the byte limit", async () => {
 const boundary = Buffer.alloc(64 * 1024, "a");
 const chunks = async function* (...values: (Buffer | string)[]) { yield* values; };
 assert.equal(await diagnosticRequestBody(chunks(boundary)), boundary.toString());
 await assert.rejects(diagnosticRequestBody(chunks(boundary, "x")), /diagnostic fixture request exceeds 64 KiB/);
 await assert.rejects(diagnosticRequestBody(chunks("é".repeat(32 * 1024 + 1))), /diagnostic fixture request exceeds 64 KiB/);
});

async function diagnosticScenario(stage: "plan" | "code", harness: "claude" | "codex", options: {
 model?: (client: WorkerClient, log: Logger) => Checker;
 failureAt?: "startup" | "usage" | "probe" | "verdict" | "terminal" | "terminal-selected" | "ambiguous";
 error?: unknown;
 post?: (messages: any[], index: number) => void;
 authenticatedMessages?: boolean;
 modelTimeoutMs?: number;
} = {}) {
 const root = await fs.mkdtemp(path.resolve(import.meta.dirname, "../../.uzi/scratch/diagnostic-"));
 const recorded = recordingLogger();
 const outbox = new Outbox({ root: path.join(root, "outbox"), log: recorded.logger,
  runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 86400000 });
 await outbox.init();
 const journalTerminal = outbox.journalTerminal.bind(outbox);
 outbox.journalTerminal = async (...args) => options.failureAt === "terminal" && args[4].status === "completed"
  ? { journaled: false, reason: "reserve_exhausted" } : journalTerminal(...args);
 const retireTerminal = outbox.retireTerminal.bind(outbox);
 let retirementFailed = false;
 outbox.retireTerminal = async (...args) => {
  if (options.failureAt === "terminal-selected" && !retirementFailed) {
   retirementFailed = true;
   throw crossCheckExecutionError("provider_error");
  }
  return retireTerminal(...args);
 };
 const c = { ...claim(), claim_generation: 7, last_seq: 10 };
 if (harness === "claude") c.secrets = { forge_pat: "", anthropic_oauth_token: "fixture-claude" };
 if (stage === "code") c.cross_check = { ...c.cross_check!, stage: "code", round: 1,
  head_commit: "b".repeat(40), candidate_digest: "c".repeat(64), code_context: { task: "Review" }, guidance_snapshot: "" };
 const messages: any[] = [], decisions: any[] = [], terminals: any[] = [];
 const handlerErrors: unknown[] = [];
 let messageClient: WorkerClient | undefined;
 const server = options.authenticatedMessages ? http.createServer(async (req, res) => {
  try {
   const body = JSON.parse(await diagnosticRequestBody(req));
   assert.equal(req.method, "POST");
   assert.equal(req.url, "/api/worker/runs/check/messages");
   assert.equal(req.headers.authorization, "Bearer join-fixture");
   assert.equal(body.claim_generation, 7);
   messages.push(...body.messages);
  } catch (error) {
   handlerErrors.push(error);
  } finally {
   res.writeHead(204).end();
  }
 }) : undefined;
 let running = 0, posts = 0;
 const fail = () => { throw options.error ?? crossCheckExecutionError("provider_error"); };
 const client = {
  reportState: async (_id: string, body: any) => {
   if (body.status === "running") {
    if (++running === 1 && options.failureAt === "startup") fail();
    if (running === 2 && options.failureAt === "probe") fail();
    return { applied: true };
   }
   terminals.push({ ...body, fence: (await outbox.readTerminalJournal(c.run_id, 7))?.messagesThroughSeq ?? body.messages_through_seq });
   if (body.status === "completed" && options.failureAt === "terminal") fail();
   return { applied: true };
  },
  getInputs: async () => ({ inputs: [] }),
  postMessages: async (id: string, batch: any[], generation?: number, signal?: AbortSignal) => {
   options.post?.(batch, posts++);
   if (options.failureAt === "usage") throw new RequestError("POST", "/messages", 503, "{}");
   if (messageClient) await messageClient.postMessages(id, batch, generation, signal);
   else messages.push(...batch);
  },
  hasFeature: (name: string) => name === "terminal_fence",
  releaseCodex: async () => ({ auth_mode: "api_key", access_token: "released-token" }),
  getCodeSnapshotCleanup: async () => ({ row_present: false }),
  reportCrossCheckVerdict: async (_id: string, _g: number, body: any) => {
   decisions.push(body);
   if (body.verdict !== "failed" && ["verdict", "ambiguous"].includes(options.failureAt ?? "")) fail();
   if (body.verdict === "failed" && options.failureAt === "ambiguous")
    throw new RequestError("POST", "/cross-check-verdict", 409, '{"reason":"cross_check_refused"}');
  },
  reportCodeCrossCheckVerdict: async (_id: string, _g: number, body: any) => {
   decisions.push(body);
   if (body.outcome !== "failed" && ["verdict", "ambiguous"].includes(options.failureAt ?? "")) fail();
   if (body.outcome === "failed" && options.failureAt === "ambiguous")
    throw new RequestError("POST", "/code-cross-check-verdict", 409, '{"reason":"cross_check_refused"}');
  },
 } as unknown as WorkerClient;
 const git = { ensureClone: async () => "/bare", existingBarePathFor: async () => "/bare",
  runnerCloneAtCommit: async () => "/checkout", removeRunnerClone: async () => {},
  readBare: async () => ({ text: "", bytes: Buffer.alloc(0), truncated: false }),
 } as unknown as GitCache;
 const instances = new Set<MessageBatcher>();
 const closes: MessageBatcher[] = [];
 const emit = MessageBatcher.prototype.emit;
 const close = MessageBatcher.prototype.close;
 const emitSpy = mock.method(MessageBatcher.prototype, "emit", function(this: MessageBatcher, ...args: Parameters<typeof emit>) {
  instances.add(this); return emit.apply(this, args);
 });
 const closeSpy = mock.method(MessageBatcher.prototype, "close", function(this: MessageBatcher) {
  closes.push(this); return close.call(this);
 });
 const rearm = new Map<string, () => void>();
 const model: Checker = options.model?.(client, recorded.logger) ?? { run: async (_c, _co, _h, _s, usage, confirm, activity) => {
  activity?.modelStarted(); confirm?.();
  await usage({ event: "init" });
  if (!options.failureAt) throw options.error;
  await usage({ event: "result", is_error: false });
  return stage === "code" ? '{"findings":[]}' : verdict;
 } };
 try {
  if (server) {
   await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
   });
   const address = server.address() as { port: number };
   messageClient = new WorkerClient("http://127.0.0.1:" + address.port, "join-fixture", "test", recorded.logger);
   messageClient.hasFeature = (name) => name === "claim_generation_fence";
  }
  await new CrossCheckRunner(client, git, recorded.logger, { homeRoot: root, outbox, rearm,
   pollMs: 1000, batchMs: 60_000, modelTimeoutMs: options.modelTimeoutMs ?? 5000,
   ...(harness === "codex" ? { model } : { claudeModel: model }),
  }).execute(c);
  if (handlerErrors.length) throw new AggregateError(handlerErrors, "authenticated message handler assertions failed");
  assert.equal(instances.size, options.failureAt === "startup" ? 0 : 1, "only the original batcher emitted");
  assert.deepEqual(closes, [...instances], "the original batcher closed exactly once");
  assert.equal(rearm.size, 0);
  return { messages, decisions, terminals, logs: recorded.lines,
   diagnostics: messages.filter(m => m.payload.event === "cross_check_diagnostic").map(m => m.payload),
   warnings: recorded.lines.filter((line: any) => line.event === "cross_check_diagnostic") };
 } finally {
  emitSpy.mock.restore(); closeSpy.mock.restore();
  try {
   if (server?.listening) {
    server.closeAllConnections();
    await new Promise<void>((resolve, reject) => server.close((error) => error ? reject(error) : resolve()));
   }
  } finally { await fs.rm(root, { recursive: true, force: true }); }
 }
}

function exactDiagnostic(stage: "plan" | "code", harness: "claude" | "codex", code: DiagnosticCode, providerClass?: string) {
 return { event: "cross_check_diagnostic", stage, harness, reason_class: "model_error", code,
  ...(providerClass === undefined ? {} : { provider_class: providerClass }), text: diagnosticPairs[code] };
}
function assertDiagnostic(r: Awaited<ReturnType<typeof diagnosticScenario>>, stage: "plan" | "code",
 harness: "claude" | "codex", code: DiagnosticCode, open = true,
 identity: Record<string, unknown> = { error_name: "Error", local_abort: false }, providerClass?: string) {
 const payload = exactDiagnostic(stage, harness, code, providerClass);
 assert.deepEqual(r.diagnostics, open ? [payload] : []);
 assert.deepEqual(r.warnings, [{ level: "warn", msg: "cross-check execution incomplete", run_id: "check", ...payload, ...identity }]);
 if (open) {
  const diagnostic = r.messages.find(m => m.payload.event === "cross_check_diagnostic")!;
  assert.equal(diagnostic.kind, "status");
  assert.equal(diagnostic.agent, "cross-checker");
  assert.equal(r.decisions.at(-1).reason_class, "model_error");
 }
 if (r.messages.length) assert.ok(r.terminals.every(t => t.fence === r.messages.at(-1).seq), "fence includes actual payload");
}

for (const stage of ["plan", "code"] as const) for (const harness of ["claude", "codex"] as const) {
 for (const code of Object.keys(diagnosticPairs) as DiagnosticCode[]) {
  it("GAP_AUTH_PATH authenticated diagnostic " + stage + " " + harness + " " + code, async () => {
   const r = await diagnosticScenario(stage, harness, { authenticatedMessages: true, error: crossCheckExecutionError(code) });
   assertDiagnostic(r, stage, harness, code);
   assert.deepEqual(r.messages.map(m => m.seq), [11, 12, 13, 14]);
   assert.ok(r.terminals.length > 0, "runner reports a terminal fence");
  });
  it("M1 exact trusted pair " + stage + " " + harness + " " + code, async () => {
   const r = await diagnosticScenario(stage, harness, { error: crossCheckExecutionError(code) });
   assertDiagnostic(r, stage, harness, code);
  });
 }
 for (const failureAt of ["usage", "probe", "verdict", "terminal", "terminal-selected", "ambiguous"] as const) {
  it("M1 closed batcher " + stage + " " + harness + " " + failureAt, async () => {
   const r = await diagnosticScenario(stage, harness, { failureAt });
   if (failureAt !== "terminal" && failureAt !== "terminal-selected") assert.equal(r.decisions.at(-1).reason_class, "model_error");
   // The usage failure surfaces as the runner's own "usage frames were not delivered" Error, not the 503.
   assertDiagnostic(r, stage, harness, "unknown_execution_error", false, { error_name: "Error", local_abort: false });
   assert.deepEqual(r.messages.map(m => m.seq), failureAt === "usage" ? [] : [11, 12, 13, 14]);
   assert.ok(r.terminals.every(t => t.fence === 14));
   if (failureAt === "terminal" || failureAt === "terminal-selected") {
    assert.equal(r.decisions.length, 1, "delivered verdict is never overwritten");
    assert.equal(r.decisions[0][stage === "code" ? "outcome" : "verdict"], stage === "code" ? "completed" : "approve");
   }
   if (failureAt === "ambiguous") assert.equal(r.decisions.length, 2);
   assert.deepEqual(r.terminals.map(t => t.status),
    failureAt === "terminal-selected" ? ["completed", "completed"] : failureAt === "terminal" ? ["completed", "failed"] : ["failed"]);
   if (failureAt === "terminal-selected") {
    assert.deepEqual(r.terminals[0], r.terminals[1], "the existing terminal winner keeps its body and fence");
   }
  });
 }
}

for (const stage of ["plan", "code"] as const) {
 for (const error of ["rate_limit", "overloaded"]) {
  it("#4988 Claude provider class " + error + " " + stage, async () => {
   const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
    secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () {
     yield sdkInit; yield { type: "assistant", parent_tool_use_id: null, error };
    })()) as unknown as SdkQueryFn,
   }) });
   assertDiagnostic(r, stage, "claude", "provider_error", true, undefined, error);
   assert.equal(r.diagnostics[0].provider_class, error);
  });
 }
 // Unpinned assistant error strings are never classified and never echoed.
 const unpinned = [["glpat-", "C".repeat(20)].join(""), "https://example.test/private?x=1", "rate_limit\u001b[31m\n\u0000"];
 for (const [i, error] of unpinned.entries()) {
  it("#4988 Claude unpinned assistant error " + stage + " " + i, async () => {
   const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
    secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () {
     yield sdkInit; yield { type: "assistant", parent_tool_use_id: null, error };
    })()) as unknown as SdkQueryFn,
   }) });
   assertDiagnostic(r, stage, "claude", "unknown_execution_error");
   assert.equal("provider_class" in r.diagnostics[0], false);
   const serialized = JSON.stringify([r.messages, r.warnings]);
   assert.equal(serialized.includes(error), false);
   assert.equal(serialized.includes(JSON.stringify(error).slice(1, -1)), false);
  });
 }
}

it("M1 unknown throws cannot brand themselves or leak arbitrary data", async () => {
 const data = ["glpat-", "A".repeat(20), " excerpt https://example.test/private /secret/path\n\t\u001b"].join("");
 const known = crossCheckExecutionError("provider_error");
 const values: unknown[] = [undefined, null, 42, data, new Error(data),
  Object.assign(new Error(data), { name: data, code: "provider_error", reason_class: "model_error", cause: known }),
  Object.create(Object.getPrototypeOf(known)), { constructor: { name: "CrossCheckExecutionError" }, code: "provider_error" },
  Object.defineProperty({}, "code", { get() { throw new Error("must not inspect"); } }),
  Object.create(Error.prototype),
  Object.assign(new Error("x"), { provider_class: "rate_limit", code: "provider_error" }),
  { provider_class: "rate_limit", code: "provider_error" }];
 // Identity is the fixed literal for the exact prototype only: Errors are "Error", everything else "other".
 const expectedName = (value: unknown) => typeof value === "object" && value !== null
  && Object.getPrototypeOf(value) === Error.prototype ? "Error" : "other";
 for (const stage of ["plan", "code"] as const) for (const harness of ["claude", "codex"] as const) for (const value of values) {
  assert.deepEqual(crossCheckDiagnostic(value, stage, harness), exactDiagnostic(stage, harness, "unknown_execution_error"));
  const r = await diagnosticScenario(stage, harness, { error: value });
  assertDiagnostic(r, stage, harness, "unknown_execution_error", true, { error_name: expectedName(value), local_abort: false });
  const serialized = JSON.stringify(r);
  assert.equal(serialized.includes(data), false);
  assert.equal(serialized.includes("error_code"), false, "a spoofed code never reaches the identity");
 }
 Object.assign(known, { message: data, name: data, stack: data, cause: data, code: "transport_ended" });
 assert.deepEqual(crossCheckDiagnostic(known, "plan", "codex"), exactDiagnostic("plan", "codex", "provider_error"));
 assert.ok(Object.isFrozen(crossCheckDiagnostic(known, "plan", "codex")));
});

// ---- Issue #4897: classification and safe error identity ----
const sentinel4897 = "SENTINEL-issue-4897-provider-text";
const confinementBody = '{"detail":"JSON confinement ' + sentinel4897 + '"}';

for (const stage of ["plan", "code"] as const) {
 it("startup state-report failure stays checker_unavailable even when its text mentions JSON " + stage, async () => {
  const r = await diagnosticScenario(stage, "codex", { failureAt: "startup", error: new Error("unexpected JSON from server " + sentinel4897) });
  assert.equal(r.decisions.at(-1).reason_class, "checker_unavailable");
  assert.equal(r.logs.some((l: any) => l.msg === "cross-check verdict malformed" || l.msg === "cross-check execution incomplete"), false);
  assert.equal(JSON.stringify(r).includes(sentinel4897), false);
 });
 for (const failureAt of ["probe", "verdict"] as const) {
  for (const kind of ["request", "plain"] as const) {
   it("post-parse " + failureAt + " failure is a model error " + stage + " " + kind, async () => {
    const error = kind === "request" ? new RequestError("POST", "/x", 502, confinementBody)
     : new Error("probe failed: confinement " + sentinel4897);
    const r = await diagnosticScenario(stage, "codex", { failureAt, error });
    assert.equal(r.decisions.at(-1).reason_class, "model_error");
    assert.deepEqual(r.diagnostics, []);
    assertDiagnostic(r, stage, "codex", "unknown_execution_error", false, kind === "request"
     ? { error_name: "RequestError", local_abort: false, http_status: 502 } : { error_name: "Error", local_abort: false });
    assert.equal(r.logs.some((l: any) => l.msg === "cross-check confinement refused" || l.msg === "cross-check verdict malformed"), false);
    assert.equal(JSON.stringify(r).includes(sentinel4897), false);
   });
  }
 }
}

async function runnerThrows(stage: "plan" | "code", run: () => unknown) {
 const root = await fs.mkdtemp(path.join(path.resolve(import.meta.dirname, "../../.uzi/scratch"), "identity-"));
 const recorded = recordingLogger();
 const messages: any[] = [], decisions: any[] = [];
 const c = { ...claim(), claim_generation: 7 };
 if (stage === "code") c.cross_check = { ...c.cross_check!, stage: "code", round: 1, head_commit: "b".repeat(40),
  candidate_digest: "c".repeat(64), code_context: { task: "Inspect committed code" }, guidance_snapshot: "" };
 const client = {
  reportState: async () => ({ applied: true }),
  getInputs: async () => ({ inputs: [] }),
  postMessages: async (_id: string, batch: unknown[]) => { messages.push(...batch); },
  reportCrossCheckVerdict: async (_i: string, _g: number, body: unknown) => { decisions.push(body); },
  reportCodeCrossCheckVerdict: async (_i: string, _g: number, body: unknown) => { decisions.push(body); },
  getCodeSnapshotCleanup: async () => ({ row_present: false }),
 } as unknown as WorkerClient;
 const git = { ensureClone: async () => "/bare", existingBarePathFor: async () => "/bare",
  runnerCloneAtCommit: async () => "/checkout", readBare: async () => ({ text: "patch", truncated: false }),
  removeRunnerClone: async () => {} } as unknown as GitCache;
 try {
  await new CrossCheckRunner(client, git, recorded.logger, { homeRoot: root, pollMs: 1, modelTimeoutMs: 1000,
   model: { run: async (_c, _co, _h, _s, _u, cleanup) => { cleanup?.(); return await (run() as Promise<string>); } },
  }).execute(c);
 } finally { await fs.rm(root, { recursive: true, force: true }); }
 const warnings = recorded.lines.filter((l: any) => l.level === "warn") as any[];
 const diagnostics = messages.map((m) => m.payload).filter((p) => p.event === "cross_check_diagnostic");
 return { warnings, diagnostics, decisions, serialized: JSON.stringify({ logs: recorded.lines, messages, decisions }) };
}

for (const stage of ["plan", "code"] as const) {
 it("confinement-wording controls " + stage, async () => {
  if (stage === "plan") {
   // Short enough that V8 quotes the whole reply in the SyntaxError message (it truncates longer
   // input), so the confinement wording reaches the message and only the parse-window guard keeps
   // this a malformed verdict.
   const a = await runnerThrows(stage, async () => "confinement");
   assert.equal(a.decisions[0].reason_class, "malformed");
   assert.equal(a.warnings[0].subreason, "unclassified_error");
   assert.equal(a.warnings[0].error_name, "SyntaxError");
  }
  const b = await runnerThrows(stage, async () => { throw new Error("cross-check cleanup unconfirmed"); });
  assert.equal(b.decisions[0].reason_class, "confinement_failed");
  const c = await runnerThrows(stage, async () => { throw new Error("upstream confinement note " + sentinel4897); });
  assert.equal(c.decisions[0].reason_class, "confinement_failed");
  assert.equal(c.serialized.includes(sentinel4897), false);
 });

 for (const [name, make, expected, absent] of [
  ["error code from cause", () => Object.assign(new TypeError("x " + sentinel4897), { cause: { code: "ECONNRESET" } }),
   { error_name: "TypeError", local_abort: false, error_code: "ECONNRESET" }, sentinel4897],
  ["sentinel-named RequestError subclass", () => new (class SentinelRequestFailure extends RequestError {})("GET", "/x", 500, sentinel4897),
   { error_name: "other", local_abort: false }, "SentinelRequestFailure"],
  ["out-of-range status", () => new RequestError("GET", "/x", 999, sentinel4897),
   { error_name: "RequestError", local_abort: false }, "999"],
  ["sentinel code", () => Object.assign(new Error("x"), { code: sentinel4897 }),
   { error_name: "Error", local_abort: false }, sentinel4897],
 ] as const) {
  it("runner identity " + stage + " " + name, async () => {
   const r = await runnerThrows(stage, async () => { throw make(); });
   assert.equal(r.decisions[0].reason_class, "model_error");
   assert.deepEqual(r.diagnostics, [exactDiagnostic(stage, "codex", "unknown_execution_error")]);
   assert.deepEqual(r.warnings, [{ level: "warn", msg: "cross-check execution incomplete", run_id: "check",
    ...exactDiagnostic(stage, "codex", "unknown_execution_error"), ...expected }]);
   assert.equal(r.serialized.includes(absent), false);
  });
 }
}

it("tampered CrossCheckMalformedError details are dropped from the plan warning", async () => {
 const r = await runnerThrows("plan", async () => {
  const error = new CrossCheckMalformedError("x " + sentinel4897, "invalid_json");
  Object.assign(error, { subreason: sentinel4897, finalTextShape: { final_text_bytes: sentinel4897, final_text_empty: false, final_text_starts_with_code_fence: false } });
  throw error;
 });
 assert.equal(r.decisions[0].reason_class, "malformed");
 assert.deepEqual(r.diagnostics, []);
 assert.deepEqual(r.warnings, [{ level: "warn", msg: "cross-check verdict malformed", run_id: "check", stage: "plan",
  subreason: "unknown", error_name: "CrossCheckMalformedError", local_abort: false }]);
 assert.equal(r.serialized.includes(sentinel4897), false);
});

const sdkInit = { type: "system", subtype: "init", session_id: "s", model: "sonnet",
 tools: ["Read", "Grep", "Glob"], mcp_servers: [], plugins: [], agents: [], skills: [] };
const sdkRead = { type: "assistant", parent_tool_use_id: null, message: { content: [
 { type: "tool_use", id: "read", name: "Read", input: { file_path: "anchor.ts" } }] } };
const sdkReadDone = { type: "user", message: { content: [{ type: "tool_result", tool_use_id: "read", content: "excerpt" }] } };

for (const stage of ["plan", "code"] as const) {
 for (const [name, frames, code] of [
  ["provider after Read", [sdkInit, sdkRead, sdkReadDone, { type: "assistant", parent_tool_use_id: null, error: "rate_limit" }], "provider_error"],
  ["provider after Search", [sdkInit, { ...sdkRead, message: { content: [{ type: "tool_use", id: "read", name: "Grep", input: { path: ".", pattern: "anchor" } }] } }, sdkReadDone,
   { type: "assistant", parent_tool_use_id: null, error: "rate_limit" }], "provider_error"],
  ["clean exhaustion", [sdkInit], "transport_ended"],
  ["checker result", [sdkInit, { type: "result", subtype: "error_max_turns", is_error: true }], "checker_error_result"],
  ["unsupported result", [sdkInit, { type: "result", subtype: "future", is_error: true }], "unknown_execution_error"],
  ["inconsistent result", [sdkInit, { type: "result", subtype: "success", is_error: true }], "unknown_execution_error"],
  ["unsupported assistant", [sdkInit, { type: "assistant", error: { code: "rate_limit" } }], "unknown_execution_error"],
 ] as const) it("M1 composed Claude " + stage + " " + name, async () => {
  const r = await diagnosticScenario(stage, "claude", { model: (_client, log) => new ClaudeCrossCheck(log, {
   secretPaths: ["/run/secrets/"], queryFn: (() => (async function* () { yield* frames; })()) as unknown as SdkQueryFn,
  }) });
  assertDiagnostic(r, stage, "claude", code, true, undefined, code === "provider_error" ? "rate_limit" : undefined);
  assert.ok(r.messages.some(m => m.payload.event === "result"), "result accounting survives failure");
  if (name === "provider after Read" || name === "provider after Search") assert.ok(r.messages.some(m => m.payload.event === "check_activity" && m.payload.outcome === "ok"));
 });

 // The Codex plan and code checkers refuse request 201 with a reply (budget201 then completes); only a further request
 // (budget202) or the end of the grace window (budgetGrace) fails it. The runner deadline keeps its precedence.
 for (const mode of (["provider", "provider-search", "failed", "no-verdict", "active", "exhausted", "foreign", "future", "preauth", "interrupted", "absent-status", "future-status", "budget200", "budget201", "budget202", "budgetGrace", "budgetRunnerDeadline"] as const)) {
  it("M1 composed Codex " + stage + " " + mode, async () => {
   const GRACE_MS = 654_321;
   const events: string[] = [];
   let replies = 0;
   const providerError = (emit: Emit, params: Record<string, unknown> = {}) => emit({ method: "error", params: {
    threadId: "thread", turnId: "turn", willRetry: false, error: { message: ["glpat-", "B".repeat(20), " excerpt https://example.test/private /private/path\\n"].join(""), codexErrorInfo: "serverOverloaded" }, ...params } });
   let count = 0;
   let r: ReturnType<typeof rig>;
   const send = (emit: Emit) => {
    if (mode === "exhausted") { r.end(); return; }
    if (mode === "foreign" || mode === "future") { providerError(emit, mode === "foreign" ? { threadId: "foreign" } : { willRetry: "future" }); return; }
    if (mode === "preauth") return;
    if (mode === "no-verdict" || mode === "failed" || mode === "interrupted" || mode === "active" || mode === "absent-status" || mode === "future-status") {
     if (mode === "active") emit({ method: "item/started", params: { threadId: "thread", turnId: "turn",
      item: { id: "unfinished", type: "agentMessage", phase: "final_answer" } } });
     emit({ method: "turn/completed", params: { threadId: "thread", turn: { id: "turn",
      status: mode === "failed" ? "failed" : mode === "interrupted" ? "interrupted" : mode === "absent-status" ? undefined : mode === "future-status" ? "future" : "completed" } } }); return;
    }
    emit({ id: ++count, method: "item/tool/call", params: { threadId: "thread", turnId: "turn",
     callId: "read-" + count, tool: mode === "provider-search" ? "Search" : "Read",
     arguments: mode === "provider-search" ? { path: ".", query: "anchor" } : { path: "anchor.ts" } } });
   };
   const budgetMode = mode.startsWith("budget");
   const limit = mode.startsWith("budget") && mode !== "budget200" ? 201 : 200;
   const graceMs = mode === "budgetGrace" ? 23 : GRACE_MS;
   const deps: Partial<CrossCheckModelDeps> = mode === "budgetGrace" || mode === "budgetRunnerDeadline" ? {
    toolBudgetGraceMs: graceMs,
    // Real timers; only the grace timer is told apart (by its delay) and logged when it fires.
    setTimer: (fn, ms) => setTimeout(() => { if (ms === graceMs) events.push("grace-fired"); fn(); }, ms),
   } as Partial<CrossCheckModelDeps> : {};
   r = rig({ notes: send, events, deps,
    beforeResponse: (frame, emit) => { if (mode === "preauth" && frame.method === "account/login/start") providerError(emit); },
    onToolReply: (frame, emit) => {
     replies++;
     const refusal = budgetMode && replies === 201;
     if (refusal) {
      assert.equal(frame.result.success, false, "reply 201 is the refusal");
      assert.match(frame.result.contentItems[0].text, /refused and not executed/);
      events.push("reply201");
      if (mode === "budget201") r.terminal(emit, stage === "code" ? '{"findings":[]}' : verdict);
      else if (mode === "budget202") send(emit);
      return;
     }
     assert.equal(frame.result.success, true);
     if (mode === "provider" || mode === "provider-search") providerError(emit);
     else if (count < limit) send(emit);
     else r.terminal(emit, stage === "code" ? '{"findings":[]}' : verdict);
    },
   });
   // The refused request 201 registered no activity: only the 200 successful Reads are counted, nothing pending or untracked.
   const assertBudgetSummary = (): void => {
    const summaries = result.messages.filter(m => m.payload.event === "check_activity_summary");
    assert.equal(summaries.length, 1);
    const s = summaries[0]!.payload as { reads: Record<string, number>; searches: Record<string, number>; unsettled: number; untracked: number; dropped: number; complete: boolean };
    assert.equal(s.dropped, 0, "no activity event was dropped");
    if (mode === "budget200" || mode === "budget201") assert.equal(s.complete, true, "the activity capture is complete");
    assert.deepEqual(s.reads, { ok: 200, denied: 0, oversize: 0, limit: 0, error: 0 });
    assert.deepEqual(s.searches, { ok: 0, denied: 0, oversize: 0, limit: 0, error: 0 });
    assert.equal(s.unsettled, 0);
    assert.equal(s.untracked, 0);
   };
   const result = await diagnosticScenario(stage, "codex", { modelTimeoutMs: mode === "budgetRunnerDeadline" ? 2000 : undefined,
    model: (client, log) => {
     const inner = new CodexCrossCheck(client, log, r.deps);
     return { run: (c, co, h, signal, ...rest) => {
      signal.addEventListener("abort", () => events.push("runner-abort"), { once: true });
      return inner.run(c, co, h, signal, ...rest);
     } };
    } });
   if (stage === "code" && mode.startsWith("budget") && mode !== "budget200") assert.ok(events.includes("reply201"), "reply 201 was the refusal");
   if (mode === "budget200" || mode === "budget201") {
    assert.deepEqual(result.diagnostics, []); assert.deepEqual(result.warnings, []);
    assert.equal(result.decisions[0][stage === "code" ? "outcome" : "verdict"], stage === "code" ? "completed" : "approve");
    if (budgetMode) assertBudgetSummary();
   } else if (mode === "budgetRunnerDeadline") {
    assert.equal(result.decisions[0].reason_class, "model_timeout");
    assert.deepEqual(result.diagnostics, []);
    const grace = events.indexOf("grace-fired");
    assert.equal(grace, -1, "the grace timer never fires before the runner deadline wins");
    assert.deepEqual(events.slice(0, 3), ["reply201", "runner-abort", "dispose:provider"]);
   } else {
    const code = mode === "provider" || mode === "provider-search" ? "provider_error" : mode === "failed" ? "checker_error_result"
     : mode === "no-verdict" || mode === "active" ? "no_complete_verdict" : mode === "exhausted" ? "transport_ended"
     : mode.startsWith("budget") ? "tool_budget_exceeded" : "unknown_execution_error";
    assertDiagnostic(result, stage, "codex", code);
    if (budgetMode) {
     assert.ok(result.messages.some(m => m.payload.event === "result"), "result accounting survives the budget failure");
     assertBudgetSummary();
    }
    if (mode === "budgetGrace") assert.deepEqual(events.slice(0, 3), ["reply201", "grace-fired", "dispose:provider"]);
    for (const d of result.diagnostics) assert.equal("provider_class" in d, false, "Codex diagnostics never carry provider_class");
    for (const w of result.warnings as object[]) assert.equal("provider_class" in w, false);
   }
   assert.deepEqual(r.disposed, ["provider", "fileop"]);
   assert.equal(JSON.stringify(result).includes("B".repeat(20)), false, "provider data never enters logs or diagnostics");
   if (mode === "provider" || mode === "provider-search") assert.ok(result.messages.some(m => m.payload.event === "check_activity" && m.payload.outcome === "ok"));
   if (mode.startsWith("budget")) assert.equal(count, mode === "budget200" ? 200 : mode === "budget202" ? 202 : 201);
  });
 }
}

// ---- Issue #4519: plan-stage repository-instructions wiring over a fake git ----
import { planClaim, runPlanCheck } from "./plan-instructions-harness.js";

function routedGit(counts: { lsTree: string[]; catFile: number; other: number }) {
 return { ensureClone: async () => "/bare", existingBarePathFor: async () => "/bare",
  runnerCloneAtCommit: async () => "/checkout", removeRunnerClone: async () => {},
  readBare: async (_bare: string, args: string[]) => {
   const i = args.indexOf("ls-tree");
   if (i >= 0) {
    counts.lsTree.push(args[i + 3]!);
    return { text: `100644 blob ${"1".repeat(40)}      12\tCLAUDE.md\0`, truncated: false };
   }
   if (args.includes("cat-file")) { counts.catFile++; return { text: "ROUTED-RULES\n", truncated: false }; }
   counts.other++;
   return { text: "committed patch", truncated: false };
  } };
}

it("plan runner reads CLAUDE.md at the base commit through readBare and renders it", async () => {
 const counts = { lsTree: [] as string[], catFile: 0, other: 0 };
 const base = "d".repeat(40);
 const r = await runPlanCheck(planClaim({ cloneUrl: "x", base, claudemd: true, flag: true }), routedGit(counts));
 assert.deepEqual(counts.lsTree, [base]);
 assert.equal(counts.catFile, 1);
 assert.equal(r.modelCalls, 1);
 assert.ok(r.prompts[0]!.includes("ROUTED-RULES"));
 assert.deepEqual(r.rowTexts, ["plan cross-check repository instructions read: supplied"]);
});

it("plan runner with consent off performs no instruction read and posts no row", async () => {
 for (const [claudemd, flag] of [[false, true], [true, false], [true, undefined]] as const) {
  const counts = { lsTree: [] as string[], catFile: 0, other: 0 };
  const r = await runPlanCheck(planClaim({ cloneUrl: "x", base: "d".repeat(40), claudemd, flag }), routedGit(counts));
  assert.deepEqual(counts.lsTree, []);
  assert.equal(counts.catFile, 0);
  assert.equal(r.modelCalls, 1);
  assert.deepEqual(r.rowTexts, []);
 }
});

it("plan runner fails an invalid claim when the server sends repo_instructions_evidence", async () => {
 const counts = { lsTree: [] as string[], catFile: 0, other: 0 };
 const r = await runPlanCheck(planClaim({ cloneUrl: "x", base: "d".repeat(40), claudemd: true, flag: true,
  extra: { repo_instructions_evidence: { status: "supplied", text: "FORGED" } } }), routedGit(counts));
 assert.equal(r.modelCalls, 0);
 assert.equal(r.decisions[0].verdict, "failed");
 assert.deepEqual(counts.lsTree, []);
});

it("code runner never attaches instructions evidence and posts no instructions row", async () => {
 const counts = { lsTree: [] as string[], catFile: 0, other: 0 };
 const c = planClaim({ cloneUrl: "x", base: "d".repeat(40), claudemd: true });
 c.cross_check = { ...c.cross_check!, stage: "code", round: 1, head_commit: "b".repeat(40),
  candidate_digest: "c".repeat(64), code_context: { task: "Inspect" }, guidance_snapshot: "" } as never;
 delete (c.cross_check as Record<string, unknown>).planning_diff;
 const r = await runPlanCheck(c, routedGit(counts), {}, () => { throw new Error("stop after recording"); });
 assert.equal(r.modelCalls, 1);
 assert.deepEqual(r.evidenceSeen, [undefined]);
 assert.deepEqual(r.rowTexts, []);
 assert.deepEqual(counts.lsTree, []);
});

// ---- Issue #4842: running-usage checkpoints ride the batcher as optional frames ----

const CHECKPOINT_EVENT = "codex_usage_checkpoint";
const checkpointFrame = { event: CHECKPOINT_EVENT, subtype: "cross_check", modelUsage: { m: { inputTokens: 10, outputTokens: 3 } } };
const isCheckpoint = (m: any): boolean => m.payload.event === CHECKPOINT_EVENT;
const hasCheckpoint = (msgs: any[]): boolean => msgs.some(isCheckpoint);
const waitFor = async (predicate: () => boolean, what: string, ms = 3000): Promise<void> => {
 const until = Date.now() + ms;
 while (!predicate()) {
  if (Date.now() > until) throw new Error("timed out waiting for " + what);
  await sleepMs(2);
 }
};
/** Records every optional emit() the runner makes, without changing what emit() does. */
function spyOptionalEmits() {
 const seen: number[] = [];
 const original = MessageBatcher.prototype.emit;
 const spy = mock.method(MessageBatcher.prototype, "emit", function (this: MessageBatcher, msg: Parameters<MessageBatcher["emit"]>[0]) {
  if (msg.optional === true) seen.push(1);
  return original.call(this, msg);
 });
 return { seen, restore: () => spy.mock.restore() };
}

it("checkpoint: an idle checkpoint is persisted ahead of the result and the verdict stands", async () => {
 const r = await scenario({ checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  await usage(checkpointFrame);
  await waitFor(() => landed.some(isCheckpoint), "checkpoint delivery");
  await usage(resultFrame);
  return verdict;
 } });
 assert.deepEqual(r.events, ["check_activity_start", "init", CHECKPOINT_EVENT, "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assertClosedThenFenced(r, "completed");
});

it("checkpoint: an outage that starts on an idle checkpoint and outlasts the trip window does not trip the channel", async () => {
 const TRIP_MS = 40;
 let outage = false;
 const rejections: number[] = [];
 let recoveredAt = 0;
 const r = await scenario({ noOutbox: true, transientTripMs: TRIP_MS, post: (msgs) => {
  if (outage && hasCheckpoint(msgs)) {
   rejections.push(Date.now());
   throw new RequestError("POST", "/messages", 503, "{}");
  }
 }, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  outage = true;
  await usage(checkpointFrame);
  // Hold the outage until the breaker threshold was genuinely exercised: at least two rejected
  // optional-only POSTs spanning more than the injected trip window, with no required frame behind them.
  await waitFor(() => rejections.length >= 2 && Date.now() - rejections[0]! > TRIP_MS * 2, "outage past the trip window");
  assert.equal(landed.some(isCheckpoint), false, "still held");
  outage = false;
  await waitFor(() => landed.some(isCheckpoint), "recovered checkpoint delivery");
  recoveredAt = Date.now();
  await usage(resultFrame);
  return verdict;
 } });
 assert.ok(rejections.length >= 2, "at least two optional-only POSTs were rejected");
 assert.ok(recoveredAt - rejections[0]! > TRIP_MS, "the first rejection to recovery spans more than transientTripMs");
 assert.deepEqual(r.events, ["check_activity_start", "init", CHECKPOINT_EVENT, "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.deepEqual(r.landed.map((m) => m.seq), r.landed.map((_m, i) => i + 1), "stream is contiguous");
});

it("checkpoint: a first checkpoint offered while the init POST is still in flight is emitted once the init is acknowledged, before the result", async () => {
 let release!: () => void;
 const gate = new Promise<void>((resolve) => { release = resolve; });
 const r = await scenario({ checkpointRetryMs: 10, post: async (msgs) => {
  if (msgs.some((m) => m.payload.event === "init")) await gate;
 }, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await sleepMs(30); // the init POST is held: the checkpoint is not yet eligible
  await usage(checkpointFrame);
  await sleepMs(40);
  assert.equal(landed.some(isCheckpoint), false, "not emitted while the init is unacknowledged");
  release();
  // No further offer: the runner retries the pending checkpoint by itself.
  await waitFor(() => landed.some(isCheckpoint), "pending checkpoint emission");
  await usage(resultFrame);
  return verdict;
 } });
 assert.deepEqual(r.events, ["check_activity_start", "init", CHECKPOINT_EVENT, "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
});

it("checkpoint: a pending checkpoint is discarded, never emitted, once the final result was emitted", async () => {
 const emits = spyOptionalEmits();
 let release!: () => void;
 const gate = new Promise<void>((resolve) => { release = resolve; });
 try {
  const r = await scenario({ checkpointRetryMs: 10, post: async (msgs) => {
   if (msgs.some((m) => m.payload.event === "init")) await gate;
  }, checker: async ({ usage, landed }) => {
   await usage(initFrame);
   await sleepMs(30);
   await usage(checkpointFrame); // pending behind the unacknowledged init
   await usage(resultFrame); // the final result supersedes it
   release();
   await waitFor(() => landed.some((m) => m.payload.event === "result"), "result delivery");
   await sleepMs(60); // several retry intervals: a stale pending checkpoint would fire here
   return verdict;
  } });
  assert.equal(emits.seen.length, 0, "no optional frame was ever emitted");
  assert.equal(r.landed.some(isCheckpoint), false);
  assert.deepEqual(r.events, ["check_activity_start", "init", "result", "check_activity_summary"]);
 } finally { release(); emits.restore(); }
});

it("checkpoint: no offer once the batcher has ever spilled, even after the spill is cleared", async () => {
 const emits = spyOptionalEmits();
 const spy = mock.method(MessageBatcher.prototype, "hasEverSpilled", () => true);
 try {
  const r = await scenario({ checkpointRetryMs: 10, checker: async ({ usage, landed }) => {
   await usage(initFrame);
   await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
   await usage(checkpointFrame); // isSpilled() is false (rearmed) but the sticky flag is set
   await sleepMs(40);
   await usage(resultFrame);
   return verdict;
  } });
  assert.equal(emits.seen.length, 0);
  assert.equal(r.landed.some(isCheckpoint), false);
 } finally { spy.mock.restore(); emits.restore(); }
});

it("checkpoint: a fatal answer to a held checkpoint POST, with the result queued behind it, is retried in order and nothing trips", async () => {
 let held = 0;
 let release!: () => void;
 let enteredHold!: () => void;
 const gate = new Promise<void>((resolve) => { release = resolve; });
 const entered = new Promise<void>((resolve) => { enteredHold = resolve; });
 const r = await scenario({ noOutbox: true, post: async (msgs) => {
  if (hasCheckpoint(msgs) && held++ === 0) {
   enteredHold();
   await gate;
   throw new RequestError("POST", "/messages", 401, "{}");
  }
 }, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  await usage(checkpointFrame);
  await entered;
  await usage(resultFrame);
  release();
  await waitFor(() => landed.some((m) => m.payload.event === "result"), "result delivery");
  return verdict;
 } });
 assert.equal(held, 2, "the held POST failed once and the ordered retry carried the checkpoint again");
 assert.deepEqual(r.events, ["check_activity_start", "init", CHECKPOINT_EVENT, "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.deepEqual(r.landed.map((m) => m.seq), r.landed.map((_m, i) => i + 1));
});

it("checkpoint: a 413 on every body carrying the checkpoint replaces it, delivers the result and keeps the verdict", async () => {
 const r = await scenario({ noOutbox: true, post: (msgs) => {
  if (hasCheckpoint(msgs)) throw new RequestError("POST", "/messages", 413, "{}");
 }, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  await usage(checkpointFrame);
  await usage(resultFrame); // same tick: the pair is posted together and refused as too large
  await waitFor(() => landed.some((m) => m.payload.event === "result"), "result delivery");
  return verdict;
 } });
 assert.equal(r.landed.some(isCheckpoint), false, "the original checkpoint payload was never accepted");
 assert.deepEqual(r.events, ["check_activity_start", "init", "message_dropped", "result", "check_activity_summary"]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.deepEqual(r.landed.map((m) => m.seq), r.landed.map((_m, i) => i + 1), "marker keeps the checkpoint's seq");
});

it("checkpoint: a permanently rejected checkpoint in a mixed batch is tombstoned without failing the check", async () => {
 const r = await scenario({ noOutbox: true, post: (msgs) => {
  if (hasCheckpoint(msgs)) throw new RequestError("POST", "/messages", 400, "{}");
 }, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  await usage(checkpointFrame);
  await usage(resultFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "result"), "result delivery");
  return verdict;
 } });
 assert.equal(r.landed.some(isCheckpoint), false);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 assert.deepEqual(r.landed.map((m) => m.seq), r.landed.map((_m, i) => i + 1));
});

it("checkpoint: an undelivered required frame still fails the check model_error", async () => {
 const r = await scenario({ post: (msgs) => {
  if (msgs.some((m) => m.payload.event === "result")) throw new RequestError("POST", "/messages", 503, "{}");
 }, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  await usage(checkpointFrame);
  await waitFor(() => landed.some(isCheckpoint), "checkpoint delivery");
  await usage(resultFrame);
  return verdict;
 } });
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
});

it("checkpoint: a journal-only checkpoint keeps the verdict", async () => {
 // Seqs: 1 marker, 2 init, 3 checkpoint, 4 result.
 const spy = mock.method(MessageBatcher.prototype, "journalOnlySeqs", () => ({ seqs: new Set<number>([3]), overflow: false }));
 try {
  const r = await scenario({ checker: async ({ usage, landed }) => {
   await usage(initFrame);
   await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
   await usage(checkpointFrame);
   await waitFor(() => landed.some(isCheckpoint), "checkpoint delivery");
   await usage(resultFrame);
   return verdict;
  } });
  assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
 } finally { spy.mock.restore(); }
});

for (const mode of ["held-init", "tombstoned-init", "journal-only-init"] as const) {
 for (const lastSeq of [0, 40]) {
  it("checkpoint: no offer while the init is " + mode.replace("-init", "") + " (claim last_seq " + lastSeq + ")", async () => {
   const emits = spyOptionalEmits();
   const spy = mode === "journal-only-init"
    ? mock.method(MessageBatcher.prototype, "journalOnlySeqs", () => ({ seqs: new Set<number>([lastSeq + 2]), overflow: false })) : undefined;
   let release!: () => void;
   const gate = new Promise<void>((resolve) => { release = resolve; });
   try {
    const r = await scenario({ lastSeq, post: async (msgs) => {
     if (msgs.some((m) => m.payload.event === "init")) {
      if (mode === "held-init") await gate;
      if (mode === "tombstoned-init") throw new RequestError("POST", "/messages", 400, "{}");
     }
    }, checker: async ({ usage, landed }) => {
     await usage(initFrame);
     if (mode === "held-init") { await sleepMs(30); await usage(checkpointFrame); release(); }
     else { await waitFor(() => landed.some((m) => m.payload.event === "init" || m.payload.event === "message_dropped"), "init settled"); await usage(checkpointFrame); }
     await usage(resultFrame);
     return verdict;
    } });
    assert.equal(emits.seen.length, 0, "no optional frame was emitted");
    assert.equal(r.landed.some(isCheckpoint), false);
    if (mode !== "held-init") assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:failed:model_error", "terminal:failed"]);
   } finally { release(); emits.restore(); spy?.mock.restore(); }
  });
 }
}

it("checkpoint: a delivered init in a later claim generation still admits a checkpoint", async () => {
 const r = await scenario({ lastSeq: 40, checker: async ({ usage, landed }) => {
  await usage(initFrame);
  await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
  await usage(checkpointFrame);
  await waitFor(() => landed.some(isCheckpoint), "checkpoint delivery");
  await usage(resultFrame);
  return verdict;
 } });
 assert.deepEqual(r.landed.filter(isCheckpoint).map((m) => m.seq), [43]);
 assert.deepEqual(r.calls.filter((x) => x !== "messages"), ["verdict:approve", "terminal:completed"]);
});

it("checkpoint: no offer behind a backlog, an unacknowledged optional frame, a trip or a spill", async () => {
 // Backlog: a required frame is still in flight.
 let emits = spyOptionalEmits();
 try {
  let release!: () => void;
  const gate = new Promise<void>((resolve) => { release = resolve; });
  await scenario({ post: async (msgs) => { if (msgs.some((m) => m.payload.event === "check_activity")) await gate; },
   checker: async ({ usage, activity, landed }) => {
    await usage(initFrame);
    await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
    settleRead(activity, "a", "api/x.go");
    await sleepMs(30);
    await usage(checkpointFrame);
    release();
    return verdict;
   } });
  assert.equal(emits.seen.length, 0, "backlog");
 } finally { emits.restore(); }
 // Unacknowledged optional frame: the second offer is refused while the first is outstanding.
 emits = spyOptionalEmits();
 try {
  let release!: () => void;
  const gate = new Promise<void>((resolve) => { release = resolve; });
  const r = await scenario({ post: async (msgs) => { if (hasCheckpoint(msgs)) await gate; },
   checker: async ({ usage, landed }) => {
    await usage(initFrame);
    await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
    await usage(checkpointFrame);
    await sleepMs(30);
    await usage(checkpointFrame);
    release();
    await usage(resultFrame);
    return verdict;
   } });
  assert.equal(emits.seen.length, 1, "unacked optional");
  assert.equal(r.landed.filter(isCheckpoint).length, 1);
 } finally { emits.restore(); }
 // Trip: a fatal answer to a required frame trips the channel; nothing optional is offered after it.
 emits = spyOptionalEmits();
 try {
  await scenario({ noOutbox: true, post: (msgs) => { if (msgs.some((m) => m.payload.event === "check_activity")) throw new RequestError("POST", "/messages", 401, "{}"); },
   checker: async ({ usage, activity, landed }) => {
    await usage(initFrame);
    await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
    settleRead(activity, "a", "api/x.go");
    await sleepMs(80);
    await usage(checkpointFrame);
    return verdict;
   } });
  assert.equal(emits.seen.length, 0, "trip");
 } finally { emits.restore(); }
 // Spill: an outage on a required frame past the window spills to the outbox; nothing optional is offered.
 emits = spyOptionalEmits();
 try {
  await scenario({ transientTripMs: 30, post: (msgs) => { if (msgs.some((m) => m.payload.event === "check_activity")) throw new RequestError("POST", "/messages", 503, "{}"); },
   checker: async ({ usage, activity, landed }) => {
    await usage(initFrame);
    await waitFor(() => landed.some((m) => m.payload.event === "init"), "init delivery");
    settleRead(activity, "a", "api/x.go");
    await sleepMs(150);
    await usage(checkpointFrame);
    return verdict;
   } });
  assert.equal(emits.seen.length, 0, "spill");
 } finally { emits.restore(); }
});

// ── issue #5162: a refused unjournaled terminal report from the checker lane ─────────────────────────────────
// The checker's three terminal sites (the plan and code `completed` after the verdict, and the `failed` report) read
// no result: a refused or deferred report never throws, so the catch that sends `failed` is not entered. These tests
// run the REAL WorkerClient over a scripted fetch against a store failed closed (the unjournaled path), so every
// answer is lifted the way production lifts it. They pin: one fixed warning for a refusal, zero `failed` wires, the
// fence of the closed batcher on the wire, the controls (stale claim or source, a dropped connection) on their old
// paths, a held selection turning a later report into a no-op, and a pending policy outcome deferring with no wire.
const CC_WARN = "outbox: unjournaled terminal report unresolved; holding the outcome and sending no competing one";
const CC_OUTSTANDING = "outbox: unjournaled terminal outstanding; deferring competing outcome";
const CC_WINNER_UNAVAILABLE = "outbox: selected terminal winner unavailable; deferring outcome";
const CC_SENTINEL = "leak-marker-" + "7f3a9c" + "-body-text";
type CcLine = Record<string, unknown>;
type CcAnswer = { status: number; body?: unknown } | Error;
type CcWire = { path: string; body: Record<string, unknown> };
const ccLines = (lines: unknown[], msg: string): CcLine[] => (lines as CcLine[]).filter((l) => l.msg === msg);
const ccRun = (status: string, id = "check", extra: Record<string, unknown> = {}) => ({ run: { id, status }, ...extra });

async function ccRefusal(opts: {
  outbox: Outbox; root: string; stage?: "plan" | "code"; runId?: string; generation?: number;
  terminal: (call: number) => CcAnswer; failModel?: boolean;
}) {
  const stage = opts.stage ?? "plan";
  const runId = opts.runId ?? "check";
  const { logger, lines } = recordingLogger();
  const wires: CcWire[] = [];
  const landed: Array<{ seq: number }> = [];
  let terminalCalls = 0;
  const client = new WorkerClient("http://ack.test", "join-token", "0.1.0-test", logger, {
    fetch: (async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
      const body = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
      wires.push({ path: new URL(String(input)).pathname, body });
      if (body.status !== "completed" && body.status !== "failed") return Response.json(ccRun("running", runId));
      const answer = opts.terminal(++terminalCalls);
      if (answer instanceof Error) throw answer;
      return answer.body === undefined ? new Response(null, { status: answer.status }) : Response.json(answer.body, { status: answer.status });
    }) as typeof fetch,
    sleep: async () => {},
    terminalRetrySchedule: [],
  }) as any;
  client.protocolFeatures = ["claim_generation_fence", "terminal_fence"];
  client.getInputs = async () => ({ inputs: [] });
  client.postMessages = async (_id: string, batch: Array<{ seq: number }>) => { landed.push(...batch); };
  client.reportCrossCheckVerdict = async () => {};
  client.reportCodeCrossCheckVerdict = async () => {};
  client.releaseCodex = async () => ({ auth_mode: "api_key", access_token: "released-token" });
  client.getCodeSnapshotCleanup = async () => ({ row_present: false });
  const git = { ensureClone: async () => "/bare", existingBarePathFor: async () => "/bare",
    runnerCloneAtCommit: async () => "/checkout", removeRunnerClone: async () => {},
    readBare: async () => ({ text: "", bytes: Buffer.alloc(0), truncated: false }) } as unknown as GitCache;
  const c = { ...claim(), run_id: runId, claim_generation: opts.generation ?? 8 };
  if (stage === "code") c.cross_check = { ...c.cross_check!, stage: "code", round: 1, head_commit: "b".repeat(40),
    candidate_digest: "c".repeat(64), code_context: { task: "Review" }, guidance_snapshot: "" } as typeof c.cross_check;
  const model = { run: async (_c: unknown, _co: unknown, _h: unknown, _s: unknown, usage: (p: Record<string, unknown>) => Promise<void>,
    confirm?: () => void, activity?: { modelStarted(): void }) => {
    activity?.modelStarted(); confirm?.();
    await usage({ event: "init" });
    if (opts.failModel) throw new Error("model exploded");
    await usage({ event: "result", is_error: false });
    return stage === "code" ? '{"findings":[]}' : verdict;
  } };
  const runner = new CrossCheckRunner(client as WorkerClient, git, logger, { homeRoot: opts.root, pollMs: 1, batchMs: 5,
    modelTimeoutMs: 5000, outbox: opts.outbox, model: model as never });
  const terminals = () => wires.filter((w) => w.body.status === "completed" || w.body.status === "failed");
  return { runner, claim: c, lines, wires, landed, terminals };
}

const ccRefusals: Array<[string, (id: string) => CcAnswer, string]> = [
  ["409 messages_pending", (id) => ({ status: 409, body: ccRun("running", id, { reason: "messages_pending" }) }), "messages_pending"],
  ["409 gap_unrecoverable", (id) => ({ status: 409, body: ccRun("running", id, { reason: "gap_unrecoverable" }) }), "gap_unrecoverable"],
  ["a thrown 422 whose body carries server text", () => ({ status: 422, body: { error: "refused " + CC_SENTINEL, reason: CC_SENTINEL } }), "not_applied"],
  // raw 200 answers that never confirm the delivery (applied:false, or no usable confirming shape)
  ["a 200 with applied:false", (id) => ({ status: 200, body: ccRun("completed", id, { applied: false }) }), "not_applied"],
  ["a 200 with a non-boolean applied", (id) => ({ status: 200, body: ccRun("completed", id, { applied: "yes" }) }), "malformed_ack"],
  ["a 200 {\"error\":\"denied\"}", () => ({ status: 200, body: { error: "denied" } }), "malformed_ack"],
  ["a 200 {}", () => ({ status: 200, body: {} }), "malformed_ack"],
  ["a 200 {\"run\":{}}", () => ({ status: 200, body: { run: {} } }), "malformed_ack"],
  ["a 200 naming a foreign run", () => ({ status: 200, body: ccRun("completed", "someone-else") }), "malformed_ack"],
];

for (const stage of ["plan", "code"] as const) for (const [name, make, refusal] of ccRefusals) {
  if (stage === "code" && !["409 messages_pending", "a 200 {}"].includes(name)) continue;
  it("issue #5162 cross-check " + stage + ": a refused unjournaled completion (" + name + ") is logged once and sends no failed", async () => {
    const { root, outbox } = await r1DisabledStore("empty");
    try {
      const h = await ccRefusal({ outbox, root, stage, terminal: () => make("check") });
      await h.runner.execute(h.claim);
      assert.deepEqual(h.terminals().map((w) => w.body.status), ["completed"], "one terminal send and no `failed` fallback");
      const warned = ccLines(h.lines, CC_WARN);
      assert.equal(warned.length, 1);
      assert.deepEqual(
        [warned[0]!.level, warned[0]!.run_id, warned[0]!.claim_generation, warned[0]!.status, warned[0]!.refusal],
        ["warn", "check", 8, "completed", refusal],
      );
      assert.ok(h.landed.length > 0, "the batcher closed with rows");
      assert.equal(h.terminals()[0]!.body.messages_through_seq, h.landed.at(-1)!.seq, "the wire carries the closed batcher's tail as its fence");
      assert.equal(JSON.stringify(h.lines).includes(CC_SENTINEL), false, "no log record carries response text");
      assert.equal(outbox.hasUnjournaledSelection("check", 8), true, "the refused outcome keeps the selection");
    } finally { await r1fs.rm(root, { recursive: true, force: true }); }
  });
}

for (const [name, answer] of [
  ["a stale claim", { status: 409, body: ccRun("running", "check", { disposition: "stale_claim" }) }],
  ["a stale revision source", { status: 409, body: ccRun("running", "check", { reason: "stale_revision_source" }) }],
  ["an already-terminal run", { status: 409, body: ccRun("completed", "check") }],
  ["an applied report", { status: 200, body: ccRun("completed", "check") }],
] as Array<[string, CcAnswer]>) {
  it("issue #5162 cross-check control: " + name + " is delivered and releases the selection", async () => {
    const { root, outbox } = await r1DisabledStore("empty");
    try {
      const h = await ccRefusal({ outbox, root, terminal: () => answer });
      await h.runner.execute(h.claim);
      assert.deepEqual(h.terminals().map((w) => w.body.status), ["completed"]);
      assert.equal(ccLines(h.lines, CC_WARN).length, 0);
      assert.equal(outbox.hasUnjournaledSelection("check", 8), false);
    } finally { await r1fs.rm(root, { recursive: true, force: true }); }
  });
}

it("issue #5162 cross-check control: a dropped connection still reaches the failed fallback", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const h = await ccRefusal({ outbox, root, terminal: () => new TypeError("fetch failed") });
    await h.runner.execute(h.claim);
    assert.deepEqual(h.terminals().map((w) => w.body.status), ["completed", "failed"], "the fallback `failed` is attempted");
    assert.equal(ccLines(h.lines, CC_WARN).length, 0);
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

it("issue #5162 cross-check: a refused failed report is logged once and sends nothing further", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const h = await ccRefusal({ outbox, root, failModel: true,
      terminal: () => ({ status: 409, body: ccRun("running", "check", { reason: "messages_pending" }) }) });
    await h.runner.execute(h.claim);
    assert.deepEqual(h.terminals().map((w) => w.body.status), ["failed"], "the model failed, so the one report is the failed one");
    const warned = ccLines(h.lines, CC_WARN);
    assert.equal(warned.length, 1);
    assert.deepEqual([warned[0]!.status, warned[0]!.refusal], ["failed", "messages_pending"]);
    assert.equal(h.terminals()[0]!.body.messages_through_seq, h.landed.at(-1)!.seq, "the failed report carries the closed tail too");
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

it("issue #5162 cross-check: a later report of the same run and generation is outstanding while a refused one is held", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const h = await ccRefusal({ outbox, root,
      terminal: () => ({ status: 409, body: ccRun("running", "check", { reason: "messages_pending" }) }) });
    await h.runner.execute(h.claim);
    await h.runner.execute(h.claim);
    assert.equal(h.terminals().length, 1, "the second report neither installs nor sends");
    assert.equal(ccLines(h.lines, CC_OUTSTANDING).length, 1);
    assert.equal(ccLines(h.lines, CC_WARN).length, 1, "the deferral warns nothing further");
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

it("issue #5162 cross-check: a pending policy outcome defers the completion with no wire", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const current = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    await r1LateEvidence(outbox, "same-policy", current);
    const h = await ccRefusal({ outbox, root, runId: current, terminal: () => ({ status: 200, body: ccRun("completed", current) }) });
    await h.runner.execute(h.claim);
    assert.equal(h.terminals().length, 0, "nothing is sent");
    assert.equal(ccLines(h.lines, CC_WINNER_UNAVAILABLE).length, 1);
    assert.equal(ccLines(h.lines, CC_WARN).length, 0);
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});
