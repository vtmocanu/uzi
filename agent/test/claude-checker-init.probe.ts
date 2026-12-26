// SUPERVISOR for the real-CLI checker-init probe. This is the only supported entry; test/claude-checker-init-driver.ts
// is the internal raw driver it launches and must never be run by hand (it refuses without --supervised-driver and a
// private fd 3). Outside the gate's *.test.ts glob: real SDK startup is a manual, bounded, offline proof.
//
// It runs ONLY inside the network-less container below, never on a host: the driver starts the real native Claude CLI.
// Run in Bash or zsh from the worktree root with Linux dependencies installed for the target architecture
// (substitute arm64 for x64 on ARM). The only writable bind is "$T/work". The host owns "$T/cid".
//
//   (
//     cd -P . || exit 1
//     W=$PWD
//     mkdir -p "$W/.uzi/scratch" || exit 1
//     T=$(mktemp -d "$W/.uzi/scratch/probe-tmp.XXXXXX") || exit 1
//     mkdir "$T/work" || exit 1
//     NAME="cdr-probe-${T##*/}"
//     CID="$T/cid"
//     rc=0
//     timeout -k 30 2200 docker run --rm --init --name "$NAME" --cidfile "$CID" --network none \
//       --user "$(id -u):$(id -g)" -v "${W}:${W}:ro" -v "$T/work:$T/work" -e TMPDIR="$T/work" -w "$W/agent" \
//       node@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 \
//       node test/claude-checker-init.probe.ts [--compare-settings-delivery] "$W/agent/node_modules/@anthropic-ai/claude-agent-sdk-linux-x64-musl/claude" <cli ver> <sdk ver> || rc=$?
//     bash agent/test/claude-checker-init-cleanup.sh "$T" "$NAME" || exit 1
//     exit "$rc"
//   )
//
// Setup must succeed before Docker starts. Cleanup runs even when the probe fails, and both must succeed.
// Keep the same Docker daemon for the entire run and any cleanup retry. Without a valid recorded ID,
// cleanup retains "$T". Manually confirm the container is gone on the original daemon before removing "$T".
//
// Without the flag it runs five legs per checker schema variant (none, plan, code, grade) against checkerSurface().
// The production options must be accepted. Each control removes one of the four builtin denials and must be refused
// with exactly that builtin loaded. With --compare-settings-delivery each cell
// instead runs twice, settingsDelivery "argv" and "initialize", and the two effective init surfaces must be identical.
//
// Only a last stdout line `{"probe":"ok",...}` (or `{"probe":"compare-ok",...}`) together with exit code 0 is a pass. Every other
// outcome prints the validated records seen so far and exactly one `{"probe":"fail","reason":...}` line, exit 1.
//
// Raw init lists are no longer emitted: the driver reports only counts, so this probe cannot recapture the
// test/fixtures/claude-checker-init-*.json files. The driver's stdout and stderr are discarded, never printed or kept; its records
// arrive on a private pipe (fd 3), one canonical JSON object per line, each validated here against the exact expected position.
// The supervisor needs only node builtins, so plain `node` (no tsx) runs it; the driver is launched with `--import tsx`.
import { spawn } from "node:child_process";
import type { ChildProcess } from "node:child_process";
import path from "node:path";

const COMPARE_FLAG = "--compare-settings-delivery";
export const SCHEMA_NAMES = ["none", "plan", "code", "grade"] as const;
export const CONTROLS = ["production", "plugin-authoring", "verbs", "flag-gate", "flag"] as const;
export type SchemaName = typeof SCHEMA_NAMES[number];
export type Control = typeof CONTROLS[number];
export type Mode = "argv" | "initialize";
export type RunMode = "original" | "compare";

/** The builtin plugin each control removes from the production denials; production removes none. */
export const REMOVED_BUILTIN: Readonly<Record<Control, string | undefined>> = {
  production: undefined,
  "plugin-authoring": "cc-plugin-plugin-authoring@builtin",
  verbs: "cc-plugin-verbs@builtin",
  "flag-gate": "cc-plugin-flag-gate@builtin",
  flag: "cc-plugin-flag@builtin",
};

/** THE matrix, in run order. Shortening it shortens the driver's work and the expected sequence together. */
export const MATRIX: ReadonlyArray<{ schema: SchemaName; control: Control }> =
  SCHEMA_NAMES.flatMap((schema) => CONTROLS.map((control) => ({ schema, control })));

