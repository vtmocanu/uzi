// The checker-init probe's supervisor, driven against fake drivers (test/fixtures/checker-init-supervisor/driver.ts). No real CLI,
// no network: the fake driver writes whatever sequence a case needs on the supervisor's fd 3 and the supervisor must turn
// that, and only that, into the verdict.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import { existsSync } from "node:fs";
import path from "node:path";
import { Writable } from "node:stream";
import {
  CONTROLS, MATRIX, REMOVED_BUILTIN, SCHEMA_NAMES, driverEnv, expectedSequence, parseProbeArgs, serializeRecord, supervise, validateRecord,
  writeReport,
} from "./claude-checker-init.probe.js";
import type { FailReason, ProbeRecord, RunMode, SuperviseResult } from "./claude-checker-init.probe.js";
import { countsFor, fullLines } from "./fixtures/checker-init-supervisor/sequence.js";

const AGENT_DIR = path.resolve(import.meta.dirname, "..");
const FIXTURE = path.join(import.meta.dirname, "fixtures", "checker-init-supervisor", "driver.ts");
const VERSIONS = { cliVersion: "2.1.346", sdkVersion: "0.3.346" };
const MODES: RunMode[] = ["original", "compare"];
let unique = 0;

const failLine = (reason: FailReason): string => serializeRecord({ probe: "fail", reason });

async function run(behavior: string, mode: RunMode, extra: { deadlineMs?: number; onSpawn?: (pid: number) => void } = {}): Promise<SuperviseResult & { marker: string }> {
  const marker = `marker-${process.pid}-${++unique}`;
  const result = await supervise({ mode, cli: `/case/${behavior}/${marker}`, cliVersion: VERSIONS.cliVersion, sdkVersion: VERSIONS.sdkVersion,
    driverPath: FIXTURE, deadlineMs: 30_000, ...extra });
  return { ...result, marker };
}

