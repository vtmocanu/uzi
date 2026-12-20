// INTERNAL raw driver of the real-CLI checker-init probe. Run only by test/claude-checker-init.probe.ts, never by hand: it
// refuses (exit 2, nothing on fd 3) without --supervised-driver and a socket or pipe on fd 3. That probe's header documents the
// only supported way to run any of this, the network-less container invocation and its cleanup script.
//
// Its only output that counts is one canonical JSON record per line on fd 3 (serializeRecord from the probe module): a leg or arm
// per matrix cell (arms plus a pair in --compare-settings-delivery), then a terminal ok / compare-ok record, or exactly one fail
// record and exit 1. stdout and stderr are drained and discarded by the supervisor, so nothing here may depend on them, and the
// raw init lists are never emitted, only counts.
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { buildClaudeCrossCheckOptions, checkerSurface } from "../src/claude-cross-check.js";
import { CODE_VERDICT_SCHEMA, PLAN_VERDICT_SCHEMA } from "../src/codex/cross-check.js";
import { EVAL_GRADE_SCHEMA } from "../src/eval-grade-contract.js";
import { uidSplitActive } from "../src/runner-uid.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { killProcessGroupOnly, processGroupPresent } from "../src/sdk-spawn.js";
import type { Logger } from "../src/log.js";
import { MATRIX, REMOVED_BUILTIN, parseProbeArgs, serializeRecord } from "./claude-checker-init.probe.js";
import type { Control, FailReason, Mode, ProbeArgs, ProbeRecord, SchemaName } from "./claude-checker-init.probe.js";
import { runArm, runComparison } from "./claude-settings-delivery-compare.js";
import type { ArmSuccess } from "./claude-settings-delivery-compare.js";

const ARM_DEADLINE_MS = 45_000;
// A local no-op logger, not test/helpers.ts: that module loads the unit-test setup (a fake proc root under TMPDIR), which has
// no place in a real-CLI proof and would throw on a bad TMPDIR before the driver can report bad_environment.
const quietLogger: Logger = {
  debug() {}, info() {}, warn() {}, error() {}, addSecret() {}, removeSecret() {}, redactDiagnostic: (text) => text,
  child: () => quietLogger,
};
const SCHEMAS: Readonly<Record<SchemaName, Record<string, unknown> | undefined>> =
  { none: undefined, plan: PLAN_VERDICT_SCHEMA, code: CODE_VERDICT_SCHEMA, grade: EVAL_GRADE_SCHEMA };
const DENIALS = Object.values(REMOVED_BUILTIN).filter((id): id is string => id !== undefined);

function emit(record: ProbeRecord): void {
  const bytes = Buffer.from(`${serializeRecord(record)}\n`);
  let offset = 0;
  while (offset < bytes.length) offset += fs.writeSync(3, bytes, offset);
}

function die(reason: FailReason): never {
  emit({ probe: "fail", reason });
  process.exit(1);
}

function fd3IsPrivatePipe(): boolean {
  try {
    const stat = fs.fstatSync(3);
    return stat.isSocket() || stat.isFIFO();
  } catch { return false; }
}

