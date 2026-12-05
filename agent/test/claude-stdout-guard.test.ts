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
import { spawn } from "node:child_process";
import { EventEmitter, getEventListeners } from "node:events";
import { PassThrough, type Readable, type Writable } from "node:stream";
import readline from "node:readline";
import v8 from "node:v8";
import vm from "node:vm";
import type { Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import { ClaudeStdoutGuard, type StdoutRefusal } from "../src/claude-stdout-guard.js";
import { CrossCheckConfinementError } from "../src/cross-check-confinement.js";
import { crossCheckDiagnostic } from "../src/cross-check-diagnostic.js";
import { CrossCheckMalformedError } from "../src/codex/cross-check.js";
import { CrossCheckCheckerUnavailableError } from "../src/codex/model-rejection.js";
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

/** The smallest line buffer the guard allocates (MIN_LINE_CAPACITY of the guard): what a short line may cost. */
const MIN_BUFFER = 1024;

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
/**
 * Line `i` of a corpus of DISTINCT, fixed-width keep_alive frames. A line that is merged with, or overwritten by, its neighbour
 * is then not the line that was sent, which a corpus of identical lines can never show.
 */
const indexed = (i: number): string => lineOf({ type: "keep_alive", n: String(i).padStart(6, "0") });
const INDEXED_WIDTH = indexed(0).length;
/** `undefined` when `got[0, count)` are exactly lines 0..count-1 of the indexed corpus; else the first difference, cut short, so a failure never prints the corpus. */
function firstMismatch(got: readonly string[], count: number): string | undefined {
  if (got.length < count) return `only ${got.length} of ${count} lines arrived`;
  for (let i = 0; i < count; i++) {
    const want = indexed(i).trimEnd();
    if (got[i] !== want) return `line ${i}: got ${JSON.stringify(got[i]!.slice(0, 90))}, want ${JSON.stringify(want)}`;
  }
  return undefined;
}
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

describe("ClaudeStdoutGuard: lines end where readline's do (LF, CRLF and a lone CR; U+2028 and U+2029 are refused below)", () => {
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

describe("ClaudeStdoutGuard: U+2028 and U+2029, where readline also splits, are refused wherever they sit", () => {
  const SENTINEL = '{"after":true}';
  const SEPARATORS = ["\u2028", "\u2029"];
  /** A name for a test or a message: the two separators spelled out, never raw. */
  const show = (text: string): string => JSON.stringify(text).replace(/[\u2028\u2029]/g, (c) => `\\u${c.charCodeAt(0).toString(16)}`);

  /** `data` cut in two at every position, and in three at every pair of positions. */
  function* cuts(data: Buffer): Generator<Buffer[]> {
    for (let i = 1; i < data.length; i++) yield [data.subarray(0, i), data.subarray(i)];
    for (let i = 1; i < data.length; i++) for (let j = i + 1; j < data.length; j++) yield [data.subarray(0, i), data.subarray(i, j), data.subarray(j)];
  }

  /** Feed `SENTINEL`, then `data` as `chunks` (an LF after it when `terminated`), then `SENTINEL` again. */
  async function drive(chunks: readonly Uint8Array[], terminated: boolean): Promise<GuardRig & { error: unknown }> {
    return pump([bytes(`${SENTINEL}\n`), ...chunks, ...(terminated ? [bytes("\n")] : []), bytes(`${SENTINEL}\n`)]);
  }

  it("readline on this Node splits a line at U+2028 and at U+2029 (the pin: if this fails, the refusal below needs a second look)", async () => {
    for (const sep of SEPARATORS) assert.deepEqual(await readlineLines([bytes(`a${sep}b`)]), ["a", "b"], show(sep));
  });

  it("the exploit shape is refused: a string holding a separator, a million opens and closes, a separator, and the string's end", async () => {
    for (const sep of SEPARATORS) {
      const line = bytes(`["${sep}${"[".repeat(1_000_000)}${"]".repeat(1_000_000)}${sep}"]\n`);
      const chunks: Buffer[] = [];
      for (let at = 0; at < line.length; at += CHUNK) chunks.push(line.subarray(at, at + CHUNK));
      const got = await drive(chunks, false);
      assert.deepEqual(got.refusals, ["line_separator"], show(sep));
      assert.deepEqual(got.lines, [SENTINEL], "neither the line nor anything after it reaches the reader");
      assert.ok(got.error instanceof Error);
      assert.equal(got.guard.destroyed, true);
      assert.equal(got.guard.stats.heldBytes, 0);
    }
  });

  const INSIDE_A_STRING = ['["a\u2028b"]', '"\u2028"', '"x\u2028"', '"\u2028y"', '"\u2028\u2028"', '{"k":"v\u2028","j":1}', '["a\u2029b"]', '"\u2029"', '"x\u2029"'];
  for (const line of INSIDE_A_STRING) {
    it(`refuses ${show(line)}, however it is chunked and whether or not it ends in an LF`, async () => {
      const data = bytes(line);
      let cases = 0;
      for (const terminated of [true, false]) {
        for (const chunks of [[data], ...cuts(data)]) {
          const got = await drive(chunks, terminated);
          cases++;
          if (JSON.stringify(got.refusals) !== '["line_separator"]' || got.lines.length !== 1) {
            assert.fail(`cut ${chunks.map((c) => c.length).join("+")}, terminated ${terminated}: refusals ${JSON.stringify(got.refusals)}, ${got.lines.length} lines`);
          }
          assert.equal(got.lines[0], SENTINEL);
        }
      }
      assert.ok(cases > 20, `${cases} cases`);
    });
  }

  it("refuses a separator outside any string, at top level, before and after a value, however it is chunked", async () => {
    for (const line of ['{"a":1}\u2028{"b":2}', '\u2028{"a":1}', '{"a":1}\u2029', '\u2029']) {
      for (const chunks of [[bytes(line)], ...cuts(bytes(line))]) {
        const got = await drive(chunks, true);
        assert.equal(got.refusals.length, 1, `${show(line)} cut ${chunks.map((c) => c.length).join("+")}: ${JSON.stringify(got.refusals)}`);
        assert.deepEqual(got.lines, [SENTINEL]);
      }
    }
  });

  it("refuses the separator's bytes however the rest of the line is built: a lead byte repeated, a stray 80 before it", async () => {
    for (const raw of [[0x22, 0xe2, 0xe2, 0x80, 0xa8, 0x22], [0x22, 0xe2, 0x80, 0xe2, 0x80, 0xa9, 0x22], [0x22, 0xe2, 0xe2, 0xe2, 0x80, 0xa8]]) {
      for (const chunks of [[Buffer.from(raw)], ...cuts(Buffer.from(raw))]) {
        const got = await drive(chunks, true);
        assert.deepEqual(got.refusals, ["line_separator"], `${Buffer.from(raw).toString("hex")} cut ${chunks.map((c) => c.length).join("+")}`);
      }
    }
  });

  it("accepts the near misses of the separator's bytes: U+2027, U+202A, U+2128, U+2000, U+2080 and a CRLF-ended blank", async () => {
    const got = await pump([bytes('"a\u2027"\n'), bytes('"\u202a"\n'), bytes('"\u2128"\n'), bytes('"\u2000"\n'), bytes('"\u2080"\n'), bytes("\r\n"), bytes('"é"\n')]);
    assert.deepEqual(got.refusals, []);
    assert.equal(got.lines.length, 7);
  });

  it("the escaped form is accepted: backslash, u, 2028 inside a JSON string is ASCII and splits nothing", async () => {
    for (const escaped of ['"\\u2028"', '"\\u2029"', '["a\\u2028b","c\\u2029d"]']) {
      const got = await pump([bytes(`${escaped}\n${SENTINEL}\n`)]);
      assert.deepEqual(got.lines, [escaped, SENTINEL], escaped);
      assert.deepEqual(got.refusals, []);
    }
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

/** Destroy the fake child's stdout (it is the child exiting and draining) and wait for its 'close'. Not `events.once`: that adds an 'error' listener of its own. */
async function closedChildStdout(t: Built): Promise<void> {
  const source = t.child.source;
  if (source.closed) return;
  const closing = new Promise<void>((resolve) => { source.once("close", () => { resolve(); }); });
  source.destroy();
  await within(closing, "the child's stdout to close");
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
    const usage = { input_tokens: 17, output_tokens: 3 };
    t.child.source.write(bytes(lineOf({ ...resultFrame(VERDICT.plan), usage }) + "{bad\n"));
    await refusedWith(outcome, "plan");
    assert.ok(t.seen.frames.some((f) => f["type"] === "result"), "the result frame was forwarded before the bad line");
    assert.deepEqual(t.usage.find((u) => u["event"] === "result")?.["usage"], usage,
      "the SDK result was processed, not replaced by the cleanup usage frame");
  });
});

describe("a refusal never relabels a failure the worker classified from an earlier frame", () => {
  const assistantError = (error: string): Record<string, unknown> => ({ type: "assistant", parent_tool_use_id: null, error, message: { content: [] } });
  const pinnedModel = (stage: Stage): ClaimResponse => {
    const pinned = claim(stage);
    (pinned.cross_check as unknown as Record<string, unknown>)["model_source"] = "pin";
    return pinned;
  };

  /** The frames and the refused line go to the child's stdout in ONE write: the guard refuses with the earlier frames already forwarded. */
  async function failedWith(stage: Stage, frames: Array<Record<string, unknown>>, over: { claim?: ClaimResponse } = {}): Promise<{ t: Built; error: unknown; code: string }> {
    const t = build(stage, over);
    const outcome = t.start(); await installed(t);
    t.child.source.write(bytes(frames.map(lineOf).join("") + "garbage after the frames\n"));
    const got = await within(outcome, "the check");
    assert.equal(got.ok, false, "the check must fail");
    if (got.ok) assert.fail("the check must fail");
    assert.equal(t.guards[0]!.destroyed, true, "the guard did refuse the line");
    assert.deepEqual(t.warns.map((w) => w?.["reason"]), ["syntax"], "and the refusal was recorded");
    return { t, error: got.error, code: got.code };
  }

  for (const stage of STAGES) {
    it(`${stage}: an init listing an extra tool, then a garbage line in one chunk, is the confinement refusal (init_tools), not a stdout refusal`, async () => {
      const { error } = await failedWith(stage, [{ ...initFrame(), tools: ["Read", "Grep", "Glob", "Bash"] }]);
      assert.ok(error instanceof CrossCheckConfinementError, String(error));
      assert.equal(error.subreason, "init_tools");
    });

    it(`${stage}: a result with no init before it (no_init) before a garbage line keeps its class`, async () => {
      const { error } = await failedWith(stage, [resultFrame(VERDICT[stage])]);
      assert.ok(error instanceof CrossCheckConfinementError, String(error));
      assert.equal(error.subreason, "no_init");
    });

    it(`${stage}: a malformed result (structured output retries exhausted) before a garbage line keeps its class`, async () => {
      const { error } = await failedWith(stage, [initFrame(), { type: "result", subtype: "error_max_structured_output_retries", is_error: true, num_turns: 1 }]);
      assert.ok(error instanceof CrossCheckMalformedError, String(error));
    });

    it(`${stage}: a pinned model the provider does not know (checker unavailable) before a garbage line keeps its class`, async () => {
      const { error } = await failedWith(stage, [initFrame(), assistantError("model_not_found")], { claim: pinnedModel(stage) });
      assert.ok(error instanceof CrossCheckCheckerUnavailableError, String(error));
    });

    it(`${stage}: a branded execution error (provider_error) before a garbage line keeps its code`, async () => {
      const { code, error } = await failedWith(stage, [initFrame(), assistantError("rate_limit")]);
      assert.equal(code, "provider_error");
      assert.equal(crossCheckDiagnostic(error, stage, "claude").provider_class, "rate_limit");
    });

    it(`${stage}: an unbranded assistant error (an untyped failure) before a garbage line is replaced by the stdout refusal`, async () => {
      const { code } = await failedWith(stage, [initFrame(), assistantError("not-a-pinned-error-literal")]);
      assert.equal(code, "provider_stdout_refused");
    });
  }

  it("the end of a stream with no result (transport_ended) is replaced by a refusal that came with it: the reader closed, then a refused line", async () => {
    let release = (): void => {};
    const t = build("plan", { plan: { afterClose: new Promise<void>((resolve) => { release = resolve; }) } });
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    await until(() => t.seen.lines.length === 1, "the init line");
    t.seen.rl!.close();
    await until(() => t.seen.sdkEnded, "the reader to close");
    t.child.source.write(bytes("{bad\n"));
    await until(() => t.guards[0]!.destroyed, "the refusal");
    release();
    await refusedWith(outcome, "plan");
  });

  it("an error the worker only looks like it classified is not trusted: a lookalike (the same message and class, never branded) is replaced", async () => {
    // A plain Error with the text of a branded one: the SDK may copy or replace text, so text is never the test.
    const t = build("plan", { plan: { afterClose: Promise.resolve() } });
    const outcome = t.start(); await installed(t);
    t.child.emit("error", Object.assign(new Error("cross-check model error"), { name: "CrossCheckConfinementError", subreason: "init_tools" }));
    t.child.source.write(bytes("garbage\n"));
    await refusedWith(outcome, "plan");
  });

  it("an untyped transport error (the child's own 'error') with the refusal flag set is the stdout refusal", async () => {
    let release = (): void => {};
    const t = build("plan", { plan: { afterClose: new Promise<void>((resolve) => { release = resolve; }) } });
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    await until(() => t.seen.lines.length === 1, "the init line");
    t.child.emit("error", new Error("write EPIPE"));
    await until(() => t.seen.sdkEnded, "the reader to close");
    t.child.source.write(bytes("garbage after the transport error\n"));
    await until(() => t.guards[0]!.destroyed, "the refusal");
    release();
    const got = await within(outcome, "the check");
    assert.equal(got.ok, false);
    if (!got.ok) {
      assert.equal(got.code, "provider_stdout_refused");
      assert.equal(String((got.error as Error).message).includes("EPIPE"), false, "the transport error's text is not what the check fails with");
    }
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
        // The child's stdout outlives the guard until the child exits and drains: until it closes, a no-op 'error' listener stands in for the guard's own.
        if (cause !== "stdout error") assert.equal(t.child.source.listenerCount("error"), base.error + 1, "one parked 'error' listener, no more");
        await closedChildStdout(t);
        assert.deepEqual(
          { data: t.child.source.listenerCount("data"), end: t.child.source.listenerCount("end"), error: t.child.source.listenerCount("error"), close: t.child.source.listenerCount("close") },
          { data: base.data, end: base.end, error: base.error, close: base.close }, "once it has closed, the child's stdout is back to its pre-wrap listeners");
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
  it("after teardown the child's stdout keeps a no-op 'error' listener until 'close': a late stdout error raises no uncaught exception, and the listener is gone at 'close'", async () => {
    const probe = unhandledProbe();
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    await until(() => t.seen.lines.length === 1, "the init line");
    t.child.source.write(bytes("garbage\n"));
    await refusedWith(outcome, "plan");
    assert.equal(t.guards[0]!.destroyed, true);
    const source = t.child.source;
    const base = t.seen.base!;
    assert.equal(source.closed, false, "the child's stdout is still live");
    assert.equal(source.listenerCount("error"), base.error + 1, "a no-op listener stands in for the guard's own");
    assert.equal(source.listenerCount("close"), base.close + 1, "and one 'close' listener removes it");
    const closing = new Promise<void>((resolve) => { source.once("close", () => { resolve(); }); });
    source.destroy(new Error("EIO: read failed after the guard was gone"));
    await within(closing, "the child's stdout to close");
    assert.equal(source.listenerCount("error"), base.error, "the parked listener is gone at 'close'");
    assert.equal(source.listenerCount("close"), base.close);
    assert.deepEqual(await probe.stop(), [], "the late error was handled, not uncaught");
  });

  it("the same for a late error emitted straight on the child's stdout, after an abort", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    await feed(t, bytes(lineOf(initFrame())));
    t.controller.abort(new Error("cross-check timed out"));
    await within(outcome, "the check");
    assert.equal(t.guards[0]!.destroyed, true);
    assert.doesNotThrow(() => t.child.source.emit("error", new Error("late error on the child's stdout")));
    await closedChildStdout(t);
    assert.equal(t.child.source.listenerCount("error"), t.seen.base!.error);
  });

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

  it("a stdout destroyed with an error and a guard destroyed in the same synchronous segment: the stream is already `closed`, its error is one tick away, and it is handled", async () => {
    const probe = unhandledProbe();
    const source = new PassThrough();
    const baseError = source.listenerCount("error");
    const baseClose = source.listenerCount("close");
    const abort = new AbortController();
    const guard = new ClaudeStdoutGuard(source, abort.signal, () => {});
    const closing = new Promise<void>((resolve) => { source.once("close", () => { resolve(); }); });
    source.destroy(new Error("EIO: read failed"));
    assert.equal(source.closed, true, "the pin's premise: `closed` is set now, while the destroy error is still to be emitted");
    abort.abort();
    assert.equal(guard.destroyed, true);
    assert.equal(source.listenerCount("error"), baseError + 1, "a no-op listener is parked for the error that is still to come");
    await within(closing, "the child's stdout to close");
    assert.equal(source.listenerCount("error"), baseError, "and gone at 'close'");
    assert.equal(source.listenerCount("close"), baseClose, "with the guard's own 'close' listener");
    assert.deepEqual(await probe.stop(), [], "the destroy error was handled, not uncaught");
  });

  it("a guard destroyed AFTER the child's stdout has emitted 'close' parks no listener: nothing is left to take it off again", async () => {
    const probe = unhandledProbe();
    const source = new PassThrough();
    const baseError = source.listenerCount("error");
    const baseClose = source.listenerCount("close");
    const abort = new AbortController();
    const guard = new ClaudeStdoutGuard(source, abort.signal, () => {});
    const closing = new Promise<void>((resolve) => { source.once("close", () => { resolve(); }); });
    source.destroy();
    await within(closing, "the child's stdout to close");
    assert.equal(guard.destroyed, false, "the pin's premise: the guard outlives the close of the stdout it reads");
    assert.equal(source.listenerCount("close"), baseClose, "the guard's own 'close' listener took itself off at the close");
    abort.abort();
    assert.equal(guard.destroyed, true);
    assert.equal(source.listenerCount("error"), baseError, "no no-op 'error' listener stays on a stream that has already closed");
    assert.equal(source.listenerCount("close"), baseClose);
    assert.deepEqual(await probe.stop(), []);
  });

  it("the same on a real child's stdout: destroy(error) and abort in one synchronous segment raise no uncaught exception", async () => {
    const probe = unhandledProbe();
    const child = spawn(process.execPath, ["-e", "setInterval(() => {}, 1000)"], { stdio: ["ignore", "pipe", "ignore"] });
    const exited = new Promise<void>((resolve) => { child.once("exit", () => { resolve(); }); });
    try {
      const stdout = child.stdout!;
      const abort = new AbortController();
      const guard = new ClaudeStdoutGuard(stdout, abort.signal, () => {});
      const closing = new Promise<void>((resolve) => { stdout.once("close", () => { resolve(); }); });
      stdout.destroy(new Error("EIO: read failed"));
      abort.abort();
      assert.equal(guard.destroyed, true);
      await within(closing, "the child's stdout to close");
    } finally {
      child.kill();
      await within(exited, "the child to exit");
    }
    assert.deepEqual(await probe.stop(), [], "the destroy error was handled, not uncaught");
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

  for (const [name, unit] of [["a lone CR", "1\r"], ["an LF", "1\n"], ["a CRLF", "1\r\n"], ["alternating CR and LF", "1\r1\n"]] as const) {
    it(`linear search: 1 MiB of lines ended by ${name}, in 64 KiB chunks, is searched for terminators at most twice over, however many lines`, async () => {
      const data = bytes(unit.repeat(Math.ceil((1024 * 1024) / unit.length)));
      const source = new PassThrough();
      const guard = new ClaudeStdoutGuard(source, new AbortController().signal, () => {});
      const closed = new Promise<void>((resolve) => { guard.once("close", () => { resolve(); }); });
      guard.resume();
      for (let at = 0; at < data.length; at += CHUNK) {
        if (!source.write(data.subarray(at, at + CHUNK))) await within(new Promise<void>((resolve) => { source.once("drain", () => { resolve(); }); }), "drain");
      }
      source.end();
      await within(closed, "the guard to close");
      const stats = guard.stats;
      assert.equal(stats.bytesIn, data.length);
      assert.equal(guard.destroyed, true);
      assert.ok(stats.searchedBytes >= stats.bytesIn, `searched ${stats.searchedBytes} for ${stats.bytesIn} bytes: the counter is live`);
      // One native pass per terminator kind: each search starts where the last one ended and a kind with no more hits in the chunk is not searched again.
      assert.ok(stats.searchedBytes <= 2 * stats.bytesIn + 1024, `searched ${stats.searchedBytes} bytes for ${stats.bytesIn}: more than two passes means a terminator is searched for again and again`);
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

  it("one reusable line buffer: 2000 distinct short lines, each cut across two chunks, are handed on as copies, each exactly as sent, and cost one allocation", async () => {
    const data = bytes(Array.from({ length: 2000 }, (_, i) => indexed(i)).join(""));
    const chunks: Buffer[] = [];
    for (let at = 0; at < data.length; at += INDEXED_WIDTH - 1) chunks.push(data.subarray(at, at + INDEXED_WIDTH - 1));
    const got = await pump(chunks);
    assert.deepEqual(got.refusals, []);
    assert.equal(got.lines.length, 2000);
    assert.equal(firstMismatch(got.lines, 2000), undefined, "every line arrived whole, and as itself");
    const stats = got.guard.stats;
    assert.equal(stats.allocations, 1, `the one buffer was reused, got ${stats.allocations} allocations`);
    assert.equal(stats.lineBuffersMax, 1);
    assert.ok(stats.capacityMax <= 2 * MIN_BUFFER, `a short line never grew the buffer: ${stats.capacityMax}`);
  });

  it("a line handed on is a copy: six distinct lines, each cut across two chunks and all queued before the reader reads, arrive exactly as sent", async () => {
    const source = new PassThrough();
    const guard = new ClaudeStdoutGuard(source, new AbortController().signal, () => {});
    const sent = Array.from({ length: 6 }, (_, i) => indexed(i));
    for (const line of sent) {
      const cut = Math.floor(line.length / 2);
      source.write(bytes(line.slice(0, cut)));
      source.write(bytes(line.slice(cut)));
    }
    const total = bytes(sent.join("")).length;
    // Nothing reads the guard yet: every line sits in its readable queue, while the one line buffer has been refilled by the lines after it.
    await until(() => guard.readableLength === total, "all six lines to be queued behind the guard");
    const rl = readline.createInterface({ input: guard });
    const lines: string[] = [];
    const finished = (async () => { for await (const line of rl) lines.push(line); })();
    source.end();
    await within(finished, "the reader");
    assert.equal(lines.length, 6);
    assert.equal(firstMismatch(lines, 6), undefined, "each queued line is the line that was sent: a queued line is a copy, never a view of the line buffer");
    assert.equal(guard.stats.allocations, 1);
  });

  it("an idle guard keeps no big buffer: a line that grew the buffer past 64 KiB lets it go once the line is out, and the next line starts again", async () => {
    const t = build("plan");
    const outcome = t.start(); await installed(t);
    const guard = t.guards[0]!;
    await feed(t, bytes(lineOf(initFrame()) + bigFrameLine(300 * 1024)), 50_000);
    await until(() => guard.stats.allocations > 0 && guard.stats.heldBytes === 0, "the big line to be out");
    assert.ok(guard.stats.capacityMax >= 300 * 1024, `the buffer grew to ${guard.stats.capacityMax}`);
    assert.equal(guard.stats.lineBuffers, 0, "and was let go");
    await feed(t, bytes(lineOf(resultFrame(VERDICT.plan)).slice(0, 10)));
    assert.equal(guard.stats.lineBuffers, 1);
    assert.ok(guard.stats.capacity <= 2 * MIN_BUFFER, `the next line's buffer is small again: ${guard.stats.capacity}`);
    await feed(t, bytes(lineOf(resultFrame(VERDICT.plan)).slice(10)));
    t.child.source.end();
    assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
  });

  /** A reader that never reads, a child that keeps writing until write() says stop: how much ArrayBuffer memory the guard pins. */
  async function pausedReaderGrowth(shape: "spanning" | "whole"): Promise<{ growth: number; buffered: number; lines: number }> {
    let open = (): void => {};
    const t = build("plan", { plan: { gate: new Promise<void>((resolve) => { open = resolve; }) } });
    const outcome = t.start(); await installed(t);
    const guard = t.guards[0]!;
    const per = shape === "spanning" ? 20_000 : Math.floor(63_800 / INDEXED_WIDTH);
    // One block per round, each a run of the next `per` DISTINCT lines (the corpus goes on across rounds), so a line the guard merged or overwrote is not the line that was sent.
    const blockOf = (round: number): Buffer => bytes(Array.from({ length: per }, (_, j) => indexed(round * per + j)).join(""));
    let block = blockOf(0);
    const size = shape === "spanning" ? INDEXED_WIDTH - 1 : block.length;
    collect();
    const before = process.memoryUsage().arrayBuffers;
    let sent = 0;
    let rounds = 0;
    let stopped = false;
    // Every chunk a view of `block` ("spanning"), or a fresh copy of it ("whole"): what the guard pins is then what it allocated or kept.
    while (!stopped && rounds < 200) {
      for (let at = 0; at < block.length && !stopped; at += size) {
        const piece = shape === "spanning" ? block.subarray(at, at + size) : Buffer.from(block.subarray(at, at + size));
        if (!t.child.source.write(piece)) stopped = true;
        sent += piece.length;
      }
      rounds++;
      if (!stopped) block = blockOf(rounds);
      await tick();
    }
    const cutAt = sent % INDEXED_WIDTH;
    const queued = Math.ceil(sent / INDEXED_WIDTH);
    assert.ok(stopped, "write() returned false");
    await sleep(20);
    assert.equal(t.child.source.isPaused(), true, "pipe paused the child's stdout");
    collect();
    const growth = process.memoryUsage().arrayBuffers - before;
    const buffered = guard.stats.heldBytes + guard.readableLength + guard.writableLength;
    assert.equal(t.seen.lines.length, 0, "the reader has read nothing");
    // Resume: the rest of the line the last write cut, then the init and the result; what was queued drains with no line lost.
    open();
    t.child.source.write(bytes((cutAt === 0 ? "" : indexed(queued - 1).slice(cutAt)) + lineOf(initFrame()) + lineOf(resultFrame(VERDICT.plan))));
    t.child.source.end();
    assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT.plan });
    const lines = t.seen.lines.length - 2;
    assert.equal(lines, queued, "no line was lost");
    assert.equal(firstMismatch(t.seen.lines, queued), undefined, "every queued line arrived as itself, in order");
    assert.equal(t.seen.lines[queued], JSON.stringify(initFrame()), "and the init and the result follow them");
    return { growth, buffered, lines };
  }

  for (const [shape, name] of [["spanning", "many short lines, each spanning a chunk boundary"], ["whole", "whole lines in 64 KiB chunks (slices of the chunk: what is pinned is the chunk)"]] as const) {
    it(`backpressure bounds ArrayBuffer memory, not only queue lengths: a paused reader behind ${name}`, async () => {
      const { growth, buffered, lines } = await pausedReaderGrowth(shape);
      assert.ok(buffered > 0 && buffered <= 8 * CHUNK, `held + readable + writable = ${buffered}`);
      assert.ok(lines > 0);
      // About what is buffered (the whole shape also pins the chunks the source itself still holds), never a buffer per line: that was 1 KiB for each of the ~3000 queued lines.
      assert.ok(growth <= 10 * CHUNK, `ArrayBuffers grew by ${growth} bytes for ${buffered} bytes buffered`);
    });
  }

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
      const large = userFrame("b".repeat(1024 * 1024));
      await feed(t, bytes(lineOf(initFrame()) + lineOf(large) + lineOf(wide) + lineOf(resultFrame(VERDICT[stage]))));
      t.child.source.end();
      assert.deepEqual(await within(outcome, "the check"), { ok: true, text: VERDICT[stage] });
      assert.deepEqual(t.seen.frames.filter((frame) => frame["type"] === "user"), [large, wide]);
      assert.equal(t.warns.length, 0);
    }
  });
});
