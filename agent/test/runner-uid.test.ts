import { afterEach, beforeEach, describe, it } from "node:test";
import childProcess, { spawn } from "node:child_process";
import { syncBuiltinESMExports } from "node:module";
import assert from "node:assert/strict";
import { WORKER_SPAWN_ENV } from "../src/worker-spawn-mark.js";
import {
  COMMAND_UID,
  RUNNER_UID,
  WORKER_UID,
  commandRootCommand,
  killCommandRootPid,
  killRunnerGroup,
  runnerCommand,
  runnerPath,
  runnerTmpdir,
  setprivArgsForUid,
  setprivRunnerArgs,
  uidSplitActive,
  workerBoundaryCommand,
} from "../src/runner-uid.js";

// PRD #51 M4 — the worker→runner uid boundary primitive. The split is gated on
// UZI_UID_SPLIT=1 (exported ONLY by the A1 root-started entrypoint); absent = the #58
// single-uid start, where every primitive is a passthrough (no setpriv, direct signal).

const SPLIT_VARS = ["UZI_UID_SPLIT", "UZI_RUNNER_PATH", "UZI_RUNNER_TMPDIR"] as const;

describe("runner-uid: split detection", () => {
  const saved: Record<string, string | undefined> = {};
  beforeEach(() => {
    for (const k of SPLIT_VARS) saved[k] = process.env[k];
    for (const k of SPLIT_VARS) delete process.env[k];
  });
  afterEach(() => {
    for (const k of SPLIT_VARS) {
      if (saved[k] === undefined) delete process.env[k];
      else process.env[k] = saved[k];
    }
  });

  it("uidSplitActive is true ONLY when UZI_UID_SPLIT=1", () => {
    assert.equal(uidSplitActive(), false);
    assert.equal(uidSplitActive({ UZI_UID_SPLIT: "0" }), false);
    assert.equal(uidSplitActive({ UZI_UID_SPLIT: "true" }), false);
    assert.equal(uidSplitActive({ UZI_UID_SPLIT: "1" }), true);
  });

  it("runnerCommand is a PASSTHROUGH single-uid (no setpriv)", () => {
    const { command, args } = runnerCommand("git", ["clone", "x", "y"]);
    assert.equal(command, "git");
    assert.deepEqual(args, ["clone", "x", "y"]);
  });

  it("runnerCommand wraps in setpriv-to-runner under the split", () => {
    process.env.UZI_UID_SPLIT = "1";
    const { command, args } = runnerCommand("git", ["clone", "x", "y"]);
    assert.equal(command, "/bin/setpriv");
    // setpriv args, then `--`, then the real command + its args verbatim.
    assert.deepEqual(args, [...setprivRunnerArgs(), "git", "clone", "x", "y"]);
    // The wrapper reuids to `runner` and CLEARS the inheritable + ambient cap sets — the
    // load-bearing bit (a plain reuid leaves ambient CAP_SETUID intact).
    const s = args.join(" ");
    assert.match(s, /--reuid runner/);
    assert.match(s, /--regid runner/);
    assert.match(s, /--init-groups/);
    assert.match(s, /--inh-caps -all/);
    assert.match(s, /--ambient-caps -all/);
    // The target is separated by `--` so it is never re-parsed as a setpriv flag.
    assert.ok(args.indexOf("--") < args.indexOf("git"), "the command must follow the -- separator");
  });

  it("runnerPath/runnerTmpdir prefer the runner-scoped vars, else the ambient ones", () => {
    assert.equal(runnerPath({ PATH: "/usr/bin" }), "/usr/bin");
    assert.equal(runnerPath({ PATH: "/usr/bin", UZI_RUNNER_PATH: "/nix/bin:/usr/bin" }), "/nix/bin:/usr/bin");
    assert.equal(runnerTmpdir({ TMPDIR: "/tmp/uzi-worker" }), "/tmp/uzi-worker");
    assert.equal(runnerTmpdir({ TMPDIR: "/tmp/uzi-worker", UZI_RUNNER_TMPDIR: "/tmp/uzi-runner" }), "/tmp/uzi-runner");
  });

  it("issue #120: the agent PATH resolves `agent-browser` to the SHIM in BOTH entrypoint modes", () => {
    // Two dirs in the worker image hold an `agent-browser` entry, and only one injects
    // --no-sandbox: the PRD #87 shim at /usr/local/bin, and the real npm CLI at
    // /app/node_modules/.bin (which the Dockerfiles never put on the image PATH).
    const SHIM_DIR = "/usr/local/bin";
    const REAL_CLI_DIR = "/app/node_modules/.bin";
    /** The dir a bare `agent-browser` resolves to — first PATH entry holding the name. */
    const resolvesFrom = (p: string | undefined): string | undefined =>
      (p ?? "").split(":").find((d) => d === SHIM_DIR || d === REAL_CLI_DIR);

    // The image PATH the entrypoint sees (it runs BEFORE the CMD), live worker order.
    const IMAGE = [
      "/opt/uzi-toolchain/bin",
      "/nix/var/nix/profiles/default/bin",
      "/usr/local/sbin",
      SHIM_DIR,
      "/usr/sbin",
      "/usr/bin",
      "/sbin",
      "/bin",
    ].join(":");
    // What the CMD (`npm run start`) turns that into inside the worker process: npm's
    // run-script prepends exactly these three entries (node-gyp-bin is its fingerprint).
    const NPM_MUTATED = [
      REAL_CLI_DIR,
      "/node_modules/.bin",
      "/app/node_modules/@npmcli/run-script/lib/node-gyp-bin",
      IMAGE,
    ].join(":");

    // THE REGRESSION (pre-#120 non-root/k8s branch): UZI_RUNNER_PATH unset ⇒ runnerPath()
    // falls back to the npm-mutated PATH ⇒ the real CLI wins ⇒ no --no-sandbox ⇒ SUID abort.
    assert.equal(
      resolvesFrom(runnerPath({ PATH: NPM_MUTATED })),
      REAL_CLI_DIR,
      "sanity: without the entrypoint pin the npm-injected dir shadows the shim",
    );

    // FIXED: the entrypoint pins UZI_RUNNER_PATH to the image PATH on the non-root branch
    // too, so the shim wins even though the worker's OWN PATH is still npm-mutated.
    assert.equal(
      resolvesFrom(runnerPath({ PATH: NPM_MUTATED, UZI_RUNNER_PATH: IMAGE })),
      SHIM_DIR,
      "the pinned runner PATH must resolve agent-browser to the shim",
    );

    // COMPOSE/A1 was always correct (worker PATH stripped, IMAGE_PATH handed over) — the
    // fix must not disturb it.
    assert.equal(
      resolvesFrom(runnerPath({ PATH: "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", UZI_RUNNER_PATH: IMAGE })),
      SHIM_DIR,
      "the A1/compose mode must keep resolving to the shim",
    );
  });

  it("killRunnerGroup is a no-op for an undefined/invalid pid", () => {
    assert.equal(killRunnerGroup(undefined), false);
    assert.equal(killRunnerGroup(0), false);
    assert.equal(killRunnerGroup(-5), false);
  });
});