const FAIL_REASONS = [
  "bad_arguments", "bad_environment", "sdk_version_mismatch", "egress_not_denied", "pin_missing", "timeout", "init_missing",
  "init_malformed", "cli_version_mismatch", "unexpected_verdict", "delivery_warning", "transport_mismatch", "spawn_unexpected",
  "spawn_unidentified", "cleanup_unconfirmed", "surface_drift", "sequence_invalid", "child_failed",
] as const;
export type FailReason = typeof FAIL_REASONS[number];

export interface Counts { tools: number; agents: number; skills: number; plugins: number; mcpServers: number }
export interface Versions { cliVersion: string; sdkVersion: string }
type ArmRecord = { probe: "leg" | "arm"; mode: Mode; schema: SchemaName; control: Control; result: "accepted" | "refused"; counts: Counts };
type PairRecord = { probe: "pair"; schema: SchemaName; control: Control; result: "match" };
type OkRecord = { probe: "ok"; legs: number; cliVersion: string; sdkPackageVersion: string };
type CompareOkRecord = { probe: "compare-ok"; arms: number; pairs: number; cliVersion: string; sdkPackageVersion: string };
type FailRecord = { probe: "fail"; reason: FailReason };
export type ProbeRecord = ArmRecord | PairRecord | OkRecord | CompareOkRecord | FailRecord;
/** What a record must be at one position of the sequence: the identity, never the counts. */
export type Slot = Omit<ArmRecord, "counts"> | PairRecord | OkRecord | CompareOkRecord;

const KEY_ORDER = ["probe", "mode", "schema", "control", "result", "counts", "legs", "arms", "pairs", "cliVersion", "sdkPackageVersion", "reason"] as const;
const COUNT_KEYS = ["tools", "agents", "skills", "plugins", "mcpServers"] as const;
const REQUIRED_KEYS: Readonly<Record<ProbeRecord["probe"], readonly string[]>> = {
  leg: ["probe", "mode", "schema", "control", "result", "counts"],
  arm: ["probe", "mode", "schema", "control", "result", "counts"],
  pair: ["probe", "schema", "control", "result"],
  ok: ["probe", "legs", "cliVersion", "sdkPackageVersion"],
  "compare-ok": ["probe", "arms", "pairs", "cliVersion", "sdkPackageVersion"],
  fail: ["probe", "reason"],
};
const MAX_LINE_BYTES = 4096;
const VERSION_PATTERN = /^\d+\.\d+\.\d+$/;

/** The one canonical rendering: fixed key order, no whitespace. The driver writes it and the supervisor compares against it. */
export function serializeRecord(record: ProbeRecord): string {
  const source = record as unknown as Record<string, unknown>;
  const out: Record<string, unknown> = {};
  for (const key of KEY_ORDER) {
    if (!Object.hasOwn(source, key)) continue;
    const value = source[key];
    if (key === "counts") {
      const counts = value as Record<string, unknown>;
      const ordered: Record<string, unknown> = {};
      for (const countKey of COUNT_KEYS) ordered[countKey] = counts[countKey];
      out[key] = ordered;
    } else out[key] = value;
  }
  return JSON.stringify(out);
}

/** The records a run must produce, in order, ending with the terminal record. */
export function expectedSequence(mode: RunMode, versions: Versions): Slot[] {
  const slots: Slot[] = [];
  for (const { schema, control } of MATRIX) {
    const result = control === "production" ? "accepted" : "refused";
    if (mode === "original") slots.push({ probe: "leg", mode: "argv", schema, control, result });
    else {
      slots.push({ probe: "arm", mode: "argv", schema, control, result });
      slots.push({ probe: "arm", mode: "initialize", schema, control, result });
      slots.push({ probe: "pair", schema, control, result: "match" });
    }
  }
  const sdkPackageVersion = versions.sdkVersion;
  const cliVersion = versions.cliVersion;
  slots.push(mode === "original"
    ? { probe: "ok", legs: MATRIX.length, cliVersion, sdkPackageVersion }
    : { probe: "compare-ok", arms: 2 * MATRIX.length, pairs: MATRIX.length, cliVersion, sdkPackageVersion });
  return slots;
}

