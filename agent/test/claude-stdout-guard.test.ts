// PRD #4322 D33 (M2b, unit 2a): the structural bound on the provider-bound Claude checker's raw stdout.
//
// Two layers. The guard itself (ClaudeStdoutGuard) is driven with a real readline in the SDK's shape (for await,
// skip a line whose trim() is empty, JSON.parse the rest), and compared with readline on the same bytes. The seam
// (ClaudeCrossCheck's `spawn` option, then `options.spawnClaudeCodeProcess`) is driven with a fake child whose
// stdout is a PassThrough and a fake queryFn that reads the wrapped stdout itself, which is how the pausable
// reader, the end-of-stream assertions and the "reader already closed" cases are made. The real SDK drains
// eagerly, so none of those could be built on it.
//
// Every key and token below is assembled from fragments at run time.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { EventEmitter, getEventListeners } from "node:events";
import { PassThrough, type Readable, type Writable } from "node:stream";
import readline from "node:readline";
import v8 from "node:v8";
import vm from "node:vm";
import type { Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import { ClaudeStdoutGuard, type StdoutRefusal } from "../src/claude-stdout-guard.js";
import { crossCheckDiagnostic } from "../src/cross-check-diagnostic.js";
import type { ClaimClaudeProviderBinding, ClaimResponse } from "../src/protocol.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type { Logger } from "../src/log.js";
import { nullLogger } from "./helpers.js";

const CAP = 4 * 1024 * 1024;
const CHUNK = 64 * 1024;
const KEY = ["gw", "k".repeat(20), "9f3a1c7e/x"].join("-");
const PAT = ["forge", "pat", "fixture", "0001"].join("-");
const OAUTH = ["oauth", "fixture", "0002"].join("-");
const PID = 424242;

const sleep = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));
const tick = (): Promise<void> => new Promise((resolve) => setImmediate(resolve));
const bytes = (text: string): Buffer => Buffer.from(text, "utf8");

/** Poll until `condition` holds; a test that waits on the wrong thing fails here, not at the 120 s cap. */
async function until(condition: () => boolean, what: string, ms = 20_000): Promise<void> {
  const deadline = Date.now() + ms;
  while (!condition()) {
    if (Date.now() > deadline) assert.fail(`timed out waiting for ${what}`);
    await sleep(2);
  }
}

/** Race a promise against a deadline so a hung check fails fast and named. */
async function within<T>(promise: Promise<T>, what: string, ms = 30_000): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  try {
    return await Promise.race([promise, new Promise<never>((_, reject) => { timer = setTimeout(() => reject(new Error(`timed out: ${what}`)), ms); })]);
  } finally { if (timer) clearTimeout(timer); }
}

/** `gc()` of this process, switched on at run time: the memory pin must measure retained heap, not garbage. */
const collect = ((): (() => void) => {
  v8.setFlagsFromString("--expose-gc");
  const gc = vm.runInNewContext("gc") as () => void;
  return () => { gc(); gc(); };
})();

/** Watches for the two ways an error becomes unhandled; `stop()` waits a beat for any late one and returns what it saw. */
function unhandledProbe(): { stop(): Promise<unknown[]> } {
  const seen: unknown[] = [];
  const record = (error: unknown): void => { seen.push(error); };
  process.on("uncaughtException", record);
  process.on("unhandledRejection", record);
  return {
    async stop() {
      await sleep(40);
      process.off("uncaughtException", record);
      process.off("unhandledRejection", record);
      return seen;
    },
  };
}

const lineOf = (value: unknown): string => JSON.stringify(value) + "\n";
const keepAlive = lineOf({ type: "keep_alive" });
const deepArray = (depth: number): string => "[".repeat(depth) + "]".repeat(depth);
const zeros = (count: number): string => `[${Array(count).fill("0").join(",")}]`;

// ── the guard alone, behind a real readline ─────────────────────────────────────────────────────

interface GuardRig {
  readonly source: PassThrough;
  readonly guard: ClaudeStdoutGuard;
  readonly abort: AbortController;
  readonly refusals: StdoutRefusal[];
  /** Every line the SDK-shaped reader delivered (raw, before the trim() skip). */
  readonly lines: string[];
  /** Resolves when the reader's loop ends; carries the error it threw, if any. */
  readonly finished: Promise<unknown>;
}

function guardRig(): GuardRig {
  const source = new PassThrough();
  const abort = new AbortController();
  const refusals: StdoutRefusal[] = [];
  const guard = new ClaudeStdoutGuard(source, abort.signal, (reason) => { refusals.push(reason); });
  const lines: string[] = [];
  const rl = readline.createInterface({ input: guard });
  const finished = (async (): Promise<unknown> => {
    try { for await (const line of rl) lines.push(line); return undefined; } catch (error) { return error ?? new Error("thrown"); }
  })();
  return { source, guard, abort, refusals, lines, finished };
}

/** Write `chunks` (synchronously, so readline's CR/LF window is never in play), end the stream and report what came out. */
async function pump(chunks: readonly Uint8Array[]): Promise<GuardRig & { error: unknown }> {
  const rig = guardRig();
  for (const chunk of chunks) rig.source.write(chunk);
  rig.source.end();
  const error = await within(rig.finished, "the guard's reader");
  return { ...rig, error };
}

/** readline over the same chunks and nothing else: the reference the framing must match. */
async function readlineLines(chunks: readonly Uint8Array[]): Promise<string[]> {
  const input = new PassThrough();
  const rl = readline.createInterface({ input });
  const out: string[] = [];
  const done = (async () => { for await (const line of rl) out.push(line); })();
  for (const chunk of chunks) input.write(chunk);
  input.end();
  await within(done, "readline");
  return out;
}

function prng(seed: number): () => number {
  let s = seed >>> 0;
  return () => { s = (Math.imul(s, 1664525) + 1013904223) >>> 0; return s / 2 ** 32; };
}

