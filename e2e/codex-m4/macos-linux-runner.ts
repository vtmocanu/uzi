// PRD #1287 C1 — the macOS Linux-container wrapper (D7 point 3), FULLY IMPLEMENTED as a pure
// argv/plan builder. The canonical macOS target runs the SAME strict P suite inside a
// lightweight pinned Linux container (NOT the full worker image). The maintainer owns the real
// macOS execution; the worker only builds and unit-tests the plan.
//
// Three stages, deliberately separated (D7 point 3 "separate image/package/dependency
// preparation from the offline execution stage"). The two PREP stages are network-enabled;
// only EXECUTE is offline:
//   • PREP (deps)  — `npm ci` from the COMMITTED lockfile INSIDE the container into a disposable
//                    cache volume (NEVER on the macOS host; agent-browser's install hook can
//                    clobber a host-wide symlink). Needs the registry, so NOT --network=none.
//   • PREP (codex) — provision the lock-verified Codex package into a disposable codex volume by
//                    running `agent/codex/install-codex.sh <arch>` with UZI_CODEX_PREFIX pointed
//                    at that volume. The installer retains fail-closed SHA256 verification and
//                    keeps the binaries OFF PATH. Needs the release artifact, so NOT
//                    --network=none. (D7 point 3 "reuse the lock-verified package"; "Linux CI may
//                    fetch only the lock-pinned release artifact during preparation".)
//   • EXECUTE      — the strict P suite, OFFLINE (--network=none). It mounts the prepared Linux
//                    node_modules volume AND the codex volume, both READ-ONLY.
//
// The codex volume is provisioned at, and mounted read-only into EXECUTE at, the image-baked
// prefix root /opt/uzi-codex (CODEX_PREFIX_MOUNT). This is the SIMPLER of the two options in D7
// point 3: because install-codex.sh lays the package down at ${UZI_CODEX_PREFIX}/<version> and
// resolveCodexBin's DEFAULT_IMAGE_ROOT is also /opt/uzi-codex, the existing image-baked branch
// resolves /opt/uzi-codex/<version>/bin/codex offline with NO env override threaded into the
// test process. EXECUTE runs --network=none with no way to install, so the volume is what makes
// resolveCodexBin succeed inside it.
//
// Every argv pins the `@sha256:` digest, selects the native architecture, drops all capabilities,
// sets no-new-privileges, and mounts ONLY disposable fixture/test inputs. The two preparation stages
// run as root so they can initialize root-owned named volumes; EXECUTE stays unprivileged and sees
// those volumes read-only. NONE mounts the Docker socket or any HOME. Treat the digest as a
// hand-reviewed pin (D7 point 3).

import path from "node:path";

import { resolveArch, type Arch } from "./provision.js";

/** The pinned multiarch runner image: node:26-bookworm (Node 26.12.1), manifest inspected 2026-10-31 with
 *  `docker buildx imagetools inspect` (amd64 + arm64 present). Not yet executed through this runner; the
 *  Node 24 image it replaces was verified 2026-09-12 (PRD D7 point 3). */
export const MACOS_LINUX_RUNNER_IMAGE = "docker.io/library/node:26-bookworm";
export const MACOS_LINUX_RUNNER_DIGEST =
  "sha256:3b764117159bda01d2396391e7789b6a9106af9729cfd001ef55e98557868310";
/** The exact `image@sha256:...` reference both stages run. */
export const MACOS_LINUX_RUNNER_REF = `${MACOS_LINUX_RUNNER_IMAGE}@${MACOS_LINUX_RUNNER_DIGEST}`;

/** An unprivileged default (node:bookworm ships the `node` user at uid 1000). */
const DEFAULT_USER = "1000:1000";

/** The strict P-layer suite (real-binary protocol tests). Single source of truth for the execute
 *  argv AND the maintainer's macOS container run. */
export const STRICT_P_SUITE: readonly string[] = [
  "startup-smoke.test.ts",
  "bound-provider-root.test.ts",
  "provider-effort-wire.test.ts",
  "codex-builtin-slugs-live.test.ts",
  "provider-effort-off-wire.test.ts",
  "provider-effort-precedence-wire.test.ts",
  "provider-advice-summary.test.ts",
  "provider-advice-judge.test.ts",
  "policy-real.test.ts",
  "native-bypass.test.ts",
  "native-exceptions.test.ts",
  "trust-construction.test.ts",
  "token-resume.test.ts",
  "phase-model-switch.test.ts",
  "large-resume.test.ts",
];

