// Pure helpers for the settings-delivery comparison in test/claude-checker-init-driver.ts: classify how the SDK handed
// the settings to the CLI (argv or initialize), run one bounded arm against an injected query, and compare two arms'
// effective init surfaces. Everything that touches a process or the clock is injected, so test/claude-settings-delivery-compare.test.ts
// covers it with fakes and no CLI.
import type { Options as SdkOptions, SpawnedProcess, SpawnOptions } from "@anthropic-ai/claude-agent-sdk";
import { checkIsolatedInit, type IsolationSurface } from "../src/isolated-executor.js";
import { promptStream } from "../src/sdk-messages.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type { Counts, FailReason, Mode } from "./claude-checker-init.probe.js";

export type Transport = Mode | "mismatch";

/** `--flag value` (split) and `--flag=value`; undefined entries mean the split form had no value (or was followed by an option). */
function flagValues(args: readonly string[], flag: string): Array<string | undefined> {
  const values: Array<string | undefined> = [];
  for (let i = 0; i < args.length; i++) {
    const arg = args[i]!;
    if (arg === flag) {
      // The SDK writes a split value only when it does not start with "-" (a bare "-" aside), so an argument starting with
      // "-" is never taken as the value here: it reads as a missing value, which classifies as a mismatch.
      const next = args[i + 1];
      if (next === undefined || next.startsWith("-")) values.push(undefined);
      else { values.push(next); i++; }
    }
    else if (arg.startsWith(`${flag}=`)) values.push(arg.slice(flag.length + 1));
  }
  return values;
}

function isJsonObject(text: string): boolean {
  try {
    const value: unknown = JSON.parse(text);
    return typeof value === "object" && value !== null && !Array.isArray(value);
  } catch { return false; }
}

/**
 * How the CLI was told its settings. argv: exactly one --settings whose value is a JSON object, at most one --initialize-fields,
 * and no list naming `settings`. initialize: exactly one --initialize-fields whose list names `settings` exactly once and no
 * --settings. Anything else (duplicates, both, neither, a bare --await-initialize, a flag missing its value) is a mismatch.
 */
export function classifySettingsTransport(args: readonly string[]): Transport {
  const settings = flagValues(args, "--settings");
  const fields = flagValues(args, "--initialize-fields");
  if (settings.includes(undefined) || fields.includes(undefined)) return "mismatch";
  const lists = (fields as string[]).map((value) => value.split(","));
  const namesSettings = lists.map((list) => list.filter((field) => field === "settings").length);
  if (settings.length === 1 && lists.length <= 1 && namesSettings.every((n) => n === 0)) return isJsonObject(settings[0]!) ? "argv" : "mismatch";
  if (settings.length === 0 && lists.length === 1 && namesSettings[0] === 1) return "initialize";
  return "mismatch";
}

export interface SurfaceLists { tools: string[]; agents: string[]; skills: string[]; plugins: string[]; mcpServers: string[] }
type SurfaceResult = { ok: true; surface: SurfaceLists; counts: Counts } | { ok: false; reason: "init_malformed" };

function strings(value: unknown): string[] | undefined {
  return Array.isArray(value) && value.every((v) => typeof v === "string") ? [...(value as string[])] : undefined;
}
function namedBy(value: unknown, key: string): string[] | undefined {
  if (!Array.isArray(value)) return undefined;
  const out: string[] = [];
  for (const item of value) {
    const field = typeof item === "object" && item !== null ? (item as Record<string, unknown>)[key] : undefined;
    if (typeof field !== "string") return undefined;
    out.push(field);
  }
  return out;
}

/** The five effective lists of an init frame, sorted with duplicates kept; any wrong shape is init_malformed. An absent plugin list is empty, as in checkIsolatedInit. */
export function initSurface(frame: Record<string, unknown>): SurfaceResult {
  const tools = strings(frame["tools"]);
  const agents = strings(frame["agents"]);
  const skills = strings(frame["skills"]);
  const plugins = frame["plugins"] === undefined || frame["plugins"] === null ? [] : namedBy(frame["plugins"], "source");
  const mcpServers = namedBy(frame["mcp_servers"], "name");
  if (!tools || !agents || !skills || !plugins || !mcpServers) return { ok: false, reason: "init_malformed" };
  const sorted = (list: string[]): string[] => [...list].sort();
  return {
    ok: true,
    surface: { tools: sorted(tools), agents: sorted(agents), skills: sorted(skills), plugins: sorted(plugins), mcpServers: sorted(mcpServers) },
    counts: { tools: tools.length, agents: agents.length, skills: skills.length, plugins: plugins.length, mcpServers: mcpServers.length },
  };
}

