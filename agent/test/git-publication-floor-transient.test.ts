import { it } from "node:test";
import assert from "node:assert/strict";
import http from "node:http";
import path from "node:path";
import type { AddressInfo } from "node:net";
import { execFileSync, spawn } from "node:child_process";
import { PassThrough } from "node:stream";
import { GitCache, ScratchPublicationError, type PublicationFloor } from "../src/git.js";
import { RunResidueBlockedError } from "../src/residue-quarantine.js";
import { makeFixture } from "./fixture-repo.js";
import { noProofReseed, nullLogger, testGitCacheOptions } from "./helpers.js";
import type { Logger } from "../src/log.js";
import { backendServer } from "./git-http-backend-server.js";

// Real-Git proof that a transient ls-remote/fetch failure during the publication floor refresh is typed
// `floor_unreachable`, while every other failure keeps its existing `floor_unverified`/movement meaning.

const defaultBranch = "agent/issue-1324";
function git(cwd: string, ...args: string[]): string {
  return execFileSync("git", ["-C", cwd, "-c", "maintenance.auto=false", "-c", "gc.auto=0",
    "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", ...args],
  { encoding: "utf8", stdio: "pipe", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" } }).trim();
}

async function fixture(branch = defaultBranch) {
  const fx = makeFixture();
  const remote = path.join(fx.dataDir, "remote.git");
  git(fx.dataDir, "clone", "--bare", fx.originPath, remote);
  git(remote, "config", "maintenance.auto", "false");
  const writer = path.join(fx.dataDir, "writer");
  git(fx.dataDir, "clone", remote, writer);
  git(writer, "checkout", "-b", branch);
  git(writer, "commit", "--allow-empty", "-m", "P");
  git(writer, "push", "origin", branch);
  // The runner clone attaches agent/issue-<n>; a differently named ref also exists at P so the clone starts there.
  if (`agent/issue-${Number(branch.split("-").pop())}` !== branch) {
    git(writer, "push", "origin", `HEAD:refs/heads/agent/issue-${Number(branch.split("-").pop())}`);
  }
  const cache = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions());
  const bare = await cache.ensureClone(remote);
  const clone = await cache.createOrAttachRunnerClone(bare, Number(branch.split("-").pop()), noProofReseed);
  // The runner clone is created on agent/issue-<n>; a differently named ref (a #4838 case) is renamed in place.
  const created = `agent/issue-${Number(branch.split("-").pop())}`;
  if (created !== branch) git(clone.path, "branch", "-m", created, branch);
  git(clone.path, "commit", "--allow-empty", "-m", "H");
  const H = git(clone.path, "rev-parse", "HEAD");
  const fetched = await cache.fetchAgentBranch(bare, clone.path, branch, "floor", { context: {
    runId: "floor", generation: 1, branch, kind: "issue", barePath: bare,
    defaultIdentity: { ref: "refs/remotes/origin/main", sha: git(bare, "rev-parse", "refs/remotes/origin/main") },
  } });
  assert.ok(fetched.kind === "updated", JSON.stringify(fetched));
  assert.equal(fetched.candidateSha, H);
  const setRemoteUrl = (url: string) => git(bare, "config", "remote.origin.url", url);
  const publish = (floor: PublicationFloor = clone.publicationFloor ?? { kind: "unverified" }) =>
    cache.pushBranch(bare, branch, "", remote, undefined, { floor, originalHead: H, candidate: H });
  const advance = () => {
    git(writer, "commit", "--allow-empty", "-m", "R");
    git(writer, "push", "origin", branch);
    return git(writer, "rev-parse", "HEAD");
  };
  return { fx, remote, cache, bare, clone, H, setRemoteUrl, publish, advance };
}

// A server that answers every request with a fixed status and a unique marker in the body, so a test
// can prove the marker (stand-in for remote stderr text) never reaches the public fields.
async function statusServer(status: number, body: string) {
  const server = http.createServer((_req, res) => { res.writeHead(status, { "content-type": "text/plain" }); res.end(body); });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = (server.address() as AddressInfo).port;
  return { url: `http://127.0.0.1:${port}/repo.git`, close: () => new Promise<void>((resolve) => server.close(() => resolve())) };
}

function closedPortUrl(): Promise<string> {
  return new Promise((resolve) => {
    const s = http.createServer();
    s.listen(0, "127.0.0.1", () => {
      const port = (s.address() as AddressInfo).port;
      s.close(() => resolve(`http://127.0.0.1:${port}/repo.git`));
    });
  });
}

it("tags a refused connection at ls-remote as floor_unreachable", async () => {
  const f = await fixture();
  try {
    f.setRemoteUrl(await closedPortUrl());
    await assert.rejects(f.publish(), (e: unknown) => {
      assert.ok(e instanceof ScratchPublicationError);
      assert.equal(e.kind, "floor_unreachable");
      assert.equal(e.step, "floor_refresh");
      return true;
    });
    assert.equal(git(f.bare, "for-each-ref", "--format=%(refname)", "refs/uzi-publication-floor"), "");
  } finally { f.fx.cleanup(); }
});

it("tags an HTTP 503 as floor_unreachable and keeps remote text out of message and detail", async () => {
  const f = await fixture();
  const marker = "SECRETMARKER-upstream-body";
  const server = await statusServer(503, marker);
  try {
    f.setRemoteUrl(server.url);
    await assert.rejects(f.publish(), (e: unknown) => {
      assert.ok(e instanceof ScratchPublicationError);
      assert.equal(e.kind, "floor_unreachable");
      assert.ok(!e.message.includes(marker) && !e.message.includes("127.0.0.1"), e.message);
      assert.ok(e.detail !== undefined);
      assert.ok(!e.detail.includes(marker) && !e.detail.includes("127.0.0.1"), e.detail);
      assert.ok(e.rawDetail !== undefined && e.rawDetail.length > 0);
      return true;
    });
  } finally { await server.close(); f.fx.cleanup(); }
});

it("tags a fetch-stage transient failure (ls-remote succeeded) as floor_unreachable", async () => {
  const f = await fixture();
  try {
    // Fail the real fetch process boundary with git-shaped stderr, so runGit retains it as it would live.
    const seam = f.cache as unknown as { execScoped: (cmd: string, args: string[], ...rest: unknown[]) => Promise<unknown> };
    const original = seam.execScoped.bind(f.cache);
    seam.execScoped = async (cmd, args, ...rest) => {
      if (args.includes("fetch")) {
        throw Object.assign(new Error("Command failed: git fetch"), {
          code: 128, stderr: "fatal: unable to access: The requested URL returned error: 503",
        });
      }
      return original(cmd, args, ...rest);
    };
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "floor_unreachable");
  } finally { f.fx.cleanup(); }
});

