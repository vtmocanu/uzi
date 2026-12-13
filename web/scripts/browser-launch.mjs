// Which Chromium runs a browser test, and the flags it needs. Shared by the vitest browser
// config (vitest.browser.config.ts) and the runtime-web-modules harness
// (scripts/modules-browser-test.mjs) so the two cannot drift.
//
// CI and contributors use Playwright's pinned download (`npx playwright install chromium`).
// A uzi worker has none, but bakes its own Chromium at the stable /opt/uzi-toolchain/bin
// handle (agent/templates/base/Dockerfile), and gate:web runs there.
// AGENT_BROWSER_EXECUTABLE_PATH now reaches Claude-lane and off-mode Codex command shells
// (pointing at the uzi-chromium wrapper), but this resolution still detects the raw binary on
// disk and passes its own launch flags. UZI_WEB_BROWSER_CHROMIUM overrides both.
//
// A non-Playwright Chromium needs the worker's launch flags: --no-sandbox (the hardened,
// unprivileged, no-new-privileges worker cannot use Chromium's setuid sandbox) and
// --disable-dev-shm-usage (a 64MB /dev/shm). FONTCONFIG_FILE is re-supplied for the same
// sparse-env reason; the nix Chromium ships no fonts of its own.
//
// The worker Chromium also gets a TMPDIR short enough for its process-singleton socket.
// Chromium binds `$TMPDIR/org.chromium.Chromium.XXXXXX/SingletonSocket` and aborts with
// "Socket path too long" past the 107-byte sun_path limit, which a worker's own TMPDIR
// (and an absolute path under a worker clone's .uzi/scratch) already exceeds. A TMPDIR that
// fits is passed through untouched; otherwise Chromium gets the worktree's .uzi/scratch,
// spelled relative to the cwd it inherits (Playwright passes none), and /tmp only when there
// is no scratch dir or it cannot be spelled short enough. Only Chromium's own env changes:
// the node process, and so Playwright's profile and artifact dirs, keep the caller's TMPDIR.
// An explicit UZI_WEB_BROWSER_CHROMIUM keeps today's env exactly (a wrapper may cd or derive
// other dirs from TMPDIR). With a relative TMPDIR the profile's SingletonSocket symlink is
// relative too and dangles from the profile dir, so a second Chromium could not find the
// first through it: harmless for Playwright's fresh per-launch profiles, but do not reuse
// this for a persistent profile.

import { existsSync, realpathSync, statSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const WORKER_CHROMIUM = "/opt/uzi-toolchain/bin/chromium";
const WORKER_FONTCONFIG = "/etc/fonts/fonts.conf";

// `/org.chromium.Chromium.XXXXXX/SingletonSocket` is 45 bytes; 100 leaves headroom under the
// 107-byte sun_path limit (the same budgets as agent/test/short-sock-dir.ts).
const SOCKET_SUFFIX_BYTES = 45;
const SUN_PATH_BUDGET = 100;

const fits = (p) => p !== "" && Buffer.byteLength(p) + SOCKET_SUFFIX_BYTES <= SUN_PATH_BUDGET;

/**
 * The TMPDIR to hand Chromium: `tmpdir` itself when its singleton socket path fits, else
 * `scratchDir` spelled relative to `cwd` (Chromium's own cwd) when that fits, else "/tmp".
 */
export function chromiumTmpdir(tmpdir, cwd, scratchDir) {
  if (fits(tmpdir)) return tmpdir;
  if (scratchDir) {
    const rel = path.relative(cwd, scratchDir);
    if (fits(rel)) return rel;
  }
  return "/tmp";
}

/** The worktree's .uzi/scratch (realpath), or null when this checkout has none. */
function defaultScratchDir() {
  const dir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..", ".uzi", "scratch");
  try {
    return statSync(dir).isDirectory() ? realpathSync(dir) : null;
  } catch {
    return null;
  }
}

/**
 * Playwright `launchOptions` for the resolved Chromium; `{}` means Playwright's own.
 * `deps` is a test seam; production callers pass nothing.
 */
export function chromiumLaunchOptions(deps = {}) {
  const env = deps.env ?? process.env;
  const workerChromium = deps.workerChromium ?? WORKER_CHROMIUM;
  const override = env.UZI_WEB_BROWSER_CHROMIUM;
  const executablePath = override || (existsSync(workerChromium) ? workerChromium : undefined);
  if (!executablePath) return {};
  const childEnv = {
    ...env,
    ...(!env.FONTCONFIG_FILE && existsSync(WORKER_FONTCONFIG) ? { FONTCONFIG_FILE: WORKER_FONTCONFIG } : {}),
  };
  if (!override) {
    const cwd = deps.cwd ?? process.cwd();
    const scratchDir = "scratchDir" in deps ? deps.scratchDir : defaultScratchDir();
    childEnv.TMPDIR = chromiumTmpdir(env.TMPDIR || os.tmpdir(), cwd, scratchDir);
  }
  return {
    executablePath,
    args: ["--no-sandbox", "--disable-dev-shm-usage"],
    env: childEnv,
  };
}