describe("ClaudeStdoutGuard: lines end where readline's do", () => {
  const VALUES = ['{"a":1}', "[1,2,3]", '"x"', "12", "true", "null", '{"k":{"j":[1,{"z":2}]}}', "", "   ", "\t"];
  const TERMINATORS = ["\n", "\r\n", "\r"];

  it("an LF, CRLF and lone-CR corpus, cut into random chunks (CR and LF apart included), splits exactly as readline does", async () => {
    const random = prng(20260801);
    const pick = <T>(items: readonly T[]): T => items[Math.floor(random() * items.length)]!;
    for (let round = 0; round < 150; round++) {
      let text = "";
      const count = 1 + Math.floor(random() * 8);
      for (let i = 0; i < count; i++) text += pick(VALUES) + (i === count - 1 && random() < 0.4 ? "" : pick(TERMINATORS));
      const data = bytes(text);
      const chunks: Buffer[] = [];
      for (let at = 0; at < data.length;) { const size = 1 + Math.floor(random() * 6); chunks.push(data.subarray(at, at + size)); at += size; }
      const expected = await readlineLines(chunks);
      const got = await pump(chunks);
      assert.deepEqual(got.lines, expected, `round ${round}: ${JSON.stringify(text)}`);
      assert.deepEqual(got.refusals, [], `round ${round}`);
      assert.equal(got.error, undefined);
    }
  });

  it("a CR ending one chunk and the LF starting the next are one terminator; a CR before anything else is a line of its own", async () => {
    for (const chunks of [["{}\r", "\n"], ["{}\r", "\n", "[]\n"], ["{}\r", "\r", "[]\r\n"], ["{}\r\n", "\n[]\r"]]) {
      const parts = chunks.map(bytes);
      const got = await pump(parts);
      assert.deepEqual(got.lines, await readlineLines(parts), JSON.stringify(chunks));
    }
  });

  it("splits on the lone CR of a mixed stream and never joins two frames into one line", async () => {
    const got = await pump([bytes('{"a":1}\r{"b":2}\n{"c":3}\r\n')]);
    assert.deepEqual(got.lines, ['{"a":1}', '{"b":2}', '{"c":3}']);
    assert.deepEqual(got.refusals, []);
  });

  it("forwards terminated lines with one LF whatever their terminator, so the reader splits where the guard did", async () => {
    const out: Buffer[] = [];
    const rig = guardRig();
    rig.guard.on("data", (chunk: Buffer) => out.push(chunk));
    rig.source.end(bytes('{"a":1}\r{"b":2}\r\n{"c":3}\n  \r'));
    await within(rig.finished, "reader");
    assert.equal(Buffer.concat(out).toString("utf8"), '{"a":1}\n{"b":2}\n{"c":3}\n  \n');
  });
});

describe("ClaudeStdoutGuard: a line is forwarded only when its scan is ok", () => {
  const SENTINEL = '{"after":true}';
  const accepted: Array<[string, string]> = [
    ["an object", '{"type":"assistant","message":{"content":[]}}'],
    ["an array", "[1,2,3]"], ["a number", "-0.5e3"], ["a string", '"s"'], ["true", "true"], ["null", "null"],
    ["a value with surrounding blanks", '  {"a":1}\t '], ["64 levels of nesting (the depth bound)", deepArray(64)],
    ["65535 elements (65536 nodes, the node bound)", zeros(65_535)],
    ["a string of exactly 4 MiB (the byte bound)", `"${"a".repeat(CAP - 2)}"`],
    ["a string with non-ASCII bytes", '"é中😀"'],
  ];
  for (const [name, line] of accepted) {
    it(`forwards ${name}`, async () => {
      const got = await pump([bytes(`${line}\n${SENTINEL}\n`)]);
      assert.deepEqual(got.lines, [line, SENTINEL]);
      assert.deepEqual(got.refusals, []);
      assert.equal(got.error, undefined);
    });
  }

  it("passes empty and blank lines through, as the SDK skips them", async () => {
    const got = await pump([bytes(`\n   \n\t\n${SENTINEL}\n`)]);
    assert.deepEqual(got.lines, ["", "   ", "\t", SENTINEL]);
    assert.deepEqual(got.refusals, []);
  });

  const refused: Array<[string, string, StdoutRefusal]> = [
    ["a syntax line", "this is not json", "syntax"],
    ["a value cut off by its terminator", '{"a":', "syntax"],
    ["a trailing comma", '{"a":1,}', "syntax"],
    ["a leading zero", "01", "syntax"],
    ["bytes after the top-level value", '{"type":"keep_alive"} {"x":1}', "syntax"],
    ["a stray byte after the value", '{"a":1}x', "syntax"],
    ["a line of non-ASCII whitespace only (not a JSON blank: it is refused, fail closed)", " ", "syntax"],
    ["65 levels of nesting", deepArray(65), "over_bound:depth"],
    ["a 5000-deep array", deepArray(5000), "over_bound:depth"],
    ["65536 elements (65537 nodes)", zeros(65_536), "over_bound:nodes"],
    ["a 4 MiB + 1 line", `"${"a".repeat(CAP - 1)}"`, "over_bound:bytes"],
  ];
  for (const [name, line, reason] of refused) {
    it(`refuses ${name}: never forwarded, the guard is destroyed, nothing after it is delivered`, async () => {
      const rig = guardRig();
      rig.source.write(bytes(`${SENTINEL}\n`));
      await until(() => rig.lines.length === 1, "the first line");
      for (let at = 0; at < line.length + 1; at += CHUNK) rig.source.write(bytes((line + "\n").slice(at, at + CHUNK)));
      rig.source.write(bytes(`${SENTINEL}\n`));
      rig.source.end();
      const error = await within(rig.finished, "the reader");
      assert.deepEqual(rig.refusals, [reason]);
      assert.deepEqual(rig.lines, [SENTINEL], "the refused line and everything after it never reach the reader");
      assert.ok(error instanceof Error, "the reader is told by an error, not by an end");
      assert.equal(rig.guard.destroyed, true);
      assert.equal(rig.guard.stats.heldBytes, 0, "the held bytes are released");
    });
  }

  it("a keep_alive frame, then a lone CR, then a 5000-deep array: the frame is delivered, the array is refused", async () => {
    const got = await pump([bytes(`{"type":"keep_alive"}\r${deepArray(5000)}\n`)]);
    assert.deepEqual(got.lines, ['{"type":"keep_alive"}']);
    assert.deepEqual(got.refusals, ["over_bound:depth"]);
  });
});