function oneOf<T extends string>(value: unknown, allowed: readonly T[]): T | undefined {
  return typeof value === "string" ? allowed.find((a) => a === value) : undefined;
}
function isCount(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}
function sameKeys(keys: readonly string[], required: readonly string[]): boolean {
  return keys.length === required.length && required.every((k) => keys.includes(k));
}

/**
 * Parse one driver line into a record, or undefined. The key set must be exactly the one for its probe type, every value must
 * be in its fixed domain, and the raw line must byte-equal the canonical rendering of the rebuilt record, which rejects duplicate
 * members, whitespace and reordering. An unknown key (including __proto__, an own property after JSON.parse) is rejected.
 */
export function validateRecord(line: string, versions: Versions): ProbeRecord | undefined {
  let parsed: unknown;
  try { parsed = JSON.parse(line); } catch { return undefined; }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return undefined;
  const raw = parsed as Record<string, unknown>;
  const kind = oneOf(raw["probe"], ["leg", "arm", "pair", "ok", "compare-ok", "fail"] as const);
  if (!kind || !sameKeys(Object.keys(raw), REQUIRED_KEYS[kind])) return undefined;
  const identity = { schema: oneOf(raw["schema"], SCHEMA_NAMES), control: oneOf(raw["control"], CONTROLS) };
  const versionsOk = raw["cliVersion"] === versions.cliVersion && raw["sdkPackageVersion"] === versions.sdkVersion;
  let record: ProbeRecord | undefined;
  if (kind === "leg" || kind === "arm") {
    const mode = oneOf(raw["mode"], ["argv", "initialize"] as const);
    const result = oneOf(raw["result"], ["accepted", "refused"] as const);
    const rawCounts = raw["counts"];
    if (!mode || !identity.schema || !identity.control || !result || typeof rawCounts !== "object" || rawCounts === null || Array.isArray(rawCounts)) return undefined;
    const counts = rawCounts as Record<string, unknown>;
    if (!sameKeys(Object.keys(counts), COUNT_KEYS) || !COUNT_KEYS.every((k) => isCount(counts[k]))) return undefined;
    if (kind === "leg" && mode !== "argv") return undefined;
    record = { probe: kind, mode, schema: identity.schema, control: identity.control, result,
      counts: { tools: counts["tools"] as number, agents: counts["agents"] as number, skills: counts["skills"] as number,
        plugins: counts["plugins"] as number, mcpServers: counts["mcpServers"] as number } };
  } else if (kind === "pair") {
    if (!identity.schema || !identity.control || raw["result"] !== "match") return undefined;
    record = { probe: "pair", schema: identity.schema, control: identity.control, result: "match" };
  } else if (kind === "ok") {
    if (!versionsOk || !isCount(raw["legs"])) return undefined;
    record = { probe: "ok", legs: raw["legs"], cliVersion: versions.cliVersion, sdkPackageVersion: versions.sdkVersion };
  } else if (kind === "compare-ok") {
    if (!versionsOk || !isCount(raw["arms"]) || !isCount(raw["pairs"])) return undefined;
    record = { probe: "compare-ok", arms: raw["arms"], pairs: raw["pairs"], cliVersion: versions.cliVersion, sdkPackageVersion: versions.sdkVersion };
  } else {
    const reason = oneOf(raw["reason"], FAIL_REASONS);
    if (!reason) return undefined;
    record = { probe: "fail", reason };
  }
  return serializeRecord(record) === line ? record : undefined;
}

export interface ProbeArgs { mode: RunMode; cli: string; cliVersion: string; sdkVersion: string }

/** `[--compare-settings-delivery] <absolute cli> <cli version> <sdk version>`; anything else is undefined. */
export function parseProbeArgs(args: readonly string[]): ProbeArgs | undefined {
  const flags = args.filter((a) => a.startsWith("-"));
  const positional = args.filter((a) => !a.startsWith("-"));
  if (flags.length > 1 || (flags.length === 1 && flags[0] !== COMPARE_FLAG)) return undefined;
  if (positional.length !== 3) return undefined;
  const [cli, cliVersion, sdkVersion] = positional as [string, string, string];
  if (!path.isAbsolute(cli) || !VERSION_PATTERN.test(cliVersion) || !VERSION_PATTERN.test(sdkVersion)) return undefined;
  return { mode: flags.length === 1 ? "compare" : "original", cli, cliVersion, sdkVersion };
}