export interface ArmSuccess { ok: true; mode: Mode; result: "accepted" | "refused"; surface: SurfaceLists; counts: Counts }
export type ArmResult = ArmSuccess | { ok: false; reason: FailReason };

export interface RunArmDeps {
  query: SdkQueryFn;
  /** Built options; its spawnClaudeCodeProcess is the base spawn. Not mutated: runArm works on a copy. */
  options: SdkOptions;
  /** The transport this arm must observe. */
  mode: Mode;
  cliVersion: string;
  surface: IsolationSurface;
  /** The builtin plugin removed from the denials, or undefined for the unchanged production options. */
  removed: string | undefined;
  /** SIGKILL the process group `pgid`. */
  kill: (pgid: number) => unknown;
  /** Whether the process group is still present; undefined means unknown, which keeps polling. */
  present: (pgid: number) => boolean | undefined;
  abort: AbortController;
  /** Absolute ms timestamp, taken by the caller before the options were built. */
  deadlineAt: number;
  /** One shared budget for abort, kill, the presence poll and the iterator return (default 5000). */
  cleanupBudgetMs?: number;
  pollIntervalMs?: number;
  prompt?: AsyncIterable<unknown>;
}

const sleep = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));

/**
 * Run one SDK session to its system/init frame and judge it, then ALWAYS tear the session down within one cleanup budget:
 * abort, SIGKILL the recorded process group, poll until it is confirmed absent, then return the iterator. A session whose
 * teardown cannot be confirmed is cleanup_unconfirmed, which outranks every other outcome. The first recorded failure wins otherwise.
 */
