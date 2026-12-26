// The settings-delivery comparison helpers, against a fake SDK query, fake spawns and injected kill/presence
// functions: no real CLI and no real process group are involved.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import type { Options as SdkOptions, SpawnedProcess, SpawnOptions } from "@anthropic-ai/claude-agent-sdk";
import { checkerSurface } from "../src/claude-cross-check.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { classifySettingsTransport, initSurface, runArm, runComparison } from "./claude-settings-delivery-compare.js";
import type { ArmSuccess, RunArmDeps } from "./claude-settings-delivery-compare.js";

const SETTINGS_JSON = JSON.stringify({ enabledPlugins: { "cc-plugin-verbs@builtin": false } });
const ARGV_ARGS = ["--output-format", "stream-json", "--settings", SETTINGS_JSON, "--await-initialize"];
const INIT_ARGS = ["--output-format", "stream-json", "--initialize-fields=settings,hooks", "--await-initialize"];
const CLI = "2.1.358";
const VERBS = "cc-plugin-verbs@builtin";

describe("classifySettingsTransport", () => {
  it("accepts the argv forms: split and equals", () => {
    assert.equal(classifySettingsTransport(["--settings", SETTINGS_JSON]), "argv");
    assert.equal(classifySettingsTransport([`--settings=${SETTINGS_JSON}`, "--await-initialize"]), "argv");
    // An initialize-fields list that does not carry settings does not turn argv delivery into something else.
    assert.equal(classifySettingsTransport(["--settings", SETTINGS_JSON, "--initialize-fields=hooks"]), "argv");
  });

  it("accepts the initialize forms: equals, split, and settings among other fields", () => {
    assert.equal(classifySettingsTransport(["--initialize-fields=settings", "--await-initialize"]), "initialize");
    assert.equal(classifySettingsTransport(["--initialize-fields", "settings", "--await-initialize"]), "initialize");
    assert.equal(classifySettingsTransport(["--initialize-fields=hooks,settings,agents"]), "initialize");
  });

  it("refuses every ambiguous or absent encoding", () => {
    const cases: Array<[string, string[]]> = [
      ["duplicate --settings", ["--settings", SETTINGS_JSON, `--settings=${SETTINGS_JSON}`]],
      ["--settings that is not JSON", ["--settings", "not json"]],
      ["--settings that is a JSON array", ["--settings", "[]"]],
      ["--settings that is JSON null", ["--settings", "null"]],
      ["repeated --initialize-fields", ["--initialize-fields=settings", "--initialize-fields=hooks"]],
      ["duplicate settings entry in the list", ["--initialize-fields=settings,settings"]],
      ["both encodings", ["--settings", SETTINGS_JSON, "--initialize-fields=settings"]],
      ["--await-initialize alone", ["--await-initialize"]],
      ["neither", ["--output-format", "stream-json"]],
      ["split --settings with no value", ["--output-format", "stream-json", "--settings"]],
      ["split --initialize-fields with no value", ["--initialize-fields"]],
      ["settings value consumed as the value, not as a flag", ["--settings", "--initialize-fields=settings"]],
      ["argv with a repeated --initialize-fields naming other fields", ["--settings", SETTINGS_JSON, "--initialize-fields=hooks", "--initialize-fields=agents"]],
      ["argv with a split --initialize-fields followed by an option", ["--settings", SETTINGS_JSON, "--initialize-fields", "--await-initialize"]],
      ["split --initialize-fields followed by an option", ["--initialize-fields", "--settings=x"]],
    ];
    for (const [name, args] of cases) assert.equal(classifySettingsTransport(args), "mismatch", name);
  });
});