async function groupGone(pid: number): Promise<boolean> {
  for (let i = 0; i < 100; i++) {
    try { process.kill(-pid, 0); } catch (error) {
      const code = (error as NodeJS.ErrnoException).code;
      if (code === "ESRCH") return true;
      if (code !== "EPERM") return false;
      // macOS can report EPERM while reaping the group. Only ESRCH confirms its absence.
    }
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
  return false;
}

it("waits for ESRCH if a dying group briefly reports EPERM", async (t) => {
  let probes = 0;
  t.mock.method(process, "kill", () => {
    throw Object.assign(new Error("probe"), { code: ++probes === 1 ? "EPERM" : "ESRCH" });
  });
  assert.ok(await groupGone(process.pid));
  assert.equal(probes, 2);
});

describe("the expected sequence", () => {
  it("is the matrix in order, schemas none, plan, code, grade by controls production, plugin-authoring, verbs", () => {
    assert.deepEqual([...SCHEMA_NAMES], ["none", "plan", "code", "grade"]);
    assert.deepEqual([...CONTROLS], ["production", "plugin-authoring", "verbs"]);
    assert.deepEqual(REMOVED_BUILTIN, { production: undefined, "plugin-authoring": "cc-plugin-plugin-authoring@builtin", verbs: "cc-plugin-verbs@builtin" });
    // The complete ordered matrix, written out independently of how MATRIX is built.
    assert.deepEqual(MATRIX, ["none", "plan", "code", "grade"].flatMap((schema) =>
      [{ schema, control: "production" }, { schema, control: "plugin-authoring" }, { schema, control: "verbs" }]));
    assert.equal(MATRIX.length, 12);
    assert.deepEqual(expectedSequence("original", VERSIONS).at(-1), { probe: "ok", legs: 12, cliVersion: VERSIONS.cliVersion, sdkPackageVersion: VERSIONS.sdkVersion });
    assert.deepEqual(expectedSequence("compare", VERSIONS).at(-1), { probe: "compare-ok", arms: 24, pairs: 12, cliVersion: VERSIONS.cliVersion, sdkPackageVersion: VERSIONS.sdkVersion });
  });

  it("derives every count from the matrix: legs plus a terminal, or two arms and a pair per cell plus a terminal", () => {
    const original = expectedSequence("original", VERSIONS);
    const compare = expectedSequence("compare", VERSIONS);
    assert.equal(original.length, MATRIX.length + 1);
    assert.equal(compare.length, 3 * MATRIX.length + 1);
    assert.deepEqual(original.at(-1), { probe: "ok", legs: MATRIX.length, cliVersion: VERSIONS.cliVersion, sdkPackageVersion: VERSIONS.sdkVersion });
    assert.deepEqual(compare.at(-1), { probe: "compare-ok", arms: 2 * MATRIX.length, pairs: MATRIX.length, cliVersion: VERSIONS.cliVersion, sdkPackageVersion: VERSIONS.sdkVersion });
    assert.deepEqual(compare.slice(0, 3).map((s) => [s.probe, "mode" in s ? s.mode : undefined]), [["arm", "argv"], ["arm", "initialize"], ["pair", undefined]]);
  });
});

describe("parseProbeArgs", () => {
  it("accepts the original and the compare form", () => {
    assert.deepEqual(parseProbeArgs(["/abs/claude", "2.1.346", "0.3.346"]), { mode: "original", cli: "/abs/claude", cliVersion: "2.1.346", sdkVersion: "0.3.346" });
    assert.equal(parseProbeArgs(["--compare-settings-delivery", "/abs/claude", "2.1.346", "0.3.346"])?.mode, "compare");
  });

  it("refuses everything else", () => {
    const bad: string[][] = [
      [], ["/abs/claude", "2.1.346"], ["/abs/claude", "2.1.346", "0.3.346", "extra"], ["relative/claude", "2.1.346", "0.3.346"],
      ["/abs/claude", "2.1", "0.3.346"], ["/abs/claude", "2.1.346", "v0.3.346"], ["/abs/claude", "2.1.346", "0.3.346-rc.1"],
      ["--bogus", "/abs/claude", "2.1.346", "0.3.346"], ["--compare-settings-delivery=1", "/abs/claude", "2.1.346", "0.3.346"],
      ["--compare-settings-delivery", "--compare-settings-delivery", "/abs/claude", "2.1.346", "0.3.346"],
      ["--compare-settings-delivery", "--bogus", "/abs/claude", "2.1.346", "0.3.346"],
    ];
    for (const args of bad) assert.equal(parseProbeArgs(args), undefined, args.join(" "));
  });
});

describe("validateRecord", () => {
  const leg: ProbeRecord = { probe: "leg", mode: "argv", schema: "plan", control: "verbs", result: "refused", counts: countsFor("verbs") };
  const good = serializeRecord(leg);

  it("round-trips every record kind through the canonical serializer", () => {
    for (const mode of MODES) {
      for (const line of fullLines(mode, VERSIONS)) assert.equal(serializeRecord(validateRecord(line, VERSIONS)!), line);
    }
    assert.deepEqual(validateRecord(failLine("timeout"), VERSIONS), { probe: "fail", reason: "timeout" });
  });

  it("rejects anything that is not the canonical rendering of a well-formed record", () => {
    const bad: Array<[string, string]> = [
      ["whitespace", good.replace(",", ", ")],
      ["reordered keys", '{"schema":"plan","probe":"leg"}'],
      ["extra key", good.replace("}}", '},"reason":"timeout"}')],
      ["missing key", good.replace('"result":"refused",', "")],
      ["duplicate member", good.replace('{"probe":"leg"', '{"probe":"leg","probe":"leg"')],
      ["__proto__ member", `{"__proto__":{},${good.slice(1)}`],
      ["negative count", good.replace('"tools":3', '"tools":-1')],
      ["fractional count", good.replace('"tools":3', '"tools":1.5')],
      ["string count", good.replace('"tools":3', '"tools":"3"')],
      ["unsafe count", good.replace('"tools":3', '"tools":9007199254740993')],
      ["extra count key", good.replace('"mcpServers":0', '"mcpServers":0,"extra":0')],
      ["unknown schema", good.replace('"plan"', '"other"')],
      ["a leg that is not argv", good.replace('"argv"', '"initialize"')],
      ["a pair with counts", `{"probe":"pair","schema":"plan","control":"verbs","result":"match","counts":${JSON.stringify(countsFor("verbs"))}}`],
      ["a pair result that is not match", '{"probe":"pair","schema":"plan","control":"verbs","result":"accepted"}'],
      ["an unknown reason", '{"probe":"fail","reason":"anything"}'],
      ["the wrong cli version", serializeRecord({ probe: "ok", legs: 1, cliVersion: "9.9.9", sdkPackageVersion: VERSIONS.sdkVersion })],
      ["the wrong sdk version", serializeRecord({ probe: "compare-ok", arms: 2, pairs: 1, cliVersion: VERSIONS.cliVersion, sdkPackageVersion: "9.9.9" })],
      ["an array", "[]"], ["null", "null"], ["a number", "7"], ["not JSON", "{"], ["empty", ""],
    ];
    for (const [name, line] of bad) assert.equal(validateRecord(line, VERSIONS), undefined, name);
  });
});

interface Case {
  name: string;
  behavior: string;
  modes?: RunMode[];
  /** Validated records the supervisor prints before its fail line, as indexes into the clean sequence's non-terminal lines. */
  prefix: number;
  reason: FailReason;
  /** The validated records the case prints when they are not simply the first `prefix` clean lines. */
  printed?: (clean: string[]) => string[];
}
const FAILURES: Case[] = [
  { name: "a startup throw before any record", behavior: "startup-throw", prefix: 0, reason: "child_failed" },
  { name: "a missing record", behavior: "missing-record", prefix: 2, reason: "sequence_invalid" },
  { name: "a record with the wrong mode", behavior: "wrong-mode", prefix: 1, reason: "sequence_invalid" },
  { name: "records out of order", behavior: "out-of-order", prefix: 0, reason: "sequence_invalid" },
  { name: "a duplicated identity", behavior: "duplicate-identity", prefix: 1, reason: "sequence_invalid" },
  { name: "a terminal without its records", behavior: "terminal-only", prefix: 0, reason: "sequence_invalid" },
  { name: "the records without a terminal, exit 0", behavior: "incomplete", prefix: -1, reason: "child_failed" },
  { name: "a full sequence followed by exit 1", behavior: "exit1-after-terminal", prefix: -1, reason: "child_failed" },
  { name: "a duplicate JSON member", behavior: "dup-member", prefix: 1, reason: "sequence_invalid" },
  { name: "a __proto__ member", behavior: "proto-key", prefix: 1, reason: "sequence_invalid" },
  { name: "an oversized line", behavior: "oversized-line", prefix: 1, reason: "sequence_invalid" },
  { name: "an oversized partial line", behavior: "oversized-partial", prefix: 1, reason: "sequence_invalid" },
  { name: "one extra record after the terminal", behavior: "extra-after-terminal", prefix: -1, reason: "sequence_invalid" },
  { name: "a whole extra sequence after the terminal", behavior: "extra-count-after-terminal", prefix: -1, reason: "sequence_invalid" },
  { name: "an in-sequence fail record", behavior: "fail-record", prefix: 2, reason: "init_missing" },
  { name: "a record after a fail record", behavior: "fail-then-extra", prefix: 1, reason: "sequence_invalid" },
  { name: "a production record that loaded a plugin", behavior: "production-plugin", prefix: 0, reason: "sequence_invalid" },
  { name: "a pair whose arms disagree on counts", behavior: "pair-count-mismatch", modes: ["compare"], prefix: 2, reason: "sequence_invalid",
    // Both arms are individually valid; only the pair that follows them is refused.
    printed: (clean) => [clean[0]!, serializeRecord({ ...validateRecord(clean[1]!, VERSIONS)!, counts: { ...countsFor("production"), tools: 4 } } as ProbeRecord)] },
];

describe("supervise", () => {
  it("passes exactly the three allowed environment keys to spawn, even on Darwin", () => {
    const source = { PATH: "/bin", TMPDIR: "/tmp/driver", HOME: "/caller", __CF_USER_TEXT_ENCODING: "inherited", EXTRA: "unexpected" };
    assert.deepEqual(driverEnv(source), { PATH: source.PATH, TMPDIR: source.TMPDIR, HOME: source.TMPDIR });
  });

  for (const mode of MODES) {
    describe(`${mode} mode`, () => {
      const clean = fullLines(mode, VERSIONS);

      it("passes the exact clean sequence through, ending with the terminal record", async () => {
        const result = await run("clean", mode);
        assert.deepEqual(result.lines, clean);
        assert.equal(result.exitCode, 0);
        assert.equal(JSON.parse(result.lines.at(-1)!).probe, mode === "original" ? "ok" : "compare-ok");
      });

      it("ignores everything the driver writes to stdout and stderr", async () => {
        const result = await run("noise", mode);
        assert.deepEqual(result.lines, clean);
        assert.equal(result.exitCode, 0);
        assert.ok(!result.lines.join("\n").includes(result.marker));
      });

      for (const c of FAILURES) {
        if (c.modes && !c.modes.includes(mode)) continue;
        it(`fails on ${c.name} with ${c.reason}, printing only the validated prefix`, async () => {
          const result = await run(c.behavior, mode);
          const records = c.printed ? c.printed(clean) : clean.slice(0, c.prefix < 0 ? clean.length - 1 : c.prefix);
          assert.deepEqual(result, { lines: [...records, failLine(c.reason)], exitCode: 1, marker: result.marker });
          assert.ok(!result.lines.some((line) => line.includes(result.marker)));
          assert.ok(!result.lines.slice(0, -1).some((line) => /"probe":"(ok|compare-ok)"/.test(line)), "no terminal on a failure");
        });
      }

      it("fails a driver that keeps the pipes alive after a clean sequence, and kills its group", async () => {
        let pid = 0;
        const result = await run("hang-after-sequence", mode, { deadlineMs: 1500, onSpawn: (p) => { pid = p; } });
        assert.deepEqual(result.lines, [...clean.slice(0, -1), failLine("child_failed")]);
        assert.equal(result.exitCode, 1);
        assert.ok(pid > 0);
        assert.ok(await groupGone(pid), "the driver's process group is gone");
      });

      it("hands the driver only PATH, TMPDIR and a HOME equal to TMPDIR", async () => {
        assert.ok(process.env.TMPDIR, "the suite runs with an explicit TMPDIR");
        const result = await run("env-check", mode);
        assert.deepEqual(result.lines, clean);
        assert.equal(result.exitCode, 0);
      });

      it("reports child_failed when the deadline expires after a driver fail record", async () => {
        let pid = 0;
        const result = await run("fail-then-hang", mode, { deadlineMs: 1000, onSpawn: (p) => { pid = p; } });
        assert.deepEqual(result.lines, [...clean.slice(0, 2), failLine("child_failed")]);
        assert.equal(result.exitCode, 1);
        assert.ok(await groupGone(pid));
      });

      it("fails a driver that never writes anything, and kills its group", async () => {
        let pid = 0;
        const result = await run("hang-silent", mode, { deadlineMs: 1000, onSpawn: (p) => { pid = p; } });
        assert.deepEqual(result.lines, [failLine("child_failed")]);
        assert.ok(await groupGone(pid));
      });

      it("does not pass while a group member still holds stdout, even after a clean exit 0", async () => {
        let pid = 0;
        const result = await run("pipe-holder", mode, { deadlineMs: 1500, onSpawn: (p) => { pid = p; } });
        assert.deepEqual(result.lines, [...clean.slice(0, -1), failLine("child_failed")]);
        assert.equal(result.exitCode, 1);
        assert.ok(await groupGone(pid), "the grandchild in the driver's group was killed with it");
      });
    });
  }
});

describe("the plain-node entry", () => {
  const entry = (...args: string[]) => spawnSync(process.execPath, ["test/claude-checker-init.probe.ts", ...args], {
    cwd: AGENT_DIR, encoding: "utf8", env: { PATH: process.env.PATH ?? "" }, timeout: 20_000,
  });
  const BAD = `${failLine("bad_arguments")}\n`;

  it("refuses a missing or relative TMPDIR with bad_environment before spawning the driver", () => {
    const relative = `rel-tmp-${process.pid}`;
    for (const env of [{ PATH: process.env.PATH ?? "" }, { PATH: process.env.PATH ?? "", TMPDIR: relative }]) {
      const result = spawnSync(process.execPath, ["test/claude-checker-init.probe.ts", "/abs/cli", "1.2.3", "4.5.6"], {
        cwd: AGENT_DIR, encoding: "utf8", env, timeout: 20_000,
      });
      assert.equal(result.stdout, `${failLine("bad_environment")}\n`, JSON.stringify(env.TMPDIR));
      assert.equal(result.stderr, "");
      assert.equal(result.status, 1);
    }
    // Nothing was launched, so nothing (not even a tsx cache) was written under the relative TMPDIR.
    assert.equal(existsSync(path.join(AGENT_DIR, relative)), false);
  });

  it("keeps stderr empty when the reader has already closed stdout", async () => {
    const child = spawn(process.execPath, ["test/claude-checker-init.probe.ts", "relative/cli", "1.2.3", "4.5.6"], {
      cwd: AGENT_DIR, env: { PATH: process.env.PATH ?? "" }, stdio: ["ignore", "pipe", "pipe"],
    });
    child.stdout!.destroy();
    let stderr = "";
    child.stderr!.on("data", (chunk: Buffer) => { stderr += chunk.toString(); });
    const [code] = await once(child, "close") as [number | null];
    assert.equal(stderr, "");
    assert.equal(code, 1);
  });

  it("exits 1 when a passing report cannot be written, and with the verdict's code once it is", async () => {
    const ok: SuperviseResult = { lines: ['{"probe":"ok"}'], exitCode: 0 };
    const exits = async (stream: Writable): Promise<number[]> => {
      const codes: number[] = [];
      writeReport(ok, stream, (code) => { codes.push(code); });
      await new Promise((resolve) => setImmediate(resolve));
      return codes;
    };
    const lost = new Writable({
      write(_chunk, _enc, cb) { cb(Object.assign(new Error("write EPIPE"), { code: "EPIPE" })); },
    });
    assert.equal((await exits(lost))[0], 1);
    let written = "";
    const kept = new Writable({ write(chunk: Buffer, _enc, cb) { written += chunk.toString(); cb(); } });
    assert.deepEqual(await exits(kept), [0]);
    assert.equal(written, '{"probe":"ok"}\n');
  });

  it("runs under plain node and rejects bad arguments before spawning anything", () => {
    const cases: string[][] = [
      ["relative/cli", "1.2.3", "4.5.6"],
      ["/abs/cli", "1.2", "4.5.6"],
      ["/abs/cli", "1.2.3", "x"],
      ["--bogus", "/abs/cli", "1.2.3", "4.5.6"],
      ["--compare-settings-delivery", "relative/cli", "1.2.3", "4.5.6"],
      ["--compare-settings-delivery", "/abs/cli", "1.2.3"],
      [],
    ];
    for (const args of cases) {
      const result = entry(...args);
      assert.equal(result.stdout, BAD, args.join(" "));
      assert.equal(result.stderr, "", args.join(" "));
      assert.equal(result.status, 1, args.join(" "));
    }
  });
});
