// node --test web/scripts/browser-launch.test.mjs
// The worker Chromium's TMPDIR must leave room for its process-singleton socket
// (`$TMPDIR/org.chromium.Chromium.XXXXXX/SingletonSocket`, 107-byte sun_path limit), or the
// browser aborts with "Socket path too long" before any browser test runs.
//
// A namespace import, so a launcher without chromiumTmpdir still loads and the wiring case
// fails on its assertion rather than at module load.
import assert from "node:assert/strict";
import { existsSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { after, describe, it } from "node:test";
import * as launch from "./browser-launch.mjs";

const SUFFIX = "/org.chromium.Chromium.XXXXXX/SingletonSocket";
const socketFits = (dir) => Buffer.byteLength(dir + SUFFIX) <= 100;

const tmp = mkdtempSync(path.join(tmpdir(), "browser-launch-"));
after(() => rmSync(tmp, { recursive: true, force: true }));

describe("chromiumTmpdir", () => {
  const scratch = "/w/repo/.uzi/scratch";
  const cwd = "/w/repo/web";
  const pad = (n) => "/" + "x".repeat(n - 1);

  it("passes a TMPDIR whose socket path fits through unchanged, relative ones included", () => {
    assert.equal(launch.chromiumTmpdir("/tmp", cwd, scratch), "/tmp");
    assert.equal(launch.chromiumTmpdir("../.uzi/scratch/tmp-a", cwd, scratch), "../.uzi/scratch/tmp-a");
  });

  it("keeps a 55-byte TMPDIR and replaces a 56-byte one", () => {
    assert.equal(launch.chromiumTmpdir(pad(55), cwd, scratch), pad(55));
    assert.equal(launch.chromiumTmpdir(pad(56), cwd, scratch), "../.uzi/scratch");
  });

  it("sends a worker's own long TMPDIR to the worktree scratch, spelled relative to cwd", () => {
    const workerDefault = "/data/runner/.tmp/uzi-runner/run-9171b1e6-a88c-4d01-b260-672992ece9bb";
    assert.equal(launch.chromiumTmpdir(workerDefault, cwd, scratch), "../.uzi/scratch");
  });

  it("sends a long absolute scratch TMPDIR to the scratch root", () => {
    const longScratch = "/data/runner/" + "c".repeat(120) + "/.uzi/scratch/tmp-e2e";
    const repo = "/data/runner/" + "c".repeat(120);
    assert.equal(launch.chromiumTmpdir(longScratch, repo + "/web", repo + "/.uzi/scratch"), "../.uzi/scratch");
  });

  it("falls back to /tmp with no scratch dir, or one that cannot be spelled short enough", () => {
    assert.equal(launch.chromiumTmpdir(pad(80), cwd, null), "/tmp");
    assert.equal(launch.chromiumTmpdir(pad(80), "/", pad(80)), "/tmp");
  });
});

describe("chromiumLaunchOptions", () => {
  const fakeChromium = path.join(tmp, "chromium");
  writeFileSync(fakeChromium, "");
  const workerChromium = existsSync("/opt/uzi-toolchain/bin/chromium") ? "/opt/uzi-toolchain/bin/chromium" : fakeChromium;

  it("hands the worker Chromium a TMPDIR its singleton socket fits in (the process TMPDIR when it fits)", () => {
    const scratchDir = mkdtempSync(path.join(tmp, "s-"));
    const cwd = path.dirname(scratchDir);
    const env = { ...process.env };
    delete env.UZI_WEB_BROWSER_CHROMIUM;
    const parentTmpdir = env.TMPDIR || tmpdir();
    const opts = launch.chromiumLaunchOptions({ workerChromium, env, cwd, scratchDir });
    assert.equal(opts.executablePath, workerChromium);
    const got = opts.env.TMPDIR;
    assert.ok(socketFits(got), `Chromium TMPDIR ${JSON.stringify(got)} leaves no room for its singleton socket`);
    const want = socketFits(parentTmpdir) ? parentTmpdir : scratchDir;
    assert.equal(path.resolve(cwd, got), path.resolve(cwd, want));
  });

  it("rewrites a long TMPDIR to the scratch dir relative to cwd, whatever the host TMPDIR", () => {
    const scratchDir = mkdtempSync(path.join(tmp, "s-"));
    const cwd = path.dirname(scratchDir);
    const opts = launch.chromiumLaunchOptions({ workerChromium, env: { TMPDIR: "/" + "y".repeat(120) }, cwd, scratchDir });
    assert.equal(opts.env.TMPDIR, path.relative(cwd, scratchDir));
  });

  it("passes a short TMPDIR to the worker Chromium byte for byte (no normalizing, no absolutizing)", () => {
    const short = "./t//a/../b/";
    const opts = launch.chromiumLaunchOptions({ workerChromium, env: { TMPDIR: short }, cwd: "/w/web", scratchDir: "/w/.uzi/scratch" });
    assert.equal(opts.env.TMPDIR, short);
  });

  it("leaves an explicit UZI_WEB_BROWSER_CHROMIUM's TMPDIR untouched", () => {
    const longTmp = "/" + "y".repeat(120);
    const opts = launch.chromiumLaunchOptions({
      workerChromium,
      env: { UZI_WEB_BROWSER_CHROMIUM: "/opt/custom/chromium", TMPDIR: longTmp },
      cwd: "/",
      scratchDir: "/s",
    });
    assert.equal(opts.executablePath, "/opt/custom/chromium");
    assert.equal(opts.env.TMPDIR, longTmp);
  });

  it("returns {} (Playwright's own Chromium) with no override and no worker Chromium", () => {
    const opts = launch.chromiumLaunchOptions({ workerChromium: path.join(tmp, "absent"), env: {}, cwd: "/", scratchDir: null });
    assert.deepEqual(opts, {});
  });
});
