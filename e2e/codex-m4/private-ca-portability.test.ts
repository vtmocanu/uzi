// Host launcher controls only; these tests never launch Docker or record proof evidence
// (the gate-entry case writes its evidence to a private scratch file).
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { closeSync, mkdirSync, mkdtempSync, openSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { test } from "node:test";
import { PRIVATE_CA_TITLE } from "./private-ca-title.js";

const launcher = resolve(__dirname, "../codex-private-ca/run.sh");
function helper(name: string, args: string[]) {
  return spawnSync("bash", ["-c", 'source "$1"; shift; "$@"', "private-ca-test", launcher, name, ...args], {
    encoding: "utf8", timeout: 5000, killSignal: "SIGKILL",
  });
}

test("portable private CA helper preserves successful output and nonzero child status", () => {
  const success = helper("bounded_child", ["2000", process.execPath, "-e", 'console.log("portable-child")']);
  assert.equal(success.error, undefined);
  assert.equal(success.status, 0);
  assert.equal(success.stdout, "portable-child\n");
  const failure = helper("bounded_child", ["2000", process.execPath, "-e", "process.exit(23)"]);
  assert.equal(failure.error, undefined);
  assert.equal(failure.status, 23);
});

test("portable private CA helper kills a TERM-resistant child and returns 124 at its deadline", () => {
  const started = Date.now();
  const result = helper("bounded_child", ["750", process.execPath, "-e",
    'process.on("SIGTERM", () => {}); console.log(process.pid); setInterval(() => {}, 1000)']);
  assert.equal(result.error, undefined);
  assert.equal(result.status, 124);
  assert.ok(Date.now() - started < 5000);
  const pid = Number(result.stdout.trim());
  assert.ok(Number.isSafeInteger(pid) && pid > 0, "child started before the deadline");
  assert.throws(() => process.kill(pid, 0), { code: "ESRCH" });
});

test("portable private CA helper rejects a missing executable", () => {
  const result = helper("bounded_child", ["2000", "/nonexistent/private-ca-cli"]);
  assert.equal(result.error, undefined);
  assert.equal(result.status, 1);
  assert.match(result.stderr, /ENOENT/);
});

test("portable private CA hashing matches the standard SHA-256 vector", () => {
  const dir = mkdtempSync(resolve(__dirname, "../../.uzi/scratch/ca-hash-"));
  try {
    const file = resolve(dir, "fixture with spaces");
    writeFileSync(file, "abc");
    const result = helper("fixture_hashes", [file]);
    assert.equal(result.error, undefined);
    assert.equal(result.status, 0);
    assert.equal(result.stdout, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad  " + file + "\n");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// Launcher build-failure advisory (fake docker/git on the child PATH only; no real Docker).
const repo = resolve(__dirname, "../..");
const ADVISORY = (rc: number) => "PRIVATE_CA_BUILD_ADVISORY: the image build step exited " + rc +
  " (124 can indicate the launcher's 1200 s build bound). Read the build output above first to find the failing step." +
  " agent/templates/base/Dockerfile's first RUN is compound (package install plus several assertions); its" +
  " root-ownership assertion (stat of / must report uid 0 gid 0) is one possible cause, which a worker host's" +
  " Docker can trip. A manual runtime check of the base image cannot identify which builder step failed." +
  " See e2e/codex-private-ca/README.md section 'Build failure triage'.";

const FAKE_DOCKER = `#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$FAKE_DOCKER_LOG"
case "$1" in
  build)
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "--iidfile" ]; then printf 'sha256:fake\\n' > "$arg"; fi
      prev=$arg
    done
    exit "\${FAKE_BUILD_RC:-0}" ;;
  image) exit 1 ;;
  rm) exit 0 ;;
  *) exit 1 ;;
esac
`;
const FAKE_GIT = `#!/usr/bin/env bash
if [ "$1" = rev-parse ] && [ "$2" = HEAD ]; then echo 0123456789abcdef0123456789abcdef01234567; exit 0; fi
exit 1
`;

function withFakes(fn: (env: NodeJS.ProcessEnv, log: string) => void): void {
  mkdirSync(resolve(repo, ".uzi/scratch"), { recursive: true });
  const dir = mkdtempSync(resolve(repo, ".uzi/scratch/ca-launcher-"));
  try {
    const bin = resolve(dir, "bin");
    mkdirSync(bin);
    writeFileSync(resolve(bin, "docker"), FAKE_DOCKER, { mode: 0o755 });
    writeFileSync(resolve(bin, "git"), FAKE_GIT, { mode: 0o755 });
    const log = resolve(dir, "docker.log");
    writeFileSync(log, "");
    const env: NodeJS.ProcessEnv = { ...process.env, PATH: `${bin}:${process.env.PATH ?? ""}`, FAKE_DOCKER_LOG: log };
    delete env.FIXTURE_IMAGE;
    delete env.FIXTURE_EXPECTED_ID;
    fn(env, resolve(dir, "evidence.jsonl"));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

function dockerCalls(env: NodeJS.ProcessEnv): string[] {
  return readFileSync(env.FAKE_DOCKER_LOG!, "utf8").split("\n").filter(line => line.length > 0);
}

/** Exact call shape: the first words of each logged call, with the trap's fixture rm kept whole. */
function callShape(calls: string[]): string[] {
  return calls.map(call => {
    if (/^rm -f cdr-private-ca-[0-9]+$/.test(call)) return "rm -f cdr-private-ca-<pid>";
    if (call.startsWith("build ")) return "build";
    if (call.startsWith("image inspect ")) return "image inspect";
    return call;
  });
}

function runLauncher(env: NodeJS.ProcessEnv, stderr: "pipe" | number = "pipe") {
  return spawnSync("bash", [launcher], {
    cwd: repo, env, encoding: "utf8", timeout: 30000, killSignal: "SIGKILL", stdio: ["ignore", "pipe", stderr],
  });
}

test("private CA launcher: gate entry carries the build-failure advisory and exit 23", () => {
  withFakes((env, evidence) => {
    const result = spawnSync(process.execPath, ["--import", "tsx", "../e2e/codex-m4/run-private-ca.ts"], {
      cwd: resolve(repo, "agent"), encoding: "utf8", timeout: 60000, killSignal: "SIGKILL",
      env: { ...env, FAKE_BUILD_RC: "23", CODEX_M4_EVIDENCE: evidence },
    });
    assert.equal(result.error, undefined);
    assert.ok(dockerCalls(env).some(call => call.startsWith("build ")), "fake build was reached");
    assert.ok(result.stderr.includes(ADVISORY(23) + "\n"), "advisory line reaches the gate's stderr");
    assert.match(result.stderr, /\bcode: 23\b/, "launcher exit status 23 reaches the gate");
    assert.ok(result.stderr.includes("BUILD_EXIT=23"), "launcher stdout carries BUILD_EXIT=23");
    assert.equal(result.signal, null);
    assert.equal(result.status, 1, "run-private-ca.ts sets exitCode 1 on the rejection");
    const rows = readFileSync(evidence, "utf8").split("\n").filter(Boolean).map(line => JSON.parse(line));
    assert.deepEqual(rows.filter(row => row.title === PRIVATE_CA_TITLE).map(row => row.result), ["fail"]);
    assert.deepEqual(callShape(dockerCalls(env)), ["build", "rm -f cdr-private-ca-<pid>"]);
  });
});

test("private CA launcher: a failed stderr write keeps the build exit status",
  { skip: process.platform !== "linux" }, () => {
    withFakes(env => {
      const full = openSync("/dev/full", "w");
      try {
        const result = runLauncher({ ...env, FAKE_BUILD_RC: "23" }, full);
        assert.equal(result.error, undefined);
        assert.ok(dockerCalls(env).some(call => call.startsWith("build ")), "fake build was reached");
        assert.equal(result.status, 23);
        assert.deepEqual(callShape(dockerCalls(env)), ["build", "rm -f cdr-private-ca-<pid>"]);
      } finally {
        closeSync(full);
      }
    });
  });

// A stderr pipe whose read end is already closed, with SIGPIPE at its default disposition in
// the launcher: python's subprocess restores default signals in the child (restore_signals).
const PIPE_NO_READER = `import os, subprocess, sys
r, w = os.pipe()
os.close(r)
p = subprocess.run(["bash", sys.argv[1]], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=w)
print(p.returncode)
`;

test("private CA launcher: a stderr pipe with no reader keeps the build exit status",
  { skip: process.platform !== "linux" }, () => {
    withFakes(env => {
      const result = spawnSync("python3", ["-c", PIPE_NO_READER, launcher], {
        cwd: repo, env: { ...env, FAKE_BUILD_RC: "23" }, encoding: "utf8", timeout: 30000, killSignal: "SIGKILL",
      });
      assert.equal(result.error, undefined);
      assert.equal(result.status, 0, result.stderr);
      assert.ok(dockerCalls(env).some(call => call.startsWith("build ")), "fake build was reached");
      assert.equal(result.stdout.trim(), "23", "launcher exit status (-13 means SIGPIPE killed it)");
      assert.deepEqual(callShape(dockerCalls(env)), ["build", "rm -f cdr-private-ca-<pid>"]);
    });
  });

test("private CA launcher: a passing build prints no advisory and adds no Docker call", () => {
  withFakes(env => {
    const result = runLauncher({ ...env, FAKE_BUILD_RC: "0" });
    assert.equal(result.error, undefined);
    assert.notEqual(result.status, 0);
    assert.ok(!result.stderr.includes("PRIVATE_CA_BUILD_ADVISORY"));
    assert.ok(!result.stderr.includes("cat:"));
    assert.deepEqual(callShape(dockerCalls(env)), ["build", "image inspect", "rm -f cdr-private-ca-<pid>"]);
  });
});

test("private CA launcher: an explicit FIXTURE_IMAGE skips the build and the advisory", () => {
  withFakes(env => {
    const result = runLauncher({ ...env, FIXTURE_IMAGE: "fixture:image", FIXTURE_EXPECTED_ID: "sha256:expected" });
    assert.equal(result.error, undefined);
    assert.notEqual(result.status, 0);
    assert.ok(!result.stderr.includes("PRIVATE_CA_BUILD_ADVISORY"));
    assert.deepEqual(callShape(dockerCalls(env)), ["image inspect", "rm -f cdr-private-ca-<pid>"]);
  });
});

test("private CA launcher: the Dockerfile's first RUN still carries the root-ownership stat the advisory names", () => {
  const lines = readFileSync(resolve(repo, "agent/templates/base/Dockerfile"), "utf8").split("\n");
  const start = lines.findIndex(line => line.startsWith("RUN "));
  assert.ok(start >= 0);
  let end = start;
  while (end < lines.length && lines[end].trimEnd().endsWith("\\")) end++;
  const firstRun = lines.slice(start, end + 1).join("\n");
  assert.ok(firstRun.includes("/bin/stat -c '%u|%g|%a|%F|%n' -- /"));
  assert.ok(firstRun.includes('fail "builder root ownership:'), "the root-ownership assertion must name itself on failure");
});