describe("initSurface", () => {
  const frame = { tools: ["Read", "Grep", "Read"], agents: [], skills: ["b", "a"], plugins: [{ name: "x", path: "builtin", source: VERBS }], mcp_servers: [{ name: "m" }] };

  it("sorts each list, keeps duplicates, and counts them", () => {
    const result = initSurface(frame);
    assert.ok(result.ok);
    assert.deepEqual(result.surface, { tools: ["Grep", "Read", "Read"], agents: [], skills: ["a", "b"], plugins: [VERBS], mcpServers: ["m"] });
    assert.deepEqual(result.counts, { tools: 3, agents: 0, skills: 2, plugins: 1, mcpServers: 1 });
  });

  it("treats an absent plugin list as empty, as checkIsolatedInit does", () => {
    for (const plugins of [undefined, null]) {
      const result = initSurface({ ...frame, plugins });
      assert.ok(result.ok && result.counts.plugins === 0);
    }
  });

  it("refuses a wrong shape in any of the five lists", () => {
    const bad: Array<Record<string, unknown>> = [
      { ...frame, tools: "Read" }, { ...frame, tools: [1] }, { ...frame, agents: undefined }, { ...frame, skills: [null] },
      { ...frame, plugins: "none" }, { ...frame, plugins: [{ name: "x" }] }, { ...frame, mcp_servers: undefined }, { ...frame, mcp_servers: [{ id: "m" }] },
    ];
    for (const b of bad) assert.deepEqual(initSurface(b), { ok: false, reason: "init_malformed" });
  });
});

interface FakeSpec {
  /** The CLI launches the fake performs on the first next(), as the real SDK transport does. */
  spawns?: Array<{ args: string[]; pid?: unknown }>;
  frames?: unknown[];
  /** Wait this long before the first frame. */
  delayMs?: number;
  /** After the frames: hang until the abort controller fires, instead of ending the stream. */
  hang?: boolean;
  returnStalls?: boolean;
  returnRejects?: boolean;
  returnMissing?: boolean;
  returnIncomplete?: boolean;
  onReturn?: () => void;
  /** During return(), attempt a CLI launch through the wrapped spawn (a launch racing the teardown). */
  spawnOnReturn?: boolean;
}

function initFrame(over: Record<string, unknown> = {}): Record<string, unknown> {
  return { type: "system", subtype: "init", claude_code_version: CLI, tools: ["Read", "Grep", "Glob"], agents: [], skills: [], plugins: [], mcp_servers: [], ...over };
}

function harness(spec: FakeSpec, mutate: Partial<RunArmDeps> = {}) {
  const calls: string[] = [];
  const received: SpawnOptions[] = [];
  const passed: SpawnOptions[] = [];
  /** Each spawn's args, copied before the wrapped callback ran: an in-place mutation shows up against these. */
  const snapshots: string[][] = [];
  const refused: unknown[] = [];
  let queries = 0;
  const abort = new AbortController();
  abort.signal.addEventListener("abort", () => calls.push("abort"));
  const base = (o: SpawnOptions): SpawnedProcess => {
    received.push(o);
    calls.push("spawn");
    const pid = (spec.spawns ?? []).length > 0 ? spec.spawns![received.length - 1]?.pid : undefined;
    return { pid } as unknown as SpawnedProcess;
  };
  const query = (({ options }: Parameters<SdkQueryFn>[0]) => {
    queries++;
    let started = false;
    let index = 0;
    const iterator = {
      async next(): Promise<IteratorResult<unknown>> {
        if (!started) {
          started = true;
          for (const s of spec.spawns ?? []) {
            const o: SpawnOptions = { command: "claude", args: s.args, env: {}, signal: new AbortController().signal };
            passed.push(o);
            snapshots.push([...o.args]);
            options.spawnClaudeCodeProcess!(o);
          }
          if (spec.delayMs) await new Promise((resolve) => setTimeout(resolve, spec.delayMs));
        }
        const frames = spec.frames ?? [];
        if (index < frames.length) return { done: false, value: frames[index++] };
        if (spec.hang) await new Promise<void>((resolve) => options.abortController!.signal.addEventListener("abort", () => resolve()));
        return { done: true, value: undefined };
      },
      async return(): Promise<IteratorResult<unknown>> {
        calls.push("return");
        spec.onReturn?.();
        if (spec.spawnOnReturn) {
          try { options.spawnClaudeCodeProcess!({ command: "claude", args: [...ARGV_ARGS], env: {}, signal: new AbortController().signal }); }
          catch (err) { refused.push(err); }
        }
        if (spec.returnStalls) await new Promise<never>(() => {});
        if (spec.returnRejects) throw new Error("iterator teardown failed");
        if (spec.returnIncomplete) return { done: false, value: undefined };
        return { done: true, value: undefined };
      },
    };
    return { [Symbol.asyncIterator]: () => spec.returnMissing ? { next: iterator.next } : iterator };
  }) as unknown as SdkQueryFn;
  let killed = false;
  const deps: RunArmDeps = {
    query, options: { spawnClaudeCodeProcess: base } as SdkOptions, mode: "argv", cliVersion: CLI, surface: checkerSurface(false), removed: undefined,
    kill: (pgid) => { calls.push(`kill:${pgid}`); killed = true; return true; },
    present: () => !killed,
    abort, deadlineAt: Date.now() + 5000, cleanupBudgetMs: 150, pollIntervalMs: 5, ...mutate,
  };
  return { deps, calls, received, passed, snapshots, refused, abort, queries: () => queries, run: () => runArm(deps) };
}