export interface SuperviseOptions extends ProbeArgs {
  /** Test seam: the driver to launch (default: claude-checker-init-driver.ts beside this file). */
  driverPath?: string;
  /** Test seam: override the overall deadline in ms. */
  deadlineMs?: number;
  /** Test seam: told the driver's pid (also its process group id) right after launch. */
  onSpawn?: (pid: number) => void;
}
export interface SuperviseResult { lines: string[]; exitCode: 0 | 1 }

/**
 * The driver's whole environment: PATH and TMPDIR, plus HOME pointed at that TMPDIR. The SDK resolves os.homedir() when it
 * loads, and in the container the caller's uid has no passwd entry, so without HOME the import throws before any record.
 * HOME is never the caller's own: each CLI arm still gets a fresh home of its own from the builder.
 */
export function driverEnv(source: NodeJS.ProcessEnv): Record<string, string> {
  const env: Record<string, string> = {};
  if (source.PATH !== undefined) env.PATH = source.PATH;
  if (source.TMPDIR !== undefined) env.TMPDIR = env.HOME = source.TMPDIR;
  return env;
}

function failLine(reason: FailReason): string {
  return serializeRecord({ probe: "fail", reason });
}

/**
 * Launch the driver and decide the run from what arrives on its fd 3 alone. Never calls process.exit and never writes stderr.
 * Success needs: driver exit code 0 with no signal, fd 1, 2 and 3 all closed, and the whole expected sequence including the
 * terminal record. Anything else yields the validated prefix plus one fail line.
 */