it("does not type an abort at the remote floor listing as floor_unreachable", async () => {
  const f = await fixture();
  try {
    const seam = f.cache as unknown as { runGit: (cwd: string, args: string[], ...rest: unknown[]) => Promise<string> };
    const original = seam.runGit.bind(f.cache);
    seam.runGit = async (cwd, args, ...rest) => {
      if (args[0] === "ls-remote") {
        const abort = new Error("git ls-remote failed: connection reset by peer");
        abort.name = "AbortError";
        throw abort;
      }
      return original(cwd, args, ...rest);
    };
    await assert.rejects(f.publish(), (e: unknown) => {
      assert.ok(!(e instanceof ScratchPublicationError && e.kind === "floor_unreachable"), String(e));
      assert.ok(e instanceof Error && e.name === "AbortError");
      return true;
    });
  } finally { f.fx.cleanup(); }
});

it("does not type a run-residue block at the remote floor listing as floor_unreachable", async () => {
  const f = await fixture();
  try {
    const seam = f.cache as unknown as { runGit: (cwd: string, args: string[], ...rest: unknown[]) => Promise<string> };
    const original = seam.runGit.bind(f.cache);
    seam.runGit = async (cwd, args, ...rest) => {
      if (args[0] === "ls-remote") throw new RunResidueBlockedError("connection reset by peer");
      return original(cwd, args, ...rest);
    };
    await assert.rejects(f.publish(), (e: unknown) => e instanceof RunResidueBlockedError);
  } finally { f.fx.cleanup(); }
});