/** Where the disposable codex volume is provisioned and, read-only, mounted for EXECUTE. It
 *  matches resolveCodexBin's DEFAULT_IMAGE_ROOT so the existing image-baked branch resolves the
 *  package offline (install-codex.sh writes to ${UZI_CODEX_PREFIX}/<version>). */
const CODEX_PREFIX_MOUNT = "/opt/uzi-codex";

/** Where the provider effort wire fixtures (wire.json and codex-builtin-slugs.json) are mounted read-only for EXECUTE. */
const EFFORT_WIRE_FIXTURE_MOUNT = "/work/fixtures/provider-effort-wire";

export interface MacosLinuxRunOptions {
  /** The native architecture (`amd64` | `arm64`), chosen by the caller after prereq checks. */
  readonly arch: Arch;
  /** Host path to the `agent/` package (source of the committed lockfile + adapter src). */
  readonly agentDir: string;
  /** Host path to the `e2e/` tree (the M4 test inputs). */
  readonly e2eDir: string;
  /** Host path to `fixtures/provider-effort-wire` (issue #5112): provider-effort-wire.test.ts reads
   *  wire.json from it at /work/fixtures/provider-effort-wire, mounted read-only. */
  readonly effortWireFixtureDir: string;
  /** A docker VOLUME name for the prepared Linux node_modules (disposable/cache). NEVER a
   *  bind mount of the macOS host's node_modules. */
  readonly depsVolume: string;
  /** A docker VOLUME name for the lock-verified Codex package (disposable/cache). install-codex.sh
   *  writes ${UZI_CODEX_PREFIX}/<version> here in PREP; EXECUTE mounts it read-only. NEVER a bind
   *  mount of a host codex install, and its binaries never join PATH. */
  readonly codexVolume: string;
  /** Unprivileged EXECUTE-stage user, `uid:gid`. Defaults to 1000:1000. */
  readonly user?: string;
  /** Host path to THIS invocation's evidence JSONL (wired from CODEX_M4_EVIDENCE, unique per run).
   *  Its directory is bind-mounted to the container .evidence dir and its basename becomes the
   *  container CODEX_M4_EVIDENCE, so the offline P suite appends to exactly the per-invocation host
   *  file the native U leg + run-completeness share (never a fixed current.jsonl two concurrent runs
   *  collide on). Optional only so the pure-builder unit tests can omit it; the real entry
   *  (run-macos-linux.ts) HARD-FAILS when CODEX_M4_EVIDENCE is unset and always supplies it. */
  readonly evidenceHostFile?: string;
}

/** The three-stage plan. Each stage is a full argv (argv[0] === "docker"). `prep` and `prepCodex`
 *  are the two network-enabled preparation stages; `execute` is the offline P suite. */
export interface MacosLinuxRunPlan {
  readonly prep: readonly string[];
  readonly prepCodex: readonly string[];
  readonly execute: readonly string[];
}

function baseArgs(arch: Arch, user: string): string[] {
  // Shared hardening every stage carries. `--network=none` is added ONLY to EXECUTE.
  return [
    "docker", "run", "--rm",
    "--platform", `linux/${arch}`,
    "--cap-drop=ALL",
    "--security-opt=no-new-privileges",
    "--user", user,
  ];
}

/**
 * Build the three-stage macOS Linux-container run plan (two network-enabled prep stages, one
 * offline execute stage). Pure: no docker is invoked, no host mutation. {@link assertPrerequisites}
 * is the caller's hard-fail gate; this only shapes argv.
 */