export async function runArm(deps: RunArmDeps): Promise<ArmResult> {
  let failure: FailReason | undefined;
  let release: () => void = () => {};
  const failed = new Promise<{ kind: "failed" }>((resolve) => { release = () => resolve({ kind: "failed" }); });
  const fail = (reason: FailReason): void => {
    failure ??= reason;
    release();
  };
  let spawns = 0;
  let closed = false;
  let pid: number | undefined;
  let transport: Transport | undefined;
  const base = deps.options.spawnClaudeCodeProcess;
  const options: SdkOptions = {
    ...deps.options,
    abortController: deps.abort,
    spawnClaudeCodeProcess: (o: SpawnOptions): SpawnedProcess => {
      // Nothing is launched once the arm's deadline has passed or its teardown has begun: a launch that late would
      // start a process group the teardown has already stopped looking for.
      if (closed || Date.now() >= deps.deadlineAt) {
        fail(closed ? "spawn_unexpected" : "timeout");
        throw new Error("a Claude CLI spawn after the arm's deadline or teardown was refused");
      }
      spawns++;
      if (spawns > 1) {
        fail("spawn_unexpected");
        throw new Error("a second Claude CLI spawn was refused");
      }
      transport = classifySettingsTransport(o.args);
      if (transport !== deps.mode) fail("transport_mismatch");
      if (!base) throw new Error("no base spawnClaudeCodeProcess to forward to");
      const proc = base(o);
      const candidate: unknown = (proc as { pid?: unknown }).pid;
      if (typeof candidate === "number" && Number.isSafeInteger(candidate) && candidate > 0) pid = candidate;
      else fail("spawn_unidentified");
      return proc;
    },
  };

  let iterator: AsyncIterator<unknown> | undefined;
  const judgeInit = (init: Record<string, unknown>): ArmSuccess | undefined => {
    if (spawns === 0 || transport === undefined) { fail("spawn_unidentified"); return undefined; }
    if (init["claude_code_version"] !== deps.cliVersion) { fail("cli_version_mismatch"); return undefined; }
    const surface = initSurface(init);
    if (!surface.ok) { fail(surface.reason); return undefined; }
    const refusal = checkIsolatedInit(init, deps.surface);
    const loaded = surface.surface.plugins;
    const verdictOk = deps.removed === undefined
      ? refusal === undefined
      : refusal === "a plugin is loaded" && loaded.length === 1 && loaded[0] === deps.removed;
    if (!verdictOk) { fail("unexpected_verdict"); return undefined; }
    if (transport === "mismatch") { fail("transport_mismatch"); return undefined; }
    return { ok: true, mode: transport, result: deps.removed === undefined ? "accepted" : "refused", surface: surface.surface, counts: surface.counts };
  };

  const terminate = async (): Promise<boolean> => {
    const end = Date.now() + (deps.cleanupBudgetMs ?? 5000);
    const poll = deps.pollIntervalMs ?? 25;
    let confirmed = true;
    closed = true;
    try { deps.abort.abort(); } catch { /* an abort listener threw; teardown continues */ }
    if (pid !== undefined) {
      try { deps.kill(pid); } catch { /* the presence poll decides */ }
      for (;;) {
        let present: boolean | undefined;
        try { present = deps.present(pid); } catch { present = undefined; }
        if (present === false) break;
        if (Date.now() >= end) { confirmed = false; break; }
        await sleep(Math.min(poll, Math.max(1, end - Date.now())));
      }
    }
    if (iterator) {
      // Like the checker, require proof that the reader stopped. An iterator
      // can yield again from its finally block even when return() resolves.
      if (!iterator.return) return false;
      const returned = Promise.resolve().then(() => iterator!.return!()).then((step) => step?.done === true, () => false);
      let timer: ReturnType<typeof setTimeout> | undefined;
      const budget = new Promise<false>((resolve) => { timer = setTimeout(() => resolve(false), Math.max(0, end - Date.now())); });
      if (!(await Promise.race([returned, budget]))) confirmed = false;
      clearTimeout(timer);
    }
    // A late synchronous return can win the race before the timer callback runs.
    return confirmed && Date.now() < end;
  };

  let deadlineFired = false;
  let deadlineTimer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<{ kind: "deadline" }>((resolve) => {
    deadlineTimer = setTimeout(() => { deadlineFired = true; resolve({ kind: "deadline" }); }, Math.max(0, deps.deadlineAt - Date.now()));
  });
  let result: ArmSuccess | undefined;
  try {
    // An arm whose deadline passed during setup never starts a session.
    if (Date.now() >= deps.deadlineAt) fail("timeout");
    else try {
      iterator = deps.query({ prompt: deps.prompt ?? promptStream('Return {"findings":[]}'), options })[Symbol.asyncIterator]();
    } catch { fail("init_missing"); }
    while (iterator && !failure) {
      let step: { kind: "next"; done: boolean; value: unknown } | { kind: "error" };
      try {
        const nextStep = iterator.next().then(
          (r): { kind: "next"; done: boolean; value: unknown } => ({ kind: "next", done: r.done === true, value: r.value }),
          (): { kind: "error" } => ({ kind: "error" }));
        const winner = await Promise.race([nextStep, deadline, failed]);
        if (winner.kind === "deadline" || winner.kind === "failed") { if (winner.kind === "deadline") fail("timeout"); break; }
        step = winner;
      } catch { fail("init_missing"); break; }
      // An init that arrives after the deadline is still a timeout, however the race fell.
      if (deadlineFired || Date.now() >= deps.deadlineAt) { fail("timeout"); break; }
      if (failure) break;
      if (step.kind === "error" || step.done) { fail("init_missing"); break; }
      const frame = step.value;
      if (typeof frame !== "object" || frame === null) continue;
      const init = frame as Record<string, unknown>;
      if (init["type"] !== "system" || init["subtype"] !== "init") continue;
      result = judgeInit(init);
      break;
    }
  } catch {
    fail("init_missing");
  } finally {
    clearTimeout(deadlineTimer);
  }

  const confirmed = await terminate();
  if (!confirmed) return { ok: false, reason: "cleanup_unconfirmed" };
  if (failure) return { ok: false, reason: failure };
  return result ?? { ok: false, reason: "init_missing" };
}

/** Element-wise comparison of the five sorted lists (lengths and every element, duplicates included). */
export function runComparison(argvArm: Pick<ArmSuccess, "surface">, initArm: Pick<ArmSuccess, "surface">): { ok: true; result: "match" } | { ok: false; reason: "surface_drift" } {
  for (const key of ["tools", "agents", "skills", "plugins", "mcpServers"] as const) {
    const a = argvArm.surface[key];
    const b = initArm.surface[key];
    if (a.length !== b.length || a.some((value, i) => value !== b[i])) return { ok: false, reason: "surface_drift" };
  }
  return { ok: true, result: "match" };
}