describe("ClaudeStdoutGuard: the last line without a terminator (readline emits it at 'end', so does the guard)", () => {
  it("forwards a complete value, a pending top-level number or literal, and a whitespace-only tail", async () => {
    for (const tail of ['{"a":1}', "12", "-1.5e2", "true", "false", "null", '"s"', "[]", "   ", "\t"]) {
      const got = await pump([bytes(`{"first":1}\n${tail}`)]);
      assert.deepEqual(got.lines, ['{"first":1}', tail], JSON.stringify(tail));
      assert.deepEqual(got.refusals, [], JSON.stringify(tail));
    }
  });

  it("refuses a truncated, invalid, over-long or over-nested tail: not forwarded, recorded, the reader errors", async () => {
    const tails: Array<[string, string, StdoutRefusal]> = [
      ["a truncated object", '{"a":', "syntax"], ["a truncated literal", "tru", "syntax"], ["an open string", '"abc', "syntax"],
      ["an open array", "[1,", "syntax"], ["a dangling number", "1.", "syntax"], ["bytes after the value", '{"a":1} x', "syntax"],
      ["a syntax error", '{"a":}', "syntax"], ["a tail over the byte cap", `"${"a".repeat(CAP)}`, "over_bound:bytes"],
      ["a tail over the depth bound", "[".repeat(70), "over_bound:depth"],
    ];
    for (const [name, tail, reason] of tails) {
      const rig = guardRig();
      rig.source.write(bytes('{"first":1}\n'));
      for (let at = 0; at < tail.length; at += CHUNK) rig.source.write(bytes(tail.slice(at, at + CHUNK)));
      rig.source.end();
      const error = await within(rig.finished, name);
      assert.deepEqual(rig.refusals, [reason], name);
      assert.deepEqual(rig.lines, ['{"first":1}'], `${name}: the tail never reaches the reader`);
      assert.ok(error instanceof Error, name);
      assert.equal(rig.guard.stats.heldBytes, 0, name);
    }
  });

  it("a valid frame, a lone CR, then the end is delivered once; so is a CR ending one chunk with the LF as the last chunk", async () => {
    const lone = await pump([bytes('{"a":1}\r')]);
    assert.deepEqual(lone.lines, ['{"a":1}']);
    const split = await pump([bytes('{"a":1}\r'), bytes("\n")]);
    assert.deepEqual(split.lines, ['{"a":1}']);
    assert.deepEqual(split.refusals, []);
  });

  it("a tail still unscanned when the guard is destroyed is discarded, never forwarded or refused", async () => {
    const rig = guardRig();
    rig.source.write(bytes('{"first":1}\n{"half":'));
    await until(() => rig.guard.stats.heldBytes > 0, "the held tail");
    rig.abort.abort();
    const error = await within(rig.finished, "the reader");
    rig.source.write(bytes("not json at all"));
    rig.source.end();
    await tick();
    assert.ok(error instanceof Error);
    assert.deepEqual(rig.lines, ['{"first":1}']);
    assert.deepEqual(rig.refusals, [], "an abort is not a refusal");
    assert.equal(rig.guard.stats.heldBytes, 0);
    assert.equal(rig.guard.stats.lineBuffers, 0);
  });
});

// ── the seam: ClaudeCrossCheck's spawn, through a fake child and a fake reader ─────────────────

type Stage = "plan" | "code";
const STAGES: readonly Stage[] = ["plan", "code"];
const VERDICT: Record<Stage, string> = { plan: JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] }), code: '{"findings":[]}' };