export function buildMacosLinuxRunPlan(opts: MacosLinuxRunOptions): MacosLinuxRunPlan {
  const user = opts.user ?? DEFAULT_USER;
  const [scratchUid, scratchGid] = user.split(":");
  // The per-invocation evidence file on the HOST. Its directory is bind-mounted as the container
  // .evidence dir; its basename is what the container writes under that mount, so the container's
  // append lands on the exact host file the native leg + run-completeness use. Defaults to the
  // legacy current.jsonl ONLY for the pure-builder unit tests; the real entry (run-macos-linux.ts)
  // always passes the CODEX_M4_EVIDENCE path (and hard-fails when it is unset). Use path.posix:
  // these are always Unix-style host paths and the container path is Unix, so this stays
  // deterministic regardless of the platform building the plan.
  const evidenceHostFile =
    opts.evidenceHostFile ?? `${opts.e2eDir}/codex-m4/.evidence/current.jsonl`;
  const evidenceHostDir = path.posix.dirname(evidenceHostFile);
  const evidenceBasename = path.posix.basename(evidenceHostFile);
  const prep = [
    ...baseArgs(opts.arch, "0:0"),
    // Committed lockfile source (read-only); node_modules is the disposable volume npm ci fills.
    "-v", `${opts.agentDir}:/prep/agent:ro`,
    "-v", `${opts.depsVolume}:/prep/agent/node_modules`,
    "-w", "/prep/agent",
    MACOS_LINUX_RUNNER_REF,
    // `npm ci` from the COMMITTED lockfile, inside the container, into the cache volume.
    "npm", "ci",
  ];
  const prepCodex = [
    ...baseArgs(opts.arch, "0:0"),
    // The installer reads UZI_CODEX_PREFIX from the env; point it at the codex volume mountpoint.
    // UZI_CODEX_LOCK defaults to the sibling lock in the mounted agent tree.
    "-e", `UZI_CODEX_PREFIX=${CODEX_PREFIX_MOUNT}`,
    // agent/ (read-only) supplies install-codex.sh + codex-package.lock; the codex volume is
    // read-WRITE here so the installer can lay the verified package down at <prefix>/<version>.
    "-v", `${opts.agentDir}:/prep/agent:ro`,
    "-v", `${opts.codexVolume}:${CODEX_PREFIX_MOUNT}`,
    "-w", "/prep/agent",
    MACOS_LINUX_RUNNER_REF,
    // The pinned, SHA256-verified Codex package install (binaries stay OFF PATH — D7 point 3).
    "/prep/agent/codex/install-codex.sh", opts.arch,
  ];
  const execute = [
    ...baseArgs(opts.arch, user),
    // External network disabled during tests (D7 point 3).
    "--network=none",
    // Disposable, unprivileged scratch for #1566 observations and runner trees.
    "--tmpfs", `/work/.uzi/scratch:uid=${scratchUid},gid=${scratchGid},mode=0700`,
    // Point the P suite's recordEvidence at the mounted host evidence file (this invocation's
    // unique basename under the .evidence mount) so the container's codex/P evidence lands on the
    // HOST in the exact per-invocation file the native U run wrote (run-completeness merges them).
    "-e", `CODEX_M4_EVIDENCE=/work/e2e/codex-m4/.evidence/${evidenceBasename}`,
    // Test inputs read-only; the prepared Linux deps volume mounted read-only.
    "-v", `${opts.agentDir}:/work/agent:ro`,
    "-v", `${opts.e2eDir}:/work/e2e:ro`,
    // The committed provider effort wire fixture (issue #5112), read-only and at the repo-relative
    // path agent/test/provider-effort-wire-capture.ts resolves from /work/agent/test.
    "-v", `${opts.effortWireFixtureDir}:${EFFORT_WIRE_FIXTURE_MOUNT}:ro`,
    // A nested READ-WRITE mount over the read-only e2e parent (docker layers the more-specific
    // path as writable) so recordEvidence can append the P evidence to the HOST .evidence file.
    // The host source is the evidence file's OWN directory, so the container writes back to exactly
    // that per-invocation file (not a fixed current.jsonl two concurrent runs would collide on).
    "-v", `${evidenceHostDir}:/work/e2e/codex-m4/.evidence`,
    "-v", `${opts.depsVolume}:/work/agent/node_modules:ro`,
    // The provisioned codex volume mounted READ-ONLY at the image-baked prefix root, so
    // resolveCodexBin's existing image-baked branch finds /opt/uzi-codex/<version>/bin/codex
    // offline (no env override needed). No install is possible under --network=none.
    "-v", `${opts.codexVolume}:${CODEX_PREFIX_MOUNT}:ro`,
    "-w", "/work/agent",
    MACOS_LINUX_RUNNER_REF,
    // The strict, serial, bounded P subset of test:codex-m4, writing evidence
    // to the host via the read-write .evidence mount above.
    "node", "--import", "tsx", "--test", "--test-concurrency=1", "--test-timeout=120000",
    ...STRICT_P_SUITE.map((f) => `../e2e/codex-m4/${f}`),
  ];
  return { prep, prepCodex, execute };
}