it("keeps an authentication failure as floor_unverified", async () => {
  const f = await fixture();
  const server = await statusServer(401, "denied");
  try {
    f.setRemoteUrl(server.url);
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "floor_unverified");
  } finally { await server.close(); f.fx.cleanup(); }
});

it("keeps an unrecognised remote failure as floor_unverified", async () => {
  const f = await fixture();
  try {
    f.setRemoteUrl(path.join(f.fx.dataDir, "does-not-exist.git"));
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "floor_unverified");
  } finally { f.fx.cleanup(); }
});

it("does not classify the branch name: a permanent remote failure on agent/issue-502 stays floor_unverified", async () => {
  const f = await fixture("agent/issue-502");
  try {
    f.setRemoteUrl(path.join(f.fx.dataDir, "does-not-exist.git"));
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "floor_unverified");
  } finally { f.fx.cleanup(); }
});

it("does not classify the branch name: a real outage on agent/issue-404 is still floor_unreachable", async () => {
  const f = await fixture("agent/issue-404");
  try {
    f.setRemoteUrl(await closedPortUrl());
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "floor_unreachable");
  } finally { f.fx.cleanup(); }
});

it("keeps a local git failure as floor_unverified even when its text looks transient", async () => {
  const f = await fixture();
  try {
    const seam = f.cache as unknown as { runGit: (cwd: string, args: string[], ...rest: unknown[]) => Promise<string> };
    const original = seam.runGit.bind(f.cache);
    // The cleanup `update-ref -d` runs locally in `finally`; a transient-looking message there must not retype it.
    seam.runGit = async (cwd, args, ...rest) => {
      if (args[0] === "update-ref" && args[1] === "-d") throw new Error("git update-ref failed: connection reset by peer");
      return original(cwd, args, ...rest);
    };
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "floor_unverified");
  } finally { f.fx.cleanup(); }
});

it("keeps an unverified floor refusal as floor_unverified without touching the remote", async () => {
  const f = await fixture();
  try {
    f.setRemoteUrl(await closedPortUrl());
    await assert.rejects(f.publish({ kind: "unverified" }), (e: unknown) =>
      e instanceof ScratchPublicationError && e.kind === "floor_unverified");
  } finally { f.fx.cleanup(); }
});

it("leaves remote_branch_advanced unchanged", async () => {
  const f = await fixture();
  try {
    const R = f.advance();
    await assert.rejects(f.publish(), (e: unknown) => e instanceof ScratchPublicationError && e.kind === "remote_branch_advanced");
    assert.equal(git(f.remote, "rev-parse", defaultBranch), R);
  } finally { f.fx.cleanup(); }
});

// ---- #4838: forge authentication rejection classifier -------------------------------------------------------
// The mark is read through a namespace lookup so a base tree (which lacks the export) fails these assertions
// instead of failing to import the file.
const gitModule = await import("../src/git.js") as unknown as { isForgeAuthRejected?: (e: unknown) => boolean };
const marked = (e: unknown): boolean => gitModule.isForgeAuthRejected?.(e) === true;
const PAT = "test-pat-" + "0123456789";

function capturingLogger(sink: { msg: string; data: unknown }[]): Logger {
  const base = nullLogger();
  const self: Logger = {
    ...base,
    debug(msg: string, data?: unknown) { sink.push({ msg, data }); },
    info(msg: string, data?: unknown) { sink.push({ msg, data }); },
    warn(msg: string, data?: unknown) { sink.push({ msg, data }); },
    child() { return self; },
  } as Logger;
  return self;
}

async function canBindLoopbackAlias(): Promise<boolean> {
  return new Promise((resolve) => {
    const s = http.createServer();
    s.once("error", () => resolve(false));
    s.listen(0, "127.0.0.2", () => s.close(() => resolve(true)));
  });
}