// PRD #1171 (M3, plan §2.8) — the Codex adapter parameterizes the setpriv identity so
// three OS identities share ONE flag discipline: provider roots stay `runner`
// (unchanged), command roots become `runner-cmd` (COMMAND_UID), and credentialed
// boundary actions run UNWRAPPED as the already-`worker` process.
describe("runner-uid: codex command/boundary identities (#1171)", () => {
  // The EXACT argv setprivRunnerArgs produces. Byte-for-byte pinned so a
  // future refactor of setprivArgsForUid cannot silently change the established #51
  // Claude/launcher path (drift guard).
  const RUNNER_SETPRIV_LITERAL = [
    "--reuid", "runner",
    "--regid", "runner",
    "--init-groups",
    "--inh-caps", "-all",
    "--ambient-caps", "-all",
    "--",
  ];

  let savedSplit: string | undefined;
  beforeEach(() => {
    savedSplit = process.env.UZI_UID_SPLIT;
    delete process.env.UZI_UID_SPLIT;
  });
  afterEach(() => {
    if (savedSplit === undefined) delete process.env.UZI_UID_SPLIT;
    else process.env.UZI_UID_SPLIT = savedSplit;
  });

  it("uid consts match the image-baked accounts (Dockerfile:37-46)", () => {
    assert.equal(RUNNER_UID, 10002);
    assert.equal(COMMAND_UID, 10003);
    assert.equal(WORKER_UID, 10001);
  });

  it("DRIFT GUARD: setprivRunnerArgs output is byte-for-byte the pinned literal", () => {
    assert.deepEqual(setprivRunnerArgs(), RUNNER_SETPRIV_LITERAL);
  });

  it("never asks setpriv to change the bounding set: the worker lacks CAP_SETPCAP and setpriv 2.42.4-r3 fails", () => {
    for (const uid of [RUNNER_UID, COMMAND_UID, WORKER_UID]) {
      assert.ok(!setprivArgsForUid(uid).includes("--bounding-set"), `uid ${uid}`);
    }
  });

  it("setprivRunnerArgs is exactly setprivArgsForUid(RUNNER_UID) — one source of truth", () => {
    assert.deepEqual(setprivRunnerArgs(), setprivArgsForUid(RUNNER_UID));
  });

  it("setprivArgsForUid(COMMAND_UID) reuids/regids to 10003 with the same cap discipline", () => {
    assert.deepEqual(setprivArgsForUid(COMMAND_UID), [
      "--reuid", "10003",
      "--regid", "10003",
      "--init-groups",
      "--inh-caps", "-all",
      "--ambient-caps", "-all",
      "--",
    ]);
  });

  it("commandRootCommand is a PASSTHROUGH single-uid (no setpriv)", () => {
    const { command, args } = commandRootCommand("bash", ["-c", "ls"]);
    assert.equal(command, "bash");
    assert.deepEqual(args, ["-c", "ls"]);
  });

  it("commandRootCommand wraps in setpriv-to-10003 under the split", () => {
    process.env.UZI_UID_SPLIT = "1";
    const { command, args } = commandRootCommand("bash", ["-c", "ls"]);
    assert.equal(command, "/bin/setpriv");
    assert.deepEqual(args, [...setprivArgsForUid(COMMAND_UID), "bash", "-c", "ls"]);
    const s = args.join(" ");
    assert.match(s, /--reuid 10003/);
    assert.match(s, /--regid 10003/);
    // Distinct from the provider `runner` uid — the OS boundary, not name/glob.
    assert.doesNotMatch(s, /--reuid runner/);
    assert.ok(args.indexOf("--") < args.indexOf("bash"), "the command must follow the -- separator");
  });

  it("workerBoundaryCommand preserves uid 10001 but clears retained controller caps under the split", () => {
    assert.deepEqual(workerBoundaryCommand("git", ["push", "origin", "HEAD"]), {
      command: "git",
      args: ["push", "origin", "HEAD"],
    });
    process.env.UZI_UID_SPLIT = "1";
    assert.deepEqual(workerBoundaryCommand("git", ["push", "origin", "HEAD"]), {
      command: "/bin/setpriv",
      args: [
        "--reuid", "10001",
        "--regid", "10001",
        "--init-groups",
        "--inh-caps", "-all",
        "--ambient-caps", "-all",
        "--",
        "git", "push", "origin", "HEAD",
      ],
    });
  });
});