/** The macOS-host facts the prerequisite gate inspects. */
export interface MacosLinuxPrereqEnv {
  /** The resolved `docker` binary path, or undefined when docker is missing. */
  readonly dockerPath: string | undefined;
  /** The macOS host's `process.arch`. */
  readonly nodeArch: string;
  /** Whether `/etc/codex` exists on the host (an unexpected managed config). */
  readonly etcCodexPresent: boolean;
}

/**
 * HARD-FAIL (throw) on missing docker, wrong/unsupported architecture, or an unexpected
 * /etc/codex (D7 point 3 — never a platform skip). Returns the resolved native {@link Arch} to
 * feed {@link buildMacosLinuxRunPlan}.
 */
export function assertPrerequisites(env: MacosLinuxPrereqEnv): Arch {
  if (env.dockerPath === undefined || env.dockerPath.length === 0) {
    throw new Error("macOS Linux-container runner requires docker; none was found");
  }
  const arch = resolveArch(env.nodeArch); // throws CodexProvisionError on an unsupported arch
  if (env.etcCodexPresent) {
    throw new Error("macOS Linux-container runner refuses to run with an unexpected /etc/codex present");
  }
  return arch;
}

/** Injectable seams so the worker can unit-test the orchestrator without a real macOS/docker run. */
export interface MacosLinuxExecDeps {
  readonly whichDocker: () => string | undefined;
  readonly nodeArch: string;
  readonly etcCodexPresent: boolean;
  readonly agentDir: string;
  readonly e2eDir: string;
  readonly effortWireFixtureDir: string;
  readonly depsVolume?: string;
  readonly codexVolume?: string;
  readonly user?: string;
  /** Host path to THIS invocation's evidence file (from CODEX_M4_EVIDENCE), threaded into
   *  buildMacosLinuxRunPlan. Optional here only so the orchestration unit tests can omit it (they
   *  don't assert the path); the entry always sets it and hard-fails when the env var is unset. */
  readonly evidenceHostFile?: string;
  /** Run one docker stage argv; returns its exit code (0 = ok). */
  readonly runStage: (argv: readonly string[]) => number;
  readonly log?: (message: string) => void;
}

/**
 * Prereq-gate (HARD-FAIL on missing docker / unsupported arch / unexpected /etc/codex via
 * {@link assertPrerequisites}), build the plan, then run prep → prepCodex → execute in order,
 * throwing on the first non-zero stage. Pure orchestration over injected seams; the entry
 * (run-macos-linux.ts) wires the real docker/child_process seams.
 */
export function executeMacosLinuxRun(deps: MacosLinuxExecDeps): void {
  const arch = assertPrerequisites({
    dockerPath: deps.whichDocker(),
    nodeArch: deps.nodeArch,
    etcCodexPresent: deps.etcCodexPresent,
  });
  const plan = buildMacosLinuxRunPlan({
    arch,
    agentDir: deps.agentDir,
    e2eDir: deps.e2eDir,
    effortWireFixtureDir: deps.effortWireFixtureDir,
    depsVolume: deps.depsVolume ?? "uzi-codex-m4-deps",
    codexVolume: deps.codexVolume ?? "uzi-codex-m4-codex",
    evidenceHostFile: deps.evidenceHostFile,
    user: deps.user,
  });
  const stages: readonly [string, readonly string[]][] = [
    ["prep (npm ci)", plan.prep],
    ["prepCodex (install-codex.sh)", plan.prepCodex],
    ["execute (strict P suite)", plan.execute],
  ];
  for (const [name, argv] of stages) {
    deps.log?.(`[codex-m4 macos] ${name}: ${argv.join(" ")}`);
    const code = deps.runStage(argv);
    if (code !== 0) throw new Error(`macOS Linux-container stage "${name}" exited ${code}`);
  }
}