const binding = (): ClaimClaudeProviderBinding => ({
  provider_id: "p-1", revision: 2, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/anthropic",
  auth_style: "bearer", credential: KEY,
  model_map: { opus: { model: "corp-opus" }, sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku" } },
});

function claim(stage: Stage, vendor = false, over: Partial<ClaimResponse> = {}): ClaimResponse {
  const cross = stage === "plan"
    ? { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest", deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan",
      milestones: [], required_capabilities: [], required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" }
    : { stage: "code", lead_run_id: "lead", round: 1, candidate_digest: "c".repeat(64), base_commit: "a".repeat(40), head_commit: "b".repeat(40),
      plan_md: "Approved plan DATA", guidance_snapshot: "", milestones: [], required_capabilities: [], required_tools: [], size_class: "small",
      code_context: { task: "context DATA" }, code_diff: "diff DATA", deadline_at: "2099-01-01T00:00:00Z" };
  return {
    kind: "cross_check", run_id: "check", issue_iid: null, issue_title: "Issue",
    repo: { id: "repo", full_name: "owner/repo", url: "https://example.test/owner/repo", clone_url: "https://example.test/owner/repo.git", default_branch: "main" },
    last_seq: 0, agents: [], issue_description: "Untrusted issue", claim_generation: 7,
    config: { default_model: "sonnet", default_effort: "high" },
    secrets: vendor ? { forge_pat: PAT, anthropic_oauth_token: OAUTH } : { forge_pat: PAT, provider: binding() },
    cross_check: cross,
    ...over,
  } as unknown as ClaimResponse;
}

const initFrame = (): Record<string, unknown> => ({
  type: "system", subtype: "init", session_id: "s", model: "sonnet", tools: ["Read", "Grep", "Glob"],
  mcp_servers: [], plugins: [], agents: ["claude", "general-purpose", "statusline-setup"], skills: ["doctor"],
});
const resultFrame = (result: unknown): Record<string, unknown> => ({ type: "result", subtype: "success", is_error: false, num_turns: 1, result });
const userFrame = (content: string): Record<string, unknown> =>
  ({ type: "user", parent_tool_use_id: null, message: { content: [{ type: "tool_result", tool_use_id: "t1", is_error: false, content }] } });
/** A result frame as a bare JSON text with a `pad` member holding raw JSON, for the bound tests. */
const resultWith = (pad: string): string => `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"x","pad":${pad}}`;

/** A fake spawned CLI: the stdout the SDK would read is `stdout`, which a gated spawn replaces with the guard. */
class FakeChild extends EventEmitter {
  readonly source = new PassThrough();
  stdout: Readable = this.source;
  readonly stdin = new PassThrough();
  killed = false;
  exitCode: number | null = null;
  signalCode: NodeJS.Signals | null = null;
  readonly kills: string[] = [];
  constructor(readonly pid: number | undefined = PID) { super(); }
  kill(signal: NodeJS.Signals = "SIGTERM"): boolean { this.kills.push(signal); this.killed = true; return true; }
}

interface Plan {
  /** Readline attaches only once this resolves: a reader that is not reading. */
  gate?: Promise<void>;
  /** Frames are held back until stdout has ended; this runs first (assertions that need the 'end' moment). */
  atEnd?: () => void;
  /** After readline closes, the reader waits for this before it finishes: closed, but not yet gone. */
  afterClose?: Promise<void>;
}

interface Seen {
  /** Every raw line the SDK-shaped reader delivered. */
  lines: string[];
  /** The frames it parsed and kept (keep_alive dropped, as the SDK drops it). */
  frames: Record<string, unknown>[];
  spawned?: unknown;
  stdoutBefore?: Readable;
  stdoutAfter?: Readable;
  signal?: AbortSignal;
  rl?: readline.Interface;
  /** Listener counts on the child's original stdout and on the local abort signal, just before the spawn. */
  base?: { data: number; end: number; error: number; close: number; abort: number };
  /** The abort-signal listeners right after the spawn. */
  abortAfterSpawn?: number;
  atEnd?: {
    kill: Array<number | undefined>; killGroupOnly: number[]; childKills: string[]; aborted: boolean;
    guardDestroyed: boolean; source: { data: number; end: number; error: number; close: number }; abort: number;
  };
  sdkEnded: boolean;
}

interface Stubs {
  kill: Array<number | undefined>;
  killGroupOnly: number[];
  groupPresent: number[];
  live: boolean;
}

type Outcome = { ok: true; text: string } | { ok: false; error: unknown; code: string };

interface Built {
  readonly child: FakeChild;
  readonly seen: Seen;
  readonly stubs: Stubs;
  readonly guards: ClaudeStdoutGuard[];
  readonly usage: Record<string, unknown>[];
  readonly warns: Array<Record<string, unknown> | undefined>;
  readonly controller: AbortController;
  settled: boolean;
  /** Start the check; the promise settles to its outcome. */
  start(): Promise<Outcome>;
}

function build(stage: Stage, over: { vendor?: boolean; plan?: Plan; child?: FakeChild; spawn?: () => { pid?: number; stdout?: Readable | null }; claim?: ClaimResponse } = {}): Built {
  const child = over.child ?? new FakeChild();
  const seen: Seen = { lines: [], frames: [], sdkEnded: false };
  const stubs: Stubs = { kill: [], killGroupOnly: [], groupPresent: [], live: true };
  const guards: ClaudeStdoutGuard[] = [];
  const usage: Record<string, unknown>[] = [];
  const warns: Array<Record<string, unknown> | undefined> = [];
  const controller = new AbortController();
  const plan: Plan = over.plan ?? {};
  const log = { ...nullLogger(), warn: (_message: string, fields?: Record<string, unknown>) => { warns.push(fields); }, child() { return log; } } as Logger;

  async function* reader(proc: FakeChild): AsyncGenerator<Record<string, unknown>> {
    let exitError: Error | undefined;
    let rl: readline.Interface | undefined;
    // The SDK's own, for the whole life of the transport: it records the failure and closes the reader.
    const onProcError = (error: Error): void => { exitError = error; rl?.close(); };
    proc.on("error", onProcError);
    try {
      if (plan.gate) await plan.gate;
      if (exitError) throw exitError;
      rl = readline.createInterface({ input: proc.stdout });
      seen.rl = rl;
      const held: Record<string, unknown>[] = [];
      for await (const line of rl) {
        seen.lines.push(line);
        if (!line.trim()) continue;
        let frame: Record<string, unknown>;
        try { frame = JSON.parse(line) as Record<string, unknown>; } catch { continue; }
        if (frame["type"] === "keep_alive") continue;
        seen.frames.push(frame);
        if (plan.atEnd) held.push(frame); else yield frame;
      }
      seen.sdkEnded = true;
      if (plan.afterClose) await plan.afterClose;
      // A beat first, so what the end of the stream sets going (auto-destroy of the guard) has run.
      if (plan.atEnd) { await tick(); plan.atEnd(); }
      yield* held;
      if (exitError) throw exitError;
    } finally {
      proc.off("error", onProcError);
      rl?.close();
    }
  }

  const queryFn = ((p: { options: SdkOptions }) => (async function* () {
    const signal = p.options.abortController!.signal;
    seen.signal = signal;
    seen.stdoutBefore = child.stdout;
    seen.base = {
      data: child.source.listenerCount("data"), end: child.source.listenerCount("end"), error: child.source.listenerCount("error"),
      close: child.source.listenerCount("close"), abort: getEventListeners(signal, "abort").length,
    };
    const proc = p.options.spawnClaudeCodeProcess!({ command: "claude", args: [], env: {}, signal: new AbortController().signal } as never);
    seen.spawned = proc;
    seen.stdoutAfter = (proc as unknown as FakeChild).stdout;
    seen.abortAfterSpawn = getEventListeners(signal, "abort").length;
    yield* reader(proc as unknown as FakeChild);
  })()) as unknown as SdkQueryFn;

  const checker = new ClaudeCrossCheck(log, {
    secretPaths: ["/run/secrets/"], queryFn,
    spawn: over.spawn ?? (() => child),
    kill: (pid) => { stubs.kill.push(pid); return true; },
    killGroupOnly: (pgid) => { stubs.killGroupOnly.push(pgid); stubs.live = false; return true; },
    groupPresent: (pgid) => { stubs.groupPresent.push(pgid); return stubs.live; },
    stdoutGuardForTest: (guard) => { guards.push(guard); },
  });
  const built: Built = {
    child, seen, stubs, guards, usage, warns, controller, settled: false,
    start: async () => {
      try {
        return { ok: true, text: await checker.run(over.claim ?? claim(stage, over.vendor), "/checkout", "/home", controller.signal, async (payload) => { usage.push(payload); }) };
      } catch (error) {
        return { ok: false, error, code: crossCheckDiagnostic(error, stage, "claude").code };
      } finally { built.settled = true; }
    },
  };
  return built;
}

/** Wait until the check has spawned its CLI and the guard sits on its stdout (or the check is already over). */
async function installed(t: Built): Promise<void> {
  await until(() => t.guards.length > 0 || t.settled, "the guard to be installed");
}

/** Write `data` to the child's stdout in `chunk`-byte writes, honouring backpressure; gives up once the run is over or the guard is gone. */
async function feed(t: Built, data: Uint8Array, chunk = CHUNK): Promise<void> {
  const out = t.child.source;
  for (let at = 0; at < data.length; at += chunk) {
    if (out.write(data.subarray(at, at + chunk))) continue;
    await drained(out, () => t.settled || t.guards.some((g) => g.destroyed));
    if (t.settled || t.guards.some((g) => g.destroyed)) return;
  }
}

function drained(out: Writable, stop: () => boolean): Promise<void> {
  return new Promise((resolve) => {
    const done = (): void => { out.off("drain", done); clearInterval(timer); resolve(); };
    const timer = setInterval(() => { if (stop()) done(); }, 5);
    out.once("drain", done);
  });
}

/**
 * A refused frame is never mapped to usage. The only `result` usage a failed check posts is the runner's own
 * fixed one (empty modelUsage, `cross_check` subtype, an error), which it sends whenever an init was seen.
 */
function assertNoFrameUsage(t: Built): void {
  assert.deepEqual(t.usage, [
    t.usage[0],
    { event: "result", subtype: "cross_check", is_error: true, modelUsage: {} },
  ]);
  assert.equal(t.usage[0]?.["event"], "init", "only the init frame was ever projected");
}

async function refusedWith(outcome: Promise<Outcome>, stage: Stage, code = "provider_stdout_refused"): Promise<void> {
  const got = await within(outcome, "the check");
  assert.equal(got.ok, false, "the check must fail");
  if (got.ok) return;
  const diagnostic = crossCheckDiagnostic(got.error, stage, "claude");
  assert.equal(diagnostic.reason_class, "model_error", "a fixed model error");
  assert.equal(diagnostic.code, code);
}

describe("the spawn seam: who is wrapped, and how", () => {
  it("a provider-bound check replaces stdout ON the spawned object: same process, its live state intact", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    assert.equal(t.guards.length, 1);
    assert.ok(t.seen.stdoutAfter instanceof ClaudeStdoutGuard);
    assert.equal(t.seen.stdoutAfter, t.guards[0]);
    assert.notEqual(t.seen.stdoutAfter, t.seen.stdoutBefore);
    assert.equal(t.seen.spawned, t.child, "the SDK is handed the very object the spawn returned, not a copy");
    // The SDK reads these from that object for the life of the transport.
    t.child.killed = true;
    t.child.exitCode = 3;
    t.child.signalCode = "SIGTERM";
    const seenByTheSdk = t.seen.spawned as FakeChild;
    assert.equal(seenByTheSdk.killed, true);
    assert.equal(seenByTheSdk.exitCode, 3);
    assert.equal(seenByTheSdk.signalCode, "SIGTERM");
    assert.equal(seenByTheSdk.kill, t.child.kill);
    let exited = 0;
    seenByTheSdk.on("exit", () => { exited++; });
    t.child.emit("exit", 3, null);
    assert.equal(exited, 1, "on and off still reach the child's own emitter");
    await feed(t, bytes(lineOf(initFrame()) + lineOf(resultFrame(VERDICT.plan))));
    t.child.source.end();
    assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
  });

  it("a vendor check keeps the child's own stdout and installs no guard", async () => {
    for (const stage of STAGES) {
      const t = build(stage, { vendor: true });
      const outcome = t.start();
      await until(() => t.seen.stdoutAfter !== undefined, "the spawn");
      assert.equal(t.seen.stdoutAfter, t.seen.stdoutBefore);
      assert.equal(t.seen.stdoutAfter, t.child.source);
      assert.equal(t.guards.length, 0);
      t.child.source.end(bytes(lineOf(initFrame()) + lineOf(resultFrame(VERDICT[stage]))));
      assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT[stage] });
    }
  });

  it("a provider grade (runGrade) keeps the child's own stdout and installs no guard", async () => {
    const child = new FakeChild();
    const guards: ClaudeStdoutGuard[] = [];
    const seen: { before?: Readable; after?: Readable; spawned?: unknown } = {};
    const checker = new ClaudeCrossCheck(nullLogger(), {
      secretPaths: ["/run/secrets/"], spawn: () => child, kill: () => true, killGroupOnly: () => true, groupPresent: () => false,
      stdoutGuardForTest: (g) => { guards.push(g); },
      queryFn: ((p: { options: SdkOptions }) => (async function* () {
        seen.before = child.stdout;
        const proc = p.options.spawnClaudeCodeProcess!({ command: "claude", args: [], env: {}, signal: new AbortController().signal } as never) as unknown as FakeChild;
        seen.after = proc.stdout;
        seen.spawned = proc;
        yield* [];
      })()) as unknown as SdkQueryFn,
    });
    await checker.runGrade(claim("plan", false, { kind: "eval_grade" } as Partial<ClaimResponse>), "grade this", "/checkout", "/home",
      new AbortController().signal, async () => {}, () => {}).catch(() => undefined);
    assert.equal(seen.spawned, child);
    assert.equal(seen.after, seen.before);
    assert.equal(seen.after, child.source);
    assert.equal(guards.length, 0);
  });

  for (const stage of STAGES) {
    it(`${stage}: a provider-bound spawn with no stdout fails closed as a stdout refusal, and the recorded pid is still cleaned up`, async () => {
      const t = build(stage, { spawn: () => ({ pid: 4242 }) });
      await refusedWith(t.start(), stage);
      assert.equal(t.guards.length, 0);
      assert.equal(t.seen.sdkEnded, false, "no reader was ever attached");
      if (stage === "plan") assert.deepEqual(t.stubs.kill, [4242]);
      else { assert.deepEqual(t.stubs.groupPresent.slice(0, 1), [4242]); assert.deepEqual(t.stubs.killGroupOnly, [4242]); }
      assert.deepEqual(t.warns.map((w) => w?.["reason"]), ["not_guarded"]);
    });
  }

  it("a vendor spawn with no stdout is not gated (control)", async () => {
    const t = build("plan", { vendor: true, spawn: () => ({ pid: 4242 }) });
    const got = await within(t.start(), "the check");
    assert.equal(got.ok, false);
    assert.deepEqual(t.warns, [], "no refusal is recorded for a check that is not provider-bound");
    assert.deepEqual(t.stubs.kill, [4242]);
  });
});