export function supervise(opts: SuperviseOptions): Promise<SuperviseResult> {
  const versions: Versions = { cliVersion: opts.cliVersion, sdkVersion: opts.sdkVersion };
  const expected = expectedSequence(opts.mode, versions);
  const driverPath = opts.driverPath ?? path.join(import.meta.dirname, "claude-checker-init-driver.ts");
  // Budget 45 seconds for startup and 5 for cleanup per arm, plus 30 for the driver.
  const arms = MATRIX.length * (opts.mode === "compare" ? 2 : 1);
  const deadlineMs = opts.deadlineMs ?? 30_000 + arms * 50_000;
  const originalArgs = [...(opts.mode === "compare" ? [COMPARE_FLAG] : []), opts.cli, opts.cliVersion, opts.sdkVersion];
  const validated: string[] = [];
  // The driver's files, its HOME and every CLI home live under TMPDIR, so a missing or relative one is refused here, before
  // any spawn: without it the SDK import fails on a passwd-less uid, and tsx would write its cache relative to the cwd.
  const tmpdir = process.env.TMPDIR;
  if (!tmpdir || !path.isAbsolute(tmpdir)) return Promise.resolve({ lines: [failLine("bad_environment")], exitCode: 1 });
  return new Promise<SuperviseResult>((resolve) => {
    let settled = false;
    let stopped = false;
    let index = 0;
    let terminalLine: string | undefined;
    let driverFail: FailReason | undefined;
    let invalid = false;
    let streamError = false;
    let exit: { code: number | null; signal: NodeJS.Signals | null } | undefined;
    let closed = 0;
    let pending: Buffer = Buffer.alloc(0);
    let armCounts: Counts[] = [];
    let child: ChildProcess | undefined;
    let timer: ReturnType<typeof setTimeout> | undefined;

    const settle = (result: SuperviseResult): void => {
      if (settled) return;
      settled = true;
      if (timer) clearTimeout(timer);
      resolve(result);
    };
    const settleFailure = (): void => {
      settle({ lines: [...validated, failLine(invalid ? "sequence_invalid" : driverFail ?? "child_failed")], exitCode: 1 });
    };
    // Stop reading, SIGKILL the driver's process group (it is the group leader), drop the pipes.
    const stopChild = (): void => {
      stopped = true;
      const pid = child?.pid;
      if (typeof pid === "number" && Number.isInteger(pid) && pid > 0) {
        try { process.kill(-pid, "SIGKILL"); } catch { /* the group is already gone */ }
      }
      for (const stream of [child?.stdout, child?.stderr, child?.stdio?.[3]]) {
        try { stream?.destroy(); } catch { /* best effort */ }
      }
    };
    const reject = (): void => {
      invalid = true;
      stopChild();
      settleFailure();
    };
    const accept = (line: string): void => {
      if (terminalLine !== undefined || driverFail !== undefined) return reject();
      const record = validateRecord(line, versions);
      if (!record) return reject();
      if (record.probe === "fail") { driverFail = record.reason; return; }
      const slot = expected[index];
      if (!slot || record.probe !== slot.probe) return reject();
      if (record.probe === "leg" || record.probe === "arm") {
        const s = slot as Omit<ArmRecord, "counts">;
        const wantPlugins = s.control === "production" ? 0 : 1;
        if (record.mode !== s.mode || record.schema !== s.schema || record.control !== s.control || record.result !== s.result || record.counts.plugins !== wantPlugins) return reject();
        if (record.probe === "arm") armCounts.push(record.counts);
      } else if (record.probe === "pair") {
        const s = slot as PairRecord;
        const [argvCounts, initCounts] = armCounts;
        if (record.schema !== s.schema || record.control !== s.control || armCounts.length !== 2 ||
          !COUNT_KEYS.every((k) => argvCounts?.[k] === initCounts?.[k])) return reject();
        armCounts = [];
      } else if (serializeRecord(record) !== serializeRecord(slot as ProbeRecord)) return reject();
      index++;
      if (index === expected.length) terminalLine = line;
      else validated.push(line);
    };
    const onData = (chunk: Buffer): void => {
      if (settled || stopped) return;
      pending = pending.length === 0 ? chunk : Buffer.concat([pending, chunk]);
      for (;;) {
        const newline = pending.indexOf(0x0a);
        if (newline < 0) break;
        const raw = pending.subarray(0, newline);
        pending = pending.subarray(newline + 1);
        if (raw.length > MAX_LINE_BYTES) return reject();
        accept(raw.toString("utf8"));
        if (settled || stopped) return;
      }
      if (pending.length > MAX_LINE_BYTES) reject();
    };
    const maybeComplete = (): void => {
      if (settled || stopped || !exit || closed < 3) return;
      if (pending.length > 0) return reject();
      if (!invalid && !streamError && !driverFail && exit.code === 0 && exit.signal === null && terminalLine !== undefined) {
        settle({ lines: [...validated, terminalLine], exitCode: 0 });
      } else settleFailure();
    };

    try {
      // The overall deadline is child_failed whatever arrived before it, a driver fail record included.
      timer = setTimeout(() => { stopChild(); settle({ lines: [...validated, failLine("child_failed")], exitCode: 1 }); }, deadlineMs);
      const env = driverEnv(process.env);
      child = spawn(process.execPath, ["--import", "tsx", driverPath, "--supervised-driver", ...originalArgs], {
        cwd: path.resolve(import.meta.dirname, ".."), env, detached: true, stdio: ["ignore", "pipe", "pipe", "pipe"],
      });
      child.on("error", () => { stopChild(); settleFailure(); });
      child.on("exit", (code, signal) => { exit = { code, signal }; maybeComplete(); });
      if (typeof child.pid === "number") opts.onSpawn?.(child.pid);
      const streams = [child.stdout, child.stderr, child.stdio[3]];
      for (const stream of streams) {
        if (!stream) { closed++; continue; }
        stream.on("error", () => { streamError = true; });
        stream.on("close", () => { closed++; maybeComplete(); });
      }
      child.stdout?.resume();
      child.stderr?.resume();
      child.stdio[3]?.on("data", onData);
    } catch {
      stopChild();
      settleFailure();
    }
  });
}

async function main(): Promise<void> {
  let result: SuperviseResult;
  try {
    const args = parseProbeArgs(process.argv.slice(2));
    result = args ? await supervise(args) : { lines: [failLine("bad_arguments")], exitCode: 1 };
  } catch {
    result = { lines: [failLine("child_failed")], exitCode: 1 };
  }
  writeReport(result, process.stdout, (code) => process.exit(code));
}

// A report that could not be written is a failed run: the write callback sees the error (EPIPE from a reader that closed
// early) before any 'error' event, so it decides the exit code there, and the listener keeps a later error off stderr.
export function writeReport(result: SuperviseResult, stream: NodeJS.WritableStream, exit: (code: number) => void): void {
  stream.on("error", () => exit(1));
  stream.write(result.lines.map((line) => `${line}\n`).join(""), (err) => exit(err ? 1 : result.exitCode));
}

if (import.meta.main) await main();
