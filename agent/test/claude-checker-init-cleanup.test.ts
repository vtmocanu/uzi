// agent/test/claude-checker-init-cleanup.sh against a stub `docker` on PATH: the exact docker argv
// sequence, the exit code, whether the probe temp dir survives, and the single stderr line on
// failure. No real docker is ever invoked; the stub records each call and replays a scripted result.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  accessSync, chmodSync, constants, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync,
  symlinkSync, writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const testDir = fileURLToPath(new URL("./", import.meta.url));
const repo = realpathSync(path.resolve(testDir, "../.."));
const scratch = path.join(repo, ".uzi", "scratch");
const script = path.join(testDir, "claude-checker-init-cleanup.sh");

const ID = "0123456789abcdef".repeat(4);
const ID2 = "fedcba9876543210".repeat(4);
const FORMAT = "{{.ID}} {{.Names}}";
const LEAK = "STUB-LEAK-MARKER";
const STUB_SECS = 1;

// One scripted docker result, by call index (1-based): stdout, exit code, or hang past the timeout.
type Call = { stdout?: string; rc?: number; hang?: boolean };

const DOCKER_STUB = `#!/usr/bin/env bash
dir="$STUB_DIR"
n=1
if [[ -f "$dir/docker.log" ]]; then n=$(( $(wc -l < "$dir/docker.log") + 1 )); fi
( IFS=$'\\t'; printf '%s\\n' "$*" ) >> "$dir/docker.log"
if [[ -f "$dir/call-$n.hang" ]]; then exec sleep 30; fi
if [[ -f "$dir/call-$n.stdout" ]]; then cat "$dir/call-$n.stdout"; fi
if [[ -f "$dir/call-$n.rc" ]]; then
  rc=$(cat "$dir/call-$n.rc")
  if [[ $rc != 0 ]]; then echo "${LEAK}-stderr" >&2; fi
  exit "$rc"
fi
echo "${LEAK}-unscripted" >&2
exit 99
`;

// Records the arguments of every `timeout` the script runs, then runs the real one.
const TIMEOUT_STUB = `#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$STUB_DIR/timeout.log"
exec "$REAL_TIMEOUT" "$@"
`;

function findOnPath(binary: string): string {
  for (const dir of (process.env.PATH ?? "").split(path.delimiter)) {
    const candidate = path.join(dir, binary);
    try {
      accessSync(candidate, constants.X_OK);
      return candidate;
    } catch {
      // keep looking
    }
  }
  throw new Error(`${binary} not found on PATH`);
}
const realTimeout = findOnPath("timeout");

const cleanups: string[] = [];

function forceRemove(target: string): void {
  if (!existsSync(target) && !isLink(target)) return;
  spawnSync("chmod", ["-R", "u+rwX", target]);
  rmSync(target, { recursive: true, force: true });
}

function isLink(target: string): boolean {
  return spawnSync("test", ["-L", target]).status === 0;
}

afterEach(() => {
  for (const target of cleanups.splice(0)) forceRemove(target);
});

function track(target: string): string {
  cleanups.push(target);
  return target;
}