describe("a refused line ends the check as the fixed model error, never forwarded", () => {
  const BAD: Array<[string, string]> = [
    ["a syntax line", "this is not json\n"],
    ["bytes after the top-level value", '{"type":"keep_alive"} {"x":1}\n'],
    ["a keep_alive frame, then a lone CR, then a 5000-deep array", `{"type":"keep_alive"}\r${deepArray(5000)}\n`],
  ];
  for (const stage of STAGES) {
    for (const [name, bad] of BAD) {
      it(`${stage}: ${name}`, async () => {
        const t = build(stage);
        const outcome = t.start(); await installed(t);
        await feed(t, bytes(lineOf(initFrame())));
        await until(() => t.seen.lines.length === 1, "the init line");
        t.child.source.end(bytes(bad + lineOf(resultFrame(VERDICT[stage]))));
        await refusedWith(outcome, stage);
        assert.ok(!t.seen.lines.some((l) => l.includes("this is not json") || l.includes('{"x":1}') || l.startsWith("[[[[")), "the refused line never reached the reader");
        assert.equal(t.seen.frames.filter((f) => f["type"] === "result").length, 0, "no frame after the refusal reached the reader");
        assertNoFrameUsage(t);
        assert.equal(t.warns.length, 1, "the refusal is recorded once, by its reason only");
        assert.ok(["syntax", "over_bound:depth"].includes(String(t.warns[0]?.["reason"])));
      });
    }
  }

  it("a result and a bad terminated line in one chunk: the result is read, and the check still fails (the flag is read after the finally)", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    t.child.source.write(bytes(lineOf(resultFrame(VERDICT.plan)) + "{bad\n"));
    await refusedWith(outcome, "plan");
    assert.ok(t.seen.frames.some((f) => f["type"] === "result"), "the result frame was forwarded before the bad line");
    assert.ok(t.usage.some((u) => u["event"] === "result"), "and processed: the refusal outranks a read result");
  });
});