async function authFixture(branch = defaultBranch, sink: { msg: string; data: unknown }[] = []) {
  const f = await fixture(branch);
  (f.cache as unknown as { log: Logger }).log = capturingLogger(sink);
  const push = (url: string, flag: boolean | undefined, pat = PAT) => f.cache.pushBranch(f.bare, branch, pat, url, undefined,
    { floor: f.clone.publicationFloor ?? { kind: "unverified" }, originalHead: f.H, candidate: f.H },
    undefined, undefined, flag);
  return { ...f, push, sink };
}

// Classifier table. The stubbed ls-remote child fails with a chosen exit record; every other git call is real.
const CHALLENGE = (origin: string) => `fatal: could not read Username for '${origin}': terminal prompts disabled`;
{
  const PORT = 45999;
  const scopeUrl = `http://127.0.0.1:${PORT}/remote.git`;
  type Row = {
    name: string; expect: boolean; stderr?: string; code?: unknown; killed?: boolean; signal?: string;
    message?: string; cause?: unknown; remote?: string; resolverFails?: boolean;
  };
  const exact = CHALLENGE(`http://127.0.0.1:${PORT}`);
  const rows: Row[] = [
    { name: "exact challenge line", expect: true, stderr: `${exact}\n`, code: 128 },
    { name: "challenge among other lines, CRLF line ending", expect: true, stderr: `remote: x\r\n${exact}\r\nfatal: more\n`, code: 128 },
    { name: "bare terminal prompts disabled", expect: false, stderr: "fatal: terminal prompts disabled\n", code: 128 },
    { name: "host differs", expect: false, stderr: `${CHALLENGE(`http://127.0.0.2:${PORT}`)}\n`, code: 128 },
    { name: "port differs", expect: false, stderr: `${CHALLENGE(`http://127.0.0.1:${PORT + 1}`)}\n`, code: 128 },
    { name: "scheme differs", expect: false, stderr: `${CHALLENGE(`https://127.0.0.1:${PORT}`)}\n`, code: 128 },
    { name: "path in origin", expect: false, stderr: `${CHALLENGE(`http://127.0.0.1:${PORT}/remote.git`)}\n`, code: 128 },
    { name: "userinfo in origin", expect: false, stderr: `${CHALLENGE(`http://user@127.0.0.1:${PORT}`)}\n`, code: 128 },
    { name: "backslash in origin", expect: false, stderr: `${CHALLENGE(`http://127.0.0.1:${PORT}\\x`)}\n`, code: 128 },
    { name: "percent in origin", expect: false, stderr: `${CHALLENGE(`http://127.0.0.1:${PORT}%41`)}\n`, code: 128 },
    { name: "CR-only split", expect: false, stderr: `junk\r${exact}`, code: 128 },
    { name: "trailing spaces", expect: false, stderr: `${exact}  \n`, code: 128 },
    { name: "403 family", expect: false, stderr: "fatal: unable to access 'x': The requested URL returned error: 403\n", code: 128 },
    { name: "rate limit", expect: false, stderr: "remote: rate limit exceeded\nfatal: unable to access 'x': The requested URL returned error: 429\n", code: 128 },
    { name: "empty stderr", expect: false, stderr: "", code: 128 },
    { name: "line only in the error message", expect: false, stderr: "", message: exact, code: 128 },
    { name: "line only in a cause", expect: false, stderr: "", cause: { stderr: exact }, code: 128 },
    { name: "resolver failure", expect: false, stderr: `${exact}\n`, code: 128, resolverFails: true },
    { name: "exact line with kill", expect: false, stderr: `${exact}\n`, code: 128, killed: true },
    { name: "exact line with timeout signal", expect: false, stderr: `${exact}\n`, code: 128, killed: true, signal: "SIGTERM" },
    { name: "exact line with signal death", expect: false, stderr: `${exact}\n`, code: null as unknown as number, signal: "SIGKILL" },
    { name: "boundary signal mapped to 128", expect: false, stderr: `${exact}\n`, code: 128, signal: "SIGTERM" },
    { name: "exact line with maxBuffer", expect: false, stderr: `${exact}\n`, code: "ERR_CHILD_PROCESS_STDIO_MAXBUFFER" },
    { name: "exact line with output exceeded", expect: false, stderr: `${exact}\n`, code: 128, outputExceeded: true } as Row,
    { name: "exact line with exit 1", expect: false, stderr: `${exact}\n`, code: 1 },
    { name: "remote differs from the credential scope", expect: false, stderr: `${exact}\n`, code: 128,
      remote: `http://127.0.0.2:${PORT}/remote.git` },
  ];
  it("classifies a forge authentication challenge only on exact, corroborated evidence", async () => {
    const f = await authFixture();
    const seam = f.cache as unknown as { execScoped: (cmd: string, args: string[], ...rest: unknown[]) => Promise<unknown> };
    const original = seam.execScoped.bind(f.cache);
    let current: Row = rows[0]!;
    seam.execScoped = async (cmd, args, ...rest) => {
      if (args.includes("ls-remote")) {
        const failure = Object.assign(new Error(current.message ?? "Command failed: git ls-remote"), {
          code: current.code, stderr: current.stderr ?? "",
          ...(current.killed ? { killed: true } : {}), ...(current.signal ? { signal: current.signal } : {}),
          ...((current as { outputExceeded?: boolean }).outputExceeded ? { outputExceeded: true } : {}),
          ...(current.cause === undefined ? {} : { cause: current.cause }),
        });
        throw failure;
      }
      if (current.resolverFails && args.includes("get-url")) throw Object.assign(new Error("boom"), { code: 2, stderr: "" });
      return original(cmd, args, ...rest);
    };
    try {
      const failures: string[] = [];
      for (const row of rows) {
        current = row;
        git(f.bare, "config", "remote.origin.url", row.remote ?? scopeUrl);
        const error = await f.push(scopeUrl, undefined).then(() => undefined, (e: unknown) => e);
        if (!(error instanceof Error)) { failures.push(`${row.name}: did not throw`); continue; }
        if (marked(error) !== row.expect) failures.push(`${row.name}: marked=${marked(error)} expected=${row.expect}`);
        // The wrapper is public text and never carries the challenge or resolver output.
        if (error instanceof ScratchPublicationError && error.message.includes("127.0.0.")) failures.push(`${row.name}: wrapper message leaks a host`);
      }
      assert.deepEqual(failures.slice(0, 1), []);
    } finally { f.fx.cleanup(); }
  });
}

it("marks a floor refresh refused with 401 and leaves the wrapper and raw diagnostic intact", async () => {
  const f = await authFixture();
  const server = await backendServer(f.fx.dataDir, { denyAll: true });
  try {
    f.setRemoteUrl(server.url);
    await assert.rejects(f.push(server.url, undefined), (e: unknown) => {
      assert.ok(e instanceof ScratchPublicationError);
      assert.equal(e.kind, "floor_unverified");
      assert.equal(e.step, "floor_refresh");
      assert.equal(e.message, "scratch_publication_refused: cannot verify fresh remote floor");
      assert.ok(marked(e), "wrapper is marked");
      assert.ok(e.cause instanceof Error && marked(e.cause), "raw cause is marked");
      assert.match((e.cause as Error).message, /git ls-remote/);
      return true;
    });
    assert.ok(server.arrivals.length > 0);
    assert.equal(git(f.bare, "for-each-ref", "--format=%(refname)", "refs/uzi-publication-floor"), "");
  } finally { await server.close(); f.fx.cleanup(); }
});

it("marks a refused push after a clean floor refresh, and the receive-pack request arrives", async () => {
  const f = await authFixture();
  const server = await backendServer(f.fx.dataDir);
  try {
    f.setRemoteUrl(server.url);
    await assert.rejects(f.push(server.url, true), (e: unknown) => {
      assert.ok(e instanceof Error && !(e instanceof ScratchPublicationError), String(e));
      assert.match(e.message, /git push origin/);
      assert.ok(marked(e), "push error is marked");
      return true;
    });
    assert.ok(server.arrivals.some(a => a.includes("git-receive-pack")), server.arrivals.join("\n"));
  } finally { await server.close(); f.fx.cleanup(); }
});

it("lets a ref named like a non-fast-forward rejection keep its base handling without the flag", async () => {
  const branch = "agent/non-fast-forward-7";
  const f = await authFixture(branch);
  const server = await backendServer(f.fx.dataDir);
  try {
    f.setRemoteUrl(server.url);
    await assert.rejects(f.push(server.url, undefined), (e: unknown) => {
      assert.ok(e instanceof Error && /git push origin/.test(e.message));
      return true;
    });
    const receive = server.arrivals.findIndex(a => a.includes("git-receive-pack"));
    assert.ok(receive >= 0);
    const followUp = server.arrivals.slice(receive + 1).filter(a => a.includes("git-upload-pack") && a.includes("info/refs"));
    assert.ok(followUp.length >= 1, `non-fast-forward handling re-lists the remote after the push: ${server.arrivals.join(" | ")}`);
  } finally { await server.close(); f.fx.cleanup(); }
});

it("rethrows a marked push before the non-fast-forward handling when the run opted in", async () => {
  const branch = "agent/non-fast-forward-7";
  const f = await authFixture(branch);
  const server = await backendServer(f.fx.dataDir);
  try {
    f.setRemoteUrl(server.url);
    await assert.rejects(f.push(server.url, true), (e: unknown) => marked(e));
    const receive = server.arrivals.findIndex(a => a.includes("git-receive-pack"));
    assert.ok(receive >= 0);
    assert.deepEqual(server.arrivals.slice(receive + 1).filter(a => a.includes("git-upload-pack") && a.includes("info/refs")), []);
  } finally { await server.close(); f.fx.cleanup(); }
});

it("does not mark an ambiguous push remote and logs only the verdict", async () => {
  for (const shape of ["two-pushurls", "two-urls"] as const) {
    const sink: { msg: string; data: unknown }[] = [];
    const f = await authFixture(defaultBranch, sink);
    const server = await backendServer(f.fx.dataDir);
    try {
      f.setRemoteUrl(server.url);
      if (shape === "two-pushurls") {
        git(f.bare, "config", "--add", "remote.origin.pushurl", server.url);
        git(f.bare, "config", "--add", "remote.origin.pushurl", `${server.url}`);
      } else git(f.bare, "config", "--add", "remote.origin.url", `${server.origin}/other.git`);
      await assert.rejects(f.push(server.url, true), (e: unknown) => { assert.ok(!marked(e), shape); return true; });
      assert.ok(server.arrivals.some(a => a.includes("git-receive-pack")), shape);
      const verdicts = sink.filter(e => e.msg === "forge auth classification");
      assert.ok(verdicts.length >= 1, shape);
      for (const v of verdicts) assert.deepEqual(Object.keys(v.data as object).sort(), ["classified", "reason"]);
      assert.ok(verdicts.every(v => (v.data as { classified: boolean }).classified === false));
    } finally { await server.close(); f.fx.cleanup(); }
  }
});

it("does not mark a challenge from a redirect target on another host or port", async (t) => {
  if (!(await canBindLoopbackAlias())) {
    t.skip("BLOCKED: this host cannot bind 127.0.0.2, so the host-only redirect case did not run");
    return;
  }
  for (const target of ["host", "port"] as const) {
    const f = await authFixture();
    // B listens only where the redirect names it: 127.0.0.2 for the host-only change, 127.0.0.1 for the port change.
    const b = await backendServer(f.fx.dataDir, { denyAll: true, ...(target === "host" ? { host: "127.0.0.2" } : {}) });
    const a = await backendServer(f.fx.dataDir, { redirectTo: target === "host" ? `http://127.0.0.2:${b.port}` : b.origin });
    try {
      // The PAT is scoped to a third origin, so the initial redirect from A is followed to B.
      const third = `http://127.0.0.1:${a.port + (target === "host" ? 1 : 2) % 60000}/remote.git`;
      f.setRemoteUrl(a.url);
      await assert.rejects(f.push(third, undefined), (e: unknown) => { assert.ok(!marked(e), target); return true; });
      assert.ok(b.arrivals.length > 0, `redirect target ${target} was contacted`);
    } finally { await a.close(); await b.close(); f.fx.cleanup(); }
  }
});

it("does not mark a challenge when insteadOf points the remote at another host", async (t) => {
  if (!(await canBindLoopbackAlias())) {
    t.skip("BLOCKED: this host cannot bind 127.0.0.2, so the insteadOf case did not run");
    return;
  }
  const f = await authFixture();
  const server = await backendServer(f.fx.dataDir, { denyAll: true });
  // The rewritten host answers on its own loopback alias at the same port.
  const alias = await backendServer(f.fx.dataDir, { denyAll: true, host: "127.0.0.2", port: server.port });
  try {
    f.setRemoteUrl(server.url);
    git(f.bare, "config", `url.http://127.0.0.2:${server.port}/.insteadOf`, `http://127.0.0.1:${server.port}/`);
    await assert.rejects(f.push(server.url, true), (e: unknown) => { assert.ok(!marked(e)); return true; });
    assert.ok(alias.arrivals.length > 0, "the rewritten host was contacted");
  } finally { await alias.close(); await server.close(); f.fx.cleanup(); }
});

// ---- #4838: exit evidence through a real boundary scope ----------------------------------------------------
// The Claude tick spawner reports a signal death as code 128 plus `signal`; the Codex supervisor reports a signal
// death as 128+signal (always above 128) and a natural git fatal as exactly 128. Only a natural 128 may classify.
for (const row of [
  { name: "natural exit 128 (either harness)", result: { code: 128 }, expect: true },
  { name: "tick spawner signal death mapped to 128", result: { code: 128, signal: "SIGTERM" }, expect: false },
  { name: "Codex supervisor signal death (128 + SIGTERM)", result: { code: 128 + 15 }, expect: false },
  { name: "Codex supervisor signal death (128 + SIGKILL)", result: { code: 128 + 9 }, expect: false },
]) {
  it(`boundary scope: ${row.name} ${row.expect ? "classifies" : "does not classify"} an auth challenge`, async () => {
    const f = await authFixture();
    const origin = "http://127.0.0.1:45998";
    const scopeUrl = `${origin}/remote.git`;
    git(f.bare, "config", "remote.origin.url", scopeUrl);
    const spawner = async (request: { argv: readonly string[]; cwd?: string; env?: NodeJS.ProcessEnv }) => {
      if (request.argv.includes("ls-remote")) {
        const stdout = new PassThrough(), stderr = new PassThrough();
        stderr.end(`${CHALLENGE(origin)}\n`); stdout.end();
        return { stdin: null, stdout, stderr, completed: Promise.resolve(row.result), cancel: async () => {} };
      }
      const child = spawn(request.argv[0]!, request.argv.slice(1), {
        cwd: request.cwd, env: request.env, stdio: ["pipe", "pipe", "pipe"],
      });
      const completed = new Promise<{ code: number; signal?: string }>((resolve) =>
        child.once("close", (code, signal) => resolve({ code: code ?? 128, ...(signal ? { signal } : {}) })));
      return { stdin: child.stdin, stdout: child.stdout, stderr: child.stderr, completed,
        cancel: async () => { child.kill(); await completed; } };
    };
    try {
      const error = await f.cache.withBoundaryProcessSpawner(spawner as never, new AbortController().signal,
        () => f.push(scopeUrl, true)).then(() => undefined, (e: unknown) => e);
      assert.ok(error instanceof Error, "the refresh failed");
      assert.equal(marked(error), row.expect, String(error));
    } finally { f.fx.cleanup(); }
  });
}