const ONE_SPAWN = [{ args: ARGV_ARGS, pid: 4242 }];

describe("runArm", () => {
  it("forwards the very same spawn options and args array to the base spawn", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()] });
    const result = await h.run();
    assert.equal(result.ok, true);
    assert.equal(h.received.length, 1);
    assert.equal(h.received[0], h.passed[0]);
    assert.equal(h.received[0]!.args, h.passed[0]!.args);
    // Against a copy taken before the callback ran, so an in-place edit of the shared array cannot pass.
    assert.deepEqual(h.received[0]!.args, h.snapshots[0]);
  });

  it("accepts the production surface over argv, then tears down in order", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [{ type: "assistant" }, initFrame()] });
    const result = await h.run();
    assert.deepEqual(result, { ok: true, mode: "argv", result: "accepted",
      surface: { tools: ["Glob", "Grep", "Read"], agents: [], skills: [], plugins: [], mcpServers: [] },
      counts: { tools: 3, agents: 0, skills: 0, plugins: 0, mcpServers: 0 } });
    assert.deepEqual(h.calls.slice(h.calls.indexOf("abort")), ["abort", "kill:4242", "return"]);
  });

  it("refuses a control that loads exactly the removed builtin, recording the initialize transport it saw", async () => {
    const h = harness({ spawns: [{ args: INIT_ARGS, pid: 77 }], frames: [initFrame({ plugins: [{ name: "cc-plugin-verbs", path: "builtin", source: VERBS }] })] },
      { removed: VERBS, mode: "initialize" });
    const result = await h.run();
    assert.ok(result.ok);
    assert.equal(result.mode, "initialize");
    assert.equal(result.result, "refused");
    assert.deepEqual(result.surface.plugins, [VERBS]);
  });

  it("times out when no init arrives before the deadline, and still kills the group", async () => {
    const h = harness({ spawns: ONE_SPAWN, hang: true }, { deadlineAt: Date.now() + 40 });
    assert.deepEqual(await h.run(), { ok: false, reason: "timeout" });
    assert.ok(h.calls.includes("kill:4242"));
  });

  it("treats an init that arrives after the deadline as a timeout", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()] }, { deadlineAt: Date.now() - 1 });
    assert.deepEqual(await h.run(), { ok: false, reason: "timeout" });
    // A deadline that passed during setup starts no session and launches nothing.
    assert.equal(h.queries(), 0, "no session was started");
    assert.equal(h.received.length, 0);
    assert.ok(!h.calls.includes("spawn"));
    const late = harness({ spawns: ONE_SPAWN, frames: [initFrame()], delayMs: 60 }, { deadlineAt: Date.now() + 20 });
    assert.deepEqual(await late.run(), { ok: false, reason: "timeout" });
  });

  it("kills the group before a stalled iterator return, then reports cleanup_unconfirmed", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()], returnStalls: true });
    assert.deepEqual(await h.run(), { ok: false, reason: "cleanup_unconfirmed" });
    const from = h.calls.indexOf("abort");
    assert.ok(from >= 0 && h.calls.indexOf("kill:4242") > from && h.calls.indexOf("return") > h.calls.indexOf("kill:4242"), h.calls.join(","));
  });

  it("reports cleanup_unconfirmed when the iterator return rejects, even after an accepted init", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()], returnRejects: true });
    assert.deepEqual(await h.run(), { ok: false, reason: "cleanup_unconfirmed" });
    assert.ok(h.calls.includes("kill:4242"));
  });

  for (const [label, spec] of [["missing", { returnMissing: true }], ["nonterminal", { returnIncomplete: true }]] as const) {
    it(`refuses an accepted init with a ${label} iterator return`, async () => {
      const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()], ...spec });
      assert.deepEqual(await h.run(), { ok: false, reason: "cleanup_unconfirmed" });
      assert.ok(h.calls.includes("kill:4242"));
    });
  }

  it("refuses an iterator return that finishes past the shared deadline before the timer fires", async (t) => {
    let now = Date.now();
    t.mock.method(Date, "now", () => now);
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()], onReturn: () => { now += 151; } });
    assert.deepEqual(await h.run(), { ok: false, reason: "cleanup_unconfirmed" });
    assert.deepEqual(h.calls.slice(-3), ["abort", "kill:4242", "return"]);
  });

  it("refuses a launch attempted during teardown well before the deadline", async () => {
    // The stream ends at once with no launch; teardown then begins with the deadline seconds away, so only the
    // teardown guard (not the deadline) can refuse the late launch.
    const h = harness({ spawnOnReturn: true }, { deadlineAt: Date.now() + 5000 });
    assert.deepEqual(await h.run(), { ok: false, reason: "init_missing" });
    assert.equal(h.refused.length, 1);
    assert.equal(h.received.length, 0, "nothing was forwarded to the base spawn");
  });

  it("refuses a first CLI launch attempted during teardown, so nothing escapes the cleanup", async () => {
    const h = harness({ hang: true, spawnOnReturn: true }, { deadlineAt: Date.now() + 30 });
    assert.deepEqual(await h.run(), { ok: false, reason: "timeout" });
    assert.equal(h.refused.length, 1, "the launch attempt reached the wrapped spawn and was refused");
    assert.equal(h.received.length, 0, "nothing was forwarded to the base spawn");
    assert.ok(!h.calls.includes("spawn"));
  });

  it("reports cleanup_unconfirmed while the group survives the abort and the kill", async () => {
    let polls = 0;
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()] }, { present: () => { polls++; return true; } });
    assert.deepEqual(await h.run(), { ok: false, reason: "cleanup_unconfirmed" });
    assert.ok(polls > 1, "the group presence was polled, not read once");
  });

  it("keeps polling while the group presence is unknown", async () => {
    let polls = 0;
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()] }, { present: () => { polls++; return undefined; } });
    assert.deepEqual(await h.run(), { ok: false, reason: "cleanup_unconfirmed" });
    assert.ok(polls > 1);
  });

  it("confirms the teardown once the presence poll turns false", async () => {
    let polls = 0;
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame()] }, { present: () => (++polls < 3 ? true : false) });
    assert.equal((await h.run()).ok, true);
    assert.equal(polls, 3);
  });

  it("refuses a second spawn, never forwards it, and still reaps the first group", async () => {
    const h = harness({ spawns: [{ args: ARGV_ARGS, pid: 4242 }, { args: ARGV_ARGS, pid: 4343 }], frames: [initFrame()] });
    assert.deepEqual(await h.run(), { ok: false, reason: "spawn_unexpected" });
    assert.equal(h.received.length, 1);
    assert.ok(h.calls.includes("kill:4242") && !h.calls.includes("kill:4343"));
  });

  it("refuses a spawn with no usable pid and kills nothing", async () => {
    for (const pid of [undefined, 0, -5, 1.5, "7"]) {
      const h = harness({ spawns: [{ args: ARGV_ARGS, pid }], frames: [initFrame()] });
      assert.deepEqual(await h.run(), { ok: false, reason: "spawn_unidentified" }, String(pid));
      assert.ok(!h.calls.some((c) => c.startsWith("kill:")));
    }
  });

  it("refuses an init that arrives with no spawn observed", async () => {
    const h = harness({ frames: [initFrame()] });
    assert.deepEqual(await h.run(), { ok: false, reason: "spawn_unidentified" });
  });

  it("refuses a transport that is not the requested one", async () => {
    const h = harness({ spawns: [{ args: INIT_ARGS, pid: 4242 }], frames: [initFrame()] });
    assert.deepEqual(await h.run(), { ok: false, reason: "transport_mismatch" });
    assert.ok(h.calls.includes("kill:4242"));
    const mismatch = harness({ spawns: [{ args: ["--await-initialize"], pid: 4242 }], frames: [initFrame()] });
    assert.deepEqual(await mismatch.run(), { ok: false, reason: "transport_mismatch" });
  });

  it("refuses a different CLI version", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame({ claude_code_version: "2.1.0" })] });
    assert.deepEqual(await h.run(), { ok: false, reason: "cli_version_mismatch" });
  });

  it("reports init_missing when the stream ends without an init, or errors", async () => {
    const ended = harness({ spawns: ONE_SPAWN, frames: [{ type: "assistant" }] });
    assert.deepEqual(await ended.run(), { ok: false, reason: "init_missing" });
    const broken = harness({ spawns: ONE_SPAWN }, { query: () => { throw new Error("no CLI"); } });
    assert.deepEqual(await broken.run(), { ok: false, reason: "init_missing" });
  });

  it("refuses the four wrong verdicts", async () => {
    const verbs = [{ name: "cc-plugin-verbs", path: "builtin", source: VERBS }];
    const other = { name: "cc-plugin-plugin-authoring", path: "builtin", source: "cc-plugin-plugin-authoring@builtin" };
    const cases: Array<[string, Partial<RunArmDeps>, Record<string, unknown>]> = [
      ["production refused", {}, initFrame({ plugins: verbs })],
      ["control accepted", { removed: VERBS }, initFrame()],
      ["control with the wrong plugin", { removed: VERBS }, initFrame({ plugins: [other] })],
      ["control with two plugins", { removed: VERBS }, initFrame({ plugins: [...verbs, other] })],
    ];
    for (const [name, over, frame] of cases) {
      const h = harness({ spawns: ONE_SPAWN, frames: [frame] }, over);
      assert.deepEqual(await h.run(), { ok: false, reason: "unexpected_verdict" }, name);
    }
  });

  it("reports a malformed control frame as init_malformed", async () => {
    const h = harness({ spawns: ONE_SPAWN, frames: [initFrame({ tools: "Read", plugins: [{ name: "x" }] })] }, { removed: VERBS });
    assert.deepEqual(await h.run(), { ok: false, reason: "init_malformed" });
  });
});