describe("documented offline probe invocation", () => {
  // Exercise the documented example. No Docker access, including when setup fails and T would be empty.
  const recipe = readFileSync(path.join(testDir, "claude-checker-init.probe.ts"), "utf8")
    .split("\n").filter((line) => line.startsWith("//   ")).map((line) => line.slice(5)).join("\n")
    .replace("[--compare-settings-delivery]", "").replace("<cli ver> <sdk ver>", "2.1.346 0.3.346");

  function invoke(failure: string, shell = "bash") {
    const root = track(mkdtempSync(path.join(tmpdir(), "cci-recipe-")));
    const stubs = `
      mkdir() {
        local target
        for target in "$@"; do
          [[ $target == -p || $target == "$PWD/"* ]] || return 1
          [[ $failure != work || $target != */work ]] || return 1
        done
        command mkdir "$@"
      }
      mktemp() { [[ $failure != mktemp ]] && command mktemp "$@"; }
      timeout() {
        [[ -d "$T/work" && $T == "$PWD"/.uzi/scratch/probe-tmp.* && $CID == "$T/cid" ]] || { echo invalid; return 99; }
        [[ " $* " == *" -v \${W}:\${W}:ro -v $T/work:$T/work "* ]] || { echo invalid-mount; return 99; }
        echo run
        [[ $failure != probe ]] || return 42
      }
      docker() { echo unexpected; return 1; }
      bash() { echo cleanup; [[ $failure != cleanup ]]; }
    `;
    return spawnSync(shell, ["-c", stubs + recipe], { cwd: root, encoding: "utf8", env: { PATH: process.env.PATH, HOME: root, failure } });
  }

  if (process.platform === "darwin") {
    it("keeps the worktree bind read-only under macOS zsh", () => {
      const result = invoke("none", "/bin/zsh");
      assert.equal(result.stdout, "run\ncleanup\n");
      assert.equal(result.status, 0, result.stderr);
    });
  }

  for (const step of ["mktemp", "work"]) {
    it(`stops before Docker and cleanup when ${step} fails`, () => {
      const result = invoke(step);
      assert.equal(result.stdout, "");
      assert.equal(result.status, 1);
    });
  }
  for (const [failure, status] of [["none", 0], ["probe", 42], ["cleanup", 1]] as const) {
    it(`runs from a clean checkout and preserves status ${status} (failure: ${failure})`, () => {
      const result = invoke(failure);
      assert.equal(result.stdout, "run\ncleanup\n");
      assert.equal(result.status, status, result.stderr);
    });
  }
});

interface Probe {
  T: string;
  name: string;
  suffix: string;
}

// A probe temp dir shaped like the real one: a direct child of <repo>/.uzi/scratch with a work/
// tree whose nested config dir is read-only, so removal only succeeds after chmod -R.
function makeProbe(cid: string | null | { symlink: true } | { directory: true } = ID): Probe {
  mkdirSync(scratch, { recursive: true });
  const T = track(mkdtempSync(path.join(scratch, "probe-tmp.")));
  const suffix = path.basename(T).slice("probe-tmp.".length);
  mkdirSync(path.join(T, "work", ".uzi-claude-config", "nested"), { recursive: true });
  writeFileSync(path.join(T, "work", ".uzi-claude-config", "nested", "settings.json"), "{}");
  chmodSync(path.join(T, "work", ".uzi-claude-config", "nested", "settings.json"), 0o444);
  chmodSync(path.join(T, "work", ".uzi-claude-config", "nested"), 0o555);
  chmodSync(path.join(T, "work", ".uzi-claude-config"), 0o555);
  if (typeof cid === "string") writeFileSync(path.join(T, "cid"), cid);
  else if (cid && "symlink" in cid) symlinkSync(path.join(T, "work"), path.join(T, "cid"));
  else if (cid && "directory" in cid) mkdirSync(path.join(T, "cid"));
  return { T, name: `cdr-probe-probe-tmp.${suffix}`, suffix };
}

interface Outcome {
  status: number | null;
  stdout: string;
  stderr: string;
  docker: string[][];
  timeouts: string[];
  elapsedMs: number;
}

interface RunOptions {
  env?: Record<string, string | undefined>;
  args?: string[];
}