describe("the end of the child's stdout is a normal end, not a cancellation", () => {
  for (const stage of STAGES) {
    it(`${stage}: every forwarded frame, the result included, is delivered; the guard kills and aborts nothing; the stage's own cleanup runs unchanged`, async () => {
      const stubsAtEnd: { t?: Built } = {};
      const plan: Plan = { atEnd: () => {
        const t = stubsAtEnd.t!;
        const src = t.child.source;
        t.seen.atEnd = {
          kill: [...t.stubs.kill], killGroupOnly: [...t.stubs.killGroupOnly], childKills: [...t.child.kills], aborted: t.seen.signal!.aborted,
          guardDestroyed: t.guards[0]!.destroyed,
          source: { data: src.listenerCount("data"), end: src.listenerCount("end"), error: src.listenerCount("error"), close: src.listenerCount("close") },
          abort: getEventListeners(t.seen.signal!, "abort").length,
        };
      } };
      const t = build(stage, { plan });
      stubsAtEnd.t = t;
      const outcome = t.start(); await installed(t);
      t.child.source.end(bytes(lineOf(initFrame()) + keepAlive + lineOf(resultFrame(VERDICT[stage]))));
      assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT[stage] });
      const base = t.seen.base!;
      assert.deepEqual(t.seen.atEnd, {
        kill: [], killGroupOnly: [], childKills: [], aborted: false,
        guardDestroyed: true, source: { data: base.data, end: base.end, error: base.error, close: base.close }, abort: base.abort,
      }, "at 'end' nothing had been killed or aborted, and the guard had already let go of the child and the signal by itself");
      assert.deepEqual(t.child.kills, [], "the guard never kills the child");
      assert.equal(t.seen.frames.at(-1)?.["type"], "result");
      assert.equal(t.warns.length, 0);
      if (stage === "plan") assert.deepEqual(t.stubs.kill, [PID], "the plan stage's kill callback ran once, with the pid");
      else {
        assert.ok(t.stubs.groupPresent.length >= 1 && t.stubs.groupPresent.every((p) => p === PID), "the code stage probed the group");
        assert.deepEqual(t.stubs.killGroupOnly, [PID], "and signalled it once, while it was live");
      }
      assert.equal(t.guards[0]!.destroyed, true);
    });
  }
});

describe("the final frame without a trailing newline", () => {
  for (const stage of STAGES) {
    it(`${stage}: a valid complete result frame as the unterminated last line is forwarded, and the check completes with its verdict`, async () => {
      const t = build(stage);
      const outcome = t.start(); await installed(t);
      t.child.source.end(bytes(lineOf(initFrame()) + JSON.stringify(resultFrame(VERDICT[stage]))));
      assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT[stage] });
      assert.equal(t.seen.lines.length, 2);
    });
  }

  const BAD_FINAL: Array<[string, () => string]> = [
    ["truncated", () => JSON.stringify(resultFrame(VERDICT.plan)).slice(0, -1)],
    ["a syntax error", () => '{"type":"result",}'],
    ["bytes after the value", () => JSON.stringify(resultFrame(VERDICT.plan)) + " {}"],
    ["over 4 MiB", () => `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"${"a".repeat(CAP)}"}`],
    ["over the node limit", () => resultWith(zeros(70_000))],
    ["over the depth limit", () => resultWith(deepArray(70))],
  ];
  for (const [name, text] of BAD_FINAL) {
    it(`plan: with no earlier result, a result frame as the final line is refused when it is ${name}: not delivered, the wrapper's own code`, async () => {
      const t = build("plan");
      const outcome = t.start(); await installed(t);
      await feed(t, bytes(lineOf(initFrame())));
      await feed(t, bytes(text()));
      t.child.source.end();
      await refusedWith(outcome, "plan");
      assert.equal(t.seen.lines.length, 1, "only the init line was delivered");
      assert.equal(t.seen.frames.some((f) => f["type"] === "result"), false);
      assert.equal(t.guards[0]!.stats.heldBytes, 0);
    });
  }

  it("plan: a result followed by a bad unterminated tail, the source ending only after the runner's abort, is a SUCCESS and the tail is never forwarded", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    t.seen.signal!.addEventListener("abort", () => { t.child.source.write(bytes('{"type":"never-delivered",')); t.child.source.end(); }, { once: true });
    await feed(t, bytes(lineOf(initFrame()) + lineOf(resultFrame(VERDICT.plan))));
    assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
    await tick();
    assert.equal(t.seen.lines.some((l) => l.includes("never-delivered")), false, "the tail never reached the reader");
    assert.equal(t.warns.length, 0, "nothing was refused: the tail was never scanned");
    assert.equal(t.guards[0]!.stats.bytesIn, bytes(lineOf(initFrame()) + lineOf(resultFrame(VERDICT.plan))).length, "or even received");
  });
});