describe("runner-uid: killCommandRootPid (issue #4089)", () => {
  it("is false for an undefined or non-positive pid", () => {
    assert.equal(killCommandRootPid(undefined, false), false);
    assert.equal(killCommandRootPid(0, false), false);
    assert.equal(killCommandRootPid(-5, false), false);
  });

  it("single-uid: SIGKILLs a real same-uid child", async () => {
    const child = spawn(process.execPath, ["-e", "setInterval(() => {}, 1000)"], { stdio: "ignore" });
    try {
      const closed = new Promise<string | null>((resolve) => child.on("close", (_code, signal) => resolve(signal)));
      assert.equal(killCommandRootPid(child.pid, false), true);
      assert.equal(await closed, "SIGKILL");
    } finally {
      child.kill("SIGKILL");
    }
  });

  describe("under the split", () => {
    interface Call { command: string; args: string[]; options: { env?: NodeJS.ProcessEnv; stdio?: unknown } }
    const stubbed = (t: { mock: { method: (o: object, m: string, f: (...a: never[]) => unknown) => unknown; restoreAll: () => void }; after: (f: () => void) => void }, result: { status: number | null; error?: Error }): Call[] => {
      const calls: Call[] = [];
      t.mock.method(childProcess, "spawnSync", ((command: string, args: string[], options: Call["options"]) => {
        calls.push({ command, args, options });
        return result;
      }) as never);
      syncBuiltinESMExports();
      return calls;
    };

    it("forks a setpriv-to-runner-cmd `kill -KILL <pid>` with the worker mark and no stdio", (t) => {
      t.after(() => { t.mock.restoreAll(); syncBuiltinESMExports(); });
      const calls = stubbed(t, { status: 0 });
      assert.equal(killCommandRootPid(4242, true), true);
      assert.equal(calls.length, 1, "the spawnSync stub intercepts runner-uid's own call");
      const call = calls[0]!;
      assert.equal(call.command, "/bin/setpriv");
      assert.deepEqual(call.args, [...setprivArgsForUid(COMMAND_UID), "kill", "-KILL", "4242"]);
      assert.ok(call.args.includes("--reuid") && call.args[call.args.indexOf("--reuid") + 1] === "10003");
      assert.ok(!call.args.includes("runner") && !call.args.includes("10002"));
      assert.deepEqual(call.args.slice(call.args.indexOf("--inh-caps"), call.args.indexOf("--inh-caps") + 2), ["--inh-caps", "-all"]);
      assert.deepEqual(call.args.slice(call.args.indexOf("--ambient-caps"), call.args.indexOf("--ambient-caps") + 2), ["--ambient-caps", "-all"]);
      assert.ok(call.options.env?.[WORKER_SPAWN_ENV], "the worker spawn mark rides the env");
      assert.equal(call.options.stdio, "ignore");
    });

    it("reports the kill's exit status", (t) => {
      t.after(() => { t.mock.restoreAll(); syncBuiltinESMExports(); });
      stubbed(t, { status: 1 });
      assert.equal(killCommandRootPid(4242, true), false);
      t.mock.restoreAll();
      stubbed(t, { status: null, error: new Error("spawn failed") });
      assert.equal(killCommandRootPid(4242, true), false);
    });

    it("spawns nothing for an undefined or non-positive pid", (t) => {
      t.after(() => { t.mock.restoreAll(); syncBuiltinESMExports(); });
      const calls = stubbed(t, { status: 0 });
      assert.equal(killCommandRootPid(0, true), false);
      assert.equal(killCommandRootPid(-1, true), false);
      assert.equal(killCommandRootPid(undefined, true), false);
      assert.equal(calls.length, 0);
    });
  });
});