describe("runComparison", () => {
  const arm = (over: Partial<ArmSuccess["surface"]> = {}): Pick<ArmSuccess, "surface"> => ({
    surface: { tools: ["Glob", "Grep", "Read"], agents: ["a"], skills: [], plugins: [], mcpServers: [], ...over },
  });

  it("matches identical surfaces", () => {
    assert.deepEqual(runComparison(arm(), arm()), { ok: true, result: "match" });
  });

  it("reports drift for a count-preserving substitution", () => {
    assert.deepEqual(runComparison(arm(), arm({ tools: ["Glob", "Grep", "Write"] })), { ok: false, reason: "surface_drift" });
  });

  it("reports drift for a difference in duplicates only", () => {
    assert.deepEqual(runComparison(arm({ tools: ["Grep", "Read", "Read"] }), arm({ tools: ["Grep", "Grep", "Read"] })), { ok: false, reason: "surface_drift" });
    assert.deepEqual(runComparison(arm({ agents: ["a"] }), arm({ agents: ["a", "a"] })), { ok: false, reason: "surface_drift" });
  });

  it("matches lists that differ only in the order the frame carried them", () => {
    const a = initSurface(initFrame({ tools: ["Read", "Glob", "Grep"] }));
    const b = initSurface(initFrame({ tools: ["Grep", "Read", "Glob"] }));
    assert.ok(a.ok && b.ok);
    assert.deepEqual(runComparison(a, b), { ok: true, result: "match" });
  });
});