describe("cleanup after an abort, a refusal or a stdout error", () => {
  type Cause = "abort" | "refusal" | "stdout error";
  const CAUSES: readonly Cause[] = ["abort", "refusal", "stdout error"];
  for (const stage of STAGES) {
    for (const cause of CAUSES) {
      it(`${stage}: ${cause} destroys the guard, unpipes the child, balances every listener and still reaches the stage's kill`, async () => {
        const timers = process.getActiveResourcesInfo().filter((r) => r === "Timeout").length;
        const t = build(stage);
        const outcome = t.start(); await installed(t);
        const guard = t.guards[0]!;
        assert.equal(t.seen.abortAfterSpawn, t.seen.base!.abort + 1, "the guard holds exactly one listener on the local abort signal while it lives");
        await feed(t, bytes(lineOf(initFrame()) + '{"type":"sys'));
        await until(() => guard.stats.heldBytes > 0, "the held half line");
        if (cause === "abort") t.controller.abort(new Error("cross-check timed out"));
        else if (cause === "refusal") t.child.source.write(bytes('tem"}garbage\n'));
        else t.child.source.destroy(new Error("EIO: read failed"));
        const got = await within(outcome, "the check");
        assert.equal(got.ok, false);
        if (!got.ok) assert.equal(got.code, cause === "refusal" ? "provider_stdout_refused" : "unknown_execution_error");
        assert.equal(guard.destroyed, true);
        const before = guard.stats.bytesIn;
        t.child.source.write(bytes("more\n"));
        await tick();
        assert.equal(guard.stats.bytesIn, before, "the child is unpiped: nothing reaches the guard any more");
        const base = t.seen.base!;
        assert.deepEqual(
          { data: t.child.source.listenerCount("data"), end: t.child.source.listenerCount("end"), error: t.child.source.listenerCount("error"), close: t.child.source.listenerCount("close") },
          { data: base.data, end: base.end, error: base.error, close: base.close }, "the child's stdout is back to its pre-wrap listeners");
        assert.equal(getEventListeners(t.seen.signal!, "abort").length, base.abort, "no listener of the guard stays on the abort signal");
        assert.equal(guard.stats.heldBytes, 0);
        assert.equal(guard.stats.lineBuffers, 0, "the buffer is released");
        if (stage === "plan") assert.deepEqual(t.stubs.kill, [PID], "the plan stage's kill recorded it");
        else assert.deepEqual(t.stubs.killGroupOnly, [PID], "the code stage's group-only kill recorded it");
        assert.equal(t.warns.length, cause === "refusal" ? 1 : 0, "only a refusal is recorded as one");
        await sleep(10);
        assert.ok(process.getActiveResourcesInfo().filter((r) => r === "Timeout").length <= timers, "no timer is left behind");
      });
    }
  }
});

describe("no error is ever unhandled", () => {
  it("async spawn failure: the child errors, then its stdout closes", async () => {
    const probe = unhandledProbe();
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    t.child.emit("error", Object.assign(new Error("spawn claude ENOENT"), { code: "ENOENT" }));
    t.child.source.destroy();
    const got = await within(outcome, "the check");
    assert.equal(got.ok, false);
    if (!got.ok) assert.equal(crossCheckDiagnostic(got.error, "plan", "claude").reason_class, "model_error");
    assert.equal(t.guards[0]!.destroyed, true);
    assert.deepEqual(await probe.stop(), []);
  });

  it("a child 'error' with the SDK reader already closed, before stdout closes, and a bad line after it", async () => {
    const probe = unhandledProbe();
    let release = (): void => {};
    const t = build("plan", { plan: { afterClose: new Promise<void>((resolve) => { release = resolve; }) } });
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    await until(() => t.seen.lines.length === 1, "the init line");
    t.child.emit("error", new Error("child failed"));
    await until(() => t.seen.sdkEnded, "the reader to close");
    t.child.source.write(bytes("garbage after the reader closed\n"));
    await until(() => t.guards[0]!.destroyed, "the refusal");
    release();
    await refusedWith(outcome, "plan");
    assert.deepEqual(await probe.stop(), []);
  });

  it("a refusal after the reader closed: a bad terminated line", async () => {
    const probe = unhandledProbe();
    let release = (): void => {};
    const t = build("code", { plan: { afterClose: new Promise<void>((resolve) => { release = resolve; }) } });
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    await until(() => t.seen.lines.length === 1, "the init line");
    t.seen.rl!.close();
    await until(() => t.seen.sdkEnded, "the reader to close");
    t.child.source.write(bytes("{bad\n"));
    await until(() => t.guards[0]!.destroyed, "the refusal");
    release();
    await refusedWith(outcome, "code");
    assert.deepEqual(await probe.stop(), []);
  });

  it("a refusal after the reader closed, raised in _flush by a truncated final line at the end of stdout", async () => {
    const probe = unhandledProbe();
    let release = (): void => {};
    const t = build("plan", { plan: { afterClose: new Promise<void>((resolve) => { release = resolve; }) } });
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    await until(() => t.seen.lines.length === 1, "the init line");
    t.seen.rl!.close();
    await until(() => t.seen.sdkEnded, "the reader to close");
    t.child.source.write(bytes('{"type":"result","subtype":'));
    await until(() => t.guards[0]!.stats.heldBytes > 0, "the held final line");
    t.child.source.end();
    await until(() => t.guards[0]!.destroyed, "the refusal raised in _flush");
    release();
    await refusedWith(outcome, "plan");
    assert.equal(t.warns.length, 1);
    assert.deepEqual(await probe.stop(), []);
  });

  it("an abort mid-line", async () => {
    const probe = unhandledProbe();
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame()) + '{"type":"assistant","message":{"content":['));
    await until(() => t.guards[0]!.stats.heldBytes > 0, "the held half line");
    t.controller.abort(new Error("cross-check timed out"));
    const got = await within(outcome, "the check");
    assert.equal(got.ok, false);
    assert.equal(t.guards[0]!.destroyed, true);
    assert.equal(t.warns.length, 0, "an abort is not a refusal");
    assert.deepEqual(await probe.stop(), []);
  });
});