function runScript(probe: Pick<Probe, "T" | "name">, calls: Call[], options: RunOptions = {}): Outcome {
  const stubDir = track(mkdtempSync(path.join(tmpdir(), "cci-stub-")));
  writeFileSync(path.join(stubDir, "docker"), DOCKER_STUB, { mode: 0o755 });
  writeFileSync(path.join(stubDir, "timeout"), TIMEOUT_STUB, { mode: 0o755 });
  calls.forEach((call, i) => {
    const n = i + 1;
    if (call.hang) writeFileSync(path.join(stubDir, `call-${n}.hang`), "");
    if (call.stdout !== undefined) writeFileSync(path.join(stubDir, `call-${n}.stdout`), call.stdout);
    if (!call.hang) writeFileSync(path.join(stubDir, `call-${n}.rc`), String(call.rc ?? 0));
  });
  const env: Record<string, string> = {
    PATH: `${stubDir}${path.delimiter}${process.env.PATH ?? ""}`,
    STUB_DIR: stubDir,
    REAL_TIMEOUT: realTimeout,
    UZI_PROBE_CLEANUP_TESTONLY: "1",
    UZI_PROBE_CLEANUP_TIMEOUT_SECS: String(STUB_SECS),
  };
  for (const [key, value] of Object.entries(options.env ?? {})) {
    if (value === undefined) delete env[key];
    else env[key] = value;
  }
  const started = Date.now();
  const result = spawnSync("bash", [script, ...(options.args ?? [probe.T, probe.name])], {
    env,
    encoding: "utf8",
    timeout: 60_000,
  });
  const elapsedMs = Date.now() - started;
  return {
    status: result.status,
    stdout: result.stdout,
    stderr: result.stderr,
    docker: readRecords(path.join(stubDir, "docker.log")),
    timeouts: readRecords(path.join(stubDir, "timeout.log")).map((record) => record.join("\t")),
    elapsedMs,
  };
}

function readRecords(file: string): string[][] {
  if (!existsSync(file)) return [];
  return readFileSync(file, "utf8").split("\n").filter((line) => line !== "").map((line) => line.split("\t"));
}

// Docker's own argv for the two queries and the removal, written out literally. The name filter
// escapes the one dot of "probe-tmp.<suffix>".
function nameQuery(p: Probe): string[] {
  return ["ps", "-a", "--no-trunc", "--filter", `name=^cdr-probe-probe-tmp\\.${p.suffix}$`, "--format", FORMAT];
}
function idQuery(id: string = ID): string[] {
  return ["ps", "-a", "--no-trunc", "--filter", `id=${id}`, "--format", FORMAT];
}
function removal(id: string = ID): string[] {
  return ["rm", "-f", id];
}
const pair = (p: Probe, id: string = ID): string => `${id} ${p.name}\n`;

function assertDockerCalls(out: Outcome, expected: string[][]): void {
  assert.deepEqual(out.docker, expected);
  // Every docker call is wrapped in the bounded timeout; nothing else is run under it.
  assert.deepEqual(out.timeouts, expected.map((argv) => ["-k", "5", String(STUB_SECS), "docker", ...argv].join(" ")));
}

function assertRemoved(out: Outcome, probe: Probe, expected: string[][]): void {
  assert.equal(out.status, 0, out.stderr);
  assert.equal(out.stderr, "");
  assert.equal(out.stdout, "");
  assert.equal(existsSync(probe.T), false);
  assertDockerCalls(out, expected);
}

// Exit 1, the probe dir kept, one reason line on stderr, none of docker's output in it, and no
// removal call unless the case expects it (a removal that succeeded before the failure).
function assertFailed(out: Outcome, probe: Probe | null, expected: string[][]): void {
  assert.equal(out.status, 1, `stderr: ${out.stderr}`);
  assert.match(out.stderr, /^claude-checker-init-cleanup: [^\n]+\n$/);
  assert.equal(out.stdout, "");
  assert.ok(!out.stderr.includes(LEAK) && !out.stdout.includes(LEAK));
  if (probe) assert.equal(existsSync(probe.T), true);
  assertDockerCalls(out, expected);
}

function noRemoval(out: Outcome): void {
  assert.equal(out.docker.some((argv) => argv[0] === "rm"), false);
}