async function main(): Promise<void> {
  if (process.argv[2] !== "--supervised-driver" || !fd3IsPrivatePipe()) process.exit(2);
  const args: ProbeArgs | undefined = parseProbeArgs(process.argv.slice(3));
  if (!args) return die("bad_arguments");

  let sawDeliveryWarning = false;
  process.on("warning", (warning) => {
    if ((warning as NodeJS.ErrnoException).code === "CLAUDE_SDK_SETTINGS_ARGV_DEPRECATED") sawDeliveryWarning = true;
  });

  // The resolved SDK package, read from the installed node_modules; the probe always exercises the SDK it asserts.
  const sdkPkg = JSON.parse(await fsp.readFile(path.join(import.meta.dirname, "..", "node_modules", "@anthropic-ai", "claude-agent-sdk", "package.json"), "utf8")) as { version?: unknown };
  if (sdkPkg.version !== args.sdkVersion) return die("sdk_version_mismatch");
  // The builder hands the CLI child runnerTmpdir() (UZI_RUNNER_TMPDIR, else TMPDIR); an explicit absolute TMPDIR keeps every probe file under the caller's root.
  if (!process.env.TMPDIR || !path.isAbsolute(process.env.TMPDIR)) return die("bad_environment");
  if (uidSplitActive()) return die("bad_environment");
  // A sanity check only: the container is started with --network none, so only loopback-style internal interfaces may exist.
  const addresses = Object.values(os.networkInterfaces()).flatMap((list) => list ?? []);
  if (addresses.length < 1 || !addresses.every((a) => a.internal === true)) return die("egress_not_denied");

  const sdk = await import("@anthropic-ai/claude-agent-sdk") as { query: SdkQueryFn };
  const root = await fsp.mkdtemp(path.join(os.tmpdir(), "claude-init-probe-"));
  const scratchTmp = await fsp.realpath(os.tmpdir());

  const arm = async (schema: SchemaName, control: Control, mode: Mode): Promise<ArmSuccess> => {
    // The arm's clock starts before the options are built, so setup counts against the same 45 s.
    const deadlineAt = Date.now() + ARM_DEADLINE_MS;
    const removed = REMOVED_BUILTIN[control];
    const outputSchema = SCHEMAS[schema];
    const home = path.join(root, `${schema}-${control}-${mode}`);
    await fsp.mkdir(home);
    const options = buildClaudeCrossCheckOptions({ cwd: root, homeDir: home, oauthToken: "dummy-offline-credential",
      log: quietLogger, secretPaths: [path.join(root, "worker-secret")], gate: { passed: false }, brief: "Return JSON findings.",
      maxTurns: 1, ...(outputSchema ? { outputSchema } : {}), ...(schema === "grade" ? { grading: true } : {}) });
    if (options.settingsDelivery !== "argv") return die("pin_missing");
    // Copy the settings map before mutating it: the production builder shares the fixed map.
    const enabledPlugins = { ...(options.settings as { enabledPlugins: Record<string, boolean> }).enabledPlugins };
    for (const denied of DENIALS) if (enabledPlugins[denied] !== false) return die("surface_drift");
    if (removed) delete enabledPlugins[removed];
    options.settings = { ...(options.settings as Record<string, unknown>), enabledPlugins };
    if (mode === "initialize") options.settingsDelivery = "initialize";
    options.pathToClaudeCodeExecutable = args.cli;
    options.env = { ...options.env, HTTPS_PROXY: "http://127.0.0.1:9", HTTP_PROXY: "http://127.0.0.1:9", ANTHROPIC_BASE_URL: "http://127.0.0.1:9" };
    // The child's effective TMPDIR is whatever the builder handed it; this fails when UZI_RUNNER_TMPDIR points elsewhere.
    // Absolute (the CLI starts in options.cwd, not here) and compared by real path, so a symlink cannot escape.
    const childTmp = options.env.TMPDIR;
    if (!childTmp || !path.isAbsolute(childTmp)) return die("bad_environment");
    const rel = path.relative(scratchTmp, await fsp.realpath(childTmp));
    if (!(rel === "" || (!rel.startsWith("..") && !path.isAbsolute(rel)))) return die("bad_environment");
    const result = await runArm({
      query: sdk.query, options, mode, cliVersion: args.cliVersion, surface: checkerSurface(outputSchema !== undefined), removed,
      kill: killProcessGroupOnly, present: (pgid) => processGroupPresent(pgid), abort: new AbortController(), deadlineAt,
    });
    // process.emitWarning delivers on a later tick.
    await new Promise<void>((resolve) => setImmediate(resolve));
    if (!result.ok) return die(result.reason);
    if (sawDeliveryWarning) return die("delivery_warning");
    return result;
  };

  let arms = 0;
  let pairs = 0;
  for (const { schema, control } of MATRIX) {
    if (args.mode === "original") {
      const leg = await arm(schema, control, "argv");
      arms++;
      emit({ probe: "leg", mode: "argv", schema, control, result: leg.result, counts: leg.counts });
      continue;
    }
    const viaArgv = await arm(schema, control, "argv");
    arms++;
    emit({ probe: "arm", mode: "argv", schema, control, result: viaArgv.result, counts: viaArgv.counts });
    const viaInitialize = await arm(schema, control, "initialize");
    arms++;
    emit({ probe: "arm", mode: "initialize", schema, control, result: viaInitialize.result, counts: viaInitialize.counts });
    const comparison = runComparison(viaArgv, viaInitialize);
    if (!comparison.ok) return die(comparison.reason);
    pairs++;
    emit({ probe: "pair", schema, control, result: comparison.result });
  }
  emit(args.mode === "original"
    ? { probe: "ok", legs: arms, cliVersion: args.cliVersion, sdkPackageVersion: args.sdkVersion }
    : { probe: "compare-ok", arms, pairs, cliVersion: args.cliVersion, sdkPackageVersion: args.sdkVersion });
  process.exit(0);
}

try {
  await main();
} catch {
  // Anything unforeseen is reported on the one channel the supervisor reads; the exit code carries the failure either way.
  try { emit({ probe: "fail", reason: "child_failed" }); } catch { /* fd 3 is gone */ }
  process.exit(1);
}