describe("work, memory, buffering and backpressure", () => {
  /** init, one big valid user frame of about `size` bytes, then the result: what a large tool result looks like on the wire. */
  function bigFrameLine(size: number): string {
    const shell = lineOf(userFrame("")).length - 1;
    return lineOf(userFrame("a".repeat(size - shell)));
  }

  for (const size of [1, 7]) {
    it(`linear work: a ~1 MiB valid line in ${size}-byte chunks is examined exactly once, byte for byte`, async () => {
      const t = build("plan");
      const outcome = t.start(); await installed(t);
      const big = bigFrameLine(1024 * 1024);
      const init = lineOf(initFrame());
      const result = lineOf(resultFrame(VERDICT.plan));
      const input = init + big + result;
      await feed(t, bytes(input), size);
      t.child.source.end();
      assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
      const stats = t.guards[0]!.stats;
      assert.equal(stats.bytesIn, bytes(input).length);
      assert.equal(stats.bytesExamined, bytes(input).length - 3, "every byte but the three LF terminators, once");
      assert.equal(stats.heldBytesMax, bytes(big).length - 1, "the whole big line was held as one line");
    });
  }

  it("memory: a line near the cap in 1-byte chunks uses one line buffer, at most twice the cap, and heap that does not grow with the chunk count", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    const line = bigFrameLine(CAP - 4096);
    const tailStart = bytes(line).length - 2000;
    await feed(t, bytes(lineOf(initFrame())));
    collect();
    const before = process.memoryUsage().heapUsed;
    await feed(t, bytes(line).subarray(0, tailStart), 1);
    const guard = t.guards[0]!;
    await until(() => guard.stats.heldBytes > tailStart - 3 * CHUNK, "nearly the whole line to be held");
    collect();
    const growth = process.memoryUsage().heapUsed - before;
    const stats = guard.stats;
    assert.ok(stats.heldBytes > 3 * 1024 * 1024, `held ${stats.heldBytes}`);
    assert.equal(stats.lineBuffers, 1);
    assert.equal(stats.lineBuffersMax, 1, "one line buffer, never a list of chunks");
    assert.ok(stats.capacity <= 2 * CAP && stats.capacityMax <= 2 * CAP, `capacity ${stats.capacityMax}`);
    assert.ok(stats.allocations <= 16, `a doubling buffer allocates about log2 of the cap, got ${stats.allocations}`);
    assert.ok(growth < 24 * 1024 * 1024, `heap grew by ${growth} bytes over ${tailStart} one-byte chunks`);
    await feed(t, bytes(line).subarray(tailStart));
    await feed(t, bytes(lineOf(resultFrame(VERDICT.plan))));
    t.child.source.end();
    assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
    assert.equal(guard.stats.lineBuffers, 0);
  });

  it("bounded buffering: an over-cap line in 64 KiB chunks holds at most 4 MiB + 64 KiB, and the refusal fires inside the crossing chunk", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    const init = lineOf(initFrame());
    await feed(t, bytes(init));
    const guard = t.guards[0]!;
    await until(() => guard.stats.bytesIn === bytes(init).length, "the init line");
    const before = guard.stats.bytesIn;
    const over = bytes(`{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"${"a".repeat(CAP)}"}\n`);
    let at = 0;
    let atRefusal = -1;
    for (; at < over.length && atRefusal < 0; at += CHUNK) {
      t.child.source.write(over.subarray(at, at + CHUNK));
      await tick();
      await tick();
      if (guard.destroyed) atRefusal = guard.stats.bytesIn - before;
    }
    assert.ok(atRefusal > 0, "the refusal fired");
    assert.ok(atRefusal <= CAP + CHUNK, `refused after ${atRefusal} bytes of the line`);
    assert.ok(atRefusal > CAP, "and not before the cap was crossed");
    assert.ok(guard.stats.heldBytesMax <= CAP + CHUNK, `held ${guard.stats.heldBytesMax}`);
    assert.equal(guard.stats.heldBytes, 0);
    assert.equal(guard.stats.bytesExamined - (bytes(init).length - 1), CAP, "the scanner examined the cap and not a byte more");
    t.child.source.write(over.subarray(at));
    await refusedWith(outcome, "plan");
    assert.equal(guard.stats.bytesIn - before, atRefusal, "nothing was received after the refusal");
  });

  it("backpressure: with the reader paused the child's write() returns false, the source pauses, and what is buffered stays bounded; on resume it drains with no loss", async () => {
    let open = (): void => {};
    const t = build("plan", { plan: { gate: new Promise<void>((resolve) => { open = resolve; }) } });
    const outcome = t.start(); await installed(t);
    const guard = t.guards[0]!;
    const per = 2900;
    const block = bytes(keepAlive.repeat(per));
    let writes = 0;
    let refusedAt = -1;
    while (writes < 400 && refusedAt < 0) {
      if (!t.child.source.write(block)) refusedAt = writes;
      writes++;
      await tick();
    }
    assert.ok(refusedAt >= 0 && refusedAt < 32, `write() returned false after ${refusedAt} blocks`);
    await sleep(20);
    assert.equal(t.child.source.isPaused(), true, "pipe paused the child's stdout");
    const buffered = guard.stats.heldBytes + guard.readableLength + guard.writableLength;
    assert.ok(buffered <= 8 * CHUNK, `held + readable + writable = ${buffered}`);
    assert.equal(t.seen.lines.length, 0, "the reader has read nothing");
    const sentBeforeResume = writes;
    // Resume: feed the rest, then the init and result, and count every line out.
    const extra = 20;
    open();
    for (let i = 0; i < extra; i++) await feed(t, block);
    await feed(t, bytes(lineOf(initFrame()) + lineOf(resultFrame(VERDICT.plan))));
    t.child.source.end();
    assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
    assert.equal(t.seen.lines.length, (sentBeforeResume + extra) * per + 2, "no line was lost");
  });
});

describe("stdout structure: a line over a bound is never forwarded, though under 4 MiB", () => {
  const OVER: Array<[string, string]> = [
    ["the node budget", resultWith(zeros(70_000)) + "\n"],
    ["the depth budget", resultWith(deepArray(70)) + "\n"],
    ["the 4 MiB cap", `{"type":"result","subtype":"success","is_error":false,"num_turns":1,"result":"${"a".repeat(CAP)}"}\n`],
  ];
  for (const [name, text] of OVER) {
    it(`over ${name}: no frame, no usage, no projection; the fixed model error`, async () => {
      const t = build("plan");
      const outcome = t.start(); await installed(t);
      await feed(t, bytes(lineOf(initFrame())));
      await feed(t, bytes(text));
      t.child.source.end();
      await refusedWith(outcome, "plan");
      assert.deepEqual(t.seen.frames.map((f) => f["type"]), ["system"], "only the init frame was ever delivered");
      assertNoFrameUsage(t);
    });
  }

  it("realistic large frames pass: a 1 MiB tool result and a wide, shallow frame", async () => {
    for (const stage of STAGES) {
      const t = build(stage);
      const outcome = t.start(); await installed(t);
      const wide = { type: "user", parent_tool_use_id: null, message: { content: Array.from({ length: 2000 }, (_, i) => ({ type: "text", text: `block ${i}` })) } };
      await feed(t, bytes(lineOf(initFrame()) + lineOf(userFrame("b".repeat(1024 * 1024))) + lineOf(wide) + lineOf(resultFrame(VERDICT[stage]))));
      t.child.source.end();
      assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT[stage] });
      assert.equal(t.warns.length, 0);
    }
  });
});