describe("claude-checker-init-cleanup: removal allowed", () => {
  it("removes the dir when a valid cid is recorded and both queries are empty", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, {}]);
    assertRemoved(out, p, [nameQuery(p), idQuery()]);
  });

  it("removes the dir with no cid file after a single empty name query", () => {
    const p = makeProbe(null);
    const out = runScript(p, [{}]);
    assertRemoved(out, p, [nameQuery(p)]);
  });

  it("tolerates exactly one trailing newline in the cid file", () => {
    const p = makeProbe(`${ID}\n`);
    const out = runScript(p, [{}, {}]);
    assertRemoved(out, p, [nameQuery(p), idQuery()]);
  });

  it("removes the dir when the cid is malformed but no container remains", () => {
    const p = makeProbe("not-a-container-id");
    const out = runScript(p, [{}]);
    assertRemoved(out, p, [nameQuery(p)]);
  });

  it("treats an empty cid like a malformed one when nothing remains", () => {
    const p = makeProbe("");
    const out = runScript(p, [{}]);
    assertRemoved(out, p, [nameQuery(p)]);
  });

  it("removes the one matching container once, de-duplicated across both queries", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, { stdout: pair(p) }, {}, {}, {}]);
    assertRemoved(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });

  it("removes the container when only the name query returns it", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, {}, {}]);
    assertRemoved(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });

  it("removes the container when only the id query returns it", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, { stdout: pair(p) }, {}, {}, {}]);
    assertRemoved(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });

  it("accepts docker output without a trailing newline", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: `${ID} ${p.name}` }, {}, {}, {}, {}]);
    assertRemoved(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });
});

describe("claude-checker-init-cleanup: query failures", () => {
  it("fails when the name query exits non-zero", () => {
    const p = makeProbe();
    const out = runScript(p, [{ rc: 3, stdout: `${LEAK}-stdout\n` }]);
    assertFailed(out, p, [nameQuery(p)]);
  });

  it("fails when the name query exits non-zero even though it printed a matching line", () => {
    const p = makeProbe();
    const out = runScript(p, [{ rc: 1, stdout: pair(p) }]);
    assertFailed(out, p, [nameQuery(p)]);
    noRemoval(out);
  });

  it("fails fast when the name query hangs past the timeout", () => {
    const p = makeProbe();
    const out = runScript(p, [{ hang: true }]);
    assertFailed(out, p, [nameQuery(p)]);
    assert.ok(out.elapsedMs < 15_000, `took ${out.elapsedMs} ms`);
  });

  it("fails when the id query fails after the name query listed the pair", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, { rc: 2, stdout: `${LEAK}-stdout\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("fails when the id query exits non-zero but printed the matching pair", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, { rc: 1, stdout: pair(p) }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("fails fast when the id query hangs after the name query listed the pair", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, { hang: true }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
    assert.ok(out.elapsedMs < 15_000, `took ${out.elapsedMs} ms`);
  });

  it("fails when the name query is empty but the id query fails", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, { rc: 2, stdout: `${LEAK}-stdout\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("fails when the name query is empty but the id query hangs", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, { hang: true }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    assert.ok(out.elapsedMs < 15_000, `took ${out.elapsedMs} ms`);
  });
});

describe("claude-checker-init-cleanup: malformed docker output", () => {
  const cases: Array<[string, (p: Probe) => string]> = [
    ["one field", () => `${ID}\n`],
    ["three fields", (p) => `${ID} ${p.name} extra\n`],
    ["a 12-character id", (p) => `${ID.slice(0, 12)} ${p.name}\n`],
    ["uppercase hex", (p) => `${ID.toUpperCase()} ${p.name}\n`],
    ["a trailing carriage return", (p) => `${ID} ${p.name}\r\n`],
    ["a blank line between two lines", (p) => `${ID} ${p.name}\n\n${ID2} ${p.name}\n`],
    ["a leading blank line", (p) => `\n${ID} ${p.name}\n`],
    ["a double space separator", (p) => `${ID}  ${p.name}\n`],
    ["a tab separator", (p) => `${ID}\t${p.name}\n`],
    ["whitespace only", () => " \n"],
    // Raw record boundaries are kept: command substitution would strip these trailing newlines and drop the NULs.
    ["a blank-only reply", () => "\n"],
    ["a reply of several blank lines", () => "\n\n\n"],
    ["a matching row followed by a blank line", (p) => `${pair(p)}\n`],
    ["a NUL inside the row", (p) => `${ID}\0 ${p.name}\n`],
    ["a NUL that would join two fields", (p) => `${ID}\0${p.name}\n`],
    ["a NUL after the matching row", (p) => `${pair(p)}\0`],
    ["a NUL separating two identical matching rows", (p) => `${ID} ${p.name}\0${pair(p)}`],
    ["an oversized reply of identical matching rows", (p) => pair(p).repeat(Math.ceil(70_000 / pair(p).length))],
    ["a NUL-only reply", () => "\0"],
  ];
  for (const [label, build] of cases) {
    it(`fails on ${label} in the name query`, () => {
      const p = makeProbe();
      const out = runScript(p, [{ stdout: build(p) }]);
      assertFailed(out, p, [nameQuery(p)]);
      if (label.startsWith("an oversized")) assert.equal(out.stderr, "claude-checker-init-cleanup: docker ps output too large\n");
    });
  }

  it("refuses a matching row whose final newline is a NUL, without removing anything", () => {
    // The NUL becomes '?', so the row is well formed but its name is not NAME: the id query runs, then ownership fails.
    const p = makeProbe();
    const out = runScript(p, [{ stdout: `${ID} ${p.name}\0` }, {}]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("fails on a malformed line in the id query", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, { stdout: `${ID.slice(0, 12)} ${p.name}\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
  });

  it("fails when a malformed line follows a valid one", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: `${pair(p)}garbage\n` }]);
    assertFailed(out, p, [nameQuery(p)]);
  });
});

describe("claude-checker-init-cleanup: ownership evidence does not match", () => {
  it("refuses a container with the recorded id but a different name", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, { stdout: `${ID} someone-elses-container\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("refuses a container with the probe name but a different id", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p, ID2) }, {}]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("refuses two distinct lines even when each matches one half of the evidence", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p, ID2) }, { stdout: `${ID} other-name\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  it("refuses two distinct lines inside one query", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: `${pair(p)}${pair(p, ID2)}` }, {}]);
    assertFailed(out, p, [nameQuery(p), idQuery()]);
    noRemoval(out);
  });

  for (const [label, cid] of [
    ["missing", null],
    ["empty", ""],
    ["too short", ID.slice(0, 12)],
    ["uppercase", ID.toUpperCase()],
    ["too long", `${ID}0`],
    ["followed by two newlines", `${ID}\n\n`],
    ["a symlink", { symlink: true as const }],
    ["a directory", { directory: true as const }],
  ] as const) {
    it(`refuses a remaining named container when the cid is ${label}`, () => {
      const p = makeProbe(cid);
      const out = runScript(p, [{ stdout: pair(p) }]);
      assertFailed(out, p, [nameQuery(p)]);
      noRemoval(out);
    });
  }

  // An unreadable cid is an invalid recorded ID: the name query still runs, one stderr line, no removal.
  // Root reads a mode-000 file anyway, so the case only means something for an unprivileged uid.
  it("refuses a remaining named container when the cid cannot be read", { skip: process.getuid?.() === 0 }, () => {
    const p = makeProbe();
    chmodSync(path.join(p.T, "cid"), 0o000);
    const out = runScript(p, [{ stdout: pair(p) }]);
    assertFailed(out, p, [nameQuery(p)]);
    noRemoval(out);
  });

  it("removes the dir when the cid cannot be read and nothing remains", { skip: process.getuid?.() === 0 }, () => {
    const p = makeProbe();
    chmodSync(path.join(p.T, "cid"), 0o000);
    const out = runScript(p, [{}]);
    assertRemoved(out, p, [nameQuery(p)]);
  });
});

describe("claude-checker-init-cleanup: failures after the removal", () => {
  it("keeps the dir when docker rm fails", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, { stdout: pair(p) }, { rc: 1, stdout: `${LEAK}-stdout\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal()]);
  });

  it("keeps the dir when docker rm hangs past the timeout", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, { hang: true }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal()]);
    assert.ok(out.elapsedMs < 15_000, `took ${out.elapsedMs} ms`);
  });

  it("keeps the dir when the re-query still lists the container by name", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, { stdout: pair(p) }, {}]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });

  it("keeps the dir when the re-query still lists the container by id", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, {}, { stdout: pair(p) }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });

  it("keeps the dir when the first re-query errors", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, { rc: 4, stdout: `${LEAK}-stdout\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p)]);
  });

  it("keeps the dir when the second re-query errors", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, {}, { rc: 4, stdout: `${LEAK}-stdout\n` }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p), idQuery()]);
  });

  it("keeps the dir when the re-query hangs", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, { hang: true }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p)]);
    assert.ok(out.elapsedMs < 15_000, `took ${out.elapsedMs} ms`);
  });

  it("keeps the dir when the re-query returns a blank-only reply", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, { stdout: "\n" }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p)]);
  });

  it("keeps the dir when the re-query returns malformed output", () => {
    const p = makeProbe();
    const out = runScript(p, [{ stdout: pair(p) }, {}, {}, { stdout: "garbage\n" }]);
    assertFailed(out, p, [nameQuery(p), idQuery(), removal(), nameQuery(p)]);
  });
});

describe("claude-checker-init-cleanup: bad inputs fail before any docker call", () => {
  function assertRejected(out: Outcome, keep: string | null): void {
    assertFailed(out, null, []);
    if (keep) assert.equal(existsSync(keep), true);
  }

  it("rejects a dir outside the scratch dir", () => {
    const outside = track(mkdtempSync(path.join(tmpdir(), "probe-tmp.")));
    const name = `cdr-probe-${path.basename(outside)}`;
    assertRejected(runScript({ T: outside, name }, []), outside);
  });

  it("rejects a dir outside the scratch dir even under /tmp", () => {
    const outside = track(mkdtempSync(path.join("/tmp", "probe-tmp.")));
    const name = `cdr-probe-${path.basename(outside)}`;
    assertRejected(runScript({ T: outside, name }, []), outside);
  });

  it("rejects a dir nested deeper than a direct child of scratch", () => {
    mkdirSync(scratch, { recursive: true });
    const parent = track(mkdtempSync(path.join(scratch, "nest-")));
    const T = path.join(parent, "probe-tmp.abc");
    mkdirSync(T);
    assertRejected(runScript({ T, name: "cdr-probe-probe-tmp.abc" }, []), T);
  });

  it("rejects a dir with the wrong prefix", () => {
    mkdirSync(scratch, { recursive: true });
    const T = track(mkdtempSync(path.join(scratch, "other.")));
    const name = `cdr-probe-${path.basename(T)}`;
    assertRejected(runScript({ T, name }, []), T);
  });

  it("rejects the scratch dir itself", () => {
    mkdirSync(scratch, { recursive: true });
    assertRejected(runScript({ T: scratch, name: "cdr-probe-scratch" }, []), scratch);
  });

  it("rejects a symlink to a valid probe dir", () => {
    const real = makeProbe();
    const link = track(path.join(scratch, `probe-tmp.link${real.suffix}`));
    symlinkSync(real.T, link);
    assertRejected(runScript({ T: link, name: `cdr-probe-${path.basename(link)}` }, []), real.T);
  });

  it("rejects a symlink named like a probe dir that points outside scratch", () => {
    const outside = track(mkdtempSync(path.join(tmpdir(), "cci-target-")));
    mkdirSync(scratch, { recursive: true });
    const link = track(path.join(scratch, `probe-tmp.out${path.basename(outside).slice(-6)}`));
    symlinkSync(outside, link);
    assertRejected(runScript({ T: link, name: `cdr-probe-${path.basename(link)}` }, []), outside);
  });

  it("rejects a trailing slash on T", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [`${p.T}/`, p.name] }), p.T);
  });

  it("rejects a trailing newline before resolving T, without looking up its sibling's container", () => {
    const p = makeProbe();
    const other = track(`${p.T}\n`);
    mkdirSync(other);
    writeFileSync(path.join(other, "cid"), ID2);
    // $(basename "$T") would also lose the newline and supply the sibling's name.
    const out = runScript({ T: other, name: p.name }, [{ stdout: pair(p) }, {}, { rc: 1 }]);
    assertRejected(out, other);
    assert.equal(existsSync(p.T), true);
  });

  it("rejects a T that does not exist", () => {
    const missing = path.join(scratch, "probe-tmp.doesnotexist");
    assertRejected(runScript({ T: missing, name: "cdr-probe-probe-tmp.doesnotexist" }, []), null);
  });

  it("rejects a T that is a regular file", () => {
    mkdirSync(scratch, { recursive: true });
    const T = track(path.join(scratch, "probe-tmp.afile1"));
    writeFileSync(T, "");
    assertRejected(runScript({ T, name: "cdr-probe-probe-tmp.afile1" }, []), T);
  });

  it("rejects a NAME that does not match T", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [p.T, "cdr-probe-something-else"] }), p.T);
  });

  it("rejects a NAME missing the cdr-probe- prefix", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [p.T, `probe-tmp.${p.suffix}`] }), p.T);
  });

  it("rejects a NAME with a suffix", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [p.T, `${p.name}-x`] }), p.T);
  });

  it("rejects a missing argument", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [p.T] }), p.T);
  });

  it("rejects no arguments", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [] }), p.T);
  });

  it("rejects an extra argument", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: [p.T, p.name, "extra"] }), p.T);
  });

  it("rejects an empty T and an empty NAME", () => {
    const p = makeProbe();
    assertRejected(runScript(p, [], { args: ["", p.name] }), p.T);
    assertRejected(runScript(p, [], { args: [p.T, ""] }), p.T);
  });

  for (const value of ["abc", "0", "-1", "1.5", "", "10 "]) {
    it(`rejects the invalid test-only timeout override ${JSON.stringify(value)}`, () => {
      const p = makeProbe();
      const out = runScript(p, [], { env: { UZI_PROBE_CLEANUP_TIMEOUT_SECS: value } });
      assertRejected(out, p.T);
    });
  }
});

describe("claude-checker-init-cleanup: the timeout override is test-only", () => {
  it("uses the override only when UZI_PROBE_CLEANUP_TESTONLY is 1", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, {}]);
    assert.equal(out.status, 0, out.stderr);
    assert.deepEqual(out.timeouts, [
      ["-k", "5", String(STUB_SECS), "docker", ...nameQuery(p)].join(" "),
      ["-k", "5", String(STUB_SECS), "docker", ...idQuery()].join(" "),
    ]);
  });

  for (const testonly of [undefined, "0", "yes", ""]) {
    it(`ignores the override and an invalid value when TESTONLY is ${JSON.stringify(testonly)}`, () => {
      const p = makeProbe();
      const out = runScript(p, [{}, {}], {
        env: { UZI_PROBE_CLEANUP_TESTONLY: testonly, UZI_PROBE_CLEANUP_TIMEOUT_SECS: "abc" },
      });
      assert.equal(out.status, 0, out.stderr);
      assert.equal(existsSync(p.T), false);
      assert.deepEqual(out.docker, [nameQuery(p), idQuery()]);
      assert.deepEqual(out.timeouts, [
        ["-k", "5", "30", "docker", ...nameQuery(p)].join(" "),
        ["-k", "5", "30", "docker", ...idQuery()].join(" "),
      ]);
    });
  }

  it("ignores a valid override without TESTONLY and keeps the 30 second bound", () => {
    const p = makeProbe();
    const out = runScript(p, [{}, {}], { env: { UZI_PROBE_CLEANUP_TESTONLY: undefined, UZI_PROBE_CLEANUP_TIMEOUT_SECS: "1" } });
    assert.equal(out.status, 0, out.stderr);
    assert.ok(out.timeouts.every((line) => line.startsWith("-k 5 30 docker ")));
  });
});
